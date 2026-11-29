package pbtest

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
)

// Sandbox provides an isolated workspace root, module/plugin cache (`PBCACHE`),
// XDG cache/config directories, and convenience file/manifest helpers for both
// unit tests and rapid property/StateMachine runs.
type Sandbox struct {
	BaseDir   string
	WorkDir   string
	CacheDir  string
	ConfigDir string
	XDGDir    string
	Cache     *fetch.Cache
}

// NewSandbox creates a fresh isolated Sandbox rooted in a new temporary directory
// registered for cleanup on tb.
func NewSandbox(tb T) *Sandbox {
	markHelper(tb)
	baseDir, err := os.MkdirTemp("", "pbtest-*")
	if err != nil {
		tb.Fatalf("pbtest.NewSandbox: MkdirTemp: %v", err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(baseDir) })

	workDir := filepath.Join(baseDir, "work")
	cacheDir := filepath.Join(baseDir, "cache")
	cfgDir := filepath.Join(baseDir, "config")
	xdgDir := filepath.Join(baseDir, "xdg_cache")
	for _, d := range []string{workDir, cacheDir, cfgDir, xdgDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			tb.Fatalf("pbtest.NewSandbox: MkdirAll(%s): %v", d, err)
		}
	}
	mc, err := fetch.NewCache(cacheDir)
	if err != nil {
		tb.Fatalf("pbtest.NewSandbox: NewCache: %v", err)
	}
	return &Sandbox{
		BaseDir:   baseDir,
		WorkDir:   workDir,
		CacheDir:  cacheDir,
		ConfigDir: cfgDir,
		XDGDir:    xdgDir,
		Cache:     mc,
	}
}

// Path joins relSlash onto s.WorkDir.
func (s *Sandbox) Path(relSlash string) string {
	return filepath.Join(s.WorkDir, filepath.FromSlash(relSlash))
}

// EnvMap returns isolated environment variables suitable for CLI invocations.
func (s *Sandbox) EnvMap(extra ...map[string]string) map[string]string {
	out := map[string]string{
		"HOME":            s.BaseDir,
		"PBCACHE":         s.CacheDir,
		"XDG_CACHE_HOME":  s.XDGDir,
		"XDG_CONFIG_HOME": s.ConfigDir,
	}
	if gc := os.Getenv("GOCACHE"); gc != "" {
		out["GOCACHE"] = gc
	}
	for _, m := range extra {
		maps.Copy(out, m)
	}
	return out
}

// Getenv resolves isolated sandbox environment keys (`HOME`, `PBCACHE`, `XDG_CACHE_HOME`,
// `XDG_CONFIG_HOME`, `GOCACHE`) and returns "" for all other keys.
func (s *Sandbox) Getenv(key string) string {
	return s.EnvMap()[key]
}

// WriteFiles writes slash-keyed relative files under s.WorkDir.
func (s *Sandbox) WriteFiles(tb T, files map[string]string) {
	markHelper(tb)
	WriteFilesIn(tb, s.WorkDir, files)
}

// WriteFilesIn writes slash-keyed relative files under rootDir.
func WriteFilesIn(tb T, rootDir string, files map[string]string) {
	markHelper(tb)
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := config.WriteAtomicRegularFileMkdir(full, []byte(files[rel]), 0o644); err != nil {
			tb.Fatalf("pbtest.WriteFilesIn(%s): %v", full, err)
		}
	}
}

// WriteManifest formats m and writes `pb.yaml` at `<WorkDir>/<relDir>/pb.yaml`.
func (s *Sandbox) WriteManifest(tb T, relDir string, m *config.Manifest) {
	markHelper(tb)
	raw, err := config.FormatManifest(m)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.WriteManifest: FormatManifest: %v", err)
	}
	dest := filepath.Join(s.Path(relDir), config.ManifestFileName)
	if err := config.WriteAtomicRegularFileMkdir(dest, raw, 0o644); err != nil {
		tb.Fatalf("pbtest.Sandbox.WriteManifest(%s): %v", dest, err)
	}
}

// WriteWork formats wf and writes `pb.work` at `<WorkDir>/<relDir>/pb.work`.
func (s *Sandbox) WriteWork(tb T, relDir string, wf *config.WorkFile) {
	markHelper(tb)
	raw, err := config.FormatWork(wf)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.WriteWork: FormatWork: %v", err)
	}
	dest := filepath.Join(s.Path(relDir), config.WorkFileName)
	if err := config.WriteAtomicRegularFileMkdir(dest, raw, 0o644); err != nil {
		tb.Fatalf("pbtest.Sandbox.WriteWork(%s): %v", dest, err)
	}
}

// ReadManifest parses `<WorkDir>/<relDir>/pb.yaml`.
func (s *Sandbox) ReadManifest(tb T, relDir string) (*config.Manifest, []byte) {
	markHelper(tb)
	p := filepath.Join(s.Path(relDir), config.ManifestFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.ReadManifest(%s): %v", p, err)
	}
	m, err := config.ParseManifest(raw)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.ReadManifest(%s): ParseManifest: %v\n%s", p, err, raw)
	}
	return m, raw
}

// ReadWork parses `<WorkDir>/<relDir>/pb.work`.
func (s *Sandbox) ReadWork(tb T, relDir string) (*config.WorkFile, []byte) {
	markHelper(tb)
	p := filepath.Join(s.Path(relDir), config.WorkFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.ReadWork(%s): %v", p, err)
	}
	wf, err := config.ParseWork(raw)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.ReadWork(%s): ParseWork: %v\n%s", p, err, raw)
	}
	return wf, raw
}

// ReadLock parses `<WorkDir>/<relDir>/pb.lock`.
func (s *Sandbox) ReadLock(tb T, relDir string) (*config.LockFile, []byte) {
	markHelper(tb)
	p := filepath.Join(s.Path(relDir), config.LockFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.ReadLock(%s): %v", p, err)
	}
	lf, err := config.ParseLock(raw)
	if err != nil {
		tb.Fatalf("pbtest.Sandbox.ReadLock(%s): ParseLock: %v\n%s", p, err, raw)
	}
	return lf, raw
}

// AssertNoTempResidue fails tb if any `.pb-*` or `*.tmp` atomic-write residue
// exists anywhere under dir.
func AssertNoTempResidue(tb T, dir string) {
	markHelper(tb)
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		base := d.Name()
		if strings.HasPrefix(base, ".pb-") || strings.HasSuffix(base, ".tmp") {
			tb.Fatalf("unexpected temporary residue file left behind: %s", p)
		}
		return nil
	})
}
