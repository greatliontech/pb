package fetch

import (
	"bytes"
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
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/authn"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/greatliontech/ocifs"
	"github.com/greatliontech/provenance"

	"github.com/greatliontech/pb/internal/config"
)

// ErrPluginVerify classifies OCI plugin resolution, digest, config, and evidence verification failures.
var ErrPluginVerify = errors.New("plugin verification failed")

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
		return 0, fmt.Errorf("%w: invalid plugin_pull %q (want if-not-present, always, or never)", config.ErrInvalidSchema, raw)
	}
}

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
		return nil, false, fmt.Errorf("%w: cached plugin evidence %s is not a regular file", ErrPluginVerify, p)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, false, err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var doc persistedCarriersWire
	if err := dec.Decode(&doc); err != nil {
		return nil, false, fmt.Errorf("%w: corrupt cached plugin evidence %s: %v", ErrPluginVerify, p, err)
	}
	var trailing any
	if tErr := dec.Decode(&trailing); !errors.Is(tErr, io.EOF) {
		return nil, false, fmt.Errorf("%w: trailing data in cached plugin evidence %s", ErrPluginVerify, p)
	}
	if doc.FormatVersion != 1 || doc.Digest != digest {
		return nil, false, fmt.Errorf("%w: mismatched cached plugin evidence %s", ErrPluginVerify, p)
	}
	out := make([]ocifs.Carrier, 0, len(doc.Carriers))
	for _, it := range doc.Carriers {
		switch it.Kind {
		case "sigstore-bundle":
			b, dErr := base64.StdEncoding.DecodeString(it.BundleB64)
			if dErr != nil {
				return nil, false, fmt.Errorf("%w: invalid base64 bundle in %s: %v", ErrPluginVerify, p, dErr)
			}
			out = append(out, ocifs.Carrier{
				Where:      it.Where,
				Kind:       ocifs.CarrierSigstoreBundle,
				BundleJSON: b,
			})
		case "simple-signing":
			payload, dErr := base64.StdEncoding.DecodeString(it.PayloadB64)
			if dErr != nil {
				return nil, false, fmt.Errorf("%w: invalid base64 payload in %s: %v", ErrPluginVerify, p, dErr)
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
			return nil, false, fmt.Errorf("%w: unknown carrier kind %q in %s", ErrPluginVerify, it.Kind, p)
		}
	}
	return out, true, nil
}

func toProvenanceCarriers(items []ocifs.Carrier) []provenance.ImageCarrier {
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

// PluginOCIDir returns the directory housing pb's pando-backed ocifs store
// under cacheDir. Using a dedicated versioned subdirectory keeps existing
// pre-pando plugin caches (<cacheDir>/plugins/oci) from breaking warm
// machines or pb clean.
func PluginOCIDir(cacheDir string) string {
	return filepath.Join(cacheDir, "plugins", "oci-v2")
}

// AcquirerOptions configures an OCI plugin `Acquirer`.
type AcquirerOptions struct {
	// CacheDir is the root pb cache directory (`<CacheDir>/plugins/{oci-v2,evidence}`).
	CacheDir               string
	PullPolicy             ocifs.PullPolicy
	TrustConfig            *config.TrustConfig
	TrustedRoot            *provenance.TrustedRoot
	AllowProvenanceUpgrade bool
	Transport              http.RoundTripper
	Auth                   map[string]authn.AuthConfig
	HostOS                 string
	HostArch               string
	Getenv                 func(string) string
}

type activeVerifyState struct {
	declaredRef            string
	pullPolicy             ocifs.PullPolicy
	trustCfg               *config.TrustConfig
	trustedRoot            *provenance.TrustedRoot
	existingPin            *config.PluginPin
	allowPinUpdate         bool
	allowProvenanceUpgrade bool
	wantDigest             string
	skipTrust              bool

	resolvedDigest string
	isIndex        bool
	platforms      []v1.Platform
	verifiedPin    config.PluginPin
}

// Acquirer resolves, verifies, pins, holds, and exports OCI plugin images
// (`REQ-codegen-oci-verify`, `REQ-trust-oci-evidence`).
type Acquirer struct {
	pluginDir              string
	ociDir                 string
	evidence               *EvidenceStore
	ofs                    *ocifs.OCIFS
	pullPolicy             ocifs.PullPolicy
	trustCfg               *config.TrustConfig
	trustedRoot            *provenance.TrustedRoot
	allowProvenanceUpgrade bool
	transport              http.RoundTripper
	hostOS                 string
	hostArch               string

	mu     sync.Mutex
	active *activeVerifyState
}

// NewAcquirer constructs an `Acquirer` backed by `<CacheDir>/plugins`.
// When CacheDir or TrustedRoot is omitted, NewAcquirer resolves them through
// BootstrapEnv so `PBCACHE`, `PBTRUSTEDROOT`, and `pb/config.yaml` apply uniformly.
func NewAcquirer(opts AcquirerOptions) (*Acquirer, error) {
	cacheDir := strings.TrimSpace(opts.CacheDir)
	tr := opts.TrustedRoot
	if cacheDir == "" || tr == nil {
		boot, err := BootstrapEnv(BootstrapOptions{
			TrustedRoot: tr,
			CacheDir:    cacheDir,
			Getenv:      opts.Getenv,
		})
		if err != nil {
			return nil, err
		}
		if cacheDir == "" {
			cacheDir = boot.CacheDir
		}
		if tr == nil {
			tr = boot.TrustedRoot
		}
	}
	absCache, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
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
	ociDir := PluginOCIDir(absCache)
	evDir := filepath.Join(pluginDir, "evidence")

	a := &Acquirer{
		pluginDir:              pluginDir,
		ociDir:                 ociDir,
		evidence:               NewEvidenceStore(evDir),
		pullPolicy:             opts.PullPolicy,
		trustCfg:               tc,
		trustedRoot:            tr,
		allowProvenanceUpgrade: opts.AllowProvenanceUpgrade,
		transport:              opts.Transport,
		hostOS:                 hostOS,
		hostArch:               hostArch,
	}

	ocifsOpts := []ocifs.Option{
		ocifs.WithWorkDir(ociDir),
		ocifs.WithPullPolicy(opts.PullPolicy),
		ocifs.WithDefaultPlatform(v1.Platform{OS: hostOS, Architecture: hostArch}),
		ocifs.WithEnableDefaultKeychain(),
		ocifs.WithVerifyCachedExports(),
		ocifs.WithVerifier(a.verifyIdentity),
	}
	if opts.Getenv != nil {
		ocifsOpts = append(ocifsOpts, ocifs.WithGetenv(opts.Getenv))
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
		return fmt.Errorf("%w: unsupported top-level digest %q (want sha256:<64-hex>)", ErrPluginVerify, id.Digest)
	}
	sum := sha256.Sum256(id.Artifact)
	if hex.EncodeToString(sum[:]) != id.Digest.Hex {
		return fmt.Errorf("%w: top-level artifact digest mismatch: got sha256:%x, want %s", ErrPluginVerify, sum, id.Digest)
	}

	isIdx, plats, err := inspectTopLevelArtifact(id.Artifact)
	if err != nil {
		return fmt.Errorf("%w: invalid top-level OCI artifact %s: %v", ErrPluginVerify, id.Digest, err)
	}

	av := a.active
	if av == nil {
		return fmt.Errorf("%w: unexpected unguarded verification callback for %s", ErrPluginVerify, id.Reference)
	}
	av.resolvedDigest = id.Digest.String()
	av.isIndex = isIdx
	av.platforms = plats

	if av.wantDigest != "" && id.Digest.String() != av.wantDigest {
		return fmt.Errorf("%w: plugin %s resolved to %s during materialization, expected verified digest %s",
			ErrPluginVerify, av.declaredRef, id.Digest, av.wantDigest)
	}
	if av.skipTrust {
		return nil
	}

	rule, err := EvaluatePluginTrustRule(av.trustCfg, av.declaredRef)
	if err != nil {
		return err
	}
	if av.existingPin != nil && !av.allowPinUpdate {
		canUpgradeUnsigned := av.allowProvenanceUpgrade &&
			(av.existingPin.Provenance.Type == "" || av.existingPin.Provenance.Type == config.ProvNone)
		if !canUpgradeUnsigned {
			if err := VerifyLockedPluginPin(av.trustCfg, *av.existingPin); err != nil {
				return err
			}
		}
		if av.existingPin.Digest != "" && id.Digest.String() != av.existingPin.Digest {
			return fmt.Errorf("%w: plugin %s resolved to %s, does not match pinned digest %s in pb.lock (run `pb dep update %s` to re-pin explicitly)",
				ErrNoDowngrade, av.declaredRef, id.Digest, av.existingPin.Digest, av.declaredRef)
		}
	}

	digestStr := id.Digest.String()
	hasVerifier := len(rule.Keys) > 0 || (rule.IssuerGlob != "" && rule.SANGlob != "")
	existingVerified := av.existingPin != nil && !av.allowPinUpdate && isVerifiedProvenance(av.existingPin.Provenance)
	needProvenance := rule.Posture == config.PostureRequireProvenance || existingVerified
	wantOpportunistic := hasVerifier && !needProvenance &&
		(av.existingPin == nil || av.allowPinUpdate || av.allowProvenanceUpgrade)

	if !needProvenance && !wantOpportunistic {
		av.verifiedPin = config.PluginPin{
			Ref:        av.declaredRef,
			Scheme:     "oci",
			Digest:     digestStr,
			Provenance: config.ProvenanceRecord{Type: config.ProvNone},
		}
		return nil
	}

	if av.pullPolicy != ocifs.PullAlways {
		cached, hasCached, lErr := a.evidence.Load(digestStr)
		if lErr != nil {
			return lErr
		}
		if hasCached || av.pullPolicy == ocifs.PullNever {
			rec, vErr := VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, toProvenanceCarriers(cached), rule, av.trustedRoot)
			if vErr == nil && (!wantOpportunistic || av.pullPolicy == ocifs.PullNever || isVerifiedProvenance(rec)) {
				cand := config.PluginPin{
					Ref:        av.declaredRef,
					Scheme:     "oci",
					Digest:     digestStr,
					Provenance: rec,
				}
				var transErr error
				if av.existingPin != nil {
					transErr = VerifyPluginPinTransition(*av.existingPin, cand, av.allowPinUpdate)
				}
				if transErr == nil {
					av.verifiedPin = cand
					return nil
				}
				if av.existingPin != nil && !av.allowPinUpdate && len(cached) > 1 {
					for _, single := range cached {
						sRec, sErr := VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, toProvenanceCarriers([]ocifs.Carrier{single}), rule, av.trustedRoot)
						if sErr != nil {
							continue
						}
						sCand := config.PluginPin{
							Ref:        av.declaredRef,
							Scheme:     "oci",
							Digest:     digestStr,
							Provenance: sRec,
						}
						if VerifyPluginPinTransition(*av.existingPin, sCand, av.allowPinUpdate) == nil {
							av.verifiedPin = sCand
							return nil
						}
					}
				}
				if av.pullPolicy == ocifs.PullNever {
					return transErr
				}
			} else if av.pullPolicy == ocifs.PullNever && vErr != nil {
				return vErr
			}
		}
	}

	var discovered []ocifs.Carrier
	var rejectedErrs []error
	for carrier, dErr := range a.ofs.DiscoverCarriers(ctx, av.declaredRef, id.Digest) {
		if dErr != nil {
			if errors.Is(dErr, ocifs.ErrRejectedCarrier) {
				rejectedErrs = append(rejectedErrs, dErr)
				continue
			}
			if !needProvenance {
				break
			}
			return fmt.Errorf("%w: discovering carriers for %s (%s): %v", ErrPluginVerify, av.declaredRef, digestStr, dErr)
		}
		discovered = append(discovered, carrier)

		rec, vErr := VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, toProvenanceCarriers([]ocifs.Carrier{carrier}), rule, av.trustedRoot)
		if vErr == nil && isVerifiedProvenance(rec) {
			cand := config.PluginPin{
				Ref:        av.declaredRef,
				Scheme:     "oci",
				Digest:     digestStr,
				Provenance: rec,
			}
			if av.existingPin == nil || VerifyPluginPinTransition(*av.existingPin, cand, av.allowPinUpdate) == nil {
				if sErr := a.evidence.Save(digestStr, []ocifs.Carrier{carrier}); sErr != nil {
					return sErr
				}
				av.verifiedPin = cand
				return nil
			}
		}
	}

	rec, err := VerifyOCIPluginProvenance(ctx, av.declaredRef, digestStr, toProvenanceCarriers(discovered), rule, av.trustedRoot)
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
		if err := VerifyPluginPinTransition(*av.existingPin, cand, av.allowPinUpdate); err != nil {
			return err
		}
	}
	if len(discovered) > 0 && isVerifiedProvenance(rec) {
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
		return nil, fmt.Errorf("%w: %v", config.ErrInvalidSchema, err)
	}
	repo := OCIRepositoryOf(ref)

	a.mu.Lock()
	defer a.mu.Unlock()

	state := &activeVerifyState{
		declaredRef:            ref,
		pullPolicy:             a.pullPolicy,
		trustCfg:               a.trustCfg,
		trustedRoot:            a.trustedRoot,
		existingPin:            existingPin,
		allowPinUpdate:         allowPinUpdate,
		allowProvenanceUpgrade: a.allowProvenanceUpgrade,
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
		return nil, fmt.Errorf("%w: resolving %s: %v", ErrPluginVerify, ref, err)
	}
	if state.verifiedPin.Digest == "" || state.verifiedPin.Digest != resolved.Digest.String() {
		return nil, fmt.Errorf("%w: verification seam did not record pin for %s", ErrPluginVerify, ref)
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

	ExtraCleanup func()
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
	if img.ExtraCleanup != nil {
		img.ExtraCleanup()
		img.ExtraCleanup = nil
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
		return nil, fmt.Errorf("%w: nil resolved plugin", ErrPluginVerify)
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
			skipTrust:   true,
		}
		img, pErr := a.ofs.Pull(ctx, targetRef, ocifs.PullWithPlatform(wantPlat))
		a.active = nil
		a.mu.Unlock()
		if pErr != nil {
			var verr *ocifs.VerificationError
			if errors.As(pErr, &verr) {
				return nil, nil, verr.Err
			}
			return nil, nil, fmt.Errorf("%w: pulling %s (%s/%s): %v", ErrPluginVerify, resolved.Ref, osName, arch, pErr)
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
		return nil, fmt.Errorf("%w: image %s (%s/%s) has nil config", ErrPluginVerify, resolved.Ref, osName, arch)
	}
	argv, env, workDir, err := ExtractOCIProcessConfig(resolved.Ref, cfg)
	if err != nil {
		_ = hold.Release(context.WithoutCancel(ctx))
		return nil, err
	}

	var rootfs string
	if exportRootfs {
		rootfs, err = img.ExportVerified(ctx)
		if err != nil {
			_ = hold.Release(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("%w: exporting verified rootfs for %s: %v", ErrPluginVerify, resolved.Ref, err)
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

// ExtractOCIProcessConfig validates and extracts `(argv, env, workDir)` from `cfg`.
func ExtractOCIProcessConfig(ref string, cfg *v1.ConfigFile) (argv []string, env []string, workDir string, err error) {
	argv = make([]string, 0, len(cfg.Config.Entrypoint)+len(cfg.Config.Cmd))
	argv = append(argv, cfg.Config.Entrypoint...)
	argv = append(argv, cfg.Config.Cmd...)
	if len(argv) == 0 || argv[0] == "" {
		return nil, nil, "", fmt.Errorf("%w: plugin image %s declares no Entrypoint or Cmd", ErrPluginVerify, ref)
	}
	env = make([]string, len(cfg.Config.Env))
	for i, kv := range cfg.Config.Env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || strings.ContainsAny(kv, "\n\x00") {
			return nil, nil, "", fmt.Errorf("%w: plugin image %s has invalid environment entry %q", ErrPluginVerify, ref, kv)
		}
		env[i] = kv
	}
	workDir = cfg.Config.WorkingDir
	if workDir == "" {
		workDir = "/"
	}
	return argv, env, workDir, nil
}
