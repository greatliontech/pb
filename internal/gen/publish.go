package gen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/greatliontech/ocifs"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
)

// BuildPluginOptions configures `BuildPlugin` (`pb plugin build --out <dir>`).
type BuildPluginOptions struct {
	OutDir      string
	Entrypoint  []string
	Executables []string
	// Platforms maps `<os>/<arch>` to its local rootfs directory.
	Platforms map[string]string
	// Bases optionally maps `<os>/<arch>` to `<repo>@sha256:<hex>`, overriding `DefaultBase`.
	Bases map[string]string
	// DefaultBase optionally specifies `<repo>@sha256:<hex>` applied to every platform
	// lacking an explicit entry in `Bases`.
	DefaultBase string
	Transport   http.RoundTripper
	Keychain    authn.Keychain
	Getenv      func(string) string
}

// PushPluginOptions configures `PushPlugin` (`pb plugin push <ref>`).
type PushPluginOptions struct {
	Reference   string
	FromDir     string // mutually exclusive with Entrypoint/Executables/Platforms/Bases/DefaultBase
	Entrypoint  []string
	Executables []string
	Platforms   map[string]string
	Bases       map[string]string
	DefaultBase string
	Force       bool
	Transport   http.RoundTripper
	Keychain    authn.Keychain
	Getenv      func(string) string
}

func resolvePublishKeychain(kc authn.Keychain, getenv func(string) string) authn.Keychain {
	if kc != nil {
		return kc
	}
	opts := []ocifs.Option{ocifs.WithEnableDefaultKeychain()}
	if getenv != nil {
		opts = append(opts, ocifs.WithGetenv(getenv))
	}
	return ocifs.NewKeychain(opts...)
}

// ParsePlatformFlag parses a `<os>/<arch>=<value>` CLI flag argument (used by
// `--platform` and per-platform `--base` on `pb plugin {build, push}`).
func ParsePlatformFlag(raw string) (platform, value string, err error) {
	plat, val, ok := strings.Cut(strings.TrimSpace(raw), "=")
	if !ok || plat == "" || val == "" {
		return "", "", fmt.Errorf("%w: %q must have form <os>/<arch>=<value>", ErrPublish, raw)
	}
	osName, arch, ok := strings.Cut(plat, "/")
	if !ok || osName == "" || arch == "" || strings.Contains(arch, "/") {
		return "", "", fmt.Errorf("%w: invalid platform %q in %q (want <os>/<arch>)", ErrPublish, plat, raw)
	}
	return plat, val, nil
}

// ParseBaseFlag parses a `--base` CLI flag argument accepting either a
// per-platform `<os>/<arch>=<repo>@sha256:<hex>` override or an unprefixed
// default `<repo>@sha256:<hex>` (returned with empty `platform`) applied to
// every platform lacking an explicit override.
func ParseBaseFlag(raw string) (platform, value string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", fmt.Errorf("%w: --base must not be empty", ErrPublish)
	}
	var plat, val string
	if strings.Contains(trimmed, "=") {
		var pErr error
		plat, val, pErr = ParsePlatformFlag(trimmed)
		if pErr != nil {
			return "", "", pErr
		}
	} else {
		val = trimmed
	}
	repo, digest, ok := strings.Cut(val, "@")
	if !ok || strings.TrimSpace(repo) == "" || strings.TrimSpace(digest) == "" {
		return "", "", fmt.Errorf("%w: --base %q must have form [<os>/<arch>=]<repo>@sha256:<hex>", ErrPublish, raw)
	}
	return plat, val, nil
}

func normalizeExecutablePath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: executable path must not be empty", ErrPublish)
	}
	if strings.HasSuffix(raw, "/") {
		return "", fmt.Errorf("%w: executable %q must name a file, not a directory", ErrPublish, raw)
	}
	if strings.ContainsAny(raw, `\`+"\x00") {
		return "", fmt.Errorf("%w: executable %q contains invalid path character", ErrPublish, raw)
	}
	trimmed := strings.TrimPrefix(raw, "/")
	if trimmed == "" {
		return "", fmt.Errorf("%w: executable %q must name a file inside the root", ErrPublish, raw)
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: executable %q must be clean without empty, '.', or '..' segments", ErrPublish, raw)
		}
	}
	return "/" + trimmed, nil
}

func assembleBuildRequest(
	entrypoint []string,
	executables []string,
	platforms map[string]string,
	bases map[string]string,
	defaultBase string,
	rt http.RoundTripper,
	kc authn.Keychain,
) (ocifs.BuildRequest, error) {
	if len(entrypoint) == 0 || strings.TrimSpace(entrypoint[0]) == "" {
		return ocifs.BuildRequest{}, fmt.Errorf("%w: --entrypoint is required", ErrPublish)
	}
	if len(platforms) == 0 {
		return ocifs.BuildRequest{}, fmt.Errorf("%w: at least one --platform <os>/<arch>=<dir> is required", ErrPublish)
	}
	normExecs := make([]string, len(executables))
	for i, rawExec := range executables {
		norm, err := normalizeExecutablePath(rawExec)
		if err != nil {
			return ocifs.BuildRequest{}, err
		}
		normExecs[i] = norm
	}
	defaultBase = strings.TrimSpace(defaultBase)
	for _, basePlat := range slices.Sorted(maps.Keys(bases)) {
		baseVal := bases[basePlat]
		if basePlat == "" {
			return ocifs.BuildRequest{}, fmt.Errorf("%w: --base platform key must not be empty (use DefaultBase for an unprefixed default base)", ErrPublish)
		}
		if _, exists := platforms[basePlat]; !exists {
			return ocifs.BuildRequest{}, fmt.Errorf("%w: --base platform %q has no matching --platform entry", ErrPublish, basePlat)
		}
		if strings.TrimSpace(baseVal) == "" {
			return ocifs.BuildRequest{}, fmt.Errorf("%w: --base for platform %q must not be empty", ErrPublish, basePlat)
		}
	}
	trees := make(map[string]ocifs.PlatformTree, len(platforms))
	for plat, dir := range platforms {
		baseRef := strings.TrimSpace(bases[plat])
		if baseRef == "" {
			baseRef = defaultBase
		}
		trees[plat] = ocifs.PlatformTree{
			Dir:  dir,
			Base: baseRef,
		}
	}
	return ocifs.BuildRequest{
		Entrypoint:  entrypoint,
		Executables: normExecs,
		Platforms:   trees,
		Transport:   rt,
		Keychain:    kc,
	}, nil
}

// BuildPlugin builds a bit-for-bit reproducible multi-platform OCI image index
// and writes it as an OCI Image Layout directory at `opts.OutDir` (`REQ-codegen-plugin-publish`).
func BuildPlugin(ctx context.Context, opts BuildPluginOptions) (*ocifs.BuiltIndex, error) {
	if strings.TrimSpace(opts.OutDir) == "" {
		return nil, fmt.Errorf("%w: --out <dir> is required", ErrPublish)
	}
	absOut, err := filepath.Abs(opts.OutDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublish, err)
	}
	if _, lErr := os.Lstat(absOut); lErr == nil {
		return nil, fmt.Errorf("%w: output path %s already exists", ErrPublish, absOut)
	} else if !errors.Is(lErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrPublish, absOut, lErr)
	}

	req, err := assembleBuildRequest(opts.Entrypoint, opts.Executables, opts.Platforms, opts.Bases, opts.DefaultBase, opts.Transport, resolvePublishKeychain(opts.Keychain, opts.Getenv))
	if err != nil {
		return nil, err
	}
	built, err := ocifs.BuildIndex(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPublish, err)
	}

	parent := filepath.Dir(absOut)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, fmt.Errorf("%w: creating parent directory %s: %v", ErrPublish, parent, err)
	}
	stageDir, err := os.MkdirTemp(parent, ".pb-plugin-layout-*")
	if err != nil {
		return nil, fmt.Errorf("%w: creating staging directory: %v", ErrPublish, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if _, err := layout.Write(stageDir, built.Index); err != nil {
		return nil, fmt.Errorf("%w: writing OCI layout: %v", ErrPublish, err)
	}
	if err := normalizeLayoutPermissions(stageDir); err != nil {
		return nil, fmt.Errorf("%w: normalizing OCI layout permissions: %v", ErrPublish, err)
	}
	if err := os.Rename(stageDir, absOut); err != nil {
		return nil, fmt.Errorf("%w: committing OCI layout to %s: %v", ErrPublish, absOut, err)
	}
	cleanup = false
	return built, nil
}

// PushPlugin builds and pushes a multi-platform OCI plugin image index (or
// pushes a pre-built OCI layout directory via `FromDir`) to `opts.Reference`,
// refusing to overwrite an existing remote tag naming a different digest with
// `ocifs.ErrTagTaken` unless `opts.Force` is true (`REQ-codegen-plugin-publish`).
func PushPlugin(ctx context.Context, opts PushPluginOptions) (*ocifs.Published, error) {
	if err := config.ValidateOCIPluginRef(opts.Reference); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublish, err)
	}
	if strings.TrimSpace(opts.FromDir) != "" {
		if len(opts.Entrypoint) > 0 || len(opts.Executables) > 0 || len(opts.Platforms) > 0 || len(opts.Bases) > 0 || strings.TrimSpace(opts.DefaultBase) != "" {
			return nil, fmt.Errorf("%w: --from cannot be combined with --entrypoint, --executable, --platform, or --base", ErrPublish)
		}
		return pushPluginFromLayoutDir(ctx, opts)
	}

	buildReq, err := assembleBuildRequest(opts.Entrypoint, opts.Executables, opts.Platforms, opts.Bases, opts.DefaultBase, opts.Transport, resolvePublishKeychain(opts.Keychain, opts.Getenv))
	if err != nil {
		return nil, err
	}
	pub, err := ocifs.Publish(ctx, ocifs.PublishRequest{
		Reference:    opts.Reference,
		BuildRequest: buildReq,
		Force:        opts.Force,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPublish, err)
	}
	return pub, nil
}

func pushPluginFromLayoutDir(ctx context.Context, opts PushPluginOptions) (*ocifs.Published, error) {
	tag, err := name.NewTag(opts.Reference, name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid reference %q: %v", ErrPublish, opts.Reference, err)
	}
	if strings.EqualFold(tag.Context().RegistryStr(), "ocifs.local") {
		return nil, fmt.Errorf("%w: reference %q uses reserved local namespace ocifs.local", ErrPublish, opts.Reference)
	}

	absFrom, err := filepath.Abs(opts.FromDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublish, err)
	}
	if err := verifyNoSymlinksInHostTree(absFrom); err != nil {
		return nil, fmt.Errorf("%w: --from %s: %v", ErrPublish, opts.FromDir, err)
	}

	idx, err := loadAndUnwrapOCILayout(absFrom)
	if err != nil {
		return nil, fmt.Errorf("%w: reading OCI layout %s: %v", ErrPublish, opts.FromDir, err)
	}
	digest, images, err := verifyLayoutIndexIntegrity(ctx, idx)
	if err != nil {
		return nil, fmt.Errorf("%w: verifying OCI layout %s: %v", ErrPublish, opts.FromDir, err)
	}

	kc := resolvePublishKeychain(opts.Keychain, opts.Getenv)
	remoteOpts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(kc),
	}
	if opts.Transport != nil {
		remoteOpts = append(remoteOpts, remote.WithTransport(opts.Transport))
	}

	out := &ocifs.Published{
		Reference: opts.Reference,
		Digest:    digest,
		Images:    images,
	}

	held, err := remote.Head(tag, remoteOpts...)
	switch {
	case err == nil && held.Digest == digest:
		out.Unchanged = true
		return out, nil
	case err == nil && !opts.Force:
		return nil, fmt.Errorf("%w: %s holds %s, layout is %s: %w", ErrPublish, opts.Reference, held.Digest, digest, ocifs.ErrTagTaken)
	case err != nil && !isRemoteRegistryNotFound(err):
		return nil, fmt.Errorf("%w: checking %s: %v", ErrPublish, opts.Reference, err)
	}

	if err := remote.WriteIndex(tag, idx, remoteOpts...); err != nil {
		return nil, fmt.Errorf("%w: pushing %s: %v", ErrPublish, opts.Reference, err)
	}
	return out, nil
}

func verifyLayoutIndexIntegrity(ctx context.Context, idx v1.ImageIndex) (v1.Hash, []ocifs.PlatformImage, error) {
	rawIdx, err := idx.RawManifest()
	if err != nil {
		return v1.Hash{}, nil, err
	}
	digest, err := idx.Digest()
	if err != nil {
		return v1.Hash{}, nil, err
	}
	if err := checkSHA256Bytes(rawIdx, digest); err != nil {
		return v1.Hash{}, nil, fmt.Errorf("index manifest: %w", err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return v1.Hash{}, nil, err
	}
	if len(im.Manifests) == 0 {
		return v1.Hash{}, nil, errors.New("OCI image index contains zero manifests")
	}

	images := make([]ocifs.PlatformImage, 0, len(im.Manifests))
	prevPlat := ""
	for _, desc := range im.Manifests {
		if err := ctx.Err(); err != nil {
			return v1.Hash{}, nil, err
		}
		if desc.Platform == nil || desc.Platform.OS == "" || desc.Platform.Architecture == "" {
			return v1.Hash{}, nil, fmt.Errorf("manifest %s has missing platform", desc.Digest)
		}
		platKey := desc.Platform.OS + "/" + desc.Platform.Architecture
		if prevPlat != "" && platKey <= prevPlat {
			return v1.Hash{}, nil, fmt.Errorf("index manifests must be in strictly increasing lexical os/arch order without duplicates (got %q after %q)", platKey, prevPlat)
		}
		prevPlat = platKey

		img, err := idx.Image(desc.Digest)
		if err != nil {
			return v1.Hash{}, nil, err
		}
		rawMan, err := img.RawManifest()
		if err != nil {
			return v1.Hash{}, nil, err
		}
		if err := checkSHA256Bytes(rawMan, desc.Digest); err != nil {
			return v1.Hash{}, nil, fmt.Errorf("child manifest %s: %w", desc.Digest, err)
		}
		cfgName, err := img.ConfigName()
		if err != nil {
			return v1.Hash{}, nil, err
		}
		rawCfg, err := img.RawConfigFile()
		if err != nil {
			return v1.Hash{}, nil, err
		}
		if err := checkSHA256Bytes(rawCfg, cfgName); err != nil {
			return v1.Hash{}, nil, fmt.Errorf("config %s: %w", cfgName, err)
		}
		cfgFile, err := img.ConfigFile()
		if err != nil || cfgFile == nil {
			return v1.Hash{}, nil, fmt.Errorf("parsing config %s: %v", cfgName, err)
		}
		if cfgFile.OS != desc.Platform.OS || cfgFile.Architecture != desc.Platform.Architecture {
			return v1.Hash{}, nil, fmt.Errorf("config %s platform %s/%s does not match index descriptor %s", cfgName, cfgFile.OS, cfgFile.Architecture, platKey)
		}
		if _, _, _, err := fetch.ExtractOCIProcessConfig(platKey, cfgFile); err != nil {
			return v1.Hash{}, nil, err
		}
		layers, err := img.Layers()
		if err != nil {
			return v1.Hash{}, nil, err
		}
		for _, lyr := range layers {
			ld, err := lyr.Digest()
			if err != nil {
				return v1.Hash{}, nil, err
			}
			rc, err := lyr.Compressed()
			if err != nil {
				return v1.Hash{}, nil, err
			}
			h := sha256.New()
			_, cErr := io.Copy(h, rc)
			_ = rc.Close()
			if cErr != nil {
				return v1.Hash{}, nil, cErr
			}
			if ld.Algorithm != "sha256" || hex.EncodeToString(h.Sum(nil)) != ld.Hex {
				return v1.Hash{}, nil, fmt.Errorf("layer %s digest mismatch", ld)
			}
		}
		images = append(images, ocifs.PlatformImage{
			Platform: platKey,
			Digest:   desc.Digest,
		})
	}
	return digest, images, nil
}

func checkSHA256Bytes(raw []byte, want v1.Hash) error {
	if want.Algorithm != "sha256" {
		return fmt.Errorf("unsupported digest algorithm %q", want.Algorithm)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != want.Hex {
		return fmt.Errorf("digest mismatch: got sha256:%x, want %s", sum, want)
	}
	return nil
}

func verifyNoSymlinksInHostTree(rootDir string) error {
	st, err := os.Lstat(rootDir)
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("%s must be a real directory, not a symbolic link", rootDir)
	}
	return filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.Type()&fs.ModeSymlink != 0 {
			rel, _ := filepath.Rel(rootDir, p)
			return fmt.Errorf("contains symbolic link %q", filepath.ToSlash(rel))
		}
		return nil
	})
}

func normalizeLayoutPermissions(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			return os.Chmod(p, 0o755)
		}
		if d.Type().IsRegular() {
			return os.Chmod(p, 0o644)
		}
		return nil
	})
}

func isRemoteRegistryNotFound(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) {
		return false
	}
	if te.StatusCode == http.StatusNotFound {
		return true
	}
	for _, d := range te.Errors {
		if d.Code == transport.ManifestUnknownErrorCode || d.Code == transport.NameUnknownErrorCode {
			return true
		}
	}
	return false
}
