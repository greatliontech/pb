package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/ocifs"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/provenance"
)

// Cache manages content-addressed module artifacts at
// `<cache>/<esc-path>/@v/<esc-ver>.<safe-digest>.<kind>` (`REQ-mod-proxy-protocol`).
type Cache struct {
	root string
}

// NewCache creates a Cache rooted at `dir`.
func NewCache(dir string) (*Cache, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("module cache directory must not be empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &Cache{root: abs}, nil
}

// Root returns the cache root directory.
func (c *Cache) Root() string { return c.root }

// ArtifactPath returns `<cache>/<esc-path>/@v/<esc-ver>.<safe-digest>.<kind>` (`REQ-mod-proxy-protocol`).
func (c *Cache) ArtifactPath(modulePath, version, h1Digest, kind string) (string, error) {
	escPath, err := mod.EscapePath(modulePath)
	if err != nil {
		return "", err
	}
	escVer, err := mod.EscapePath(version)
	if err != nil {
		return "", err
	}
	safeDig, err := mod.SafeCacheDigest(h1Digest)
	if err != nil {
		return "", err
	}
	if kind == "" || strings.ContainsAny(kind, `/\.`) {
		return "", fmt.Errorf("invalid cache artifact kind %q", kind)
	}
	return filepath.Join(c.root, filepath.FromSlash(escPath), "@v", fmt.Sprintf("%s.%s.%s", escVer, safeDig, kind)), nil
}

// ExtractedDir returns the read-only materialized directory `<cache>/<esc-path>/@v/<esc-ver>.<safe-digest>.dir`.
func (c *Cache) ExtractedDir(modulePath, version, h1Digest string) (string, error) {
	return c.ArtifactPath(modulePath, version, h1Digest, "dir")
}

// Store persists `.zip`, `.mod`, `.info`, and optional `.prov` atomically and materializes
// the read-only `.dir` tree (`REQ-mod-archive-format`, `REQ-mod-proxy-protocol`).
func (c *Cache) Store(art *FetchedArtifact) (string, error) {
	verStr := art.Version.String()
	zipPath, err := c.ArtifactPath(art.ModulePath, verStr, art.Digest, "zip")
	if err != nil {
		return "", err
	}
	modPath, err := c.ArtifactPath(art.ModulePath, verStr, art.Digest, "mod")
	if err != nil {
		return "", err
	}
	infoPath, err := c.ArtifactPath(art.ModulePath, verStr, art.Digest, "info")
	if err != nil {
		return "", err
	}
	provPath, err := c.ArtifactPath(art.ModulePath, verStr, art.Digest, "prov")
	if err != nil {
		return "", err
	}
	dirPath, err := c.ExtractedDir(art.ModulePath, verStr, art.Digest)
	if err != nil {
		return "", err
	}

	infos, _, _, err := mod.VerifyZip(bytes.NewReader(art.ZipBytes), int64(len(art.ZipBytes)), art.Digest)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(zipPath), 0o755); err != nil {
		return "", err
	}
	infoBytes, err := FormatVersionInfoJSON(art.Version, art.CommitTime)
	if err != nil {
		return "", err
	}
	if err := writeAtomicFile(zipPath, art.ZipBytes); err != nil {
		return "", err
	}
	if err := writeAtomicFile(modPath, art.ModBytes); err != nil {
		return "", err
	}
	if err := writeAtomicFile(infoPath, infoBytes); err != nil {
		return "", err
	}
	if len(art.ProvBytes) > 0 {
		if err := writeAtomicFile(provPath, art.ProvBytes); err != nil {
			return "", err
		}
	}

	if err := verifyMaterializedDir(dirPath, infos); err != nil {
		if _, stErr := os.Lstat(dirPath); stErr == nil {
			_ = chmodWritableAll(dirPath)
			_ = os.RemoveAll(dirPath)
		}
		if err := materializeDirAtomically(dirPath, art.ZipBytes, art.Digest, infos); err != nil {
			return "", err
		}
	}
	return dirPath, nil
}

func materializeDirAtomically(dirPath string, zipBytes []byte, digest string, infos []mod.FileInfo) error {
	stageDir, err := os.MkdirTemp(filepath.Dir(dirPath), ".pb-extract-*")
	if err != nil {
		return err
	}
	if err := mod.MaterializeReadOnly(bytes.NewReader(zipBytes), int64(len(zipBytes)), digest, stageDir); err != nil {
		_ = chmodWritableAll(stageDir)
		_ = os.RemoveAll(stageDir)
		return err
	}
	if err := os.Rename(stageDir, dirPath); err != nil {
		_ = chmodWritableAll(stageDir)
		_ = os.RemoveAll(stageDir)
		if vErr := verifyMaterializedDir(dirPath, infos); vErr == nil {
			return nil
		}
		return err
	}
	return nil
}

func verifyMaterializedDir(dirPath string, infos []mod.FileInfo) error {
	st, err := os.Lstat(dirPath)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%w: cached .dir %s is not a directory", mod.ErrDigestMismatch, dirPath)
	}
	wantFiles := make(map[string][32]byte, len(infos))
	for _, fi := range infos {
		if fi.Kind == mod.KindFile {
			wantFiles[fi.Path] = fi.SHA256
		}
	}
	seenFiles := make(map[string]bool, len(wantFiles))
	walkErr := filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if p == dirPath {
			return nil
		}
		rel, rErr := filepath.Rel(dirPath, p)
		if rErr != nil {
			return rErr
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%w: cached .dir entry %s is non-regular (%s)", mod.ErrDigestMismatch, relSlash, d.Type())
		}
		fiStat, sErr := d.Info()
		if sErr != nil {
			return sErr
		}
		if runtime.GOOS != "windows" && fiStat.Mode().Perm()&0o333 != 0 {
			return fmt.Errorf("%w: cached .dir file %s has writable/executable permissions %04o", mod.ErrDigestMismatch, relSlash, fiStat.Mode().Perm())
		}
		wantSum, ok := wantFiles[relSlash]
		if !ok {
			return fmt.Errorf("%w: unexpected file %s in cached .dir", mod.ErrDigestMismatch, relSlash)
		}
		raw, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		if sha256.Sum256(raw) != wantSum {
			return fmt.Errorf("%w: cached .dir file %s content modified", mod.ErrDigestMismatch, relSlash)
		}
		seenFiles[relSlash] = true
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	if len(seenFiles) != len(wantFiles) {
		return fmt.Errorf("%w: cached .dir %s is missing %d expected regular file(s)", mod.ErrDigestMismatch, dirPath, len(wantFiles)-len(seenFiles))
	}
	return nil
}

// LoadVerified verifies a cached module artifact completely offline against `pin`, `tc`, and `tr`
// (`REQ-mod-proxy-protocol`, `REQ-trust-offline-root`, `REQ-trust-no-downgrade`).
func (c *Cache) LoadVerified(
	ctx context.Context,
	originalModulePath string,
	pin config.ModulePin,
	tc *config.TrustConfig,
	tr *provenance.TrustedRoot,
	extraOriginalPaths ...string,
) (*FetchedArtifact, string, error) {
	ver, err := mod.ParseVersion(pin.Version)
	if err != nil {
		return nil, "", err
	}
	if err := VerifyLockedModulePin(tc, pin); err != nil {
		return nil, "", err
	}

	zipPath, err := c.ArtifactPath(pin.Path, pin.Version, pin.Digest, "zip")
	if err != nil {
		return nil, "", err
	}
	modPath, err := c.ArtifactPath(pin.Path, pin.Version, pin.Digest, "mod")
	if err != nil {
		return nil, "", err
	}
	infoPath, err := c.ArtifactPath(pin.Path, pin.Version, pin.Digest, "info")
	if err != nil {
		return nil, "", err
	}
	provPath, err := c.ArtifactPath(pin.Path, pin.Version, pin.Digest, "prov")
	if err != nil {
		return nil, "", err
	}

	zipRaw, err := os.ReadFile(zipPath)
	if err != nil {
		return nil, "", err
	}
	infos, zipModBytes, hasMod, err := mod.VerifyZip(bytes.NewReader(zipRaw), int64(len(zipRaw)), pin.Digest)
	if err != nil {
		return nil, "", err
	}

	modRaw, err := os.ReadFile(modPath)
	if err != nil {
		return nil, "", err
	}

	normRoot := "."
	var deps map[string]string
	if hasMod {
		if !bytes.Equal(modRaw, zipModBytes) {
			return nil, "", fmt.Errorf("%w: cached .mod for %s@%s differs from archive pb.yaml", mod.ErrDigestMismatch, pin.Path, pin.Version)
		}
		sum := sha256.Sum256(zipModBytes)
		gotModHash := "sha256:" + hex.EncodeToString(sum[:])
		if pin.Modfile != gotModHash {
			return nil, "", fmt.Errorf("%w: cached pb.yaml hash %s != pb.lock modfile %s on %s@%s", mod.ErrDigestMismatch, gotModHash, pin.Modfile, pin.Path, pin.Version)
		}
		ext, pErr := config.ParseExternalManifest(zipModBytes)
		if pErr != nil {
			return nil, "", pErr
		}
		allowedDecl := ext.Module == pin.Path ||
			(originalModulePath != "" && ext.Module == originalModulePath) ||
			slices.Contains(extraOriginalPaths, ext.Module)
		if !allowedDecl {
			return nil, "", fmt.Errorf("%w: cached %s@%s declares module %q", config.ErrInvalidSchema, pin.Path, pin.Version, ext.Module)
		}
		normRoot = ext.Root
		deps = ext.Deps
	} else {
		if pin.Modfile != "" {
			return nil, "", fmt.Errorf("%w: %s@%s has no pb.yaml in archive, but pb.lock sets modfile %s", mod.ErrDigestMismatch, pin.Path, pin.Version, pin.Modfile)
		}
		wantSynth := []byte("module: " + pin.Path + "\n")
		if !bytes.Equal(modRaw, wantSynth) {
			return nil, "", fmt.Errorf("%w: cached synthesized .mod for %s@%s is %q, want %q", mod.ErrDigestMismatch, pin.Path, pin.Version, string(modRaw), string(wantSynth))
		}
	}

	infoRaw, err := os.ReadFile(infoPath)
	if err != nil {
		return nil, "", err
	}
	vi, err := parseVersionInfoJSON(infoRaw, pin.Version)
	if err != nil {
		return nil, "", fmt.Errorf("%w: invalid cached .info for %s@%s: %v", mod.ErrDigestMismatch, pin.Path, pin.Version, err)
	}
	commitTime := vi.Time

	var provRaw []byte
	if pin.Provenance.Type != "" && pin.Provenance.Type != config.ProvNone {
		provRaw, err = os.ReadFile(provPath)
		if err != nil {
			return nil, "", fmt.Errorf("%w: cached provenance envelope missing for %s@%s: %w", ErrProvenanceRejected, pin.Path, pin.Version, err)
		}
		evList, pErr := parseProvenanceEnvelope(provRaw)
		if pErr != nil {
			return nil, "", pErr
		}
		rule, rErr := EvaluateModuleTrustRule(tc, pin.Path, pin.Provenance.Repo)
		if rErr != nil {
			return nil, "", rErr
		}
		expectedTag := ""
		if !ver.IsPseudo() {
			if pin.Provenance.Subtree != "" && hasMod {
				expectedTag = pin.Provenance.Subtree + "/" + ver.String()
			} else {
				expectedTag = ver.String()
			}
		}
		strictRule := rule
		strictRule.Posture = config.PostureRequireProvenance
		reverified, vErr := verifyGitProvenance(ctx, gitVerifySubject{
			ModulePath:       pin.Path,
			Version:          ver,
			CanonicalRepoURL: pin.Provenance.Repo,
			ModuleSubpath:    pin.Provenance.Subtree,
			Root:             normRoot,
			ExpectedTag:      expectedTag,
		}, evList, strictRule, tr, bytes.NewReader(zipRaw), int64(len(zipRaw)))
		if vErr != nil {
			return nil, "", vErr
		}
		if err := config.VerifyNoDowngrade(pin.Provenance, reverified, pin.Path+"@"+pin.Version); err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrNoDowngrade, err)
		}
	}

	art := &FetchedArtifact{
		ModulePath:  pin.Path,
		Version:     ver,
		CommitTime:  commitTime,
		ZipBytes:    zipRaw,
		Digest:      pin.Digest,
		ModBytes:    modRaw,
		ModfileHash: pin.Modfile,
		HasModfile:  hasMod,
		Root:        normRoot,
		Deps:        deps,
		ProvBytes:   provRaw,
		Provenance:  pin.Provenance,
	}
	dirPath, err := c.ExtractedDir(pin.Path, pin.Version, pin.Digest)
	if err != nil {
		return nil, "", err
	}
	if _, lErr := os.Lstat(dirPath); errors.Is(lErr, os.ErrNotExist) {
		if err := materializeDirAtomically(dirPath, zipRaw, pin.Digest, infos); err != nil {
			return nil, "", err
		}
	} else if vErr := verifyMaterializedDir(dirPath, infos); vErr != nil {
		return nil, "", vErr
	}
	return art, dirPath, nil
}

func writeAtomicFile(destPath string, data []byte) error {
	if st, err := os.Lstat(destPath); err == nil {
		if !st.Mode().IsRegular() {
			return fmt.Errorf("cache destination %s exists and is not a regular file", destPath)
		}
		if existing, rErr := os.ReadFile(destPath); rErr == nil && bytes.Equal(existing, data) {
			_ = os.Chmod(destPath, 0o444)
			return nil
		}
		_ = os.Chmod(destPath, 0o644)
	}
	if err := config.WriteAtomicRegularFile(destPath, data, 0o444); err != nil {
		if dstSt, sErr := os.Lstat(destPath); sErr == nil && dstSt.Mode().IsRegular() {
			if existing, rErr := os.ReadFile(destPath); rErr == nil && bytes.Equal(existing, data) {
				return nil
			}
		}
		return err
	}
	return nil
}

func chmodWritableAll(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
}

// CleanOptions selects which cache subtrees `(*Cache).Clean` evicts.
// When both ModCache and PluginCache are false, both subtrees are cleaned.
type CleanOptions struct {
	ModCache    bool
	PluginCache bool
}

// Clean removes cached module artifacts and/or OCI plugin images and carrier
// evidence under `c.root` while respecting active `ocifs` holds and `.lock` files (`REQ-cli-command-surface`).
func (c *Cache) Clean(ctx context.Context, opts CleanOptions) error {
	if c == nil || c.root == "" {
		return nil
	}
	cleanMod := opts.ModCache || (!opts.ModCache && !opts.PluginCache)
	cleanPlugins := opts.PluginCache || (!opts.ModCache && !opts.PluginCache)

	if cleanPlugins {
		keptPlugins := false
		pluginRoot := filepath.Join(c.root, "plugins")
		ociDir := PluginOCIDir(c.root)
		if st, stErr := os.Stat(ociDir); stErr == nil && st.IsDir() {
			ofs, oErr := ocifs.New(ocifs.WithWorkDir(ociDir))
			if oErr != nil {
				return fmt.Errorf("opening plugin cache: %w", oErr)
			}
			kept, rErr := ofs.RemoveAll(ctx)
			_ = ofs.Close()
			if rErr != nil {
				return fmt.Errorf("cleaning plugin cache: %w", rErr)
			}
			keptPlugins = len(kept) > 0
		}
		if !keptPlugins {
			_ = chmodWritableAll(pluginRoot)
			if err := os.RemoveAll(pluginRoot); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}

	if cleanMod {
		entries, rErr := os.ReadDir(c.root)
		if rErr != nil && !errors.Is(rErr, fs.ErrNotExist) {
			return rErr
		}
		for _, ent := range entries {
			if ent.Name() == "plugins" || strings.HasSuffix(ent.Name(), ".lock") {
				continue
			}
			target := filepath.Join(c.root, ent.Name())
			_ = chmodWritableAll(target)
			if err := os.RemoveAll(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// ClientOptions configures `Client`.
type ClientOptions struct {
	Cache              *Cache
	ProxySources       []ProxySource
	NoProxy            PathMatcherList
	SSHMatchers        SSHMatcherList
	SSHCarrier         transport.Carrier
	Netrc              *HTTPSNetrc
	EnableHostGitCreds bool
	Getenv             func(string) string
	TrustedRoot        *provenance.TrustedRoot
	TrustConfig        *config.TrustConfig
	Replacements       map[string]mod.ResolvedReplace
	Direct             *DirectGitSource
	HTTPClient         *http.Client
	TLSConfig          *tls.Config
	RootCAs            *x509.CertPool
	MetaURLMapper      func(modulePath string) string
}

// ClientOptionsFromMachineSettings populates a `*ClientOptions` template from
// `ms` (`proxy`, `noproxy`, `netrc`, `ssh`, and `DefaultSSHCarrier`) while
// preserving any non-zero caller overrides on `base`.
func ClientOptionsFromMachineSettings(
	ms *config.MachineSettings,
	modCache *Cache,
	tr *provenance.TrustedRoot,
	base *ClientOptions,
	getenv func(string) string,
) (*ClientOptions, error) {
	envLookup := getenv
	if envLookup == nil {
		envLookup = os.Getenv
	}
	var copts ClientOptions
	if base != nil {
		copts = *base
	}
	copts.Cache = modCache
	copts.EnableHostGitCreds = true
	if copts.Getenv == nil {
		copts.Getenv = getenv
	}
	if copts.TrustedRoot == nil {
		copts.TrustedRoot = tr
	}
	homeDir := resolveHomeDir(getenv)
	if len(copts.ProxySources) == 0 && ms != nil {
		pRes, err := ms.Resolve(config.KeyProxy, "", false)
		if err != nil {
			return nil, err
		}
		srcs, err := ParseProxyList(pRes.Value)
		if err != nil {
			return nil, err
		}
		copts.ProxySources = srcs
	}
	if copts.NoProxy.IsZero() && ms != nil {
		npRes, err := ms.Resolve(config.KeyNoProxy, "", false)
		if err != nil {
			return nil, err
		}
		np, err := CompilePathMatchers(npRes.Value)
		if err != nil {
			return nil, err
		}
		copts.NoProxy = np
	}
	if copts.Netrc == nil && ms != nil {
		nRes, err := ms.Resolve(config.KeyNetrc, "", false)
		if err != nil {
			return nil, err
		}
		nr, err := LoadHTTPSNetrc(nRes.Value, homeDir)
		if err != nil {
			return nil, err
		}
		copts.Netrc = nr
	}
	if copts.SSHMatchers.IsZero() && ms != nil {
		sRes, err := ms.Resolve(config.KeySSH, "", false)
		if err != nil {
			return nil, err
		}
		sm, err := CompileSSHMatchers(sRes.Value)
		if err != nil {
			return nil, err
		}
		copts.SSHMatchers = sm
	}
	if !copts.SSHMatchers.IsZero() && copts.SSHCarrier == nil {
		sc, err := defaultSSHCarrierWithProgramData(
			lookupSSHAuthSock(getenv),
			envLookup("SSH_KNOWN_HOSTS"),
			homeDir,
			lookupProgramData(envLookup),
		)
		if err != nil {
			return nil, err
		}
		copts.SSHCarrier = sc
	}
	return &copts, nil
}

// BootstrapOptions configures BootstrapEnv for resolving machine settings,
// trusted roots, and the content-addressed module cache directory.
type BootstrapOptions struct {
	MachineSettings *config.MachineSettings
	TrustedRoot     *provenance.TrustedRoot
	Cache           *Cache
	CacheDir        string
	Getenv          func(string) string
}

// BootstrappedEnv holds the resolved MachineSettings, TrustedRoot, CacheDir,
// and *Cache for a command or subsystem invocation.
type BootstrappedEnv struct {
	MachineSettings *config.MachineSettings
	TrustedRoot     *provenance.TrustedRoot
	CacheDir        string
	Cache           *Cache
}

// BootstrapEnv resolves MachineSettings, TrustedRoot, CacheDir, and *Cache
// from opts and the active platform environment.
func BootstrapEnv(opts BootstrapOptions) (*BootstrappedEnv, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	ms := opts.MachineSettings
	var err error
	if ms == nil {
		ms, err = config.LoadMachineSettingsWithEnv(runtime.GOOS, getenv)
		if err != nil {
			return nil, err
		}
	}
	tr := opts.TrustedRoot
	if tr == nil {
		trRes, tErr := ms.Resolve(config.KeyTrustedRoot, "", false)
		if tErr != nil {
			return nil, tErr
		}
		tr, err = loadTrustedRoot(trRes.Value)
		if err != nil {
			return nil, err
		}
	}
	cacheDir := opts.CacheDir
	if cacheDir == "" && opts.Cache != nil {
		cacheDir = opts.Cache.Root()
	}
	if cacheDir == "" {
		cRes, cErr := ms.Resolve(config.KeyCache, "", false)
		if cErr != nil {
			return nil, cErr
		}
		if cRes.Value != "" {
			cacheDir = cRes.Value
		} else {
			cacheDir, err = config.DefaultCacheDir(runtime.GOOS, getenv)
			if err != nil {
				return nil, err
			}
		}
	}
	modCache := opts.Cache
	if modCache == nil {
		modCache, err = NewCache(cacheDir)
		if err != nil {
			return nil, err
		}
		cacheDir = modCache.Root()
	} else {
		cacheDir, err = filepath.Abs(cacheDir)
		if err != nil {
			return nil, err
		}
	}
	return &BootstrappedEnv{
		MachineSettings: ms,
		TrustedRoot:     tr,
		CacheDir:        cacheDir,
		Cache:           modCache,
	}, nil
}

// NewClientFromSettings constructs a *Client from MachineSettings, Cache,
// TrustedRoot, optional TrustConfig and Replacements, and optional base overrides.
func NewClientFromSettings(
	ms *config.MachineSettings,
	modCache *Cache,
	tr *provenance.TrustedRoot,
	tc *config.TrustConfig,
	replacements map[string]mod.ResolvedReplace,
	base *ClientOptions,
	getenv func(string) string,
) (*Client, error) {
	copts, err := ClientOptionsFromMachineSettings(ms, modCache, tr, base, getenv)
	if err != nil {
		return nil, err
	}
	if copts.TrustConfig == nil {
		copts.TrustConfig = tc
	}
	if copts.Replacements == nil {
		copts.Replacements = replacements
	}
	return NewClient(*copts)
}

// Client orchestrates module acquisition across the local content-addressed cache,
// comma-separated stateless HTTP proxies (`proxy` + `noproxy`), and `DirectGitSource` (`REQ-mod-proxy-protocol`).
type Client struct {
	cache         *Cache
	sources       []ProxySource
	noProxy       PathMatcherList
	sshMatchers   SSHMatcherList
	netrc         *HTTPSNetrc
	trustedRoot   *provenance.TrustedRoot
	trustConfig   *config.TrustConfig
	replacements  map[string]mod.ResolvedReplace
	direct        *DirectGitSource
	httpClient    *http.Client
	tlsConfig     *tls.Config
	metaURLMapper func(string) string
}

// NewClient constructs a `Client`, defaulting `TrustedRoot` to `EmbeddedTrustedRoot()`
// and `ProxySources` to `[direct]` when unset.
func NewClient(opts ClientOptions) (*Client, error) {
	if opts.Cache == nil {
		return nil, errors.New("fetch.NewClient requires a non-nil Cache")
	}
	tr := opts.TrustedRoot
	if tr == nil {
		var err error
		tr, err = EmbeddedTrustedRoot()
		if err != nil {
			return nil, err
		}
	}
	sources := opts.ProxySources
	if len(sources) == 0 {
		sources = []ProxySource{{Kind: ProxyDirect}}
	}
	direct := opts.Direct
	if direct == nil {
		direct = NewDirectGitSource(DirectGitOptions{
			Netrc:              opts.Netrc,
			EnableHostGitCreds: opts.EnableHostGitCreds,
			Getenv:             opts.Getenv,
			RootCAs:            opts.RootCAs,
			SSHCarrier:         opts.SSHCarrier,
			SSHMatchers:        opts.SSHMatchers,
		})
	}
	tlsCfg := opts.TLSConfig
	if tlsCfg == nil && opts.RootCAs != nil {
		tlsCfg = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    opts.RootCAs,
		}
	}
	httpClient := opts.HTTPClient
	if httpClient == nil && tlsCfg != nil {
		if defTr, ok := http.DefaultTransport.(*http.Transport); ok {
			cloned := defTr.Clone()
			cloned.TLSClientConfig = tlsCfg.Clone()
			httpClient = &http.Client{Transport: cloned}
		}
	}
	var reps map[string]mod.ResolvedReplace
	if len(opts.Replacements) > 0 {
		reps = make(map[string]mod.ResolvedReplace, len(opts.Replacements))
		for k, v := range opts.Replacements {
			reps[k] = v
		}
	}
	return &Client{
		cache:         opts.Cache,
		sources:       sources,
		noProxy:       opts.NoProxy,
		sshMatchers:   opts.SSHMatchers,
		netrc:         opts.Netrc,
		trustedRoot:   tr,
		trustConfig:   opts.TrustConfig,
		replacements:  reps,
		direct:        direct,
		httpClient:    httpClient,
		tlsConfig:     tlsCfg,
		metaURLMapper: opts.MetaURLMapper,
	}, nil
}

func (c *Client) effectiveSources(modulePath string) []ProxySource {
	if len(c.sources) > 0 && c.sources[0].Kind == ProxyOff {
		return c.sources
	}
	if c.noProxy.Match(modulePath) {
		return []ProxySource{{Kind: ProxyDirect}}
	}
	return c.sources
}

func (c *Client) discoverOrigin(ctx context.Context, modulePath string) (Origin, error) {
	return discoverOrigin(ctx, modulePath, originDiscoveryOptions{
		HTTPClient:    c.httpClient,
		TLSRootCAs:    c.tlsConfig,
		Netrc:         c.netrc,
		SSHMatchers:   c.sshMatchers,
		ProbeGitRepo:  c.direct.ProbeRepo,
		MetaURLMapper: c.metaURLMapper,
	})
}

// ListVersions resolves `@v/list` across configured `proxy` / `noproxy` / `direct` sources,
// falling through to later sources ONLY on HTTP 404/410 (`REQ-mod-proxy-protocol`).
func (c *Client) ListVersions(ctx context.Context, modulePath string) ([]mod.Version, error) {
	if err := config.ValidateModulePath(modulePath); err != nil {
		return nil, err
	}
	triedRemote := false
	for _, src := range c.effectiveSources(modulePath) {
		switch src.Kind {
		case ProxyOff:
			if triedRemote {
				return nil, fmt.Errorf("%w: %s not found across configured proxy sources", ErrVersionNotFound, modulePath)
			}
			return nil, fmt.Errorf("%w: cannot list %s", ErrProxyOff, modulePath)
		case ProxyHTTPS:
			triedRemote = true
			pc := newHTTPProxyClient(src.BaseURL, httpProxyOptions{
				HTTPClient: c.httpClient,
				TLSConfig:  c.tlsConfig,
				Netrc:      c.netrc,
			})
			vers, err := pc.ListVersions(ctx, modulePath)
			if errors.Is(err, errProxyNotFound) {
				continue
			}
			return vers, err
		case ProxyDirect:
			origin, err := c.discoverOrigin(ctx, modulePath)
			if err != nil {
				return nil, err
			}
			return c.direct.ListVersions(ctx, modulePath, origin)
		}
	}
	return nil, fmt.Errorf("%w: %s not found across configured proxy sources", ErrVersionNotFound, modulePath)
}

// Latest resolves `@latest` across configured `proxy` / `noproxy` / `direct` sources (`REQ-mod-proxy-protocol`).
func (c *Client) Latest(ctx context.Context, modulePath string) (VersionInfo, error) {
	if err := config.ValidateModulePath(modulePath); err != nil {
		return VersionInfo{}, err
	}
	triedRemote := false
	for _, src := range c.effectiveSources(modulePath) {
		switch src.Kind {
		case ProxyOff:
			if triedRemote {
				return VersionInfo{}, fmt.Errorf("%w: @latest for %s not found across configured proxy sources", ErrVersionNotFound, modulePath)
			}
			return VersionInfo{}, fmt.Errorf("%w: cannot resolve @latest for %s", ErrProxyOff, modulePath)
		case ProxyHTTPS:
			triedRemote = true
			pc := newHTTPProxyClient(src.BaseURL, httpProxyOptions{
				HTTPClient: c.httpClient,
				TLSConfig:  c.tlsConfig,
				Netrc:      c.netrc,
			})
			vi, err := pc.Latest(ctx, modulePath)
			if errors.Is(err, errProxyNotFound) {
				continue
			}
			return vi, err
		case ProxyDirect:
			origin, err := c.discoverOrigin(ctx, modulePath)
			if err != nil {
				return VersionInfo{}, err
			}
			return c.direct.Latest(ctx, modulePath, origin)
		}
	}
	return VersionInfo{}, fmt.Errorf("%w: @latest for %s not found across configured proxy sources", ErrVersionNotFound, modulePath)
}

// ResolveQuery resolves `"latest"`, a canonical SemVer/pseudo-version, or an arbitrary Git
// branch/commit query (`main`, `<sha-prefix>`) for `modulePath` (`REQ-mod-pseudo-versions`, `REQ-mod-minimal-deps`).
func (c *Client) ResolveQuery(ctx context.Context, modulePath, query string) (VersionInfo, error) {
	if err := config.ValidateModulePath(modulePath); err != nil {
		return VersionInfo{}, err
	}
	q := strings.TrimSpace(query)
	if q == "" || q == "latest" {
		return c.Latest(ctx, modulePath)
	}
	if v, err := mod.ParseVersion(q); err == nil {
		return VersionInfo{Version: v, RawVer: v.String()}, nil
	}
	triedRemote := false
	for _, src := range c.effectiveSources(modulePath) {
		switch src.Kind {
		case ProxyOff:
			if triedRemote {
				return VersionInfo{}, fmt.Errorf("%w: revision %q for %s not found across configured proxy sources", ErrVersionNotFound, q, modulePath)
			}
			return VersionInfo{}, fmt.Errorf("%w: cannot resolve %s@%s", ErrProxyOff, modulePath, q)
		case ProxyHTTPS:
			triedRemote = true
			pc := newHTTPProxyClient(src.BaseURL, httpProxyOptions{
				HTTPClient: c.httpClient,
				TLSConfig:  c.tlsConfig,
				Netrc:      c.netrc,
			})
			escPath, eErr := mod.EscapePath(modulePath)
			if eErr != nil {
				return VersionInfo{}, eErr
			}
			escQ, eErr := mod.EscapePath(q)
			if eErr == nil {
				if raw, gErr := pc.get(ctx, escPath+"/@v/"+escQ+".info", maxProxyInfoBytes); gErr == nil {
					vi, pErr := parseVersionInfoJSON(raw, "")
					if pErr != nil {
						return VersionInfo{}, pErr
					}
					return vi, nil
				} else if !errors.Is(gErr, errProxyNotFound) {
					return VersionInfo{}, gErr
				}
			}
		case ProxyDirect:
			origin, err := c.discoverOrigin(ctx, modulePath)
			if err != nil {
				return VersionInfo{}, err
			}
			return c.direct.ResolveRevision(ctx, modulePath, origin, q)
		}
	}
	return VersionInfo{}, fmt.Errorf("%w: revision %q for %s not found across configured proxy sources", ErrVersionNotFound, q, modulePath)
}

// FetchRequest specifies a module or external ruleset acquisition request.
type FetchRequest struct {
	ModulePath             string
	OriginalModulePath     string // set when fetched via `replace <Original> => <ModulePath>@<Version>`
	Version                mod.Version
	ExistingPin            *config.ModulePin // existing `pb.lock` pin if already locked
	AllowPinUpdate         bool              // true ONLY on explicit `pb dep update <target>` (`REQ-trust-no-downgrade`)
	AllowProvenanceUpgrade bool              // true during unlocked lockfile reconciliation (`pb dep tidy`/`download`) to upgrade `none` -> verified on same digest
}

func hasDotGitSegment(modulePath string) bool {
	_, rest, _ := strings.Cut(modulePath, "/")
	for seg := range strings.SplitSeq(rest, "/") {
		if len(seg) > len(".git") && strings.HasSuffix(seg, ".git") {
			return true
		}
	}
	return false
}

func isGitHubTwoSegmentRepoPath(modulePath string) bool {
	host, rest, ok := strings.Cut(modulePath, "/")
	if !ok || host != "github.com" {
		return false
	}
	segs := strings.Split(rest, "/")
	return len(segs) >= 2 && segs[0] != "" && segs[1] != ""
}

func (c *Client) allowsDirectOrigin(modulePath string) bool {
	for _, s := range c.effectiveSources(modulePath) {
		switch s.Kind {
		case ProxyDirect:
			return true
		case ProxyOff:
			return false
		}
	}
	return false
}

func (c *Client) resolveProxyKnownOrigin(ctx context.Context, req FetchRequest) (*Origin, error) {
	if hasDotGitSegment(req.ModulePath) {
		orig := fallbackOriginFromModulePath(req.ModulePath)
		return &orig, nil
	}
	if isGitHubTwoSegmentRepoPath(req.ModulePath) && c.metaURLMapper == nil {
		orig := fallbackOriginFromModulePath(req.ModulePath)
		return &orig, nil
	}
	if c.allowsDirectOrigin(req.ModulePath) || c.metaURLMapper != nil {
		orig, ok, metaErr := discoverViaMetaTag(ctx, req.ModulePath, originDiscoveryOptions{
			HTTPClient:    c.httpClient,
			TLSRootCAs:    c.tlsConfig,
			Netrc:         c.netrc,
			SSHMatchers:   c.sshMatchers,
			MetaURLMapper: c.metaURLMapper,
		})
		if metaErr != nil {
			return nil, metaErr
		}
		if ok {
			return &orig, nil
		}
		return nil, nil
	}
	// Proxy-only / air-gapped mode (effective proxy sources exclude `direct` and no test meta mapper is set):
	// never make unauthorized outbound `?pb-get=1` connections to the module host; consult `ExistingPin.Provenance.Repo`
	// only after validating canonical HTTPS syntax and deterministic/GitLab path consistency.
	if req.ExistingPin != nil && !req.AllowPinUpdate && req.ExistingPin.Provenance.Repo != "" {
		orig, err := validateProvenanceOrigin(req.ModulePath, req.Version.String(), req.ExistingPin.Provenance.Repo, req.ExistingPin.Provenance.Subtree)
		if err != nil {
			return nil, err
		}
		return &orig, nil
	}
	return nil, nil
}

// Fetch resolves, verifies, caches, materializes, and returns `(artifact, extractedDir, lockPin, err)`.
func (c *Client) Fetch(ctx context.Context, req FetchRequest) (*FetchedArtifact, string, config.ModulePin, error) {
	if err := config.ValidateModulePath(req.ModulePath); err != nil {
		return nil, "", config.ModulePin{}, err
	}
	if !req.Version.IsValid() {
		return nil, "", config.ModulePin{}, fmt.Errorf("%w: invalid version %q", mod.ErrInvalidVersion, req.Version)
	}
	if req.ExistingPin != nil {
		if req.ExistingPin.Path != req.ModulePath || req.ExistingPin.Version != req.Version.String() {
			return nil, "", config.ModulePin{}, fmt.Errorf("existing pb.lock pin %s@%s does not match requested %s@%s",
				req.ExistingPin.Path, req.ExistingPin.Version, req.ModulePath, req.Version)
		}
	}

	// Fast path: if already pinned in `pb.lock` and cached locally (and not explicitly re-updating),
	// verify completely offline against `Cache.LoadVerified`!
	if req.ExistingPin != nil && !req.AllowPinUpdate {
		if art, dir, err := c.cache.LoadVerified(ctx, req.OriginalModulePath, *req.ExistingPin, c.trustConfig, c.trustedRoot, c.originalPathsForPin(*req.ExistingPin)...); err == nil {
			return art, dir, *req.ExistingPin, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			canUpgradeUnsigned := req.AllowProvenanceUpgrade &&
				(req.ExistingPin.Provenance.Type == "" || req.ExistingPin.Provenance.Type == config.ProvNone) &&
				errors.Is(err, ErrTrustPolicy)
			if !canUpgradeUnsigned {
				return nil, "", config.ModulePin{}, err
			}
		}
	}

	var fetched *FetchedArtifact
	triedRemote := false
	for _, src := range c.effectiveSources(req.ModulePath) {
		switch src.Kind {
		case ProxyOff:
			if triedRemote {
				return nil, "", config.ModulePin{}, fmt.Errorf("%w: %s@%s not found across configured proxy sources", ErrVersionNotFound, req.ModulePath, req.Version)
			}
			return nil, "", config.ModulePin{}, fmt.Errorf("%w: %s@%s is not in local cache and proxy=off", ErrProxyOff, req.ModulePath, req.Version)
		case ProxyHTTPS:
			triedRemote = true
			pc := newHTTPProxyClient(src.BaseURL, httpProxyOptions{
				HTTPClient: c.httpClient,
				TLSConfig:  c.tlsConfig,
				Netrc:      c.netrc,
			})
			knownOrigin, kErr := c.resolveProxyKnownOrigin(ctx, req)
			if kErr != nil {
				return nil, "", config.ModulePin{}, kErr
			}
			art, err := pc.FetchModule(ctx, proxyFetchRequest{
				ModulePath:         req.ModulePath,
				OriginalModulePath: req.OriginalModulePath,
				Version:            req.Version,
				KnownOrigin:        knownOrigin,
				TrustConfig:        c.trustConfig,
				TrustedRoot:        c.trustedRoot,
			})
			if errors.Is(err, errProxyNotFound) {
				continue
			}
			if err != nil {
				return nil, "", config.ModulePin{}, err
			}
			fetched = art
		case ProxyDirect:
			origin, err := c.discoverOrigin(ctx, req.ModulePath)
			if err != nil {
				return nil, "", config.ModulePin{}, err
			}
			rule, err := EvaluateModuleTrustRule(c.trustConfig, req.ModulePath, origin.CanonicalRepoURL)
			if err != nil {
				return nil, "", config.ModulePin{}, err
			}
			art, err := c.direct.FetchModule(ctx, DirectFetchRequest{
				ModulePath:         req.ModulePath,
				OriginalModulePath: req.OriginalModulePath,
				Version:            req.Version,
				Origin:             origin,
				TrustRule:          rule,
				TrustedRoot:        c.trustedRoot,
			})
			if err != nil {
				return nil, "", config.ModulePin{}, err
			}
			fetched = art
		}
		if fetched != nil {
			break
		}
	}
	if fetched == nil {
		return nil, "", config.ModulePin{}, fmt.Errorf("%w: %s@%s not found across configured proxy sources", ErrVersionNotFound, req.ModulePath, req.Version)
	}

	// Enforce existing `pb.lock` digest, modfile, and no-downgrade hold unless explicitly updating (`REQ-trust-no-downgrade`).
	if req.ExistingPin != nil && !req.AllowPinUpdate {
		if fetched.Digest != req.ExistingPin.Digest {
			return nil, "", config.ModulePin{}, fmt.Errorf("%w: %s@%s fetched digest %s != locked digest %s", mod.ErrDigestMismatch, req.ModulePath, req.Version, fetched.Digest, req.ExistingPin.Digest)
		}
		if fetched.ModfileHash != req.ExistingPin.Modfile {
			return nil, "", config.ModulePin{}, fmt.Errorf("%w: %s@%s fetched modfile %s != locked modfile %s", mod.ErrDigestMismatch, req.ModulePath, req.Version, fetched.ModfileHash, req.ExistingPin.Modfile)
		}
		if err := config.VerifyNoDowngrade(req.ExistingPin.Provenance, fetched.Provenance, req.ModulePath+"@"+req.Version.String()); err != nil {
			return nil, "", config.ModulePin{}, fmt.Errorf("%w: %v", ErrNoDowngrade, err)
		}
	}

	dirPath, err := c.cache.Store(fetched)
	if err != nil {
		return nil, "", config.ModulePin{}, err
	}
	pin := config.ModulePin{
		Path:       fetched.ModulePath,
		Version:    fetched.Version.String(),
		Digest:     fetched.Digest,
		Modfile:    fetched.ModfileHash,
		Provenance: fetched.Provenance,
	}
	return fetched, dirPath, pin, nil
}

// ReplacedOriginalPaths returns the sorted original module paths in `reps` that
// redirect to `pin.Path@pin.Version` via a module@version replacement.
func ReplacedOriginalPaths(reps map[string]mod.ResolvedReplace, pin config.ModulePin) []string {
	if len(reps) == 0 {
		return nil
	}
	var out []string
	for origPath, rr := range reps {
		if !rr.IsDir() && rr.Module == pin.Path && rr.Version.String() == pin.Version {
			out = append(out, origPath)
		}
	}
	slices.Sort(out)
	return out
}

func (c *Client) originalPathsForPin(pin config.ModulePin) []string {
	return ReplacedOriginalPaths(c.replacements, pin)
}

// VerifyLock verifies all cached module, ruleset, and plugin pins in `lf` offline against
// the active `TrustConfig` and `TrustedRoot` (`pb dep verify`, `REQ-mod-minimal-deps`, `REQ-trust-no-downgrade`).
func (c *Client) VerifyLock(ctx context.Context, lf *config.LockFile) error {
	if lf == nil {
		return nil
	}
	modByCoord := make(map[string]config.ModulePin, len(lf.Modules))
	for _, pin := range lf.Modules {
		modByCoord[pin.Path+"@"+pin.Version] = pin
		if _, _, err := c.cache.LoadVerified(ctx, "", pin, c.trustConfig, c.trustedRoot, c.originalPathsForPin(pin)...); err != nil {
			return fmt.Errorf("modules %s@%s: %w", pin.Path, pin.Version, err)
		}
	}
	for _, pin := range lf.Rulesets {
		if mp, dup := modByCoord[pin.Path+"@"+pin.Version]; dup {
			if err := config.VerifyNoDowngrade(mp.Provenance, pin.Provenance, pin.Path+"@"+pin.Version); err != nil {
				return fmt.Errorf("rulesets %s@%s: %w: %v", pin.Path, pin.Version, ErrNoDowngrade, err)
			}
			if err := config.VerifyNoDowngrade(pin.Provenance, mp.Provenance, pin.Path+"@"+pin.Version); err != nil {
				return fmt.Errorf("modules %s@%s: %w: %v", pin.Path, pin.Version, ErrNoDowngrade, err)
			}
		}
		if _, _, err := c.cache.LoadVerified(ctx, "", pin, c.trustConfig, c.trustedRoot, c.originalPathsForPin(pin)...); err != nil {
			return fmt.Errorf("rulesets %s@%s: %w", pin.Path, pin.Version, err)
		}
	}
	for _, ppin := range lf.Plugins {
		if err := VerifyLockedPluginPin(c.trustConfig, ppin); err != nil {
			return fmt.Errorf("plugins %s: %w", ppin.Ref, err)
		}
	}
	return nil
}

// CheckLockedBytes enforces `--locked` (`REQ-mod-proxy-protocol`) over pre-read
// regular-file or overlay bytes: fails with `ErrLockedDrift` if `!exists`, if
// `raw` is not valid `pb.lock` YAML, or if `raw` differs from the canonical
// serialization of `expected`.
func CheckLockedBytes(lockPath string, raw []byte, exists bool, expected *config.LockFile) error {
	if !exists {
		return fmt.Errorf("%w: %s does not exist (--locked requires an up-to-date lockfile)", ErrLockedDrift, lockPath)
	}
	if _, err := config.ParseLock(raw); err != nil {
		return fmt.Errorf("%w: invalid %s: %v", ErrLockedDrift, lockPath, err)
	}
	wantBytes, err := config.FormatLock(expected)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, wantBytes) {
		return fmt.Errorf("%w: %s is out of date (run `pb dep tidy` without --locked)", ErrLockedDrift, lockPath)
	}
	return nil
}

// CheckLockedFile enforces `--locked` (`REQ-mod-proxy-protocol`): fails with `ErrLockedDrift`
// if `lockPath` does not exist on disk as a regular file or differs from the canonical serialization of `expected`.
func CheckLockedFile(lockPath string, expected *config.LockFile) error {
	st, err := os.Lstat(lockPath)
	if err != nil {
		return fmt.Errorf("%w: reading %s: %v", ErrLockedDrift, lockPath, err)
	}
	if st.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s must be a regular file, not a symbolic link", ErrLockedDrift, lockPath)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrLockedDrift, lockPath)
	}
	diskBytes, err := os.ReadFile(lockPath)
	if err != nil {
		return fmt.Errorf("%w: reading %s: %v", ErrLockedDrift, lockPath, err)
	}
	return CheckLockedBytes(lockPath, diskBytes, true, expected)
}
