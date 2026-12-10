package gen

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/greatliontech/ocifs"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
)

// --- Invocation-Only `--plugin-override <ref>=<executable-or-oci-layout>` (`REQ-codegen-oci-verify`) ---

// overrideKind classifies a `--plugin-override` source path.
type overrideKind uint8

const (
	overrideExecutable overrideKind = iota + 1
	overrideOCILayout
)

// loadedOverride represents a resolved `--plugin-override` target (`REQ-codegen-oci-verify`).
type loadedOverride struct {
	Kind        overrideKind
	Executable  string
	Platforms   []v1.Platform
	Materialize func(ctx context.Context, osName, arch string, exportRootfs bool) (*fetch.AcquiredOCIImage, error)
	Cleanup     func()
}

// loadPluginOverride inspects `source` for `--plugin-override <ref>=<source>`
// (`REQ-codegen-oci-verify`): directories and OCI/docker-save tar archives load
// as local OCI image indexes (materialized via `ocifs` with `Hold` and
// `ExportVerified`), while other regular files resolve as host executables
// (searching `pathEnv` first for bare names without leaking ambient `PATH`).
// Neither form reads or writes `pb.lock`.
func loadPluginOverride(ctx context.Context, ref, source, baseDir, pathEnv string) (*loadedOverride, error) {
	return loadPluginOverrideForOS(ctx, runtime.GOOS, ref, source, baseDir, pathEnv)
}

func loadPluginOverrideForOS(ctx context.Context, goos, ref, source, baseDir, pathEnv string) (*loadedOverride, error) {
	ref = strings.TrimSpace(ref)
	source = strings.TrimSpace(source)
	if err := config.ValidateOCIPluginRef(ref); err != nil {
		return nil, fmt.Errorf("%w: --plugin-override %q: %v", ErrConfig, ref, err)
	}
	if source == "" {
		return nil, fmt.Errorf("%w: --plugin-override for %s has empty target", ErrConfig, ref)
	}

	resolvedPath := source
	hasSep := strings.ContainsAny(source, `/\`)
	if !hasSep {
		if lp, err := lookupExecutableInPathForOS(goos, source, pathEnv); err == nil {
			resolvedPath = lp
		} else if baseDir != "" {
			cand := filepath.Join(baseDir, source)
			if _, sErr := os.Stat(cand); sErr == nil {
				resolvedPath = cand
			} else if execPath, rErr := resolveHostExecutablePathForOS(goos, cand); rErr == nil {
				return &loadedOverride{
					Kind:       overrideExecutable,
					Executable: execPath,
					Cleanup:    func() {},
				}, nil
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

	if fi, err := os.Stat(resolvedPath); err == nil && (fi.IsDir() || isOCIOrDockerTarArchive(resolvedPath)) {
		return loadOCIOverride(ctx, ref, resolvedPath, fi.IsDir())
	}
	execPath, err := resolveHostExecutablePathForOS(goos, resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("%w: --plugin-override %s=%s: %v", ErrConfig, ref, source, err)
	}
	return &loadedOverride{
		Kind:       overrideExecutable,
		Executable: execPath,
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

func loadOCIOverride(ctx context.Context, ref, sourcePath string, isDir bool) (*loadedOverride, error) {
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
	return &loadedOverride{
		Kind:      overrideOCILayout,
		Platforms: platforms,
		Cleanup:   cleanupAll,
		Materialize: func(ctx context.Context, osName, arch string, exportRootfs bool) (*fetch.AcquiredOCIImage, error) {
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
			argv, env, workDir, cErr := fetch.ExtractOCIProcessConfig(ref, cfg)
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
			return &fetch.AcquiredOCIImage{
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
