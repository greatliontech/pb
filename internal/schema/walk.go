package schema

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
)

// ScannedTree holds the `.proto` and `*.rules.yaml` files discovered under a scanned include root.
type ScannedTree struct {
	ProtoFiles    map[string][]byte
	ProtoHostPath map[string]string
	RuleFiles     map[string][]byte
	RuleHostPath  map[string]string
}

// ScanOptions configures `ScanModuleTree`.
type ScanOptions struct {
	Context             context.Context // optional cancellation context for filesystem walks
	RootSubdir          string
	DeclaredManifest    bool  // fail with mod.ErrNestedManifest on any nested pb.yaml / PB.YAML
	SkipNestedManifests bool  // when !DeclaredManifest, skip subdirectories containing pb.yaml
	ValidatePaths       bool  // enforce mod.ValidatePaths across all non-manifest regular files
	CollectProtos       bool  // populate ProtoFiles / ProtoHostPath (excluding embedded WKTs)
	SkipAtV             bool  // skip `@v` cache subdirectories
	AllowMissingDir     bool  // return empty ScannedTree if `<moduleDir>/<RootSubdir>` does not exist
	MaxFileBytes        int64 // optional per-file byte limit (0 = unlimited; oversized files are skipped)
	ModuleLabel         string
	Overlay             *Overlay
}

// ScanModuleTree walks `<moduleDir>/<opts.RootSubdir>` over `opts.Overlay` + disk,
// enforcing `.git`/`@v` exclusions, `pb.yaml`/`PB.YAML` boundary invariants, and
// optional `mod.ValidatePaths` checks (`REQ-mod-include-root`, `REQ-mod-archive-format`).
func ScanModuleTree(moduleDir string, opts ScanOptions) (*ScannedTree, string, error) {
	normRoot, err := config.ValidateRootSubdir(opts.RootSubdir)
	if err != nil {
		return nil, "", err
	}
	includeDir := moduleDir
	if normRoot != "." {
		includeDir = filepath.Join(moduleDir, filepath.FromSlash(normRoot))
	}
	if resolvedInc, rErr := config.EvalExistingPath(includeDir); rErr == nil {
		includeDir = resolvedInc
	} else if opts.AllowMissingDir && errors.Is(rErr, fs.ErrNotExist) && !opts.Overlay.HasOverlayFilesUnder(includeDir) {
		return &ScannedTree{
			ProtoFiles:    make(map[string][]byte),
			ProtoHostPath: make(map[string]string),
			RuleFiles:     make(map[string][]byte),
			RuleHostPath:  make(map[string]string),
		}, filepath.Clean(includeDir), nil
	}
	if opts.AllowMissingDir && !opts.Overlay.HasOverlayFilesUnder(includeDir) {
		if st, sErr := os.Stat(includeDir); errors.Is(sErr, fs.ErrNotExist) {
			return &ScannedTree{
				ProtoFiles:    make(map[string][]byte),
				ProtoHostPath: make(map[string]string),
				RuleFiles:     make(map[string][]byte),
				RuleHostPath:  make(map[string]string),
			}, filepath.Clean(includeDir), nil
		} else if sErr == nil && !st.IsDir() {
			return nil, "", fmt.Errorf("%s is not a directory", includeDir)
		}
	}

	shouldRead := func(relSlash string, info fs.FileInfo) bool {
		leaf := relSlash
		if idx := strings.LastIndexByte(relSlash, '/'); idx >= 0 {
			leaf = relSlash[idx+1:]
		}
		want := (opts.CollectProtos && config.IsProtoFileName(leaf) && !IsWellKnownImport(relSlash)) ||
			config.IsRuleFileName(leaf)
		if !want {
			return false
		}
		if opts.MaxFileBytes > 0 && info != nil && info.Size() > opts.MaxFileBytes {
			return false
		}
		return true
	}

	walked, err := opts.Overlay.WalkRegularFilesContext(opts.Context, includeDir, func(absSubdir, relSlash string) (bool, error) {
		base := filepath.Base(absSubdir)
		if base == ".git" || (opts.SkipAtV && base == "@v") {
			return true, nil
		}
		if strings.EqualFold(base, config.ManifestFileName) {
			if opts.DeclaredManifest {
				return false, fmt.Errorf("%w: directory %q inside %s collides with %s",
					mod.ErrNestedManifest, relSlash, includeDir, config.ManifestFileName)
			}
			if opts.SkipNestedManifests {
				return true, nil
			}
		}
		if opts.DeclaredManifest || opts.SkipNestedManifests {
			subManifest := filepath.Join(absSubdir, config.ManifestFileName)
			_, hasSub, subSym, sErr := opts.Overlay.ReadRegularFile(subManifest)
			if sErr != nil {
				return false, sErr
			}
			if hasSub || subSym {
				if opts.DeclaredManifest {
					lbl := cmp.Or(opts.ModuleLabel, includeDir)
					return false, fmt.Errorf("%w: nested %s at %q lies strictly inside %s (%s)",
						mod.ErrNestedManifest, config.ManifestFileName, relSlash+"/"+config.ManifestFileName, lbl, normRoot)
				}
				return true, nil
			}
		}
		return false, nil
	}, shouldRead)
	if err != nil {
		return nil, "", err
	}

	var relPaths []string
	protos := make(map[string][]byte)
	protoHosts := make(map[string]string)
	rules := make(map[string][]byte)
	ruleHosts := make(map[string]string)

	for relSlash, f := range walked {
		segs := strings.Split(relSlash, "/")
		leaf := segs[len(segs)-1]
		if strings.EqualFold(leaf, config.ManifestFileName) {
			if len(segs) == 1 && normRoot == "." {
				if leaf != config.ManifestFileName {
					return nil, "", fmt.Errorf("%w: manifest must be lowercase %s, got %q", mod.ErrArchiveEntry, config.ManifestFileName, leaf)
				}
				continue
			}
			if opts.DeclaredManifest {
				lbl := cmp.Or(opts.ModuleLabel, includeDir)
				return nil, "", fmt.Errorf("%w: nested %q inside %s (%s)", mod.ErrNestedManifest, relSlash, lbl, normRoot)
			}
			continue
		}
		if opts.ValidatePaths {
			relPaths = append(relPaths, relSlash)
		}
		switch {
		case opts.CollectProtos && config.IsProtoFileName(leaf):
			if IsWellKnownImport(relSlash) || (opts.MaxFileBytes > 0 && f.Data == nil) {
				continue
			}
			protos[relSlash] = f.Data
			protoHosts[relSlash] = f.HostPath
		case config.IsRuleFileName(leaf):
			if opts.MaxFileBytes > 0 && f.Data == nil {
				continue
			}
			rules[relSlash] = f.Data
			ruleHosts[relSlash] = f.HostPath
		}
	}
	if opts.ValidatePaths && len(relPaths) > 0 {
		if err := mod.ValidatePaths(relPaths); err != nil {
			if opts.ModuleLabel != "" {
				return nil, "", fmt.Errorf("%s: %w", opts.ModuleLabel, err)
			}
			return nil, "", err
		}
	}

	return &ScannedTree{
		ProtoFiles:    protos,
		ProtoHostPath: protoHosts,
		RuleFiles:     rules,
		RuleHostPath:  ruleHosts,
	}, includeDir, nil
}

// LocalDirOptions configures `ReadLocalDir`.
type LocalDirOptions struct {
	CollectProtos       bool
	ValidatePaths       bool
	StrictNestedOnMod   bool // enforce DeclaredManifest when a root pb.yaml exists with Module != "" (or when StrictNestedOnAnyManifest is set)
	StrictNestedAlways  bool // enforce DeclaredManifest whenever a root pb.yaml exists
	AllowMissingRootSub bool // allow `<dir>/<root>` to be absent (returning empty maps)
	Overlay             *Overlay
}

// LocalDirResult holds the resolved metadata and scanned tree of a local module or ruleset directory.
type LocalDirResult struct {
	ModuleDir    string
	IncludeDir   string
	Root         string
	HasManifest  bool
	DeclaredMod  string
	Requirements []mod.Requirement
	Tree         *ScannedTree
}

// ReadLocalDir inspects `absDir` for an optional `pb.yaml` (via `ParseExternalManifest`),
// resolves `<absDir>/<root>`, and scans its `.proto` and `*.rules.yaml` tree.
func ReadLocalDir(absDir string, opts LocalDirOptions) (*LocalDirResult, error) {
	resolvedDir, err := config.EvalExistingPath(absDir)
	if err != nil {
		if !(errors.Is(err, fs.ErrNotExist) && opts.Overlay.HasOverlayFilesUnder(absDir)) {
			return nil, err
		}
		resolvedDir = filepath.Clean(absDir)
	}
	st, err := os.Stat(resolvedDir)
	if err != nil {
		if !(errors.Is(err, fs.ErrNotExist) && opts.Overlay.HasOverlayFilesUnder(resolvedDir)) {
			return nil, err
		}
	} else if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", resolvedDir)
	}

	manifestPath := filepath.Join(resolvedDir, config.ManifestFileName)
	mb, hasManifest, isSym, err := opts.Overlay.ReadRegularFile(manifestPath)
	if err != nil {
		return nil, err
	}
	if isSym {
		return nil, fmt.Errorf("%w: %s must not be a symbolic link", config.ErrSymlinkTarget, manifestPath)
	}

	normRoot := "."
	var declaredMod string
	var reqs []mod.Requirement
	if hasManifest {
		ext, pErr := config.ParseExternalManifest(mb)
		if pErr != nil {
			return nil, pErr
		}
		normRoot = ext.Root
		declaredMod = ext.Module
		reqs, pErr = mod.DepsToRequirements(ext.Deps)
		if pErr != nil {
			return nil, pErr
		}
	}

	declaredBoundary := false
	if hasManifest {
		if opts.StrictNestedAlways || (opts.StrictNestedOnMod && declaredMod != "") {
			declaredBoundary = true
		}
	}

	tree, incDir, err := ScanModuleTree(resolvedDir, ScanOptions{
		RootSubdir:          normRoot,
		DeclaredManifest:    declaredBoundary,
		SkipNestedManifests: !declaredBoundary,
		ValidatePaths:       opts.ValidatePaths,
		CollectProtos:       opts.CollectProtos,
		SkipAtV:             true,
		AllowMissingDir:     opts.AllowMissingRootSub,
		Overlay:             opts.Overlay,
	})
	if err != nil {
		return nil, err
	}
	return &LocalDirResult{
		ModuleDir:    resolvedDir,
		IncludeDir:   incDir,
		Root:         normRoot,
		HasManifest:  hasManifest,
		DeclaredMod:  declaredMod,
		Requirements: reqs,
		Tree:         tree,
	}, nil
}

// ExtraRuleFile represents a standalone `*.rules.yaml` file discovered inside a module's
// `ModuleDir` outside `<ModuleDir>/<root>` and outside local ruleset directories already
// imported by `lint.rulesets` / `breaking.rulesets`.
type ExtraRuleFile struct {
	RelPath  string // forward-slash path relative to ModuleDir
	HostPath string // absolute host path
	BaseDir  string // `filepath.Dir(HostPath)` for resolving relative `./` imports
	Data     []byte
}

// DeclaredLocalRulesetDirs returns the deduplicated canonical directory paths of all local
// filesystem rulesets declared in `manifest.Lint.Rulesets` and `manifest.Breaking.Rulesets`
// (resolved relative to `manifestBaseDir`), excluding `includeDir` when non-empty.
func DeclaredLocalRulesetDirs(manifest *config.Manifest, manifestBaseDir, includeDir string) []string {
	if manifest == nil {
		return nil
	}
	incClean := ""
	if includeDir != "" {
		incClean = filepath.Clean(includeDir)
		if eval, err := config.EvalExistingPath(incClean); err == nil {
			incClean = eval
		}
	}
	var out []string
	seen := make(map[string]bool)
	note := func(imps []config.RulesetImport) {
		for _, imp := range imps {
			if !config.IsLocalOrAbsPath(imp.Path) {
				continue
			}
			absDir := imp.Path
			if !filepath.IsAbs(absDir) {
				absDir = filepath.Join(manifestBaseDir, filepath.FromSlash(imp.Path))
			}
			c := filepath.Clean(absDir)
			if eval, err := config.EvalExistingPath(c); err == nil {
				c = eval
			}
			if (incClean == "" || c != incClean) && !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	if manifest.Lint != nil {
		note(manifest.Lint.Rulesets)
	}
	if manifest.Breaking != nil {
		note(manifest.Breaking.Rulesets)
	}
	return out
}

// FilterRootRuleFiles returns copies of `ruleFiles` and `ruleHosts` omitting any `*.rules.yaml`
// file located inside one of `excludedDirs` (e.g. a nested local ruleset directory such as `./rules`
// when `root: .` is active so relative `./` imports resolve against `./rules` rather than `<ModuleDir>`).
func FilterRootRuleFiles(
	includeDir string,
	ruleFiles map[string][]byte,
	ruleHosts map[string]string,
	excludedDirs []string,
) (map[string][]byte, map[string]string) {
	if len(ruleFiles) == 0 || len(excludedDirs) == 0 {
		return ruleFiles, ruleHosts
	}
	sep := string(filepath.Separator)
	outBytes := make(map[string][]byte, len(ruleFiles))
	var outHosts map[string]string
	if ruleHosts != nil {
		outHosts = make(map[string]string, len(ruleHosts))
	}
	for rel, raw := range ruleFiles {
		var absRuleDir string
		if ruleHosts != nil && ruleHosts[rel] != "" {
			absRuleDir = filepath.Dir(ruleHosts[rel])
		} else {
			absRuleDir = filepath.Dir(filepath.Join(includeDir, filepath.FromSlash(rel)))
		}
		absRuleDir = filepath.Clean(absRuleDir)
		if eval, err := config.EvalExistingPath(absRuleDir); err == nil {
			absRuleDir = eval
		}
		skip := false
		for _, excl := range excludedDirs {
			if absRuleDir == excl || strings.HasPrefix(absRuleDir, excl+sep) {
				skip = true
				break
			}
		}
		if !skip {
			outBytes[rel] = raw
			if outHosts != nil {
				outHosts[rel] = ruleHosts[rel]
			}
		}
	}
	return outBytes, outHosts
}

// DiscoverExtraModuleRuleFiles discovers standalone `*.rules.yaml` files under `moduleDir`
// outside `includeDir` when `root != "."`, skipping `.git`, `@v`, nested `pb.yaml` directories,
// and local ruleset directories already covered by `manifest` (`REQ-mod-minimal-deps`, `REQ-rule-test-runner`).
func DiscoverExtraModuleRuleFiles(
	moduleDir string,
	includeDir string,
	manifest *config.Manifest,
	manifestBaseDir string,
	overlay *Overlay,
) ([]ExtraRuleFile, error) {
	modClean := filepath.Clean(moduleDir)
	if eval, err := config.EvalExistingPath(modClean); err == nil {
		modClean = eval
	}
	incClean := ""
	if includeDir != "" {
		incClean = filepath.Clean(includeDir)
		if eval, err := config.EvalExistingPath(incClean); err == nil {
			incClean = eval
		}
	}
	if incClean != "" && modClean == incClean {
		return nil, nil
	}

	coveredLocalDirs := make(map[string]bool)
	for _, d := range DeclaredLocalRulesetDirs(manifest, cmp.Or(manifestBaseDir, modClean), "") {
		coveredLocalDirs[d] = true
	}

	walked, err := overlay.WalkRegularFilesContext(context.Background(), modClean, func(absSubdir, _ string) (bool, error) {
		b := filepath.Base(absSubdir)
		if b == ".git" || b == "@v" {
			return true, nil
		}
		subClean := filepath.Clean(absSubdir)
		if eval, eErr := config.EvalExistingPath(subClean); eErr == nil {
			subClean = eval
		}
		if subClean == incClean || coveredLocalDirs[subClean] {
			return true, nil
		}
		subM := filepath.Join(absSubdir, config.ManifestFileName)
		_, hasSub, subSym, sErr := overlay.ReadRegularFile(subM)
		if sErr != nil {
			return false, sErr
		}
		return hasSub || subSym, nil
	}, func(relSlash string, _ fs.FileInfo) bool {
		return config.IsRuleFileName(relSlash)
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var out []ExtraRuleFile
	for _, rel := range slices.Sorted(maps.Keys(walked)) {
		if !config.IsRuleFileName(rel) {
			continue
		}
		of := walked[rel]
		out = append(out, ExtraRuleFile{
			RelPath:  rel,
			HostPath: of.HostPath,
			BaseDir:  filepath.Dir(of.HostPath),
			Data:     of.Data,
		})
	}
	return out, nil
}
