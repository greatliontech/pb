package gen

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/greatliontech/ocifs"
	"github.com/greatliontech/provenance"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
)

// ParsePullPolicy maps pb's `plugin_pull` setting (`if-not-present`, `always`,
// or `never`) onto `ocifs.PullPolicy` (`REQ-codegen-oci-verify`).
func ParsePullPolicy(raw string) (ocifs.PullPolicy, error) {
	switch raw {
	case "", "if-not-present":
		return ocifs.PullIfNotPresent, nil
	case "always":
		return ocifs.PullAlways, nil
	case "never":
		return ocifs.PullNever, nil
	default:
		return 0, fmt.Errorf("%w: invalid plugin_pull %q (want if-not-present, always, or never)", ErrConfig, raw)
	}
}

// --- Offline OCI Carrier Evidence Store (`REQ-trust-oci-evidence`) ---

// EvidenceStore persists verified OCI signature carriers by manifest-list
// `sha256:<hex>` digest under `<cache>/plugins/evidence` so offline
// re-verification (`plugin_pull: never`, `pb dep verify`, `--locked`) holds
// with zero network I/O (`REQ-trust-oci-evidence`, `REQ-trust-offline-root`).
type EvidenceStore struct {
	root string
}

// NewEvidenceStore constructs an EvidenceStore rooted at `dir`.
func NewEvidenceStore(dir string) *EvidenceStore {
	return &EvidenceStore{root: filepath.Clean(dir)}
}

type persistedCarriersWire struct {
	FormatVersion int                    `json:"formatVersion"`
	Digest        string                 `json:"digest"`
	Carriers      []persistedCarrierItem `json:"carriers"`
}

type persistedCarrierItem struct {
	Kind             string `json:"kind"` // "sigstore-bundle" or "simple-signing"
	Where            string `json:"where,omitempty"`
	BundleB64        string `json:"bundle,omitempty"`
	PayloadB64       string `json:"payload,omitempty"`
	Signature        string `json:"signature,omitempty"`
	Certificate      string `json:"certificate,omitempty"`
	Chain            string `json:"chain,omitempty"`
	RekorBundle      string `json:"rekorBundle,omitempty"`
	RFC3161Timestamp string `json:"rfc3161Timestamp,omitempty"`
}

func (s *EvidenceStore) pathForDigest(digest string) (string, error) {
	if err := config.ValidateSHA256Digest(digest); err != nil {
		return "", err
	}
	hexPart := strings.TrimPrefix(digest, "sha256:")
	return filepath.Join(s.root, "sha256", hexPart+".json"), nil
}

func carrierDedupKey(it persistedCarrierItem) string {
	return strings.Join([]string{
		it.Kind,
		it.BundleB64,
		it.PayloadB64,
		it.Signature,
		it.Certificate,
		it.Chain,
		it.RekorBundle,
		it.RFC3161Timestamp,
	}, "\x00")
}

func encodeCarrierItem(c ocifs.Carrier) (persistedCarrierItem, bool) {
	switch c.Kind {
	case ocifs.CarrierSigstoreBundle:
		return persistedCarrierItem{
			Kind:      "sigstore-bundle",
			Where:     c.Where,
			BundleB64: base64.StdEncoding.EncodeToString(c.BundleJSON),
		}, true
	case ocifs.CarrierSimpleSigning:
		if c.SimpleSigning == nil {
			return persistedCarrierItem{}, false
		}
		return persistedCarrierItem{
			Kind:             "simple-signing",
			Where:            c.Where,
			PayloadB64:       base64.StdEncoding.EncodeToString(c.SimpleSigning.Payload),
			Signature:        c.SimpleSigning.Signature,
			Certificate:      c.SimpleSigning.Certificate,
			Chain:            c.SimpleSigning.Chain,
			RekorBundle:      c.SimpleSigning.RekorBundle,
			RFC3161Timestamp: c.SimpleSigning.RFC3161Timestamp,
		}, true
	default:
		return persistedCarrierItem{}, false
	}
}

// Save atomically persists verified `carriers` for `digest` (`sha256:<hex>`),
// merging with any previously cached carriers for the same content-addressed
// digest so multi-signer or multi-repository evidence never overwrites earlier
// verified signers (`REQ-trust-oci-evidence`, `REQ-trust-existential`).
func (s *EvidenceStore) Save(digest string, carriers []ocifs.Carrier) error {
	if s == nil || s.root == "" {
		return nil
	}
	dest, err := s.pathForDigest(digest)
	if err != nil {
		return err
	}
	existing, _, err := s.Load(digest)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(existing)+len(carriers))
	items := make([]persistedCarrierItem, 0, len(existing)+len(carriers))
	for _, c := range existing {
		it, ok := encodeCarrierItem(c)
		if !ok {
			continue
		}
		k := carrierDedupKey(it)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		items = append(items, it)
	}
	for _, c := range carriers {
		it, ok := encodeCarrierItem(c)
		if !ok {
			continue
		}
		k := carrierDedupKey(it)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		items = append(items, it)
	}
	doc := persistedCarriersWire{
		FormatVersion: 1,
		Digest:        digest,
		Carriers:      items,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	return config.WriteAtomicRegularFileMkdir(dest, raw, 0o644)
}

// Load reads persisted OCI signature carriers for `digest` (`sha256:<hex>`).
// Returns `(nil, false, nil)` if no evidence file exists for `digest`.
func (s *EvidenceStore) Load(digest string) ([]ocifs.Carrier, bool, error) {
	if s == nil || s.root == "" {
		return nil, false, nil
	}
	p, err := s.pathForDigest(digest)
	if err != nil {
		return nil, false, err
	}
	info, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: cached plugin evidence %s is not a regular file", ErrVerify, p)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, false, err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var doc persistedCarriersWire
	if err := dec.Decode(&doc); err != nil {
		return nil, false, fmt.Errorf("%w: corrupt cached plugin evidence %s: %v", ErrVerify, p, err)
	}
	var trailing any
	if tErr := dec.Decode(&trailing); !errors.Is(tErr, io.EOF) {
		return nil, false, fmt.Errorf("%w: trailing data in cached plugin evidence %s", ErrVerify, p)
	}
	if doc.FormatVersion != 1 || doc.Digest != digest {
		return nil, false, fmt.Errorf("%w: mismatched cached plugin evidence %s", ErrVerify, p)
	}
	out := make([]ocifs.Carrier, 0, len(doc.Carriers))
	for _, it := range doc.Carriers {
		switch it.Kind {
		case "sigstore-bundle":
			b, dErr := base64.StdEncoding.DecodeString(it.BundleB64)
			if dErr != nil {
				return nil, false, fmt.Errorf("%w: invalid base64 bundle in %s: %v", ErrVerify, p, dErr)
			}
			out = append(out, ocifs.Carrier{
				Where:      it.Where,
				Kind:       ocifs.CarrierSigstoreBundle,
				BundleJSON: b,
			})
		case "simple-signing":
			payload, dErr := base64.StdEncoding.DecodeString(it.PayloadB64)
			if dErr != nil {
				return nil, false, fmt.Errorf("%w: invalid base64 payload in %s: %v", ErrVerify, p, dErr)
			}
			out = append(out, ocifs.Carrier{
				Where: it.Where,
				Kind:  ocifs.CarrierSimpleSigning,
				SimpleSigning: &ocifs.SimpleSigning{
					Payload:          payload,
					Signature:        it.Signature,
					Certificate:      it.Certificate,
					Chain:            it.Chain,
					RekorBundle:      it.RekorBundle,
					RFC3161Timestamp: it.RFC3161Timestamp,
				},
			})
		default:
			return nil, false, fmt.Errorf("%w: unknown carrier kind %q in %s", ErrVerify, it.Kind, p)
		}
	}
	return out, true, nil
}

// ToProvenanceCarriers converts `ocifs.Carrier` items into `provenance.ImageCarrier` values.
func ToProvenanceCarriers(items []ocifs.Carrier) []provenance.ImageCarrier {
	out := make([]provenance.ImageCarrier, 0, len(items))
	for _, c := range items {
		switch c.Kind {
		case ocifs.CarrierSigstoreBundle:
			out = append(out, provenance.SigstoreBundle{JSON: c.BundleJSON})
		case ocifs.CarrierSimpleSigning:
			if c.SimpleSigning != nil {
				out = append(out, provenance.SimpleSigningEnvelope{
					Payload:          c.SimpleSigning.Payload,
					Signature:        c.SimpleSigning.Signature,
					Certificate:      c.SimpleSigning.Certificate,
					Chain:            c.SimpleSigning.Chain,
					RekorBundle:      c.SimpleSigning.RekorBundle,
					RFC3161Timestamp: c.SimpleSigning.RFC3161Timestamp,
				})
			}
		}
	}
	return out
}

// --- OCI Plugin Acquirer (`ocifs` + `provenance` + `Hold` + `ExportVerified`) ---

// AcquirerOptions configures an OCI plugin `Acquirer`.
type AcquirerOptions struct {
	// CacheDir is the root pb cache directory (`<CacheDir>/plugins/{oci,evidence}`).
	CacheDir    string
	PullPolicy  ocifs.PullPolicy
	TrustConfig *config.TrustConfig
	TrustedRoot *provenance.TrustedRoot
	Transport   http.RoundTripper
	Auth        map[string]authn.AuthConfig
	HostOS      string
	HostArch    string
}

type activeVerifyState struct {
	declaredRef    string
	pullPolicy     ocifs.PullPolicy
	trustCfg       *config.TrustConfig
	trustedRoot    *provenance.TrustedRoot
	existingPin    *config.PluginPin
	allowPinUpdate bool
	wantDigest     string
	skipTrust      bool

	resolvedDigest string
	isIndex        bool
	platforms      []v1.Platform
	verifiedPin    config.PluginPin
}

// Acquirer resolves, verifies, pins, holds, and exports OCI plugin images
// (`REQ-codegen-oci-verify`, `REQ-trust-oci-evidence`).
type Acquirer struct {
	pluginDir   string
	ociDir      string
	evidence    *EvidenceStore
	ofs         *ocifs.OCIFS
	pullPolicy  ocifs.PullPolicy
	trustCfg    *config.TrustConfig
	trustedRoot *provenance.TrustedRoot
	transport   http.RoundTripper
	hostOS      string
	hostArch    string

	mu     sync.Mutex
	active *activeVerifyState
}

// NewAcquirer constructs an `Acquirer` backed by `<CacheDir>/plugins`.
func NewAcquirer(opts AcquirerOptions) (*Acquirer, error) {
	cacheDir := opts.CacheDir
	if strings.TrimSpace(cacheDir) == "" {
		def, err := config.DefaultCacheDir(runtime.GOOS, os.Getenv)
		if err != nil {
			return nil, err
		}
		cacheDir = def
	}
	absCache, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	tr := opts.TrustedRoot
	if tr == nil {
		tr, err = fetch.EmbeddedTrustedRoot()
		if err != nil {
			return nil, err
		}
	}
	tc := opts.TrustConfig
	if tc == nil {
		tc = &config.TrustConfig{Posture: config.PostureAllowUnsigned}
	}
	hostOS := opts.HostOS
	if hostOS == "" {
		hostOS = runtime.GOOS
	}
	hostArch := opts.HostArch
	if hostArch == "" {
		hostArch = runtime.GOARCH
	}

	pluginDir := filepath.Join(absCache, "plugins")
	ociDir := filepath.Join(pluginDir, "oci")
	evDir := filepath.Join(pluginDir, "evidence")

	a := &Acquirer{
		pluginDir:   pluginDir,
		ociDir:      ociDir,
		evidence:    NewEvidenceStore(evDir),
		pullPolicy:  opts.PullPolicy,
		trustCfg:    tc,
		trustedRoot: tr,
		transport:   opts.Transport,
		hostOS:      hostOS,
		hostArch:    hostArch,
	}

	ocifsOpts := []ocifs.Option{
		ocifs.WithWorkDir(ociDir),
		ocifs.WithPullPolicy(opts.PullPolicy),
		ocifs.WithDefaultPlatform(v1.Platform{OS: hostOS, Architecture: hostArch}),
		ocifs.WithEnableDefaultKeychain(),
		ocifs.WithVerifyCachedExports(),
		ocifs.WithVerifier(a.verifyIdentity),
	}
	if opts.Transport != nil {
		ocifsOpts = append(ocifsOpts, ocifs.WithTransport(opts.Transport))
	}
	for _, pfx := range slices.Sorted(maps.Keys(opts.Auth)) {
		ocifsOpts = append(ocifsOpts, ocifs.WithAuthSource(pfx, opts.Auth[pfx]))
	}

	ofs, err := ocifs.New(ocifsOpts...)
	if err != nil {
		return nil, err
	}
	a.ofs = ofs
	return a, nil
}

// Close releases the underlying `ocifs` bookkeeping handles.
func (a *Acquirer) Close() error {
	if a == nil || a.ofs == nil {
		return nil
	}
	return a.ofs.Close()
}

// Evidence returns the acquirer's offline OCI signature carrier store.
func (a *Acquirer) Evidence() *EvidenceStore {
	return a.evidence
}

func (a *Acquirer) verifyIdentity(ctx context.Context, id ocifs.ResolvedIdentity) error {
	if id.Digest.Algorithm != "sha256" || len(id.Digest.Hex) != 64 {
		return fmt.Errorf("%w: unsupported top-level digest %q (want sha256:<64-hex>)", ErrVerify, id.Digest)
	}
	sum := sha256.Sum256(id.Artifact)
	if hex.EncodeToString(sum[:]) != id.Digest.Hex {
		return fmt.Errorf("%w: top-level artifact digest mismatch: got sha256:%x, want %s", ErrVerify, sum, id.Digest)
	}

	isIdx, plats, err := inspectTopLevelArtifact(id.Artifact)
	if err != nil {
		return fmt.Errorf("%w: invalid top-level OCI artifact %s: %v", ErrVerify, id.Digest, err)
	}

	av := a.active
	if av == nil {
		return fmt.Errorf("%w: unexpected unguarded verification callback for %s", ErrVerify, id.Reference)
	}
	av.resolvedDigest = id.Digest.String()
	av.isIndex = isIdx
	av.platforms = plats

	if av.wantDigest != "" && id.Digest.String() != av.wantDigest {
		return fmt.Errorf("%w: plugin %s resolved to %s during materialization, expected verified digest %s",
			ErrVerify, av.declaredRef, id.Digest, av.wantDigest)
	}
	if av.skipTrust {
		return nil
	}

	rule, err := fetch.EvaluatePluginTrustRule(av.trustCfg, av.declaredRef)
	if err != nil {
		return err
	}
	if av.existingPin != nil && !av.allowPinUpdate {
		if err := fetch.VerifyLockedPluginPin(av.trustCfg, *av.existingPin); err != nil {
			return err
		}
		if av.existingPin.Digest != "" && id.Digest.String() != av.existingPin.Digest {
			return fmt.Errorf("%w: plugin %s resolved to %s, does not match pinned digest %s in pb.lock (run `pb dep update %s` to re-pin explicitly)",
				fetch.ErrNoDowngrade, av.declaredRef, id.Digest, av.existingPin.Digest, av.declaredRef)
		}
	}

	digestStr := id.Digest.String()
	needProvenance := rule.Posture == config.PostureRequireProvenance ||
		(av.existingPin != nil && !av.allowPinUpdate && av.existingPin.Provenance.Type != "" && av.existingPin.Provenance.Type != config.ProvNone)

	// 1. Try offline cached carrier evidence first (unless `plugin_pull: always` asks for fresh discovery).
	if av.pullPolicy != ocifs.PullAlways {
		cached, hasCached, lErr := a.evidence.Load(digestStr)
		if lErr != nil {
			return lErr
		}
		if hasCached || av.pullPolicy == ocifs.PullNever || !needProvenance {
			rec, vErr := fetch.VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, ToProvenanceCarriers(cached), rule, av.trustedRoot)
			if vErr == nil {
				cand := config.PluginPin{
					Ref:        av.declaredRef,
					Scheme:     "oci",
					Digest:     digestStr,
					Provenance: rec,
				}
				transErr := error(nil)
				if av.existingPin != nil {
					transErr = fetch.VerifyPluginPinTransition(*av.existingPin, cand, av.allowPinUpdate)
				}
				if transErr == nil {
					av.verifiedPin = cand
					return nil
				}
				// When `EvidenceStore` holds merged carriers from multiple signers for the same
				// content-addressed digest, test each cached carrier individually so an earlier
				// co-signer never masks the pinned signer (`REQ-trust-existential`, `REQ-trust-no-downgrade`).
				if av.existingPin != nil && !av.allowPinUpdate && len(cached) > 1 {
					for _, single := range cached {
						sRec, sErr := fetch.VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, ToProvenanceCarriers([]ocifs.Carrier{single}), rule, av.trustedRoot)
						if sErr != nil {
							continue
						}
						sCand := config.PluginPin{
							Ref:        av.declaredRef,
							Scheme:     "oci",
							Digest:     digestStr,
							Provenance: sRec,
						}
						if fetch.VerifyPluginPinTransition(*av.existingPin, sCand, av.allowPinUpdate) == nil {
							av.verifiedPin = sCand
							return nil
						}
					}
				}
				if av.pullPolicy == ocifs.PullNever {
					return transErr
				}
			} else if av.pullPolicy == ocifs.PullNever {
				return vErr
			}
		}
	}

	// 2. Discover attached Sigstore bundle referrers / legacy cosign referrers / `.sig` tag carriers lazily (`REQ-trust-oci-evidence`).
	var discovered []ocifs.Carrier
	var rejectedErrs []error
	for carrier, dErr := range a.ofs.DiscoverCarriers(ctx, av.declaredRef, id.Digest) {
		if dErr != nil {
			if errors.Is(dErr, ocifs.ErrRejectedCarrier) {
				rejectedErrs = append(rejectedErrs, dErr)
				continue
			}
			if !needProvenance {
				// Unsigned image under verifier-less allow-unsigned where registry has no carrier endpoints.
				break
			}
			return fmt.Errorf("%w: discovering carriers for %s (%s): %v", ErrVerify, av.declaredRef, digestStr, dErr)
		}
		discovered = append(discovered, carrier)

		// Existential short-circuit: stop fetching later carriers as soon as one satisfies policy and no-downgrade (`REQ-trust-existential`).
		if needProvenance {
			rec, vErr := fetch.VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, ToProvenanceCarriers([]ocifs.Carrier{carrier}), rule, av.trustedRoot)
			if vErr == nil && rec.Type != config.ProvNone {
				cand := config.PluginPin{
					Ref:        av.declaredRef,
					Scheme:     "oci",
					Digest:     digestStr,
					Provenance: rec,
				}
				if av.existingPin == nil || fetch.VerifyPluginPinTransition(*av.existingPin, cand, av.allowPinUpdate) == nil {
					if sErr := a.evidence.Save(digestStr, []ocifs.Carrier{carrier}); sErr != nil {
						return sErr
					}
					av.verifiedPin = cand
					return nil
				}
			}
		}
	}

	rec, err := fetch.VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, ToProvenanceCarriers(discovered), rule, av.trustedRoot)
	if err != nil {
		if len(rejectedErrs) > 0 {
			return fmt.Errorf("%w (rejected malformed carriers: %v)", err, errors.Join(rejectedErrs...))
		}
		return err
	}
	cand := config.PluginPin{
		Ref:        av.declaredRef,
		Scheme:     "oci",
		Digest:     digestStr,
		Provenance: rec,
	}
	if av.existingPin != nil {
		if err := fetch.VerifyPluginPinTransition(*av.existingPin, cand, av.allowPinUpdate); err != nil {
			return err
		}
	}
	if len(discovered) > 0 {
		if err := a.evidence.Save(digestStr, discovered); err != nil {
			return err
		}
	}
	av.verifiedPin = cand
	return nil
}

func inspectTopLevelArtifact(raw []byte) (isIndex bool, platforms []v1.Platform, err error) {
	var probe struct {
		MediaType string          `json:"mediaType"`
		Manifests []v1.Descriptor `json:"manifests"`
		Layers    []v1.Descriptor `json:"layers"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false, nil, err
	}
	if len(probe.Manifests) > 0 || strings.Contains(probe.MediaType, "index") || strings.Contains(probe.MediaType, "manifest.list") {
		for _, m := range probe.Manifests {
			if m.Platform != nil && m.Platform.OS != "" && m.Platform.Architecture != "" {
				// Ignore OCI attestation manifests (`unknown/unknown`).
				if m.Platform.OS == "unknown" && m.Platform.Architecture == "unknown" {
					continue
				}
				platforms = append(platforms, *m.Platform)
			}
		}
		return true, platforms, nil
	}
	return false, nil, nil
}

// ResolvedOCIPlugin holds a verified top-level OCI plugin resolution ready to
// be pinned in `pb.lock` before any plugin executes (`REQ-codegen-oci-verify`).
type ResolvedOCIPlugin struct {
	Ref       string
	Repo      string
	Pin       config.PluginPin
	IsIndex   bool
	Platforms []v1.Platform
	fromTag   bool
}

// HasPlatform reports whether `r` advertises at least one entry matching `osName/arch`.
func (r *ResolvedOCIPlugin) HasPlatform(osName, arch string) bool {
	if !r.IsIndex {
		// Direct single-platform manifest: platform is checked strictly on PullWithPlatform.
		return true
	}
	for _, p := range r.Platforms {
		if p.OS == osName && p.Architecture == arch {
			return true
		}
	}
	return false
}

// PublishesLinuxOnly reports whether `r` is an index whose published platform
// entries are all `linux/*` (`REQ-codegen-container-and-local`).
func (r *ResolvedOCIPlugin) PublishesLinuxOnly() bool {
	if !r.IsIndex || len(r.Platforms) == 0 {
		return false
	}
	for _, p := range r.Platforms {
		if p.OS != "linux" {
			return false
		}
	}
	return true
}

// ResolvePlugin resolves and verifies `ref` (`<registry>/<repo>:<tag>`) against
// the active pull policy, `trust` config, and optional `existingPin` (`REQ-codegen-oci-verify`).
func (a *Acquirer) ResolvePlugin(
	ctx context.Context,
	ref string,
	existingPin *config.PluginPin,
	allowPinUpdate bool,
) (*ResolvedOCIPlugin, error) {
	if err := config.ValidateOCIPluginRef(ref); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	repo := fetch.OCIRepositoryOf(ref)

	a.mu.Lock()
	defer a.mu.Unlock()

	state := &activeVerifyState{
		declaredRef:    ref,
		pullPolicy:     a.pullPolicy,
		trustCfg:       a.trustCfg,
		trustedRoot:    a.trustedRoot,
		existingPin:    existingPin,
		allowPinUpdate: allowPinUpdate,
	}
	a.active = state
	defer func() { a.active = nil }()

	fromTag := true
	queryRef := ref
	if existingPin != nil && existingPin.Digest != "" && !allowPinUpdate && a.pullPolicy != ocifs.PullAlways {
		queryRef = repo + "@" + existingPin.Digest
		fromTag = false
	}

	resolved, err := a.ofs.Resolve(ctx, queryRef, ocifs.ResolveUnder(a.pullPolicy))
	if err != nil {
		var verr *ocifs.VerificationError
		if errors.As(err, &verr) {
			return nil, verr.Err
		}
		return nil, fmt.Errorf("%w: resolving %s: %v", ErrVerify, ref, err)
	}
	if state.verifiedPin.Digest == "" || state.verifiedPin.Digest != resolved.Digest.String() {
		return nil, fmt.Errorf("%w: verification seam did not record pin for %s", ErrVerify, ref)
	}

	return &ResolvedOCIPlugin{
		Ref:       ref,
		Repo:      repo,
		Pin:       state.verifiedPin,
		IsIndex:   state.isIndex,
		Platforms: slices.Clone(state.platforms),
		fromTag:   fromTag,
	}, nil
}

// AcquiredOCIImage holds a platform-selected, held, and verified OCI plugin image.
type AcquiredOCIImage struct {
	Ref      string
	Digest   string // top-level manifest-list digest (`sha256:<hex>`)
	Platform v1.Platform
	Image    *ocifs.Image
	Hold     *ocifs.Hold
	Rootfs   string // populated via ExportVerified when ExportRootfs is requested
	Argv     []string
	Env      []string
	WorkDir  string

	extraCleanup func()
}

// Release releases the `ocifs.Hold` lease and any ephemeral override state.
func (img *AcquiredOCIImage) Release(ctx context.Context) error {
	if img == nil {
		return nil
	}
	var err error
	if img.Hold != nil {
		err = img.Hold.Release(ctx)
		img.Hold = nil
	}
	if img.extraCleanup != nil {
		img.extraCleanup()
		img.extraCleanup = nil
	}
	return err
}

// MaterializeOCIPlugin pulls the exact `<osName>/<arch>` child of a verified
// `ResolvedOCIPlugin` (failing closed on zero or multiple variant entries with
// zero silent CPU emulation), acquires an `ocifs.Hold` lease BEFORE exporting,
// and optionally extracts the verified rootfs via `img.ExportVerified(ctx)`
// (`REQ-codegen-oci-verify`).
func (a *Acquirer) MaterializeOCIPlugin(
	ctx context.Context,
	resolved *ResolvedOCIPlugin,
	osName, arch string,
	exportRootfs bool,
) (*AcquiredOCIImage, error) {
	if resolved == nil {
		return nil, fmt.Errorf("%w: nil resolved plugin", ErrVerify)
	}
	targetRef := resolved.Repo + "@" + resolved.Pin.Digest
	if resolved.fromTag {
		targetRef = resolved.Ref
	}
	wantPlat := v1.Platform{OS: osName, Architecture: arch}

	pullAndHold := func() (*ocifs.Image, *ocifs.Hold, error) {
		a.mu.Lock()
		a.active = &activeVerifyState{
			declaredRef: resolved.Ref,
			pullPolicy:  a.pullPolicy,
			trustCfg:    a.trustCfg,
			trustedRoot: a.trustedRoot,
			existingPin: &resolved.Pin,
			wantDigest:  resolved.Pin.Digest,
			skipTrust:   true, // Already verified during ResolvePlugin for this exact digest; SHA-256 of Artifact and wantDigest still checked!
		}
		img, pErr := a.ofs.Pull(ctx, targetRef, ocifs.PullWithPlatform(wantPlat))
		a.active = nil
		a.mu.Unlock()
		if pErr != nil {
			var verr *ocifs.VerificationError
			if errors.As(pErr, &verr) {
				return nil, nil, verr.Err
			}
			return nil, nil, fmt.Errorf("%w: pulling %s (%s/%s): %v", ErrVerify, resolved.Ref, osName, arch, pErr)
		}
		hold, hErr := a.ofs.Hold(ctx, img)
		if hErr != nil {
			return nil, nil, hErr
		}
		return img, hold, nil
	}

	img, hold, err := pullAndHold()
	if (errors.Is(err, ocifs.ErrGone) || errors.Is(err, ocifs.ErrCondemned)) && a.pullPolicy != ocifs.PullNever {
		img, hold, err = pullAndHold()
	}
	if err != nil {
		return nil, err
	}

	cfg := img.ConfigFile()
	if cfg == nil {
		_ = hold.Release(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("%w: image %s (%s/%s) has nil config", ErrVerify, resolved.Ref, osName, arch)
	}
	argv, env, workDir, err := extractOCIProcessConfig(resolved.Ref, cfg)
	if err != nil {
		_ = hold.Release(context.WithoutCancel(ctx))
		return nil, err
	}

	var rootfs string
	if exportRootfs {
		rootfs, err = img.ExportVerified(ctx)
		if err != nil {
			_ = hold.Release(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("%w: exporting verified rootfs for %s: %v", ErrVerify, resolved.Ref, err)
		}
	}

	return &AcquiredOCIImage{
		Ref:      resolved.Ref,
		Digest:   resolved.Pin.Digest,
		Platform: wantPlat,
		Image:    img,
		Hold:     hold,
		Rootfs:   rootfs,
		Argv:     argv,
		Env:      env,
		WorkDir:  workDir,
	}, nil
}

func extractOCIProcessConfig(ref string, cfg *v1.ConfigFile) (argv []string, env []string, workDir string, err error) {
	argv = make([]string, 0, len(cfg.Config.Entrypoint)+len(cfg.Config.Cmd))
	argv = append(argv, cfg.Config.Entrypoint...)
	argv = append(argv, cfg.Config.Cmd...)
	if len(argv) == 0 || argv[0] == "" {
		return nil, nil, "", fmt.Errorf("%w: plugin image %s declares no Entrypoint or Cmd", ErrVerify, ref)
	}
	env = make([]string, len(cfg.Config.Env))
	for i, kv := range cfg.Config.Env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || strings.ContainsAny(kv, "\n\x00") {
			return nil, nil, "", fmt.Errorf("%w: plugin image %s has invalid environment entry %q", ErrVerify, ref, kv)
		}
		env[i] = kv
	}
	workDir = cfg.Config.WorkingDir
	if workDir == "" {
		workDir = "/"
	}
	return argv, env, workDir, nil
}

// --- Invocation-Only `--plugin-override <ref>=<executable-or-oci-layout>` (`REQ-codegen-oci-verify`) ---

// OverrideKind classifies a `--plugin-override` source path.
type OverrideKind uint8

const (
	OverrideExecutable OverrideKind = iota + 1
	OverrideOCILayout
)

// LoadedOverride represents a resolved `--plugin-override` target (`REQ-codegen-oci-verify`).
type LoadedOverride struct {
	Kind        OverrideKind
	Executable  string
	Platforms   []v1.Platform
	Materialize func(ctx context.Context, osName, arch string, exportRootfs bool) (*AcquiredOCIImage, error)
	Cleanup     func()
}

// LoadPluginOverride inspects `source` for `--plugin-override <ref>=<source>`
// (`REQ-codegen-oci-verify`): directories and OCI/docker-save tar archives load
// as local OCI image indexes (materialized via `ocifs` with `Hold` and
// `ExportVerified`), while other regular files resolve as host executables.
// Neither form reads or writes `pb.lock`.
func LoadPluginOverride(ctx context.Context, ref, source string, baseDir string) (*LoadedOverride, error) {
	if err := config.ValidateOCIPluginRef(ref); err != nil {
		return nil, fmt.Errorf("%w: --plugin-override %q: %v", ErrConfig, ref, err)
	}
	if strings.TrimSpace(source) == "" {
		return nil, fmt.Errorf("%w: --plugin-override for %s has empty target", ErrConfig, ref)
	}

	resolvedPath := source
	hasSep := strings.ContainsAny(source, `/\`)
	if !hasSep {
		if lp, err := exec.LookPath(source); err == nil {
			resolvedPath = lp
		} else if baseDir != "" {
			cand := filepath.Join(baseDir, source)
			if _, sErr := os.Stat(cand); sErr == nil {
				resolvedPath = cand
			} else {
				return nil, fmt.Errorf("%w: --plugin-override %s=%s: %v", ErrConfig, ref, source, err)
			}
		} else {
			return nil, fmt.Errorf("%w: --plugin-override %s=%s: %v", ErrConfig, ref, source, err)
		}
	} else if !filepath.IsAbs(resolvedPath) {
		if baseDir != "" {
			resolvedPath = filepath.Join(baseDir, resolvedPath)
		} else {
			abs, err := filepath.Abs(resolvedPath)
			if err != nil {
				return nil, err
			}
			resolvedPath = abs
		}
	}

	fi, err := os.Stat(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("%w: --plugin-override %s=%s: %v", ErrConfig, ref, source, err)
	}

	if fi.IsDir() || isOCIOrDockerTarArchive(resolvedPath) {
		return loadOCIOverride(ctx, ref, resolvedPath, fi.IsDir())
	}
	return &LoadedOverride{
		Kind:       OverrideExecutable,
		Executable: resolvedPath,
		Cleanup:    func() {},
	}, nil
}

func isOCIOrDockerTarArchive(filePath string) bool {
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [512]byte
	n, _ := io.ReadFull(f, hdr[:])
	if n >= 262 && string(hdr[257:262]) == "ustar" {
		return true
	}
	if n >= 2 && hdr[0] == 0x1f && hdr[1] == 0x8b {
		return true
	}
	return false
}

const overrideStagingHost = "override.pb.invalid"

func loadOCIOverride(ctx context.Context, ref, sourcePath string, isDir bool) (*LoadedOverride, error) {
	idx, unpackDir, err := readOverrideImageIndex(ctx, sourcePath, isDir)
	if err != nil {
		return nil, fmt.Errorf("%w: --plugin-override %s=%s: %v", ErrConfig, ref, sourcePath, err)
	}
	cleanupUnpack := func() {
		if unpackDir != "" {
			_ = os.RemoveAll(unpackDir)
		}
	}

	idx, platforms, err := normalizeOverridePlatforms(idx)
	if err != nil {
		cleanupUnpack()
		return nil, fmt.Errorf("%w: --plugin-override %s=%s: %v", ErrConfig, ref, sourcePath, err)
	}
	rt, digest, err := newStaticIndexTransport(overrideStagingHost, "plugin", idx)
	cleanupUnpack()
	if err != nil {
		return nil, fmt.Errorf("%w: staging override %s: %v", ErrVerify, sourcePath, err)
	}
	stageRepo := overrideStagingHost + "/plugin"

	storeDir, err := os.MkdirTemp("", "pb-override-ocifs-*")
	if err != nil {
		return nil, err
	}
	ofs, err := ocifs.New(
		ocifs.WithWorkDir(storeDir),
		ocifs.WithPullPolicy(ocifs.PullIfNotPresent),
		ocifs.WithTransport(rt),
		ocifs.WithVerifyCachedExports(),
	)
	if err != nil {
		_ = os.RemoveAll(storeDir)
		return nil, err
	}

	var closeOnce sync.Once
	cleanupAll := func() {
		closeOnce.Do(func() {
			_ = ofs.Close()
			_ = os.RemoveAll(storeDir)
		})
	}

	targetDigestRef := stageRepo + "@" + digest.String()
	return &LoadedOverride{
		Kind:      OverrideOCILayout,
		Platforms: platforms,
		Cleanup:   cleanupAll,
		Materialize: func(ctx context.Context, osName, arch string, exportRootfs bool) (*AcquiredOCIImage, error) {
			wantPlat := v1.Platform{OS: osName, Architecture: arch}
			img, pErr := ofs.Pull(ctx, targetDigestRef, ocifs.PullWithPlatform(wantPlat))
			if pErr != nil {
				return nil, fmt.Errorf("%w: override %s (%s/%s): %v", ErrVerify, sourcePath, osName, arch, pErr)
			}
			hold, hErr := ofs.Hold(ctx, img)
			if hErr != nil {
				return nil, hErr
			}
			cfg := img.ConfigFile()
			if cfg == nil {
				_ = hold.Release(context.WithoutCancel(ctx))
				return nil, fmt.Errorf("%w: override %s has nil config", ErrVerify, sourcePath)
			}
			argv, env, workDir, cErr := extractOCIProcessConfig(ref, cfg)
			if cErr != nil {
				_ = hold.Release(context.WithoutCancel(ctx))
				return nil, cErr
			}
			var rootfs string
			if exportRootfs {
				rootfs, err = img.ExportVerified(ctx)
				if err != nil {
					_ = hold.Release(context.WithoutCancel(ctx))
					return nil, err
				}
			}
			return &AcquiredOCIImage{
				Ref:      ref,
				Digest:   digest.String(),
				Platform: wantPlat,
				Image:    img,
				Hold:     hold,
				Rootfs:   rootfs,
				Argv:     argv,
				Env:      env,
				WorkDir:  workDir,
			}, nil
		},
	}, nil
}

func readOverrideImageIndex(ctx context.Context, sourcePath string, isDir bool) (v1.ImageIndex, string, error) {
	if isDir {
		idx, err := loadAndUnwrapOCILayout(sourcePath)
		return idx, "", err
	}
	tmpDir, err := os.MkdirTemp("", "pb-override-untar-*")
	if err != nil {
		return nil, "", err
	}
	if uErr := extractSafeTarArchive(ctx, sourcePath, tmpDir); uErr == nil {
		if idx, lErr := loadAndUnwrapOCILayout(tmpDir); lErr == nil {
			return idx, tmpDir, nil
		}
	}
	_ = os.RemoveAll(tmpDir)

	img, err := tarball.ImageFromPath(sourcePath, nil)
	if err != nil {
		return nil, "", fmt.Errorf("neither a valid OCI image layout nor a docker-save archive: %v", err)
	}
	return mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img}), "", nil
}

func loadAndUnwrapOCILayout(dir string) (v1.ImageIndex, error) {
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return nil, err
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	if len(im.Manifests) == 1 && im.Manifests[0].MediaType.IsIndex() && im.Manifests[0].Platform == nil {
		return idx.ImageIndex(im.Manifests[0].Digest)
	}
	return idx, nil
}

func normalizeOverridePlatforms(idx v1.ImageIndex) (v1.ImageIndex, []v1.Platform, error) {
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, nil, err
	}
	out := v1.ImageIndex(empty.Index)
	var plats []v1.Platform
	for _, d := range im.Manifests {
		if d.Platform != nil && d.Platform.OS == "unknown" && d.Platform.Architecture == "unknown" {
			continue
		}
		if d.MediaType.IsIndex() {
			return nil, nil, fmt.Errorf("nested image index %s without platform is unsupported", d.Digest)
		}
		img, err := idx.Image(d.Digest)
		if err != nil {
			return nil, nil, err
		}
		if d.Platform == nil || d.Platform.OS == "" || d.Platform.Architecture == "" {
			cfg, cErr := img.ConfigFile()
			if cErr != nil {
				return nil, nil, cErr
			}
			if cfg == nil || cfg.OS == "" || cfg.Architecture == "" {
				return nil, nil, fmt.Errorf("image %s declares no platform in index or config", d.Digest)
			}
			d.Platform = &v1.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}
		}
		plats = append(plats, *d.Platform)
		out = mutate.AppendManifests(out, mutate.IndexAddendum{Add: img, Descriptor: d})
	}
	if len(plats) == 0 {
		return nil, nil, errors.New("OCI layout contains zero platform images")
	}
	return out, plats, nil
}

func extractSafeTarArchive(ctx context.Context, archivePath, dstDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	var r io.Reader = f
	var magic [2]byte
	if n, _ := io.ReadFull(f, magic[:]); n == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	} else if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	root, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer root.Close()

	tr := tar.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		cleanRel := filepath.FromSlash(strings.TrimPrefix(hdr.Name, "./"))
		if cleanRel == "" || cleanRel == "." {
			continue
		}
		if !filepath.IsLocal(cleanRel) {
			return fmt.Errorf("archive entry %q escapes layout root", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(cleanRel, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if dir := filepath.Dir(cleanRel); dir != "." {
				if err := root.MkdirAll(dir, 0o755); err != nil {
					return err
				}
			}
			outF, err := root.OpenFile(cleanRel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			_, cErr := io.Copy(outF, io.LimitReader(tr, 512<<20))
			clErr := outF.Close()
			if cErr != nil || clErr != nil {
				return errors.Join(cErr, clErr)
			}
		default:
			return fmt.Errorf("unsupported archive entry type %v for %q", hdr.Typeflag, hdr.Name)
		}
	}
}

type staticManifestEntry struct {
	mediaType string
	digest    string
	raw       []byte
}

type staticIndexTransport struct {
	host      string
	repo      string
	manifests map[string]staticManifestEntry
	blobs     map[string][]byte
}

func newStaticIndexTransport(host, repo string, idx v1.ImageIndex) (*staticIndexTransport, v1.Hash, error) {
	idxDigest, err := idx.Digest()
	if err != nil {
		return nil, v1.Hash{}, err
	}
	idxMT, err := idx.MediaType()
	if err != nil {
		return nil, v1.Hash{}, err
	}
	idxRaw, err := idx.RawManifest()
	if err != nil {
		return nil, v1.Hash{}, err
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, v1.Hash{}, err
	}

	manifests := map[string]staticManifestEntry{
		idxDigest.String(): {mediaType: string(idxMT), digest: idxDigest.String(), raw: bytes.Clone(idxRaw)},
	}
	blobs := make(map[string][]byte)

	for _, d := range im.Manifests {
		img, err := idx.Image(d.Digest)
		if err != nil {
			return nil, v1.Hash{}, err
		}
		imgDigest, err := img.Digest()
		if err != nil {
			return nil, v1.Hash{}, err
		}
		imgMT, err := img.MediaType()
		if err != nil {
			return nil, v1.Hash{}, err
		}
		imgRaw, err := img.RawManifest()
		if err != nil {
			return nil, v1.Hash{}, err
		}
		entry := staticManifestEntry{mediaType: string(imgMT), digest: imgDigest.String(), raw: bytes.Clone(imgRaw)}
		manifests[imgDigest.String()] = entry
		manifests[d.Digest.String()] = entry

		cfgName, err := img.ConfigName()
		if err != nil {
			return nil, v1.Hash{}, err
		}
		cfgRaw, err := img.RawConfigFile()
		if err != nil {
			return nil, v1.Hash{}, err
		}
		blobs[cfgName.String()] = bytes.Clone(cfgRaw)

		layers, err := img.Layers()
		if err != nil {
			return nil, v1.Hash{}, err
		}
		for _, layer := range layers {
			lDigest, err := layer.Digest()
			if err != nil {
				return nil, v1.Hash{}, err
			}
			rc, err := layer.Compressed()
			if err != nil {
				return nil, v1.Hash{}, err
			}
			lBytes, rErr := io.ReadAll(rc)
			cErr := rc.Close()
			if rErr != nil || cErr != nil {
				return nil, v1.Hash{}, errors.Join(rErr, cErr)
			}
			blobs[lDigest.String()] = lBytes
		}
	}

	return &staticIndexTransport{
		host:      host,
		repo:      repo,
		manifests: manifests,
		blobs:     blobs,
	}, idxDigest, nil
}

func (t *staticIndexTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if req.URL.Host != t.host {
		return nil, fmt.Errorf("unexpected outbound registry host %q", req.URL.Host)
	}
	rec := &memoryResponseWriter{header: make(http.Header)}
	rec.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")

	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		rec.WriteHeader(http.StatusMethodNotAllowed)
		return rec.result(req), nil
	}

	p := req.URL.Path
	manifestPfx := "/v2/" + t.repo + "/manifests/"
	blobPfx := "/v2/" + t.repo + "/blobs/"

	switch {
	case p == "/v2" || p == "/v2/":
		rec.Header().Set("Content-Type", "application/json")
		rec.Header().Set("Content-Length", "2")
		rec.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = rec.Write([]byte("{}"))
		}
	case strings.HasPrefix(p, manifestPfx):
		ref := strings.TrimPrefix(p, manifestPfx)
		entry, ok := t.manifests[ref]
		if !ok {
			rec.Header().Set("Content-Type", "application/json")
			rec.WriteHeader(http.StatusNotFound)
			if req.Method == http.MethodGet {
				_, _ = rec.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`))
			}
			break
		}
		rec.Header().Set("Content-Type", entry.mediaType)
		rec.Header().Set("Docker-Content-Digest", entry.digest)
		rec.Header().Set("Content-Length", strconv.Itoa(len(entry.raw)))
		rec.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = rec.Write(entry.raw)
		}
	case strings.HasPrefix(p, blobPfx):
		dgst := strings.TrimPrefix(p, blobPfx)
		raw, ok := t.blobs[dgst]
		if !ok {
			rec.Header().Set("Content-Type", "application/json")
			rec.WriteHeader(http.StatusNotFound)
			if req.Method == http.MethodGet {
				_, _ = rec.Write([]byte(`{"errors":[{"code":"BLOB_UNKNOWN","message":"blob unknown"}]}`))
			}
			break
		}
		rec.Header().Set("Docker-Content-Digest", dgst)
		rec.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(rec, req, "", time.Time{}, bytes.NewReader(raw))
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.result(req), nil
}

type memoryResponseWriter struct {
	header      http.Header
	status      int
	wroteHeader bool
	body        bytes.Buffer
}

func (w *memoryResponseWriter) Header() http.Header { return w.header }

func (w *memoryResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		return
	}
	w.status = code
	w.wroteHeader = true
}

func (w *memoryResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(p)
}

func (w *memoryResponseWriter) result(req *http.Request) *http.Response {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	contentLength := int64(-1)
	if cl := strings.TrimSpace(w.header.Get("Content-Length")); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil {
			contentLength = n
		}
	}
	return &http.Response{
		Status:        fmt.Sprintf("%03d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        w.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(w.body.Bytes())),
		ContentLength: contentLength,
		Request:       req,
	}
}
