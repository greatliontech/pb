package gen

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
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/greatliontech/ocifs"
	"github.com/greatliontech/provenance"
	"github.com/greatliontech/provenance/provtest"
	"github.com/greatliontech/sandbox"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/pbtest/ocitest"
)

func newReferrersTestRegistry() *ocitest.ReferrersHandler {
	return ocitest.NewReferrersHandler()
}

func attachBundleReferrer(t testing.TB, rt http.RoundTripper, repoStr string, subjectDigest v1.Hash, subjectSize int64, bundleJSON []byte) {
	t.Helper()
	ocitest.AttachBundleReferrer(t, rt, repoStr, subjectDigest, subjectSize, bundleJSON)
}

func attachSimpleSigningTag(t testing.TB, rt http.RoundTripper, repoStr string, subjectDigest v1.Hash, envs ...provenance.SimpleSigningEnvelope) {
	t.Helper()
	ocitest.AttachSimpleSigningTag(t, rt, repoStr, subjectDigest, envs...)
}

// assertProbeReadableUnsandboxed executes `pluginBin` directly outside `sandbox`
// against `probeFile` and verifies both `os.Stat` and `os.ReadFile` succeed, so
// subsequent sandboxed assertions (`ProbeReadBlocked == true`) cannot pass due
// to path mangling or unreadable test fixtures.
func assertProbeReadableUnsandboxed(t testing.TB, pluginBin, probeFile string) {
	t.Helper()
	param := "probe_path=" + filepath.ToSlash(probeFile)
	reqBytes, err := proto.Marshal(&pluginpb.CodeGeneratorRequest{
		Parameter: &param,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(pluginBin)
	cmd.Stdin = bytes.NewReader(reqBytes)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("unsandboxed probe plugin failed: %v", err)
	}
	var resp pluginpb.CodeGeneratorResponse
	if err := proto.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.File) != 1 {
		t.Fatalf("expected 1 summary file from unsandboxed probe, got %d", len(resp.File))
	}
	var doc struct {
		ProbePathMissing bool `json:"probe_path_missing"`
		ProbeReadBlocked bool `json:"probe_read_blocked"`
	}
	if err := json.Unmarshal([]byte(resp.File[0].GetContent()), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.ProbePathMissing || doc.ProbeReadBlocked {
		t.Fatalf("unsandboxed plugin could not stat/read %s: %+v", probeFile, doc)
	}
}

// unexpectedOCISandboxEnvKeys returns any environment variable keys visible inside
// an OCI sandbox with `Spec.Env = []string{}` beyond the platform's own launch
// substrate: zero keys on Linux and macOS, and on Windows `AppContainer` (`sandbox.OS`)
// only `LOCALAPPDATA`, `SystemRoot`, `TEMP`, and `TMP` (redirected to the package's
// private directory by Win32 AppContainer launch; see `sandbox` `containerEnv`).
func unexpectedOCISandboxEnvKeys(keys []string) []string {
	if runtime.GOOS != "windows" {
		return keys
	}
	var unexpected []string
	for _, k := range keys {
		if strings.EqualFold(k, "LOCALAPPDATA") ||
			strings.EqualFold(k, "SystemRoot") ||
			strings.EqualFold(k, "TEMP") ||
			strings.EqualFold(k, "TMP") {
			continue
		}
		unexpected = append(unexpected, k)
	}
	return unexpected
}

func pushTestPluginImage(t testing.TB, rt http.RoundTripper, ref string, pluginBin string, platforms ...string) *ocifs.Published {
	t.Helper()
	binData, err := os.ReadFile(pluginBin)
	if err != nil {
		t.Fatal(err)
	}
	entryName := "/bin/protoc-gen-pbtest"
	if len(platforms) > 0 && !slices.ContainsFunc(platforms, func(p string) bool { return !strings.HasPrefix(p, "windows/") }) {
		entryName += ".exe"
	}
	platMap := make(map[string]string, len(platforms))
	for _, p := range platforms {
		dir := t.TempDir()
		full := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(entryName, "/")))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, binData, 0o755); err != nil {
			t.Fatal(err)
		}
		platMap[p] = dir
	}
	pub, err := PushPlugin(context.Background(), PushPluginOptions{
		Reference:  ref,
		Entrypoint: []string{entryName},
		Platforms:  platMap,
		Force:      true,
		Transport:  rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// --- `REQ-trust-oci-evidence`: Sigstore Bundle & Simple-Signing Discovery + Offline Evidence Store ---

func TestOCIPluginProvenanceCarriersAndOfflineEvidenceStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)

	sig := provtest.New(t)
	pkixKey := provtest.NewPKIXKey(t)
	wrongPKIX := provtest.NewPKIXKey(t)

	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("ghcr.pb.invalid", reg)

	hostPlat := runtime.GOOS + "/" + runtime.GOARCH

	// 1. Keyless OIDC Sigstore Bundle v0.3 referrer + malformed co-referrer (`REQ-trust-oci-evidence`, `REQ-trust-existential`).
	refKeyless := "ghcr.pb.invalid/greatliontech/plugins/go:v1.0.0"
	pubKeyless := pushTestPluginImage(t, rt, refKeyless, pluginBin, hostPlat)
	bundleValid := sig.Bundle(t, pubKeyless.Digest.String(),
		"https://github.com/greatliontech/pb-plugins/.github/workflows/release.yml@refs/tags/v1.0.0",
		"https://token.actions.githubusercontent.com",
		provtest.BundleOptions{},
	)
	bundleWrongOrg := sig.Bundle(t, pubKeyless.Digest.String(),
		"https://github.com/evil-org/pb-plugins/.github/workflows/release.yml@refs/tags/v1.0.0",
		"https://token.actions.githubusercontent.com",
		provtest.BundleOptions{},
	)
	// Attach malformed JSON carrier, wrong-org valid bundle, and matching valid bundle!
	attachBundleReferrer(t, rt, "ghcr.pb.invalid/greatliontech/plugins/go", pubKeyless.Digest, 512, []byte("{malformed-json"))
	attachBundleReferrer(t, rt, "ghcr.pb.invalid/greatliontech/plugins/go", pubKeyless.Digest, 512, bundleWrongOrg.JSON)
	attachBundleReferrer(t, rt, "ghcr.pb.invalid/greatliontech/plugins/go", pubKeyless.Digest, 512, bundleValid.JSON)

	// 2. Legacy cosign `.sig` tag carrying both an unaccepted PKIX signature and a valid PKIX signature!
	refPinned := "ghcr.pb.invalid/acme/internal-plugin:v2.1.0"
	pubPinned := pushTestPluginImage(t, rt, refPinned, pluginBin, hostPlat)
	envWrongKey := wrongPKIX.Envelope(t, pubPinned.Digest.String(), provtest.PKIXCarrierOptions{})
	envValidKey := pkixKey.Envelope(t, pubPinned.Digest.String(), provtest.PKIXCarrierOptions{})
	attachSimpleSigningTag(t, rt, "ghcr.pb.invalid/acme/internal-plugin", pubPinned.Digest, envWrongKey, envValidKey)

	// 3. Unsigned image rejected under `require-provenance`!
	refUnsigned := "ghcr.pb.invalid/greatliontech/plugins/unsigned:v0.1.0"
	_ = pushTestPluginImage(t, rt, refUnsigned, pluginBin, hostPlat)

	trustCfg := &config.TrustConfig{
		Posture: config.PostureRequireProvenance,
		Plugins: []config.TrustRule{
			{
				Prefix:  "ghcr.pb.invalid/greatliontech",
				Posture: config.PostureRequireProvenance,
				Issuer:  "https://token.actions.githubusercontent.com",
				SAN:     "https://github.com/greatliontech/pb-plugins/.github/workflows/*@refs/**",
			},
			{
				Prefix:  "ghcr.pb.invalid/acme/internal-plugin",
				Posture: config.PostureRequireProvenance,
				Keys:    []string{pkixKey.Public()},
			},
		},
	}

	cacheDir := t.TempDir()
	acqOnline, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    cacheDir,
		PullPolicy:  ocifs.PullIfNotPresent,
		TrustConfig: trustCfg,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unsigned plugin MUST fail closed with `fetch.ErrProvenanceRejected`!
	if _, err := acqOnline.ResolvePlugin(ctx, refUnsigned, nil, false); !errors.Is(err, fetch.ErrProvenanceRejected) {
		t.Fatalf("unsigned plugin under require-provenance must fail with ErrProvenanceRejected, got %v", err)
	}

	// Keyless bundle plugin succeeds existentially and records `image-signature`!
	resKeyless, err := acqOnline.ResolvePlugin(ctx, refKeyless, nil, false)
	if err != nil {
		t.Fatalf("keyless plugin resolution failed: %v", err)
	}
	if resKeyless.Pin.Provenance.Type != config.ProvImageSignature ||
		resKeyless.Pin.Provenance.Identity == nil ||
		resKeyless.Pin.Provenance.Identity.Issuer != "https://token.actions.githubusercontent.com" {
		t.Fatalf("unexpected keyless ProvenanceRecord: %+v", resKeyless.Pin.Provenance)
	}
	matKeyless, err := acqOnline.MaterializeOCIPlugin(ctx, resKeyless, runtime.GOOS, runtime.GOARCH, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = matKeyless.Release(ctx)

	// Pinned-key `.sig` tag plugin succeeds existentially and records `image-pinned-key`!
	resPinned, err := acqOnline.ResolvePlugin(ctx, refPinned, nil, false)
	if err != nil {
		t.Fatalf("pinned-key plugin resolution failed: %v", err)
	}
	if resPinned.Pin.Provenance.Type != config.ProvImagePinnedKey ||
		resPinned.Pin.Provenance.Key == nil ||
		resPinned.Pin.Provenance.Key.Fingerprint != pkixKey.Fingerprint() {
		t.Fatalf("unexpected pinned-key ProvenanceRecord: %+v", resPinned.Pin.Provenance)
	}
	matPinned, err := acqOnline.MaterializeOCIPlugin(ctx, resPinned, runtime.GOOS, runtime.GOARCH, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = matPinned.Release(ctx)
	_ = acqOnline.Close()

	// 4. Cut the network completely (`rt.SetOffline(true)` + `PullNever`) and verify BOTH plugins
	//    re-verify 100% offline from `<cache>/plugins/evidence` (`REQ-trust-oci-evidence`, `REQ-trust-offline-root`)!
	rt.SetOffline(true)
	acqOffline, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    cacheDir,
		PullPolicy:  ocifs.PullNever,
		TrustConfig: trustCfg,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acqOffline.Close()

	offKeyless, err := acqOffline.ResolvePlugin(ctx, refKeyless, &resKeyless.Pin, false)
	if err != nil {
		t.Fatalf("offline re-verification of keyless plugin failed: %v", err)
	}
	if offKeyless.Pin.Digest != resKeyless.Pin.Digest {
		t.Fatalf("offline digest mismatch: %s != %s", offKeyless.Pin.Digest, resKeyless.Pin.Digest)
	}
	offPinned, err := acqOffline.ResolvePlugin(ctx, refPinned, &resPinned.Pin, false)
	if err != nil {
		t.Fatalf("offline re-verification of pinned-key plugin failed: %v", err)
	}
	if offPinned.Pin.Digest != resPinned.Pin.Digest {
		t.Fatalf("offline digest mismatch: %s != %s", offPinned.Pin.Digest, resPinned.Pin.Digest)
	}

	// Changing active trust policy to a non-matching SAN offline MUST reject the cached carrier
	// both with `existingPin != nil` AND with `existingPin == nil` (exercising EvidenceStore.Load -> VerifyOCIPluginProvenance)!
	// First materialise `refKeyless` by tag into `ocifs` reference cache while online, or resolve by tag!
	// Note: `acqOnline.MaterializeOCIPlugin` already pulled `refKeyless` by tag, so `refKeyless` is in `ocifs` refs!
	acqWrongSAN, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:   cacheDir,
		PullPolicy: ocifs.PullNever,
		TrustConfig: &config.TrustConfig{
			Posture: config.PostureRequireProvenance,
			Plugins: []config.TrustRule{{
				Prefix:  "ghcr.pb.invalid/greatliontech",
				Posture: config.PostureRequireProvenance,
				Issuer:  "https://token.actions.githubusercontent.com",
				SAN:     "https://github.com/another-org/**",
			}},
		},
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acqWrongSAN.Close()
	if _, err := acqWrongSAN.ResolvePlugin(ctx, refKeyless, &resKeyless.Pin, false); !errors.Is(err, fetch.ErrTrustPolicy) {
		t.Fatalf("expected offline locked-pin policy mismatch to fail with ErrTrustPolicy, got %v", err)
	}
	if _, err := acqWrongSAN.ResolvePlugin(ctx, refKeyless, nil, false); !errors.Is(err, fetch.ErrProvenanceRejected) {
		t.Fatalf("expected offline EvidenceStore carrier policy mismatch (existingPin=nil) to fail with ErrProvenanceRejected, got %v", err)
	}

	// Verify multi-signer merged EvidenceStore no-downgrade selection:
	// Cache a second OIDC signer (`ci-secondary.yml`) after `release.yml` on `resKeyless.Pin.Digest`
	// and verify an offline `existingPin` pinned to `ci-secondary.yml` succeeds without `ErrNoDowngrade`
	// even though `release.yml` appears first in `EvidenceStore`!
	secondURI := "https://github.com/greatliontech/pb-plugins/.github/workflows/ci-secondary.yml@refs/tags/v1.0.0"
	bundleSecondary := sig.Bundle(t, pubKeyless.Digest.String(), secondURI,
		"https://token.actions.githubusercontent.com", provtest.BundleOptions{})
	if err := acqOffline.Evidence().Save(resKeyless.Pin.Digest, []ocifs.Carrier{{
		Kind:       ocifs.CarrierSigstoreBundle,
		BundleJSON: bundleSecondary.JSON,
	}}); err != nil {
		t.Fatal(err)
	}
	pinSecondary := config.PluginPin{
		Ref:    refKeyless,
		Scheme: "oci",
		Digest: resKeyless.Pin.Digest,
		Provenance: config.ProvenanceRecord{
			Type: config.ProvImageSignature,
			Identity: &config.OIDCIdentity{
				Issuer: "https://token.actions.githubusercontent.com",
				SAN:    secondURI,
			},
		},
	}
	offSecondary, err := acqOffline.ResolvePlugin(ctx, refKeyless, &pinSecondary, false)
	if err != nil {
		t.Fatalf("offline multi-signer re-verification for secondary pinned signer failed: %v", err)
	}
	if offSecondary.Pin.Provenance.Identity == nil || offSecondary.Pin.Provenance.Identity.SAN != secondURI {
		t.Fatalf("expected secondary pinned signer SAN %q, got %+v", secondURI, offSecondary.Pin.Provenance)
	}

	// Verify `EvidenceStore.Load` rejects trailing garbage bytes!
	evDirTmp := t.TempDir()
	evTmp := fetch.NewEvidenceStore(evDirTmp)
	validDigest := "sha256:" + strings.Repeat("c", 64)
	if err := evTmp.Save(validDigest, []ocifs.Carrier{{Kind: ocifs.CarrierSigstoreBundle, BundleJSON: []byte(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	evFile := filepath.Join(evDirTmp, "sha256", strings.Repeat("c", 64)+".json")
	fAppend, err := os.OpenFile(evFile, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fAppend.WriteString("TRAILING_GARBAGE")
	_ = fAppend.Close()
	if _, _, err := evTmp.Load(validDigest); !errors.Is(err, ErrVerify) {
		t.Fatalf("expected trailing garbage in EvidenceStore file to fail with ErrVerify, got %v", err)
	}
}

// --- `REQ-codegen-oci-verify`: Property Witness (`rapid.Check`), Hold Lease, ExportVerified & `--plugin-override` ---

func TestOCIPluginHoldExportVerifiedLockAndOverride(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)
	binBytes, err := os.ReadFile(pluginBin)
	if err != nil {
		t.Fatal(err)
	}

	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("oci.pb.invalid", reg)
	hostPlat := runtime.GOOS + "/" + runtime.GOARCH
	pluginRef := "oci.pb.invalid/plugins/gen:v1.2.3"
	pub := pushTestPluginImage(t, rt, pluginRef, pluginBin, hostPlat)

	projDir := t.TempDir()
	cacheDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/ociverify
generate:
  plugins:
    - ref: %s
      out: gen
      opt: out_file=first.json
`, pluginRef),
		"acme/v1/item.proto": `edition = "2023";
package acme.v1;
message Item { string id = 1; }
`,
	})

	// 1A. `--locked` MUST fail closed before running when `pb.lock` does not exist yet!
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   projDir,
		CacheDir:     cacheDir,
		OCITransport: rt,
		Locked:       true,
	}); !errors.Is(err, fetch.ErrLockedDrift) {
		t.Fatalf("expected --locked without pb.lock to return ErrLockedDrift, got %v", err)
	}

	// 1B. `--plugin-override <ref>=<executable>` runs without writing `pb.lock`!
	_, err = Generate(ctx, GenerateOptions{
		WorkingDir:      projDir,
		CacheDir:        cacheDir,
		OCITransport:    rt,
		PluginOverrides: map[string]string{pluginRef: pluginBin},
		UpdateLock:      true,
	})
	if err != nil {
		t.Fatalf("Generate with executable --plugin-override failed: %v", err)
	}
	if _, lErr := os.Stat(filepath.Join(projDir, "pb.lock")); !errors.Is(lErr, os.ErrNotExist) {
		t.Fatalf("executable --plugin-override MUST NOT create pb.lock, stat err=%v", lErr)
	}

	// 1C. `--plugin-override <ref>=<oci-layout-dir>` ALSO runs without writing `pb.lock`!
	layoutDir := filepath.Join(t.TempDir(), "local-oci-layout")
	entryName := "/bin/protoc-gen-pbtest"
	if runtime.GOOS == "windows" {
		entryName += ".exe"
	}
	treeDir := t.TempDir()
	pbtest.WriteFilesIn(t, treeDir, map[string]string{strings.TrimPrefix(entryName, "/"): string(binBytes)})
	if _, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:     layoutDir,
		Entrypoint: []string{entryName},
		Platforms:  map[string]string{hostPlat: treeDir},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:      projDir,
		CacheDir:        cacheDir,
		OCITransport:    rt,
		PluginOverrides: map[string]string{pluginRef: layoutDir},
		UpdateLock:      true,
	}); err != nil {
		t.Fatalf("Generate with OCI-layout --plugin-override failed: %v", err)
	}
	if _, lErr := os.Stat(filepath.Join(projDir, "pb.lock")); !errors.Is(lErr, os.ErrNotExist) {
		t.Fatalf("OCI-layout --plugin-override MUST NOT create pb.lock, stat err=%v", lErr)
	}

	// 1D. Normal OCI `Generate` resolves, pins `pb.lock` before running, executes in `sandbox`,
	//     and passes `--locked` on subsequent runs even with `plugin_pull: never`!
	rep, err := Generate(ctx, GenerateOptions{
		WorkingDir:   projDir,
		CacheDir:     cacheDir,
		OCITransport: rt,
		UpdateLock:   true,
	})
	if err != nil {
		t.Fatalf("normal OCI Generate failed: %v", err)
	}
	if len(rep.Pinned) != 1 || rep.Pinned[0].Digest != pub.Digest.String() {
		t.Fatalf("unexpected pinned plugin: %+v", rep.Pinned)
	}
	lockRaw, err := os.ReadFile(filepath.Join(projDir, "pb.lock"))
	if err != nil {
		t.Fatalf("expected pb.lock to be written: %v", err)
	}
	lf, err := config.ParseLock(lockRaw)
	if err != nil || len(lf.Plugins) != 1 || lf.Plugins[0].Digest != pub.Digest.String() {
		t.Fatalf("unexpected pb.lock plugins: %+v, err=%v", lf, err)
	}

	rt.SetOffline(true)
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:     projDir,
		CacheDir:       cacheDir,
		OCITransport:   rt,
		PluginPullFlag: "never",
		PluginPullSet:  true,
		Locked:         true,
	}); err != nil {
		t.Fatalf("offline --locked + plugin_pull=never Generate failed: %v", err)
	}

	// 1E. Verify `ocifs.Hold` protects active layers against concurrent `RemoveAll` + `GC(GCIgnoreGrace())`,
	//     AND `ExportVerified` heals dirtied cached exports and rejects corrupted CAS blobs with `ocifs.ErrIntegrity`!
	acq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:   cacheDir,
		PullPolicy: ocifs.PullNever,
		Transport:  rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acq.Close()

	res, err := acq.ResolvePlugin(ctx, pluginRef, &lf.Plugins[0], false)
	if err != nil {
		t.Fatal(err)
	}
	heldImg, err := acq.MaterializeOCIPlugin(ctx, res, runtime.GOOS, runtime.GOARCH, true)
	if err != nil {
		t.Fatal(err)
	}

	concurrentStore, err := ocifs.New(
		ocifs.WithWorkDir(fetch.PluginOCIDir(cacheDir)),
		ocifs.WithPullPolicy(ocifs.PullNever),
	)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := concurrentStore.RemoveAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(kept, heldImg.Image.Digest().String()) {
		t.Fatalf("ocifs.Hold failed to protect active image %s from RemoveAll (kept=%v)", heldImg.Image.Digest(), kept)
	}
	if _, err := concurrentStore.GC(ctx, ocifs.GCIgnoreGrace()); err != nil {
		t.Fatal(err)
	}
	_ = concurrentStore.Close()

	// Inject a rogue file into the cached `Rootfs` export directory -> `ExportVerified` MUST detect & replace it!
	rogueFile := filepath.Join(heldImg.Rootfs, "TAMPERED_ROGUE_FILE")
	if err := os.WriteFile(rogueFile, []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	healedRoot, err := heldImg.Image.ExportVerified(ctx)
	if err != nil {
		t.Fatalf("ExportVerified failed to heal tampered cached export: %v", err)
	}
	if _, sErr := os.Stat(filepath.Join(healedRoot, "TAMPERED_ROGUE_FILE")); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("ExportVerified served tampered cached export without removing rogue file!")
	}

	// Now corrupt the underlying content-CAS blob in `<ociDir>/blobs/sha256/<hex>` AND dirty the export:
	// `ExportVerified` MUST fail closed with `ocifs.ErrIntegrity`!
	binHash := sha256.Sum256(binBytes)
	binHex := hex.EncodeToString(binHash[:])
	casBlobPath := filepath.Join(fetch.PluginOCIDir(cacheDir), "blobs", "sha256", binHex)
	_ = os.Chmod(casBlobPath, 0o644)
	if err := os.WriteFile(casBlobPath, []byte("corrupted-cas-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(healedRoot, "FORCE_REVERIFY"), []byte("dirty"), 0o644)

	if _, err := heldImg.Image.ExportVerified(ctx); !errors.Is(err, ocifs.ErrIntegrity) {
		t.Fatalf("expected corrupted CAS blob to fail closed with ocifs.ErrIntegrity, got %v", err)
	}
	_ = heldImg.Release(ctx)
}

func TestPropertyOCIPluginVerificationAndExportIntegrity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// `rapid.Check` property witness over OCI plugin reference validation, `plugin_pull` policy,
	// strict single-match `<os>/<arch>` platform selection (failing closed on 0 matches, cross-arch CPU
	// emulation, or >1 variant entries), and no-downgrade digest drift rejection!
	rapid.Check(t, func(rt *rapid.T) {
		scenario := rapid.IntRange(0, 4).Draw(rt, "scenario")
		switch scenario {
		case 0:
			// Invalid OCI plugin reference forms (`pb.yaml` forbids short names, missing tags, and `@digest`).
			badRefs := []string{
				"protoc-gen-go:v1.0.0",
				"ubuntu/protoc-gen-go:v1.0.0",
				"ghcr.io/acme/protoc-gen-go",
				"ghcr.io/acme/protoc-gen-go@sha256:" + strings.Repeat("a", 64),
				"ghcr.io/acme/protoc-gen-go:v1.0.0@sha256:" + strings.Repeat("b", 64),
			}
			pick := badRefs[rapid.IntRange(0, len(badRefs)-1).Draw(rt, "badRefIdx")]
			if err := config.ValidateOCIPluginRef(pick); err == nil {
				rt.Fatalf("ValidateOCIPluginRef(%q) MUST fail closed", pick)
			}

		case 1:
			// Zero matching `<os>/<arch>` entries (e.g. `linux/amd64` only on `linux/arm64` — zero silent CPU emulation!).
			reg := newReferrersTestRegistry()
			tr := newHostBoundTransport("prop.pb.invalid", reg)
			imgAMD64 := syntheticEmptyPluginImage(t, v1.Platform{OS: "linux", Architecture: "amd64"})
			idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), mutate.IndexAddendum{
				Add:        imgAMD64,
				Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}},
			})
			tag, _ := name.NewTag("prop.pb.invalid/p/crossarch:v1", name.StrictValidation)
			if err := remote.WriteIndex(tag, idx, remote.WithTransport(tr)); err != nil {
				rt.Fatal(err)
			}
			acq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
				CacheDir:   t.TempDir(),
				PullPolicy: ocifs.PullIfNotPresent,
				Transport:  tr,
				HostOS:     "linux",
				HostArch:   "arm64",
			})
			if err != nil {
				rt.Fatal(err)
			}
			defer acq.Close()
			res, err := acq.ResolvePlugin(ctx, "prop.pb.invalid/p/crossarch:v1", nil, false)
			if err != nil {
				rt.Fatal(err)
			}
			if _, err := acq.MaterializeOCIPlugin(ctx, res, "linux", "arm64", false); err == nil {
				rt.Fatal("cross-architecture MaterializeOCIPlugin MUST fail closed without CPU emulation")
			}

		case 2:
			// Multiple variant entries for the same `<os>/<arch>` (`linux/arm64` v8 + v9) MUST fail closed!
			reg := newReferrersTestRegistry()
			tr := newHostBoundTransport("prop.pb.invalid", reg)
			imgV8 := syntheticEmptyPluginImage(t, v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"})
			imgV9 := syntheticEmptyPluginImage(t, v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v9"})
			idx := mutate.AppendManifests(
				mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
				mutate.IndexAddendum{
					Add:        imgV8,
					Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}},
				},
				mutate.IndexAddendum{
					Add:        imgV9,
					Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v9"}},
				},
			)
			tag, _ := name.NewTag("prop.pb.invalid/p/multivariant:v1", name.StrictValidation)
			if err := remote.WriteIndex(tag, idx, remote.WithTransport(tr)); err != nil {
				rt.Fatal(err)
			}
			acq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
				CacheDir:   t.TempDir(),
				PullPolicy: ocifs.PullIfNotPresent,
				Transport:  tr,
				HostOS:     "linux",
				HostArch:   "arm64",
			})
			if err != nil {
				rt.Fatal(err)
			}
			defer acq.Close()
			res, err := acq.ResolvePlugin(ctx, "prop.pb.invalid/p/multivariant:v1", nil, false)
			if err != nil {
				rt.Fatal(err)
			}
			if _, err := acq.MaterializeOCIPlugin(ctx, res, "linux", "arm64", false); err == nil {
				rt.Fatal("ambiguous multi-variant MaterializeOCIPlugin MUST fail closed")
			}

		case 3:
			// `plugin_pull: never` on an uncached plugin MUST fail closed with zero network traffic!
			tr := newHostBoundTransport("prop.pb.invalid", newReferrersTestRegistry())
			tr.SetOffline(true)
			acq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
				CacheDir:   t.TempDir(),
				PullPolicy: ocifs.PullNever,
				Transport:  tr,
			})
			if err != nil {
				rt.Fatal(err)
			}
			defer acq.Close()
			if _, err := acq.ResolvePlugin(ctx, "prop.pb.invalid/p/uncached:v1", nil, false); err == nil {
				rt.Fatal("uncached plugin under PullNever MUST fail closed")
			}

		case 4:
			// `plugin_pull: always` detects upstream mutable-tag digest drift against `pb.lock` (`ErrNoDowngrade`),
			// unless `allowPinUpdate == true` (`pb dep update <ref>`)!
			reg := newReferrersTestRegistry()
			tr := newHostBoundTransport("prop.pb.invalid", reg)
			img1 := syntheticEmptyPluginImage(t, v1.Platform{OS: "linux", Architecture: "amd64"})
			idx1 := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), mutate.IndexAddendum{
				Add:        img1,
				Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}},
			})
			tag, _ := name.NewTag("prop.pb.invalid/p/retag:v1", name.StrictValidation)
			if err := remote.WriteIndex(tag, idx1, remote.WithTransport(tr)); err != nil {
				rt.Fatal(err)
			}
			acq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
				CacheDir:   t.TempDir(),
				PullPolicy: ocifs.PullAlways,
				Transport:  tr,
			})
			if err != nil {
				rt.Fatal(err)
			}
			defer acq.Close()
			res1, err := acq.ResolvePlugin(ctx, "prop.pb.invalid/p/retag:v1", nil, false)
			if err != nil {
				rt.Fatal(err)
			}

			// Mutate tag upstream to a different image!
			img2, _ := mutate.AppendLayers(img1, static.NewLayer(makeSimpleTar(t, "extra", "v2"), types.OCIUncompressedLayer))
			idx2 := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), mutate.IndexAddendum{
				Add:        img2,
				Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}},
			})
			if err := remote.WriteIndex(tag, idx2, remote.WithTransport(tr)); err != nil {
				rt.Fatal(err)
			}

			allowUpdate := rapid.Bool().Draw(rt, "allowPinUpdate")
			res2, err := acq.ResolvePlugin(ctx, "prop.pb.invalid/p/retag:v1", &res1.Pin, allowUpdate)
			if !allowUpdate {
				if !errors.Is(err, fetch.ErrNoDowngrade) {
					rt.Fatalf("expected ErrNoDowngrade on tag mutation with allowPinUpdate=false, got %v", err)
				}
			} else {
				if err != nil || res2.Pin.Digest == res1.Pin.Digest {
					rt.Fatalf("expected explicit allowPinUpdate=true to advance pin cleanly, got res=%+v, err=%v", res2, err)
				}
			}
		}
	})
}

func syntheticEmptyPluginImage(t testing.TB, plat v1.Platform) v1.Image {
	t.Helper()
	lyr := static.NewLayer(makeSimpleTar(t, "bin/p", "stub"), types.OCIUncompressedLayer)
	img, err := mutate.AppendLayers(empty.Image, lyr)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := img.ConfigFile()
	cfg = cfg.DeepCopy()
	cfg.OS = plat.OS
	cfg.Architecture = plat.Architecture
	cfg.Variant = plat.Variant
	cfg.Config.Entrypoint = []string{"/bin/p"}
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return mutate.MediaType(mutate.ConfigMediaType(img, types.OCIConfigJSON), types.OCIManifestSchema1)
}

// --- `REQ-codegen-sandbox-runner`: Layered Precedence & Real Native `sandbox` Isolation ---

func TestSandboxRunnerIsolationEnvNetworkAndResourceBounds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)

	// 1. Verify `--runner > PBRUNNER > config.yaml runner > auto` precedence (`REQ-codegen-sandbox-runner`).
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("runner: podman\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	msFileOnly, err := config.LoadMachineSettingsFile(cfgFile, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if mode, err := resolveRunnerMode(msFileOnly, "", false); err != nil || mode != runnerPodman {
		t.Fatalf("expected config.yaml runner=podman, got %q (%v)", mode, err)
	}
	msWithEnv, err := config.LoadMachineSettingsFile(cfgFile, func(k string) string {
		if k == "PBRUNNER" {
			return "docker"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if mode, err := resolveRunnerMode(msWithEnv, "", false); err != nil || mode != runnerDocker {
		t.Fatalf("expected PBRUNNER=docker to beat config.yaml, got %q (%v)", mode, err)
	}
	if mode, err := resolveRunnerMode(msWithEnv, "native", true); err != nil || mode != runnerNative {
		t.Fatalf("expected --runner=native to beat PBRUNNER and config.yaml, got %q (%v)", mode, err)
	}

	// 2. Stand up a loopback TCP listener on the host so the sandboxed OCI plugin attempts to connect
	//    to it and proves `Network: false` blocks outbound loopback/network sockets inside `sandbox`!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("sandbox.pb.invalid", reg)
	hostPlat := runtime.GOOS + "/" + runtime.GOARCH
	pluginRef := "sandbox.pb.invalid/plugins/isolated:v1.0.0"
	_ = pushTestPluginImage(t, rt, pluginRef, pluginBin, hostPlat)

	projDir := t.TempDir()
	secretFile := filepath.Join(projDir, "TOP_SECRET_CREDENTIAL")
	if err := os.WriteFile(secretFile, []byte("super-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertProbeReadableUnsandboxed(t, pluginBin, secretFile)
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/sandboxtest
generate:
  plugins:
    - ref: %s
      out: gen
      opt: probe_dial=%s,probe_path=%s,chunked=true
`, pluginRef, ln.Addr().String(), filepath.ToSlash(secretFile)),
		"acme/v1/msg.proto": `edition = "2023";
package acme.v1;
message Msg { string id = 1; }
`,
	})

	// Run with `--runner native` and ambient secret env vars; verify the OCI plugin:
	// - cannot dial `ln.Addr()` (`DialBlocked == true`)
	// - cannot read `secretFile` (`ProbeReadBlocked == true`, plus `ProbePathMissing == true`
	//   everywhere except Linux `sandbox.OS` where Landlock denies `open` with `EACCES` without
	//   a mount namespace and leaves `stat(2)` unmediated per `man 7 landlock`)
	// - sees ZERO ambient host environment variables (`unexpectedOCISandboxEnvKeys` is empty)!
	reachedTier, _, reachErr := sandbox.Reach(ctx, sandbox.Spec{})
	if reachErr != nil {
		t.Fatalf("sandbox.Reach: %v", reachErr)
	}
	cacheDir := t.TempDir()
	_, err = Generate(ctx, GenerateOptions{
		WorkingDir:    projDir,
		CacheDir:      cacheDir,
		OCITransport:  rt,
		RunnerFlag:    "native",
		RunnerFlagSet: true,
		Getenv: func(k string) string {
			switch k {
			case "AWS_SECRET_ACCESS_KEY":
				return "AKIA_MUST_NOT_LEAK"
			case "HOME":
				return os.Getenv("HOME")
			default:
				return os.Getenv(k)
			}
		},
		UpdateLock: true,
	})
	if err != nil {
		t.Fatalf("native sandbox Generate failed: %v", err)
	}

	rawSummary, err := os.ReadFile(filepath.Join(projDir, "gen", "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		EnvKeys          []string `json:"env_keys"`
		Hostname         string   `json:"hostname"`
		DialBlocked      bool     `json:"dial_blocked"`
		ProbePathMissing bool     `json:"probe_path_missing"`
		ProbeReadBlocked bool     `json:"probe_read_blocked"`
	}
	if err := json.Unmarshal(rawSummary, &parsed); err != nil {
		t.Fatal(err)
	}
	if !parsed.DialBlocked {
		t.Fatal("OCI plugin inside sandbox was able to establish a TCP connection (Network: false failed!)")
	}
	if !parsed.ProbeReadBlocked {
		t.Fatal("OCI plugin inside sandbox was able to read host project secret file!")
	}
	if (reachedTier == sandbox.Strong || runtime.GOOS != "linux") && !parsed.ProbePathMissing {
		t.Fatalf("OCI plugin inside %s/%s sandbox was able to stat host project secret file!", runtime.GOOS, reachedTier)
	}
	if leaked := unexpectedOCISandboxEnvKeys(parsed.EnvKeys); len(leaked) != 0 {
		t.Fatalf("OCI plugin leaked ambient host environment variables: %v (all=%v)", leaked, parsed.EnvKeys)
	}

	// 3. Enforce wall-clock timeout (`ErrBoundExceeded`) and `sandbox.KillExitCode` (`137`) recognition!
	timeoutDir := t.TempDir()
	pbtest.WriteFilesIn(t, timeoutDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/timeout
generate:
  plugins:
    - ref: %s
      out: gen
      opt: sleep_ms=2500
`, pluginRef),
		"acme/v1/t.proto": "edition = \"2023\";\npackage acme.v1;\nmessage T {}\n",
	})
	_, err = Generate(ctx, GenerateOptions{
		WorkingDir:    timeoutDir,
		CacheDir:      cacheDir,
		OCITransport:  rt,
		RunnerFlag:    "native",
		RunnerFlagSet: true,
		limits: pluginLimits{
			Timeout:     150 * time.Millisecond,
			MemoryBytes: 2 << 30,
			CPUSeconds:  30,
			MaxProcs:    128,
		},
	})
	if !errors.Is(err, ErrBoundExceeded) {
		t.Fatalf("expected wall-clock timeout to fail with ErrBoundExceeded, got %v", err)
	}

	// Also verify synthetic `sandbox.KillExitCode` (137) + `MemoryKills` / `trust.min_tier: Strong` refusal on `OS` row!
	fakeSB := &sandboxRunner{
		Reach: func(context.Context, sandbox.Spec) (sandbox.Isolation, []string, error) {
			return sandbox.OS, []string{"userns disabled"}, nil
		},
		Create: func(spec sandbox.Spec) (sandbox.Sandbox, error) {
			return &stubSandbox{
				spec: spec,
				tier: sandbox.OS,
				exit: sandbox.ExitStatus{Code: sandbox.KillExitCode},
				stats: sandbox.Stats{
					Accounting:  sandbox.AccountingCgroups,
					MemoryKills: 1,
				},
			}, nil
		},
	}
	acq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:   cacheDir,
		PullPolicy: ocifs.PullNever,
		Transport:  rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acq.Close()
	resolved, err := acq.ResolvePlugin(ctx, pluginRef, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	img, err := acq.MaterializeOCIPlugin(ctx, resolved, runtime.GOOS, runtime.GOARCH, true)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Release(ctx)

	if _, err := fakeSB.RunOCI(ctx, img, sandbox.OS, defaultPluginLimits(), nil); !errors.Is(err, ErrBoundExceeded) {
		t.Fatalf("expected KillExitCode + MemoryKills=1 to return ErrBoundExceeded, got %v", err)
	}
	if _, err := fakeSB.RunOCI(ctx, img, sandbox.Strong, defaultPluginLimits(), nil); !errors.Is(err, sandbox.ErrWeakerThanRequired) {
		t.Fatalf("expected OS host under min_tier=Strong to fail with ErrWeakerThanRequired, got %v", err)
	}

	// Verify wall-clock timeout during `sb.Start(runCtx)` (e.g. slow Windows AppContainer launch)
	// maps to `ErrBoundExceeded` (and not `ErrRunner`) when parent `ctx` is live, including for
	// wrapped `context.DeadlineExceeded` errors, while keeping `ErrRunner` for parent timeouts,
	// non-deadline errors (e.g. `sandbox.ErrUndeliverable`) racing with timeout, and synthetic
	// `context.DeadlineExceeded` returned while `runCtx` is still live.
	makeStartSB := func(fn func(context.Context) error) *sandboxRunner {
		return &sandboxRunner{
			Reach: fakeSB.Reach,
			Create: func(spec sandbox.Spec) (sandbox.Sandbox, error) {
				return &stubSandbox{spec: spec, tier: sandbox.OS, onStart: fn}, nil
			},
		}
	}
	shortLimits := defaultPluginLimits()
	shortLimits.Timeout = 10 * time.Millisecond
	wrappedStartTimeoutSB := makeStartSB(func(runCtx context.Context) error {
		<-runCtx.Done()
		return fmt.Errorf("sandbox: launch aborted: %w", runCtx.Err())
	})
	if _, err := wrappedStartTimeoutSB.RunOCI(ctx, img, sandbox.OS, shortLimits, nil); !errors.Is(err, ErrBoundExceeded) || errors.Is(err, ErrRunner) {
		t.Fatalf("expected wrapped Start wall-clock timeout to return ErrBoundExceeded (not ErrRunner), got %v", err)
	}
	parentCtx, parentCancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer parentCancel()
	if _, err := wrappedStartTimeoutSB.RunOCI(parentCtx, img, sandbox.OS, defaultPluginLimits(), nil); !errors.Is(err, ErrRunner) || errors.Is(err, ErrBoundExceeded) {
		t.Fatalf("expected parent ctx deadline during Start to return ErrRunner (not ErrBoundExceeded), got %v", err)
	}
	undeliverableRaceSB := makeStartSB(func(runCtx context.Context) error {
		<-runCtx.Done()
		return sandbox.ErrUndeliverable
	})
	if _, err := undeliverableRaceSB.RunOCI(ctx, img, sandbox.OS, shortLimits, nil); !errors.Is(err, ErrRunner) || !errors.Is(err, sandbox.ErrUndeliverable) || errors.Is(err, ErrBoundExceeded) {
		t.Fatalf("expected ErrUndeliverable racing with runCtx deadline to stay ErrRunner+ErrUndeliverable, got %v", err)
	}
	spuriousDeadlineSB := makeStartSB(func(context.Context) error {
		return context.DeadlineExceeded
	})
	if _, err := spuriousDeadlineSB.RunOCI(ctx, img, sandbox.OS, defaultPluginLimits(), nil); !errors.Is(err, ErrRunner) || errors.Is(err, ErrBoundExceeded) {
		t.Fatalf("expected DeadlineExceeded while runCtx is live to stay ErrRunner (not ErrBoundExceeded), got %v", err)
	}
}

type stubSandbox struct {
	spec     sandbox.Spec
	tier     sandbox.Isolation
	startErr error
	onStart  func(context.Context) error
	exit     sandbox.ExitStatus
	stats    sandbox.Stats
}

func (s *stubSandbox) Start(ctx context.Context) error {
	if s.onStart != nil {
		return s.onStart(ctx)
	}
	if s.startErr != nil {
		return s.startErr
	}
	if s.tier < s.spec.MinTier {
		return &sandbox.TierError{Reached: s.tier, Required: s.spec.MinTier, Lacking: []string{"userns"}}
	}
	return nil
}
func (s *stubSandbox) Wait() (sandbox.ExitStatus, error) { return s.exit, nil }
func (s *stubSandbox) Signal(os.Signal) error            { return nil }
func (s *stubSandbox) Destroy() error                    { return nil }
func (s *stubSandbox) Stats() (sandbox.Stats, error)     { return s.stats, nil }
func (s *stubSandbox) Tier() sandbox.Isolation           { return s.tier }

// --- `REQ-codegen-container-and-local`: Container Subprocess Fallback & Sandboxed `local` Plugins ---

func TestContainerRunnerFallbackAndSandboxedLocalPlugins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)

	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("container.pb.invalid", reg)

	// Publish a `linux/arm64` + `linux/amd64` ONLY image (`linux/*` only, NO `darwin/*` or `windows/*`!).
	linuxOnlyRef := "container.pb.invalid/plugins/linux-only:v1.0.0"
	_ = pushTestPluginImage(t, rt, linuxOnlyRef, pluginBin, "linux/amd64", "linux/arm64")

	// Build a mock zero-SDK container CLI recorder verifying exact security & resource flags!
	makeMockContainerRunner := func(engine runnerMode, arch string, containerdStore bool, recordedRuns *[][]string) *containerRunner {
		return &containerRunner{
			Engine: engine,
			LookPath: func(name string) (string, error) {
				return "/usr/bin/" + name, nil
			},
			Exec: func(ctx context.Context, cli string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
				if len(args) == 0 {
					return errors.New("empty args")
				}
				switch args[0] {
				case "version":
					_, _ = fmt.Fprintf(stdout, "linux %s\n", arch)
					return nil
				case "info":
					if slices.Contains(args, "{{json .DriverStatus}}") {
						if containerdStore {
							_, _ = io.WriteString(stdout, `[["driver-type","io.containerd.snapshotter.v1"]]`)
						} else {
							_, _ = io.WriteString(stdout, `[["Backing Filesystem","extfs"]]`)
						}
						return nil
					}
					_, _ = fmt.Fprintf(stdout, "linux %s\n", arch)
					return nil
				case "load":
					rawArchive, err := io.ReadAll(stdin)
					if err != nil || len(rawArchive) == 0 {
						return errors.New("expected non-empty verified image archive on stdin")
					}
					_, _ = io.WriteString(stdout, "Loaded image\n")
					return nil
				case "run":
					*recordedRuns = append(*recordedRuns, slices.Clone(args))
					reqBytes, _ := io.ReadAll(stdin)
					var req pluginpb.CodeGeneratorRequest
					if err := proto.Unmarshal(reqBytes, &req); err != nil {
						return err
					}
					resp := &pluginpb.CodeGeneratorResponse{
						SupportedFeatures: proto.Uint64(uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL | pluginpb.CodeGeneratorResponse_FEATURE_SUPPORTS_EDITIONS)),
						MinimumEdition:    proto.Int32(int32(descriptorpb.Edition_EDITION_PROTO2)),
						MaximumEdition:    proto.Int32(int32(descriptorpb.Edition_EDITION_MAX)),
						File: []*pluginpb.CodeGeneratorResponse_File{{
							Name:    proto.String("from_" + string(engine) + ".txt"),
							Content: proto.String("generated-by-" + string(engine) + "\n"),
						}},
					}
					outBytes, _ := proto.Marshal(resp)
					_, _ = stdout.Write(outBytes)
					return nil
				case "rm":
					return nil
				default:
					return fmt.Errorf("unexpected command %v", args)
				}
			},
		}
	}

	assertRequiredContainerFlags := func(t *testing.T, runArgs []string) {
		t.Helper()
		for _, want := range []string{
			"--network=none",
			"--read-only",
			"--cap-drop=ALL",
			"--security-opt=no-new-privileges",
		} {
			if !slices.Contains(runArgs, want) {
				t.Fatalf("container run args missing required security flag %q: %v", want, runArgs)
			}
		}
	}

	// 1. Explicit `--runner docker` (classic store) and `--runner podman`!
	for _, eng := range []runnerMode{runnerDocker, runnerPodman} {
		projDir := t.TempDir()
		pbtest.WriteFilesIn(t, projDir, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: github.com/acme/cont
generate:
  plugins:
    - ref: %s
      out: gen
`, linuxOnlyRef),
			"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage A {}\n",
		})
		var runs [][]string
		mockEng := makeMockContainerRunner(eng, runtime.GOARCH, eng == runnerDocker, &runs)
		opts := GenerateOptions{
			WorkingDir:    projDir,
			CacheDir:      t.TempDir(),
			OCITransport:  rt,
			RunnerFlag:    string(eng),
			RunnerFlagSet: true,
			UpdateLock:    true,
		}
		if eng == runnerDocker {
			opts.dockerRunner = mockEng
		} else {
			opts.podmanRunner = mockEng
		}
		if _, err := Generate(ctx, opts); err != nil {
			t.Fatalf("explicit --runner %s failed: %v", eng, err)
		}
		if len(runs) != 1 {
			t.Fatalf("expected 1 %s run, got %d", eng, len(runs))
		}
		assertRequiredContainerFlags(t, runs[0])
		if _, err := os.Stat(filepath.Join(projDir, "gen", "from_"+string(eng)+".txt")); err != nil {
			t.Fatalf("missing output from %s: %v", eng, err)
		}
	}

	// 2. `auto` fallback #1: `darwin/arm64` host where image publishes `linux/*` entries ONLY and `docker` is reachable!
	darwinDir := t.TempDir()
	pbtest.WriteFilesIn(t, darwinDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/darwinfallback
generate:
  plugins:
    - ref: %s
      out: gen
`, linuxOnlyRef),
		"acme/v1/d.proto": "edition = \"2023\";\npackage acme.v1;\nmessage D {}\n",
	})
	var darwinDockerRuns [][]string
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   darwinDir,
		CacheDir:     t.TempDir(),
		OCITransport: rt,
		HostOS:       "darwin",
		HostArch:     "arm64",
		dockerRunner: makeMockContainerRunner(runnerDocker, "arm64", false, &darwinDockerRuns),
		UpdateLock:   true,
	}); err != nil {
		t.Fatalf("darwin/arm64 auto fallback to docker failed: %v", err)
	}
	if len(darwinDockerRuns) != 1 {
		t.Fatalf("expected 1 docker fallback run on darwin/arm64, got %d", len(darwinDockerRuns))
	}
	assertRequiredContainerFlags(t, darwinDockerRuns[0])

	// 3. `auto` fallback #2: `linux` host where user namespaces are disabled (`reached == sandbox.OS`)
	//    and the image requires a `/` rootfs (`sandbox.ErrUndeliverable` -> falls back to `podman` when `docker` is absent)!
	linuxOSDir := t.TempDir()
	pbtest.WriteFilesIn(t, linuxOSDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/linuxosfallback
generate:
  plugins:
    - ref: %s
      out: gen
`, linuxOnlyRef),
		"acme/v1/l.proto": "edition = \"2023\";\npackage acme.v1;\nmessage L {}\n",
	})
	var podmanFallbackRuns [][]string
	osRowDynamicRefusalSB := &sandboxRunner{
		Reach: func(context.Context, sandbox.Spec) (sandbox.Isolation, []string, error) {
			return sandbox.OS, []string{"userns disabled"}, nil
		},
		Create: func(spec sandbox.Spec) (sandbox.Sandbox, error) {
			return &stubSandbox{
				spec:     spec,
				tier:     sandbox.OS,
				startErr: fmt.Errorf("%w: dynamically linked entrypoint requires / rootfs", sandbox.ErrUndeliverable),
			}, nil
		},
	}
	unreachableDocker := &containerRunner{
		Engine: runnerDocker,
		LookPath: func(string) (string, error) {
			return "", errors.New("docker not installed")
		},
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:    linuxOSDir,
		CacheDir:      t.TempDir(),
		OCITransport:  rt,
		HostOS:        "linux",
		HostArch:      runtime.GOARCH,
		sandboxRunner: osRowDynamicRefusalSB,
		dockerRunner:  unreachableDocker,
		podmanRunner:  makeMockContainerRunner(runnerPodman, runtime.GOARCH, false, &podmanFallbackRuns),
		UpdateLock:    true,
	}); err != nil {
		t.Fatalf("linux OS-row auto fallback to podman failed: %v", err)
	}
	if len(podmanFallbackRuns) != 1 {
		t.Fatalf("expected 1 podman fallback run on Linux OS row, got %d", len(podmanFallbackRuns))
	}
	assertRequiredContainerFlags(t, podmanFallbackRuns[0])

	// 3b. Direct single-platform (non-index) `linux/<arch>` OCI manifest on simulated `darwin/<arch>`
	//     under `auto` MUST ALSO fall back to `docker` (`REQ-codegen-container-and-local`)!
	singleLinuxRef := "container.pb.invalid/plugins/single-manifest-linux:v1.0.0"
	singleLinuxImg := syntheticEmptyPluginImage(t, v1.Platform{OS: "linux", Architecture: runtime.GOARCH})
	singleTag, err := name.NewTag(singleLinuxRef, name.StrictValidation)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(singleTag, singleLinuxImg, remote.WithTransport(rt)); err != nil {
		t.Fatal(err)
	}
	singleMacDir := t.TempDir()
	pbtest.WriteFilesIn(t, singleMacDir, map[string]string{
		"pb.yaml":         fmt.Sprintf("module: github.com/acme/singlemanifest\ngenerate:\n  plugins:\n    - ref: %s\n      out: gen\n", singleLinuxRef),
		"acme/v1/m.proto": "edition = \"2023\";\npackage acme.v1;\nmessage M {}\n",
	})
	var singleManifestRuns [][]string
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   singleMacDir,
		CacheDir:     t.TempDir(),
		OCITransport: rt,
		HostOS:       "darwin",
		HostArch:     runtime.GOARCH,
		dockerRunner: makeMockContainerRunner(runnerDocker, runtime.GOARCH, false, &singleManifestRuns),
		UpdateLock:   true,
	}); err != nil {
		t.Fatalf("single-manifest linux/<arch> auto fallback on darwin failed: %v", err)
	}
	if len(singleManifestRuns) != 1 {
		t.Fatalf("expected 1 docker fallback run for single-manifest linux plugin, got %d", len(singleManifestRuns))
	}
	assertRequiredContainerFlags(t, singleManifestRuns[0])

	// 4. `local` plugin:
	//    - Refused with `fetch.ErrTrustPolicy` when `trust.allow_local` is false!
	//    - Runs inside real `sandbox` when `trust.allow_local: true`, with network denied, ambient host env scrubbed,
	//      and NEVER writes `pb.lock`!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	localDeniedDir := t.TempDir()
	pbtest.WriteFilesIn(t, localDeniedDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/localdenied
generate:
  plugins:
    - local: %q
      out: gen
`, pluginBin),
		"acme/v1/x.proto": "edition = \"2023\";\npackage acme.v1;\nmessage X {}\n",
	})
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir: localDeniedDir,
		CacheDir:   t.TempDir(),
		UpdateLock: true,
	}); !errors.Is(err, fetch.ErrTrustPolicy) {
		t.Fatalf("expected local plugin without trust.allow_local: true to fail with ErrTrustPolicy, got %v", err)
	}

	localAllowedDir := t.TempDir()
	pbtest.WriteFilesIn(t, localAllowedDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/localallowed
trust:
  allow_local: true
generate:
  plugins:
    - local:
        - %q
      out: gen
      opt: probe_dial=%s,out_file=local_summary.json
`, pluginBin, ln.Addr().String()),
		"acme/v1/x.proto": "edition = \"2023\";\npackage acme.v1;\nmessage X {}\n",
	})
	localRep, err := Generate(ctx, GenerateOptions{
		WorkingDir: localAllowedDir,
		CacheDir:   t.TempDir(),
		Getenv: func(k string) string {
			if k == "SECRET_HOST_TOKEN" {
				return "MUST_NOT_LEAK"
			}
			return os.Getenv(k)
		},
		UpdateLock: true,
	})
	if err != nil {
		t.Fatalf("sandboxed local plugin failed: %v", err)
	}
	if len(localRep.Pinned) != 0 {
		t.Fatalf("local plugin MUST NOT record pins: %+v", localRep.Pinned)
	}
	if _, lErr := os.Stat(filepath.Join(localAllowedDir, "pb.lock")); !errors.Is(lErr, os.ErrNotExist) {
		t.Fatalf("local-only project MUST NOT write pb.lock, stat err=%v", lErr)
	}

	rawLocalSum, err := os.ReadFile(filepath.Join(localAllowedDir, "gen", "local_summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var localDoc struct {
		EnvKeys     []string `json:"env_keys"`
		DialBlocked bool     `json:"dial_blocked"`
	}
	if err := json.Unmarshal(rawLocalSum, &localDoc); err != nil {
		t.Fatal(err)
	}
	if !localDoc.DialBlocked {
		t.Fatal("local plugin inside sandbox was able to dial outbound network!")
	}
	if slices.Contains(localDoc.EnvKeys, "SECRET_HOST_TOKEN") || slices.Contains(localDoc.EnvKeys, "HOME") {
		t.Fatalf("local plugin leaked scrubbed host env keys: %v", localDoc.EnvKeys)
	}
}

// TestLiveRunnerArms witnesses the host's live sandbox tier, delegated Linux
// cgroup v2 accounting (`PB_TEST_REQUIRE_CGROUPS=1`), and live `docker` daemon
// execution (`PB_TEST_REQUIRE_DOCKER=1`).
func TestLiveRunnerArms(t *testing.T) {
	ctx := context.Background()
	reached, lacking, err := sandbox.Reach(ctx, sandbox.Spec{})
	if err != nil {
		t.Fatalf("sandbox.Reach: %v", err)
	}
	if os.Getenv("PB_TEST_REQUIRE_SANDBOX") == "1" {
		wantTier := sandbox.OS
		if runtime.GOOS == "linux" && os.Getenv("PB_TEST_REQUIRE_OS_ROW") != "1" {
			wantTier = sandbox.Strong
		}
		if reached < wantTier {
			t.Fatalf("PB_TEST_REQUIRE_SANDBOX=1 demanded tier %s on %s, reached %s (lacking=%v)", wantTier, runtime.GOOS, reached, lacking)
		}
	}

	if os.Getenv("PB_TEST_REQUIRE_CGROUPS") == "1" {
		pluginBin := buildStaticTestPluginBinary(t)
		reqBytes, mErr := proto.Marshal(&pluginpb.CodeGeneratorRequest{
			FileToGenerate: []string{"a.proto"},
		})
		if mErr != nil {
			t.Fatal(mErr)
		}
		var stdout, stderr bytes.Buffer
		workDir := t.TempDir()
		sb, cErr := sandbox.New(sandbox.Spec{
			Exec:       pluginBin,
			Env:        []string{},
			WorkDir:    workDir,
			Network:    false,
			PathGrants: []sandbox.PathGrant{{Path: workDir, Access: sandbox.ReadWrite}},
			Limits: sandbox.Limits{
				MemoryBytes: 512 << 20,
				CPUSeconds:  30,
				MaxProcs:    64,
			},
			MinTier: sandbox.OS,
			Stdin:   bytes.NewReader(reqBytes),
			Stdout:  &stdout,
			Stderr:  &stderr,
		})
		if cErr != nil {
			t.Fatalf("creating sandbox for cgroup check: %v", cErr)
		}
		defer func() { _ = sb.Destroy() }()
		if sErr := sb.Start(ctx); sErr != nil {
			t.Fatalf("starting sandbox for cgroup check: %v", sErr)
		}
		es, wErr := sb.Wait()
		if wErr != nil || es.Code != 0 {
			t.Fatalf("cgroup probe sandbox failed: code=%d waitErr=%v stderr=%s", es.Code, wErr, stderr.String())
		}
		st, stErr := sb.Stats()
		if stErr != nil {
			t.Fatalf("reading sandbox stats: %v", stErr)
		}
		if st.Accounting != sandbox.AccountingCgroups {
			t.Fatalf("PB_TEST_REQUIRE_CGROUPS=1 demanded AccountingCgroups, got %s", st.Accounting)
		}
	}

	dockerRunner := &containerRunner{Engine: runnerDocker}
	if _, probeErr := dockerRunner.Probe(ctx, runtime.GOARCH); probeErr != nil {
		if os.Getenv("PB_TEST_REQUIRE_DOCKER") == "1" {
			t.Fatalf("PB_TEST_REQUIRE_DOCKER=1 but live docker engine probe failed: %v", probeErr)
		}
		t.Logf("live docker daemon unavailable (%v); skipping live docker container run", probeErr)
		return
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	linuxBin := buildStaticLinuxTestPluginBinary(t, runtime.GOARCH)
	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("livedocker.pb.invalid", reg)
	ref := "livedocker.pb.invalid/plugins/live:v1.0.0"
	_ = pushTestPluginImage(t, rt, ref, linuxBin, "linux/"+runtime.GOARCH)

	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/livedocker
generate:
  plugins:
    - ref: %s
      out: gen
      opt: probe_dial=%s
`, ref, ln.Addr().String()),
		"acme/v1/live.proto": "edition = \"2023\";\npackage acme.v1;\nmessage Live { string id = 1; }\n",
	})

	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:    projDir,
		CacheDir:      t.TempDir(),
		OCITransport:  rt,
		RunnerFlag:    "docker",
		RunnerFlagSet: true,
		UpdateLock:    true,
	}); err != nil {
		t.Fatalf("live --runner docker Generate failed: %v", err)
	}
	rawSummary, err := os.ReadFile(filepath.Join(projDir, "gen", "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		DialBlocked bool `json:"dial_blocked"`
	}
	if err := json.Unmarshal(rawSummary, &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.DialBlocked {
		t.Fatal("live docker container was able to dial outbound TCP socket (--network=none failed)")
	}
}

// TestRunOnOSRow witnesses native OCI plugin execution on the `sandbox.OS` row
// (`Seatbelt` on macOS, `AppContainer` on Windows, and `Landlock` + `seccomp`
// on Linux when unprivileged user namespaces are disabled via `PB_TEST_REQUIRE_OS_ROW=1`).
func TestRunOnOSRow(t *testing.T) {
	ctx := context.Background()
	reached, lacking, err := sandbox.Reach(ctx, sandbox.Spec{})
	if err != nil {
		t.Fatalf("sandbox.Reach: %v", err)
	}
	if reached != sandbox.OS {
		if os.Getenv("PB_TEST_REQUIRE_OS_ROW") == "1" {
			t.Fatalf("PB_TEST_REQUIRE_OS_ROW=1 demanded sandbox.OS tier, got %s (lacking=%v)", reached, lacking)
		}
		t.Skipf("host reaches %s tier; TestRunOnOSRow requires sandbox.OS", reached)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	pluginBin := buildStaticTestPluginBinary(t)
	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("osrow.pb.invalid", reg)
	ref := "osrow.pb.invalid/plugins/static:v1.0.0"
	_ = pushTestPluginImage(t, rt, ref, pluginBin, runtime.GOOS+"/"+runtime.GOARCH)

	projDir := t.TempDir()
	secretFile := filepath.Join(projDir, "OS_ROW_SECRET")
	if err := os.WriteFile(secretFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertProbeReadableUnsandboxed(t, pluginBin, secretFile)
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/osrow
generate:
  plugins:
    - ref: %s
      out: gen
      opt: probe_dial=%s,probe_path=%s
`, ref, ln.Addr().String(), filepath.ToSlash(secretFile)),
		"acme/v1/osrow.proto": "edition = \"2023\";\npackage acme.v1;\nmessage OSRow {}\n",
	})

	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:    projDir,
		CacheDir:      t.TempDir(),
		OCITransport:  rt,
		RunnerFlag:    "native",
		RunnerFlagSet: true,
		UpdateLock:    true,
	}); err != nil {
		t.Fatalf("OS-row native sandbox Generate failed: %v", err)
	}
	rawSummary, err := os.ReadFile(filepath.Join(projDir, "gen", "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		EnvKeys          []string `json:"env_keys"`
		DialBlocked      bool     `json:"dial_blocked"`
		ProbePathMissing bool     `json:"probe_path_missing"`
		ProbeReadBlocked bool     `json:"probe_read_blocked"`
	}
	if err := json.Unmarshal(rawSummary, &doc); err != nil {
		t.Fatal(err)
	}
	// On Linux `sandbox.OS`, Landlock restricts the world at its host paths without a
	// mount namespace (`open`/`ReadFile` denied with `EACCES`, while `stat(2)` is
	// intentionally unmediated by the kernel's Landlock LSM; see `man 7 landlock`).
	// On macOS Seatbelt and Windows AppContainer, both `stat` and `open` are denied.
	if !doc.DialBlocked || !doc.ProbeReadBlocked || (runtime.GOOS != "linux" && !doc.ProbePathMissing) || len(unexpectedOCISandboxEnvKeys(doc.EnvKeys)) != 0 {
		t.Fatalf("unexpected OS-row isolation summary: %+v", doc)
	}
}

func TestPrivateOCIRegistryGetenvKeychainAuth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)

	const regHost = "privoci.pb.invalid"
	baseReg := newReferrersTestRegistry()
	var authedHits atomic.Int32
	authReg := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "oci-bot" || p != "oci-secret" {
			w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
			w.Header().Set("WWW-Authenticate", `Basic realm="privoci"`)
			http.Error(w, `{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`, http.StatusUnauthorized)
			return
		}
		authedHits.Add(1)
		baseReg.ServeHTTP(w, r)
	})
	rt := newHostBoundTransport(regHost, authReg)
	pluginRef := regHost + "/team/protoc-gen-priv:v1.2.0"

	binData, err := os.ReadFile(pluginBin)
	if err != nil {
		t.Fatal(err)
	}
	entryName := "/bin/protoc-gen-priv"
	if runtime.GOOS == "windows" {
		entryName += ".exe"
	}
	rootfsDir := t.TempDir()
	fullEntry := filepath.Join(rootfsDir, filepath.FromSlash(strings.TrimPrefix(entryName, "/")))
	if err := os.MkdirAll(filepath.Dir(fullEntry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullEntry, binData, 0o755); err != nil {
		t.Fatal(err)
	}
	platKey := runtime.GOOS + "/" + runtime.GOARCH

	// 1. Unauthenticated PushPlugin (isolated empty Getenv) MUST fail closed against private registry!
	emptyEnv := func(string) string { return "" }
	if _, err := PushPlugin(ctx, PushPluginOptions{
		Reference:  pluginRef,
		Entrypoint: []string{entryName},
		Platforms:  map[string]string{platKey: rootfsDir},
		Force:      true,
		Transport:  rt,
		Getenv:     emptyEnv,
	}); err == nil {
		t.Fatal("PushPlugin without credentials MUST fail against private registry")
	}

	// 2. PushPlugin with `DOCKER_AUTH_CONFIG` supplied strictly via `Getenv` (zero `$HOME`) succeeds!
	basicToken := base64.StdEncoding.EncodeToString([]byte("oci-bot:oci-secret"))
	dockerAuthJSON := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, regHost, basicToken)
	authedEnv := func(k string) string {
		if k == "DOCKER_AUTH_CONFIG" {
			return dockerAuthJSON
		}
		return ""
	}
	if _, err := PushPlugin(ctx, PushPluginOptions{
		Reference:  pluginRef,
		Entrypoint: []string{entryName},
		Platforms:  map[string]string{platKey: rootfsDir},
		Force:      true,
		Transport:  rt,
		Getenv:     authedEnv,
	}); err != nil {
		t.Fatalf("PushPlugin with DOCKER_AUTH_CONFIG in Getenv failed: %v", err)
	}
	if authedHits.Load() == 0 {
		t.Fatal("expected authenticated registry requests during PushPlugin")
	}

	// 3. Generate (`fetch.NewAcquirer`) fails closed with empty Getenv and succeeds with `authedEnv`!
	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/privoci
generate:
  plugins:
    - ref: %s
      out: gen
`, pluginRef),
		"acme/v1/priv.proto": "edition = \"2023\";\npackage acme.v1;\nmessage Priv { string id = 1; }\n",
	})
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   projDir,
		CacheDir:     t.TempDir(),
		OCITransport: rt,
		Getenv:       emptyEnv,
		UpdateLock:   true,
	}); err == nil {
		t.Fatal("Generate without credentials MUST fail pulling private OCI plugin")
	}

	hitsBeforePull := authedHits.Load()
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   projDir,
		CacheDir:     t.TempDir(),
		OCITransport: rt,
		Getenv:       authedEnv,
		UpdateLock:   true,
	}); err != nil {
		t.Fatalf("Generate with DOCKER_AUTH_CONFIG in Getenv failed: %v", err)
	}
	if authedHits.Load() <= hitsBeforePull {
		t.Fatal("expected authenticated registry requests during Generate")
	}
}

func TestOCIPluginProvenanceUpgradeFromNoneAndExecutableNormalization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)
	sig := provtest.New(t)

	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("upgrade.pb.invalid", reg)
	hostPlat := runtime.GOOS + "/" + runtime.GOARCH

	refSigned := "upgrade.pb.invalid/greatliontech/plugins/go:v1.0.0"
	pubSigned := pushTestPluginImage(t, rt, refSigned, pluginBin, hostPlat)
	bundle := sig.Bundle(t, pubSigned.Digest.String(),
		"https://github.com/greatliontech/pb-plugins/.github/workflows/release.yml@refs/tags/v1.0.0",
		"https://token.actions.githubusercontent.com",
		provtest.BundleOptions{},
	)
	attachBundleReferrer(t, rt, "upgrade.pb.invalid/greatliontech/plugins/go", pubSigned.Digest, 512, bundle.JSON)

	cacheDir := t.TempDir()
	// 1. Resolve initially under `allow-unsigned` with no identity rule (`provenance: none`, zero cached carriers).
	acqUnsigned, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    cacheDir,
		PullPolicy:  ocifs.PullIfNotPresent,
		TrustConfig: &config.TrustConfig{Posture: config.PostureAllowUnsigned},
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	resInitial, err := acqUnsigned.ResolvePlugin(ctx, refSigned, nil, false)
	if err != nil {
		t.Fatalf("initial allow-unsigned ResolvePlugin: %v", err)
	}
	_ = acqUnsigned.Close()
	if resInitial.Pin.Provenance.Type != config.ProvNone {
		t.Fatalf("expected initial ProvenanceRecord Type=none, got %+v", resInitial.Pin.Provenance)
	}

	strictTrust := &config.TrustConfig{
		Posture: config.PostureRequireProvenance,
		Plugins: []config.TrustRule{{
			Prefix:  "upgrade.pb.invalid/greatliontech",
			Posture: config.PostureRequireProvenance,
			Issuer:  "https://token.actions.githubusercontent.com",
			SAN:     "https://github.com/greatliontech/pb-plugins/.github/workflows/*@refs/**",
		}},
	}

	// 2. Without `AllowProvenanceUpgrade`, resolving against an existing `provenance: none` pin MUST fail with `ErrTrustPolicy`.
	acqStrictNoUpgrade, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    cacheDir,
		PullPolicy:  ocifs.PullIfNotPresent,
		TrustConfig: strictTrust,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acqStrictNoUpgrade.ResolvePlugin(ctx, refSigned, &resInitial.Pin, false); !errors.Is(err, fetch.ErrTrustPolicy) {
		t.Fatalf("expected ErrTrustPolicy when AllowProvenanceUpgrade=false on ProvNone pin, got %v", err)
	}
	_ = acqStrictNoUpgrade.Close()

	// 3. With `AllowProvenanceUpgrade: true`, `ResolvePlugin` discovers carriers on the exact pinned digest,
	//    upgrades `none -> image-signature`, and persists carriers for offline `PullNever` verification!
	acqStrictUpgrade, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:               cacheDir,
		PullPolicy:             ocifs.PullIfNotPresent,
		TrustConfig:            strictTrust,
		TrustedRoot:            sig.TrustedRoot(),
		AllowProvenanceUpgrade: true,
		Transport:              rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	resUpgraded, err := acqStrictUpgrade.ResolvePlugin(ctx, refSigned, &resInitial.Pin, false)
	if err != nil {
		t.Fatalf("expected AllowProvenanceUpgrade=true to upgrade ProvNone -> image-signature, got %v", err)
	}
	_ = acqStrictUpgrade.Close()
	if resUpgraded.Pin.Digest != resInitial.Pin.Digest || resUpgraded.Pin.Provenance.Type != config.ProvImageSignature {
		t.Fatalf("unexpected upgraded pin: %+v (want digest %s + image-signature)", resUpgraded.Pin, resInitial.Pin.Digest)
	}

	// Verify offline `PullNever` now succeeds without `AllowProvenanceUpgrade`!
	rt.SetOffline(true)
	acqOffline, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    cacheDir,
		PullPolicy:  ocifs.PullNever,
		TrustConfig: strictTrust,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acqOffline.Close()
	if _, err := acqOffline.ResolvePlugin(ctx, refSigned, &resUpgraded.Pin, false); err != nil {
		t.Fatalf("offline verification after provenance upgrade failed: %v", err)
	}

	// 4. Verify `BuildPlugin` normalizes clean rootfs-relative `--executable` paths identically to `/...`
	//    and rejects dirty/empty/backslash/traversal executable paths with `ErrPublish`.
	treeDir := t.TempDir()
	pbtest.WriteFilesIn(t, treeDir, map[string]string{
		"protoc-gen-demo": "entry",
		"bin/helper":      "helper",
	})
	outRel := filepath.Join(t.TempDir(), "out-rel")
	outAbs := filepath.Join(t.TempDir(), "out-abs")
	builtRel, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:      outRel,
		Entrypoint:  []string{"/protoc-gen-demo"},
		Executables: []string{"protoc-gen-demo", "bin/helper"},
		Platforms:   map[string]string{"linux/amd64": treeDir},
	})
	if err != nil {
		t.Fatalf("BuildPlugin with relative Executables failed: %v", err)
	}
	builtAbs, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:      outAbs,
		Entrypoint:  []string{"/protoc-gen-demo"},
		Executables: []string{"/protoc-gen-demo", "/bin/helper"},
		Platforms:   map[string]string{"linux/amd64": treeDir},
	})
	if err != nil {
		t.Fatalf("BuildPlugin with absolute Executables failed: %v", err)
	}
	if builtRel.Digest != builtAbs.Digest {
		t.Fatalf("relative vs absolute --executable digests differ: %s != %s", builtRel.Digest, builtAbs.Digest)
	}

	for _, badExec := range []string{"", "/", "./bin/helper", "../helper", "/bin/../helper", "bin/", "bin//helper", `bin\helper`} {
		if _, err := BuildPlugin(ctx, BuildPluginOptions{
			OutDir:      filepath.Join(t.TempDir(), "bad"),
			Entrypoint:  []string{"/protoc-gen-demo"},
			Executables: []string{badExec},
			Platforms:   map[string]string{"linux/amd64": treeDir},
		}); !errors.Is(err, ErrPublish) {
			t.Fatalf("BuildPlugin(%q) = %v, want ErrPublish", badExec, err)
		}
	}
}

func TestPBPluginsDefaultOIDCOpportunisticVerifyAndCrossTagRatchet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)
	sig := provtest.New(t)
	hostPlat := runtime.GOOS + "/" + runtime.GOARCH

	const (
		pbIssuer = "https://token.actions.githubusercontent.com"
		pbSAN    = "https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main"
		wrongSAN = "https://github.com/greatliontech/pb-plugins/.github/workflows/evil.yaml@refs/heads/main"
	)

	reg := newReferrersTestRegistry()
	rt := newHostBoundTransport("ghcr.io", reg)

	binData, err := os.ReadFile(pluginBin)
	if err != nil {
		t.Fatal(err)
	}
	pushDistinct := func(ref, marker string) *ocifs.Published {
		t.Helper()
		dir := t.TempDir()
		entryName := "/bin/protoc-gen-pbtest"
		if runtime.GOOS == "windows" {
			entryName += ".exe"
		}
		full := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(entryName, "/")))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, binData, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
		pub, pErr := PushPlugin(ctx, PushPluginOptions{
			Reference:  ref,
			Entrypoint: []string{entryName},
			Platforms:  map[string]string{hostPlat: dir},
			Transport:  rt,
			Getenv:     func(string) string { return "" },
		})
		if pErr != nil {
			t.Fatalf("PushPlugin(%s): %v", ref, pErr)
		}
		return pub
	}

	// Publish distinct-digest images:
	// - signed official pb-plugins v1.36.12 and v1.36.14 (valid canonical OIDC)
	// - unsigned official pb-plugins v1.36.13
	// - wrong-SAN official pb-plugins v1.36.15
	// - tampered-bundle official pb-plugins v1.36.16
	// - signed third-party ghcr.io/acme/other:v1.0.0
	refSigned1 := "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12"
	pubSigned1 := pushDistinct(refSigned1, "v1.36.12")
	bundle1 := sig.Bundle(t, pubSigned1.Digest.String(), pbSAN, pbIssuer, provtest.BundleOptions{})
	attachBundleReferrer(t, rt, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", pubSigned1.Digest, 512, bundle1.JSON)

	refUnsigned := "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.13"
	pubUnsigned := pushDistinct(refUnsigned, "v1.36.13")

	refSigned2 := "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.14"
	pubSigned2 := pushDistinct(refSigned2, "v1.36.14")
	bundle2 := sig.Bundle(t, pubSigned2.Digest.String(), pbSAN, pbIssuer, provtest.BundleOptions{})
	attachBundleReferrer(t, rt, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", pubSigned2.Digest, 512, bundle2.JSON)

	refWrongSAN := "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.15"
	pubWrongSAN := pushDistinct(refWrongSAN, "v1.36.15")
	bundleWrong := sig.Bundle(t, pubWrongSAN.Digest.String(), wrongSAN, pbIssuer, provtest.BundleOptions{})
	attachBundleReferrer(t, rt, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", pubWrongSAN.Digest, 512, bundleWrong.JSON)

	refTampered := "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.16"
	pubTampered := pushDistinct(refTampered, "v1.36.16")
	// Attach bundle signed for `pubSigned1`'s digest to `pubTampered` (digest mismatch / tampered subject).
	attachBundleReferrer(t, rt, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", pubTampered.Digest, 512, bundle1.JSON)

	refThirdParty := "ghcr.io/acme/other:v1.0.0"
	pubThirdParty := pushDistinct(refThirdParty, "third-party")
	bundleThird := sig.Bundle(t, pubThirdParty.Digest.String(), pbSAN, pbIssuer, provtest.BundleOptions{})
	attachBundleReferrer(t, rt, "ghcr.io/acme/other", pubThirdParty.Digest, 512, bundleThird.JSON)

	seenDigests := map[string]bool{
		pubSigned1.Digest.String():    true,
		pubUnsigned.Digest.String():   true,
		pubSigned2.Digest.String():    true,
		pubWrongSAN.Digest.String():   true,
		pubTampered.Digest.String():   true,
		pubThirdParty.Digest.String(): true,
	}
	if len(seenDigests) != 6 {
		t.Fatalf("expected 6 distinct test image digests, got %d", len(seenDigests))
	}

	cacheDir := t.TempDir()
	// 1. Default allow-unsigned (nil TrustConfig) opportunistically verifies and locks `pb-plugins`!
	acqDefault, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    cacheDir,
		PullPolicy:  ocifs.PullIfNotPresent,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := acqDefault.ResolvePlugin(ctx, refSigned1, nil, false)
	if err != nil {
		t.Fatalf("ResolvePlugin(default allow-unsigned, pb-plugins signed): %v", err)
	}
	if res1.Pin.Provenance.Type != config.ProvImageSignature || res1.Pin.Provenance.Identity == nil || res1.Pin.Provenance.Identity.SAN != pbSAN {
		t.Fatalf("expected opportunistic image-signature with canonical pb-plugins SAN, got %+v", res1.Pin.Provenance)
	}

	// 2. Third-party signed image under default allow-unsigned stays `none` and does NOT cache carriers.
	resThird, err := acqDefault.ResolvePlugin(ctx, refThirdParty, nil, false)
	if err != nil {
		t.Fatalf("ResolvePlugin(default allow-unsigned, third-party): %v", err)
	}
	if resThird.Pin.Provenance.Type != config.ProvNone {
		t.Fatalf("third-party plugin under default allow-unsigned should record none, got %+v", resThird.Pin.Provenance)
	}
	if _, hasEv, _ := acqDefault.Evidence().Load(resThird.Pin.Digest); hasEv {
		t.Fatal("third-party plugin under verifier-less allow-unsigned must not persist unverified carriers")
	}

	// 3. Wrong-SAN & tampered-subject `pb-plugins` under fresh allow-unsigned degrade to `none` WITHOUT polluting EvidenceStore.
	for _, badRef := range []string{refWrongSAN, refTampered} {
		resBad, bErr := acqDefault.ResolvePlugin(ctx, badRef, nil, false)
		if bErr != nil {
			t.Fatalf("ResolvePlugin(fresh allow-unsigned, %s): %v", badRef, bErr)
		}
		if resBad.Pin.Provenance.Type != config.ProvNone {
			t.Fatalf("%s must not lock image-signature, got %+v", badRef, resBad.Pin.Provenance)
		}
		if _, hasEv, _ := acqDefault.Evidence().Load(resBad.Pin.Digest); hasEv {
			t.Fatalf("%s invalid carrier must not be saved into EvidenceStore", badRef)
		}
	}

	// 4. Unsigned `pb-plugins` under fresh allow-unsigned succeeds with `none`.
	resUns, err := acqDefault.ResolvePlugin(ctx, refUnsigned, nil, false)
	if err != nil {
		t.Fatalf("ResolvePlugin(fresh allow-unsigned, unsigned pb-plugins): %v", err)
	}
	if resUns.Pin.Provenance.Type != config.ProvNone {
		t.Fatalf("unsigned pb-plugins should record none, got %+v", resUns.Pin.Provenance)
	}
	_ = acqDefault.Close()

	// 5. Offline PullNever re-verifies cached `pb-plugins` signature with zero network I/O!
	rt.SetOffline(true)
	acqOffline, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    cacheDir,
		PullPolicy:  ocifs.PullNever,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acqOffline.ResolvePlugin(ctx, refSigned1, &res1.Pin, false); err != nil {
		t.Fatalf("offline PullNever verification of opportunistically locked pb-plugins failed: %v", err)
	}
	_ = acqOffline.Close()
	rt.SetOffline(false)

	// 6. `trust.posture: require-provenance` with ZERO `trust.plugins` rules:
	//    - valid `pb-plugins` passes
	//    - unsigned & wrong-SAN `pb-plugins` fail ErrProvenanceRejected
	//    - third-party plugin fails ErrTrustPolicy
	reqTrust := &config.TrustConfig{Posture: config.PostureRequireProvenance}
	acqReq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    t.TempDir(),
		PullPolicy:  ocifs.PullIfNotPresent,
		TrustConfig: reqTrust,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := acqReq.ResolvePlugin(ctx, refSigned1, nil, false); err != nil || r.Pin.Provenance.Type != config.ProvImageSignature {
		t.Fatalf("require-provenance without trust.plugins should verify pb-plugins: res=%+v err=%v", r, err)
	}
	if _, err := acqReq.ResolvePlugin(ctx, refUnsigned, nil, false); !errors.Is(err, fetch.ErrProvenanceRejected) {
		t.Fatalf("unsigned pb-plugins under require-provenance = %v, want ErrProvenanceRejected", err)
	}
	if _, err := acqReq.ResolvePlugin(ctx, refWrongSAN, nil, false); !errors.Is(err, fetch.ErrProvenanceRejected) {
		t.Fatalf("wrong-SAN pb-plugins under require-provenance = %v, want ErrProvenanceRejected", err)
	}
	if _, err := acqReq.ResolvePlugin(ctx, refTampered, nil, false); !errors.Is(err, fetch.ErrProvenanceRejected) {
		t.Fatalf("tampered pb-plugins under require-provenance = %v, want ErrProvenanceRejected", err)
	}
	if _, err := acqReq.ResolvePlugin(ctx, refThirdParty, nil, false); !errors.Is(err, fetch.ErrTrustPolicy) {
		t.Fatalf("third-party plugin under require-provenance without rule = %v, want ErrTrustPolicy", err)
	}
	_ = acqReq.Close()

	// 7. Existing `none` pin for `pb-plugins` upgrades to `image-signature` under allow-unsigned
	//    ONLY when `AllowProvenanceUpgrade: true` (stays `none` when false — including on warm shared
	//    `EvidenceStore` caches, `PullNever`, and `PullAlways`!).
	nonePin := config.PluginPin{
		Ref:        refSigned1,
		Scheme:     "oci",
		Digest:     pubSigned1.Digest.String(),
		Provenance: config.ProvenanceRecord{Type: config.ProvNone},
	}
	upgradeCache := t.TempDir()
	for _, tc := range []struct {
		name  string
		cache string
		pull  ocifs.PullPolicy
	}{
		{"cold_if_not_present", upgradeCache, ocifs.PullIfNotPresent},
		{"warm_shared_evidence_if_not_present", cacheDir, ocifs.PullIfNotPresent},
		{"warm_shared_evidence_pull_never", cacheDir, ocifs.PullNever},
		{"cold_pull_always", upgradeCache, ocifs.PullAlways},
		{"warm_shared_evidence_pull_always", cacheDir, ocifs.PullAlways},
	} {
		acqNoUpg, aErr := fetch.NewAcquirer(fetch.AcquirerOptions{
			CacheDir:    tc.cache,
			PullPolicy:  tc.pull,
			TrustedRoot: sig.TrustedRoot(),
			Transport:   rt,
		})
		if aErr != nil {
			t.Fatal(aErr)
		}
		rStayNone, rErr := acqNoUpg.ResolvePlugin(ctx, refSigned1, &nonePin, false)
		_ = acqNoUpg.Close()
		if rErr != nil || rStayNone.Pin.Provenance.Type != config.ProvNone {
			t.Fatalf("case %s: AllowProvenanceUpgrade=false on existing none pin must stay none: res=%+v err=%v", tc.name, rStayNone, rErr)
		}
	}
	// Verifier-less third-party plugin under PullAlways + allow-unsigned stays `none` without caching carriers.
	thirdAlwaysCache := t.TempDir()
	acqThirdAlways, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:    thirdAlwaysCache,
		PullPolicy:  ocifs.PullAlways,
		TrustedRoot: sig.TrustedRoot(),
		Transport:   rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rTA, rErr := acqThirdAlways.ResolvePlugin(ctx, refThirdParty, nil, false); rErr != nil || rTA.Pin.Provenance.Type != config.ProvNone {
		t.Fatalf("third-party under PullAlways + default allow-unsigned: res=%+v err=%v", rTA, rErr)
	}
	if _, hasEv, _ := acqThirdAlways.Evidence().Load(pubThirdParty.Digest.String()); hasEv {
		t.Fatal("third-party under PullAlways + default allow-unsigned must not save carriers")
	}
	_ = acqThirdAlways.Close()

	acqUpg, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:               upgradeCache,
		PullPolicy:             ocifs.PullIfNotPresent,
		TrustedRoot:            sig.TrustedRoot(),
		AllowProvenanceUpgrade: true,
		Transport:              rt,
	})
	if err != nil {
		t.Fatal(err)
	}
	rUpgraded, err := acqUpg.ResolvePlugin(ctx, refSigned1, &nonePin, false)
	if err != nil || rUpgraded.Pin.Provenance.Type != config.ProvImageSignature || rUpgraded.Pin.Digest != nonePin.Digest {
		t.Fatalf("AllowProvenanceUpgrade=true under allow-unsigned should upgrade pb-plugins none -> image-signature: res=%+v err=%v", rUpgraded, err)
	}
	_ = acqUpg.Close()

	// 8. End-to-end `gen.Generate` cross-tag ratchet on `pb.lock` (under default allow-unsigned):
	//    - initial Generate locks signed `:v1.36.12`
	//    - bumping to unsigned `:v1.36.13` fails closed with `ErrNoDowngrade` (leaving `pb.lock` untouched!)
	//    - bumping to signed `:v1.36.14` succeeds
	//    - explicit `trust.plugins` `posture: allow-unsigned` prefix rule permits bumping to unsigned `:v1.36.13`
	//    - third-party signed plugin bumping to unsigned `:v1.1.0` with explicit `posture: allow-unsigned` succeeds
	//    - multi-job coexistence (signed `:v1.36.12` + already-pinned unsigned `:v1.36.13`) passes `Generate(Locked: true)`
	projDir := t.TempDir()
	genCache := t.TempDir()
	writeManifest := func(ref, trustBlock string) {
		t.Helper()
		yml := fmt.Sprintf("module: github.com/acme/demo\ngenerate:\n  plugins:\n    - ref: %s\n      out: gen\n%s", ref, trustBlock)
		if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"demo/v1/a.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage A {}\n",
	})
	writeManifest(refSigned1, "")

	runGen := func(optsMod ...func(*GenerateOptions)) error {
		gOpts := GenerateOptions{
			WorkingDir:   projDir,
			CacheDir:     genCache,
			TrustedRoot:  sig.TrustedRoot(),
			OCITransport: rt,
			UpdateLock:   true,
		}
		for _, fn := range optsMod {
			fn(&gOpts)
		}
		_, gErr := Generate(ctx, gOpts)
		return gErr
	}
	if err := runGen(); err != nil {
		t.Fatalf("initial Generate(signed v1.36.12): %v", err)
	}
	lockBefore, err := os.ReadFile(filepath.Join(projDir, "pb.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lockBefore), "type: image-signature") {
		t.Fatalf("expected initial pb.lock to lock image-signature, got:\n%s", lockBefore)
	}

	// Bump to unsigned `:v1.36.13` without explicit opt-out -> MUST fail ErrNoDowngrade and leave pb.lock untouched!
	writeManifest(refUnsigned, "")
	if err := runGen(); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("Generate(unsigned v1.36.13 after verified v1.36.12) = %v, want ErrNoDowngrade", err)
	}
	lockAfterFail, _ := os.ReadFile(filepath.Join(projDir, "pb.lock"))
	if !bytes.Equal(lockBefore, lockAfterFail) {
		t.Fatalf("pb.lock mutated on failed ratchet:\nbefore:\n%s\nafter:\n%s", lockBefore, lockAfterFail)
	}

	// Bump to signed `:v1.36.14` -> MUST succeed!
	writeManifest(refSigned2, "")
	if err := runGen(); err != nil {
		t.Fatalf("Generate(signed v1.36.14): %v", err)
	}

	// Explicit `trust.plugins` `posture: allow-unsigned` prefix rule -> permits unsigned `:v1.36.13`!
	writeManifest(refUnsigned, "trust:\n  plugins:\n    - prefix: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go\n      posture: allow-unsigned\n")
	if err := runGen(); err != nil {
		t.Fatalf("Generate(unsigned v1.36.13 with explicit allow-unsigned prefix rule): %v", err)
	}

	// Third-party signed plugin (`ghcr.io/acme/other:v1.0.0`) bumping to unsigned `:v1.1.0`
	// with explicit `posture: allow-unsigned` rule MUST succeed in `Generate` (not fail on superseded `:v1.0.0`)!
	refThirdUnsigned := "ghcr.io/acme/other:v1.1.0"
	_ = pushDistinct(refThirdUnsigned, "third-party-unsigned")
	thirdProj := t.TempDir()
	pbtest.WriteFilesIn(t, thirdProj, map[string]string{
		"demo/v1/a.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage A {}\n",
	})
	writeThird := func(ref, trustBlock string) {
		t.Helper()
		yml := fmt.Sprintf("module: github.com/acme/third\ngenerate:\n  plugins:\n    - ref: %s\n      out: gen\n%s", ref, trustBlock)
		if err := os.WriteFile(filepath.Join(thirdProj, "pb.yaml"), []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeThird(refThirdParty, fmt.Sprintf("trust:\n  plugins:\n    - prefix: ghcr.io/acme/other\n      posture: require-provenance\n      issuer: %s\n      san: %s\n", pbIssuer, pbSAN))
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   thirdProj,
		CacheDir:     genCache,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
		UpdateLock:   true,
	}); err != nil {
		t.Fatalf("initial Generate(signed third-party): %v", err)
	}
	writeThird(refThirdUnsigned, "trust:\n  plugins:\n    - prefix: ghcr.io/acme/other\n      posture: allow-unsigned\n")
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   thirdProj,
		CacheDir:     genCache,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
		UpdateLock:   true,
	}); err != nil {
		t.Fatalf("Generate(unsigned third-party v1.1.0 with explicit allow-unsigned rule after signed v1.0.0): %v", err)
	}
	// Superseded signed `:v1.0.0` MUST have been pruned from `pb.lock` so subsequent `--locked` passes!
	thirdLockBytes, err := os.ReadFile(filepath.Join(thirdProj, "pb.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(thirdLockBytes), refThirdParty) {
		t.Fatalf("expected superseded third-party pin %s to be pruned from pb.lock:\n%s", refThirdParty, thirdLockBytes)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   thirdProj,
		CacheDir:     genCache,
		Locked:       true,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
	}); err != nil {
		t.Fatalf("Generate(Locked: true) after explicit allow-unsigned third-party transition: %v", err)
	}

	// Upgrade unsigned -> signed -> silent rollback to unsigned MUST fail closed with `ErrNoDowngrade`
	// because upgrading pruned the stale unsigned `:v1.36.13` pin from `pb.lock`!
	rollbackProj := t.TempDir()
	pbtest.WriteFilesIn(t, rollbackProj, map[string]string{
		"demo/v1/a.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage A {}\n",
	})
	writeRB := func(ref string) {
		t.Helper()
		yml := fmt.Sprintf("module: github.com/acme/rb\ngenerate:\n  plugins:\n    - ref: %s\n      out: gen\n", ref)
		if err := os.WriteFile(filepath.Join(rollbackProj, "pb.yaml"), []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRB(refUnsigned)
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   rollbackProj,
		CacheDir:     genCache,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
		UpdateLock:   true,
	}); err != nil {
		t.Fatalf("rollbackProj initial unsigned Generate: %v", err)
	}
	writeRB(refSigned2)
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   rollbackProj,
		CacheDir:     genCache,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
		UpdateLock:   true,
	}); err != nil {
		t.Fatalf("rollbackProj upgrade to signed Generate: %v", err)
	}
	writeRB(refUnsigned)
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   rollbackProj,
		CacheDir:     genCache,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
		UpdateLock:   true,
	}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("rollbackProj silent rollback signed -> previously-used unsigned = %v, want ErrNoDowngrade", err)
	}

	// Multi-job coexistence: `pb.lock` holds both verified `:v1.36.12` and previously-authorized unsigned `:v1.36.13` ->
	// `Generate(AllJobs: true, Locked: true)` MUST succeed (not deadlock on its own lockfile)!
	coexistProj := t.TempDir()
	pbtest.WriteFilesIn(t, coexistProj, map[string]string{
		"demo/v1/a.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage A {}\n",
		"pb.yaml": fmt.Sprintf(
			"module: github.com/acme/coexist\ngenerate:\n  plugins:\n    - ref: %s\n      out: gen1\n  jobs:\n    alt:\n      plugins:\n        - ref: %s\n          out: gen2\n",
			refSigned1, refUnsigned,
		),
	})
	coexistLock, err := config.FormatLock(&config.LockFile{
		Version: 1,
		Plugins: []config.PluginPin{
			res1.Pin,
			{Ref: refUnsigned, Scheme: "oci", Digest: pubUnsigned.Digest.String(), Provenance: config.ProvenanceRecord{Type: config.ProvNone}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coexistProj, "pb.lock"), coexistLock, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   coexistProj,
		CacheDir:     genCache,
		AllJobs:      true,
		Locked:       true,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
	}); err != nil {
		t.Fatalf("Generate(AllJobs, Locked) on authorized multi-job signed+unsigned coexistence lockfile: %v", err)
	}

	// 9. Multi-job partial run MUST NOT prune verified ratchet anchor for an unresolved job, and
	//    `--plugin-override` MUST NOT mutate `pb.lock` or erase the verified ratchet anchor!
	partialProj := t.TempDir()
	pbtest.WriteFilesIn(t, partialProj, map[string]string{
		"demo/v1/a.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage A {}\n",
		"pb.yaml": fmt.Sprintf(
			"module: github.com/acme/partial\ngenerate:\n  plugins:\n    - ref: %s\n      out: gen_other\n  jobs:\n    alt:\n      plugins:\n        - ref: %s\n          out: gen_go\n",
			refThirdUnsigned, refSigned1,
		),
	})
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   partialProj,
		CacheDir:     genCache,
		AllJobs:      true,
		UpdateLock:   true,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
	}); err != nil {
		t.Fatalf("partialProj initial AllJobs Generate: %v", err)
	}
	partialLockInitial, _ := os.ReadFile(filepath.Join(partialProj, "pb.lock"))
	// Edit jobs.alt to unsigned `:v1.36.13`, then run ONLY the default job -> MUST preserve verified `:v1.36.12`!
	partialEdited := fmt.Sprintf(
		"module: github.com/acme/partial\ngenerate:\n  plugins:\n    - ref: %s\n      out: gen_other\n  jobs:\n    alt:\n      plugins:\n        - ref: %s\n          out: gen_go\n",
		refThirdUnsigned, refUnsigned,
	)
	if err := os.WriteFile(filepath.Join(partialProj, "pb.yaml"), []byte(partialEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   partialProj,
		CacheDir:     genCache,
		UpdateLock:   true,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
	}); err != nil {
		t.Fatalf("partialProj default-job-only Generate: %v", err)
	}
	partialLockAfterDefault, _ := os.ReadFile(filepath.Join(partialProj, "pb.lock"))
	if !strings.Contains(string(partialLockAfterDefault), refSigned1) {
		t.Fatalf("default-job Generate pruned verified anchor %s for unresolved jobs.alt:\n%s", refSigned1, partialLockAfterDefault)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   partialProj,
		CacheDir:     genCache,
		Jobs:         []string{"alt"},
		UpdateLock:   true,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
	}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("partialProj Generate(--job alt) after default-job run = %v, want ErrNoDowngrade", err)
	}

	// `--plugin-override` on unsigned `:v1.36.13` (both alone AND mixed with a non-overridden sibling via `AllJobs: true`)
	// MUST NOT create or mutate `pb.lock`, and MUST NOT delete verified `:v1.36.12`!
	if err := os.WriteFile(filepath.Join(partialProj, "pb.lock"), partialLockInitial, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:      partialProj,
		CacheDir:        genCache,
		Jobs:            []string{"alt"},
		PluginOverrides: map[string]string{refUnsigned: pluginBin},
		UpdateLock:      true,
		TrustedRoot:     sig.TrustedRoot(),
		OCITransport:    rt,
	}); err != nil {
		t.Fatalf("partialProj Generate(--job alt, --plugin-override): %v", err)
	}
	partialLockAfterOv, _ := os.ReadFile(filepath.Join(partialProj, "pb.lock"))
	if !bytes.Equal(partialLockInitial, partialLockAfterOv) {
		t.Fatalf("--plugin-override mutated pb.lock:\nbefore:\n%s\nafter:\n%s", partialLockInitial, partialLockAfterOv)
	}
	// Mixed non-overridden (`default`: refThirdUnsigned) + overridden (`alt`: refUnsigned) on a checkout with NO `pb.lock`
	// MUST NOT create `pb.lock`, and with an existing `pb.lock` MUST leave it untouched!
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:      partialProj,
		CacheDir:        genCache,
		AllJobs:         true,
		PluginOverrides: map[string]string{refUnsigned: pluginBin},
		UpdateLock:      true,
		TrustedRoot:     sig.TrustedRoot(),
		OCITransport:    rt,
	}); err != nil {
		t.Fatalf("partialProj Generate(AllJobs, mixed --plugin-override): %v", err)
	}
	partialLockAfterMixedOv, _ := os.ReadFile(filepath.Join(partialProj, "pb.lock"))
	if !bytes.Equal(partialLockInitial, partialLockAfterMixedOv) {
		t.Fatalf("mixed --plugin-override mutated pb.lock:\nbefore:\n%s\nafter:\n%s", partialLockInitial, partialLockAfterMixedOv)
	}
	mixedNoLockProj := t.TempDir()
	pbtest.WriteFilesIn(t, mixedNoLockProj, map[string]string{
		"demo/v1/a.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage A {}\n",
		"pb.yaml":         partialEdited,
	})
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:      mixedNoLockProj,
		CacheDir:        genCache,
		AllJobs:         true,
		PluginOverrides: map[string]string{refUnsigned: pluginBin},
		UpdateLock:      true,
		TrustedRoot:     sig.TrustedRoot(),
		OCITransport:    rt,
	}); err != nil {
		t.Fatalf("mixedNoLockProj Generate(AllJobs, mixed --plugin-override): %v", err)
	}
	if _, stErr := os.Stat(filepath.Join(mixedNoLockProj, "pb.lock")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("mixed --plugin-override must not create pb.lock, stat err=%v", stErr)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:   partialProj,
		CacheDir:     genCache,
		Jobs:         []string{"alt"},
		UpdateLock:   true,
		TrustedRoot:  sig.TrustedRoot(),
		OCITransport: rt,
	}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("partialProj Generate(--job alt) after --plugin-override = %v, want ErrNoDowngrade", err)
	}

	// `--config` override (both with `Module != ""` and `Module == ""`) sharing `ConfigDir == partialProj`
	// MUST NOT mutate `pb.lock` (preserving both `modules:` and verified `plugins:` anchors byte-for-byte)!
	parsedPartialLock, err := config.ParseLock(partialLockInitial)
	if err != nil {
		t.Fatal(err)
	}
	parsedPartialLock.Modules = []config.ModulePin{{
		Path:       "github.com/acme/anchored",
		Version:    "v1.0.0",
		Digest:     "h1:" + strings.Repeat("A", 43) + "=",
		Provenance: config.ProvenanceRecord{Type: config.ProvNone},
	}}
	partialLockWithMod, err := config.FormatLock(parsedPartialLock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partialProj, "pb.lock"), partialLockWithMod, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cfg  *config.Manifest
	}{
		{
			name: "module_set",
			cfg: &config.Manifest{
				Module: "github.com/acme/partial",
				Generate: &config.GenerateConfig{
					GenerateJob: config.GenerateJob{
						Plugins: []config.PluginSpec{{Ref: refThirdUnsigned, Out: "gen_alt"}},
					},
				},
			},
		},
		{
			name: "module_empty",
			cfg: &config.Manifest{
				Generate: &config.GenerateConfig{
					GenerateJob: config.GenerateJob{
						Inputs:  []config.InputSpec{{Path: "."}},
						Plugins: []config.PluginSpec{{Ref: refThirdUnsigned, Out: "gen_alt2"}},
					},
				},
			},
		},
	} {
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:     partialProj,
			ConfigOverride: tc.cfg,
			ConfigDir:      partialProj,
			CacheDir:       genCache,
			UpdateLock:     true,
			TrustedRoot:    sig.TrustedRoot(),
			OCITransport:   rt,
		}); err != nil {
			t.Fatalf("partialProj Generate(ConfigOverride %s): %v", tc.name, err)
		}
		gotLock, _ := os.ReadFile(filepath.Join(partialProj, "pb.lock"))
		if !bytes.Equal(partialLockWithMod, gotLock) {
			t.Fatalf("ConfigOverride %s mutated pb.lock:\nbefore:\n%s\nafter:\n%s", tc.name, partialLockWithMod, gotLock)
		}
	}
}

func TestExcerptStderrHeadTailUTF8AndHostExecutableHermetic(t *testing.T) {
	t.Parallel()

	// 1. `excerptStderr` boundary table (empty, exact 4096, 4097, panic header + footer, multi-byte UTF-8 boundaries).
	if got := excerptStderr(nil); got != "<empty stderr>" {
		t.Fatalf("excerptStderr(nil) = %q", got)
	}
	if got := excerptStderr([]byte("  \n\t  ")); got != "<empty stderr>" {
		t.Fatalf("excerptStderr(whitespace) = %q", got)
	}
	exact4096 := strings.Repeat("a", 4096)
	if got := excerptStderr([]byte(exact4096)); got != exact4096 {
		t.Fatalf("excerptStderr(4096) truncated: len=%d", len(got))
	}
	over1 := "H" + strings.Repeat("m", 4095) + "T"
	if got := excerptStderr([]byte(over1)); !strings.HasPrefix(got, "H") || !strings.HasSuffix(got, "T") || !strings.Contains(got, "... (1 byte omitted) ...") {
		t.Fatalf("excerptStderr(4097) = %q", got)
	}
	panicLog := "panic: boom header\n" + strings.Repeat("frame line 0123456789\n", 400) + "fatal tail marker"
	ex := excerptStderr([]byte(panicLog))
	if !strings.HasPrefix(ex, "panic: boom header\n") || !strings.HasSuffix(ex, "fatal tail marker") || !strings.Contains(ex, "bytes omitted") {
		t.Fatalf("excerptStderr(panicLog) lost header or tail: %q", ex)
	}
	// Multi-byte UTF-8 runes straddling both 2048 and len-2048 boundaries.
	utf8Payload := strings.Repeat("a", 2046) + "🚀" + strings.Repeat("中", 1000) + "🎯" + strings.Repeat("z", 2046)
	exUTF8 := excerptStderr([]byte(utf8Payload))
	if !utf8.ValidString(exUTF8) {
		t.Fatalf("excerptStderr split UTF-8 rune: %q", exUTF8)
	}
	if !strings.HasPrefix(exUTF8, strings.Repeat("a", 2046)) || !strings.HasSuffix(exUTF8, strings.Repeat("z", 2046)) {
		t.Fatalf("excerptStderr UTF-8 head/tail corrupted")
	}
	// Non-UTF-8 continuation runs (`0x80`) must NOT collapse head/tail to empty!
	nonUTF8 := bytes.Repeat([]byte{0x80}, 5000)
	exNonUTF8 := excerptStderr(nonUTF8)
	if !strings.Contains(exNonUTF8, "... (904 bytes omitted) ...") || len(exNonUTF8) < 4096 {
		t.Fatalf("excerptStderr collapsed non-UTF-8 payload: len=%d", len(exNonUTF8))
	}
	mixedBad := append(append([]byte("ERR_HEAD:"), bytes.Repeat([]byte{0x80}, 4500)...), []byte(":ERR_TAIL")...)
	exMixed := excerptStderr(mixedBad)
	if !strings.HasPrefix(exMixed, "ERR_HEAD:") || !strings.HasSuffix(exMixed, ":ERR_TAIL") {
		t.Fatalf("excerptStderr lost ASCII head/tail around non-UTF-8 middle")
	}

	// Property test: arbitrary valid UTF-8 inputs ALWAYS produce valid UTF-8 and obey size/prefix/suffix invariants.
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 2600).Draw(rt, "n")
		var b strings.Builder
		alphabet := []string{"a", "é", "中", "🚀", "\n", " "}
		for range n {
			b.WriteString(alphabet[rapid.IntRange(0, len(alphabet)-1).Draw(rt, "ch")])
		}
		raw := []byte(b.String())
		trimmed := strings.TrimSpace(b.String())
		got := excerptStderr(raw)
		if !utf8.ValidString(got) {
			rt.Fatalf("excerptStderr produced invalid UTF-8 for len=%d", len(raw))
		}
		if trimmed == "" {
			if got != "<empty stderr>" {
				rt.Fatalf("empty trimmed input got %q", got)
			}
			return
		}
		if len(trimmed) <= 4096 {
			if got != trimmed {
				rt.Fatalf("short input (len=%d) altered", len(trimmed))
			}
			return
		}
		if !strings.Contains(got, " omitted) ...") {
			rt.Fatalf("long input (len=%d) missing omission marker", len(trimmed))
		}
		parts := strings.SplitN(got, "\n... (", 2)
		if len(parts) != 2 || !strings.HasPrefix(trimmed, parts[0]) {
			rt.Fatalf("head mismatch for len=%d", len(trimmed))
		}
		tailParts := strings.SplitN(parts[1], ") ...\n", 2)
		if len(tailParts) != 2 || !strings.HasSuffix(trimmed, tailParts[1]) {
			rt.Fatalf("tail mismatch for len=%d", len(trimmed))
		}
	})

	// 2. `resolveHostExecutable` and `loadPluginOverride` never leak ambient `os.Getenv("PATH")`
	//    and reject missing, directory, and non-executable slash-containing paths.
	emptyPathDir := t.TempDir()
	// Pick a bare executable name guaranteed to exist on the host's ambient PATH.
	ambientCmd := "sh"
	if runtime.GOOS == "windows" {
		ambientCmd = "cmd"
	}
	if _, err := exec.LookPath(ambientCmd); err == nil {
		if got, err := resolveHostExecutable(ambientCmd, emptyPathDir, ""); !errors.Is(err, exec.ErrNotFound) {
			t.Fatalf("resolveHostExecutable(%q, empty pathEnv) leaked ambient PATH: got=%q err=%v", ambientCmd, got, err)
		}
		if got, err := resolveHostExecutable(ambientCmd, emptyPathDir, emptyPathDir); !errors.Is(err, exec.ErrNotFound) {
			t.Fatalf("resolveHostExecutable(%q, isolated pathEnv) leaked ambient PATH: got=%q err=%v", ambientCmd, got, err)
		}
		if _, err := loadPluginOverride(context.Background(), "ghcr.io/acme/p:v1", ambientCmd, emptyPathDir, emptyPathDir); !errors.Is(err, ErrConfig) {
			t.Fatalf("loadPluginOverride(%q, isolated pathEnv) leaked ambient PATH: %v", ambientCmd, err)
		}
	}

	// Custom isolated PATH resolves bare executable cleanly in both `resolveHostExecutable` and `loadPluginOverride`.
	customBinDir := t.TempDir()
	customName := "protoc-gen-hermetic"
	if runtime.GOOS == "windows" {
		customName += ".cmd"
	}
	customExe := filepath.Join(customBinDir, customName)
	if err := os.WriteFile(customExe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gotPath, err := resolveHostExecutable(strings.TrimSuffix(customName, ".cmd"), emptyPathDir, customBinDir)
	if err != nil || filepath.Base(gotPath) != customName {
		t.Fatalf("resolveHostExecutable(custom pathEnv) = (%q, %v)", gotPath, err)
	}
	lo, err := loadPluginOverride(context.Background(), " ghcr.io/acme/p:v1 ", " "+strings.TrimSuffix(customName, ".cmd")+" ", emptyPathDir, customBinDir)
	if err != nil || lo.Kind != overrideExecutable || filepath.Base(lo.Executable) != customName {
		t.Fatalf("loadPluginOverride(custom pathEnv + whitespace) = (%+v, %v)", lo, err)
	}
	lo.Cleanup()

	// Slash-containing paths: missing file, directory, and non-executable file (on Unix) fail closed!
	baseDir := t.TempDir()
	subDir := filepath.Join(baseDir, "adir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonExec := filepath.Join(baseDir, "notexec")
	if err := os.WriteFile(nonExec, []byte("plain text"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveHostExecutable("./does-not-exist", baseDir, ""); err == nil {
		t.Fatal("resolveHostExecutable accepted missing relative path")
	}
	if _, err := resolveHostExecutable("./adir", baseDir, ""); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("resolveHostExecutable(./adir) = %v, want directory error", err)
	}
	if runtime.GOOS != "windows" {
		if _, err := resolveHostExecutable("./notexec", baseDir, ""); err == nil || !strings.Contains(err.Error(), "not executable") {
			t.Fatalf("resolveHostExecutable(./notexec) = %v, want not executable error", err)
		}
		if _, err := loadPluginOverride(context.Background(), "ghcr.io/acme/p:v1", "./notexec", baseDir, ""); !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "not executable") {
			t.Fatalf("loadPluginOverride(./notexec) = %v, want not executable ErrConfig", err)
		}
	}

	// Relative PATH entry returns an absolute canonical path (never a relative path that breaks under temp WorkDir).
	if cwd, err := os.Getwd(); err == nil {
		if relPath, rErr := filepath.Rel(cwd, customBinDir); rErr == nil {
			relGot, err := resolveHostExecutable(strings.TrimSuffix(customName, ".cmd"), emptyPathDir, relPath)
			if err != nil || !filepath.IsAbs(relGot) {
				t.Fatalf("resolveHostExecutable(relative PATH %q) = (%q, %v), want absolute path", relPath, relGot, err)
			}
		}
	}

	// Windows extension precedence (via `*ForOS("windows", ...)`):
	// - extensionless & dot-versioned POSIX shims must NOT beat `.cmd`/`.exe` on PATH or slash paths,
	// - dot-containing slash paths (`./sub/protoc-gen-acme.v2`) resolve `.v2.exe`,
	// - `loadPluginOverrideForOS("windows", ...)` selects `.cmd` over co-located POSIX shim.
	winBin := t.TempDir()
	pbtest.WriteFilesIn(t, winBin, map[string]string{
		"protoc-gen-shim":            "#!/bin/sh\n",
		"protoc-gen-shim.cmd":        "@echo off\r\n",
		"protoc-gen-acme.v2":         "#!/bin/sh\n",
		"protoc-gen-acme.v2.cmd":     "@echo off\r\n",
		"sub/tool.exe":               "MZ",
		"sub/protoc-gen-acme.v2.exe": "MZ",
		"nm/protoc-gen-es":           "#!/bin/sh\n",
		"nm/protoc-gen-es.cmd":       "@echo off\r\n",
	})
	winGot, err := lookupExecutableInPathForOS("windows", "protoc-gen-shim", winBin)
	if err != nil || filepath.Base(winGot) != "protoc-gen-shim.cmd" || !filepath.IsAbs(winGot) {
		t.Fatalf("lookupExecutableInPathForOS(windows) = (%q, %v), want protoc-gen-shim.cmd", winGot, err)
	}
	winDotPath, err := lookupExecutableInPathForOS("windows", "protoc-gen-acme.v2", winBin)
	if err != nil || filepath.Base(winDotPath) != "protoc-gen-acme.v2.cmd" || !filepath.IsAbs(winDotPath) {
		t.Fatalf("lookupExecutableInPathForOS(windows, dot-name) = (%q, %v), want protoc-gen-acme.v2.cmd", winDotPath, err)
	}
	winSlash, err := resolveHostExecutableForOS("windows", "./sub/tool", winBin, "")
	if err != nil || filepath.Base(winSlash) != "tool.exe" || !filepath.IsAbs(winSlash) {
		t.Fatalf("resolveHostExecutableForOS(windows, ./sub/tool) = (%q, %v), want tool.exe", winSlash, err)
	}
	winDotSlash, err := resolveHostExecutableForOS("windows", "./sub/protoc-gen-acme.v2", winBin, "")
	if err != nil || filepath.Base(winDotSlash) != "protoc-gen-acme.v2.exe" || !filepath.IsAbs(winDotSlash) {
		t.Fatalf("resolveHostExecutableForOS(windows, ./sub/protoc-gen-acme.v2) = (%q, %v), want protoc-gen-acme.v2.exe", winDotSlash, err)
	}
	winOv, err := loadPluginOverrideForOS(context.Background(), "windows", "ghcr.io/acme/es:v1", "./nm/protoc-gen-es", winBin, "")
	if err != nil || winOv.Kind != overrideExecutable || filepath.Base(winOv.Executable) != "protoc-gen-es.cmd" {
		t.Fatalf("loadPluginOverrideForOS(windows, shim+cmd) = (%+v, %v), want protoc-gen-es.cmd", winOv, err)
	}
	winOv.Cleanup()

	// Hermetic `containerRunner.LookPath` wiring inside `Generate` (`RunnerFlag: "docker"`):
	// positive control runs custom-PATH stub `docker` (emitting sentinel stderr), while
	// negative control with empty `PATH` fails with "not found" without leaking ambient `PATH`.
	ociLayoutDir := filepath.Join(t.TempDir(), "docker-probe-layout")
	plugTree := t.TempDir()
	pbtest.WriteFilesIn(t, plugTree, map[string]string{"bin/protoc-gen-demo": "stub\n"})
	if _, err := BuildPlugin(context.Background(), BuildPluginOptions{
		OutDir:     ociLayoutDir,
		Entrypoint: []string{"/bin/protoc-gen-demo"},
		Platforms:  map[string]string{"linux/amd64": plugTree, "linux/arm64": plugTree},
	}); err != nil {
		t.Fatalf("BuildPlugin(docker probe layout): %v", err)
	}
	dockerProj := t.TempDir()
	pbtest.WriteFilesIn(t, dockerProj, map[string]string{
		"pb.yaml": "module: github.com/acme/dprobe\ngenerate:\n  plugins:\n    - ref: ghcr.io/acme/demo:v1.0.0\n      out: gen\n",
		"a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage M {}\n",
	})
	stubDir := t.TempDir()
	stubName := "docker"
	stubBody := "#!/bin/sh\necho PB_DOCKER_STUB_SENTINEL >&2\nexit 1\n"
	if runtime.GOOS == "windows" {
		stubName = "docker.cmd"
		stubBody = "@echo PB_DOCKER_STUB_SENTINEL 1>&2\r\n@exit /b 1\r\n"
	}
	if err := os.WriteFile(filepath.Join(stubDir, stubName), []byte(stubBody), 0o755); err != nil {
		t.Fatal(err)
	}
	_, posErr := Generate(context.Background(), GenerateOptions{
		WorkingDir:      dockerProj,
		CacheDir:        t.TempDir(),
		RunnerFlag:      "docker",
		RunnerFlagSet:   true,
		PluginOverrides: map[string]string{"ghcr.io/acme/demo:v1.0.0": ociLayoutDir},
		Getenv: func(k string) string {
			if k == "PATH" {
				return stubDir
			}
			return ""
		},
	})
	if posErr == nil || !strings.Contains(posErr.Error(), "PB_DOCKER_STUB_SENTINEL") {
		t.Fatalf("Generate(docker, custom PATH stub) = %v, want PB_DOCKER_STUB_SENTINEL", posErr)
	}
	_, negErr := Generate(context.Background(), GenerateOptions{
		WorkingDir:      dockerProj,
		CacheDir:        t.TempDir(),
		RunnerFlag:      "docker",
		RunnerFlagSet:   true,
		PluginOverrides: map[string]string{"ghcr.io/acme/demo:v1.0.0": ociLayoutDir},
		Getenv:          func(string) string { return "" },
	})
	if negErr == nil || !strings.Contains(negErr.Error(), "not found") {
		t.Fatalf("Generate(docker, empty PATH) = %v, want docker not found error", negErr)
	}

	// Padded & duplicate `GenerateOptions.PluginOverrides` keys: trimmed key matches `p.Ref`,
	// while duplicate trimmed keys fail closed with `ErrConfig`.
	ovProj := t.TempDir()
	pbtest.WriteFilesIn(t, ovProj, map[string]string{
		"pb.yaml": "module: github.com/acme/ovpad\ngenerate:\n  plugins:\n    - ref: ghcr.io/acme/demo:v1.0.0\n      out: gen\n",
		"a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage M {}\n",
	})
	if _, err := Generate(context.Background(), GenerateOptions{
		WorkingDir: ovProj,
		CacheDir:   t.TempDir(),
		PluginOverrides: map[string]string{
			"ghcr.io/acme/demo:v1.0.0":   customExe,
			" ghcr.io/acme/demo:v1.0.0 ": customExe,
		},
		Getenv: func(string) string { return "" },
	}); !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "duplicate --plugin-override") {
		t.Fatalf("Generate(duplicate padded PluginOverrides) = %v, want duplicate ErrConfig", err)
	}
	// Single padded key must match `p.Ref` (executing the local override instead of failing on remote OCI pull).
	padPlug := buildStaticTestPluginBinary(t)
	if _, err := Generate(context.Background(), GenerateOptions{
		WorkingDir: ovProj,
		CacheDir:   t.TempDir(),
		PluginOverrides: map[string]string{
			" ghcr.io/acme/demo:v1.0.0 ": padPlug,
		},
		Getenv: func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Generate(padded PluginOverrides key): %v", err)
	}
}
