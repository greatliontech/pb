package schema

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/provenance"
)

// WorldMode classifies the active schema entry world (`REQ-schema-worlds`).
type WorldMode uint8

const (
	ModeManifestFree WorldMode = iota + 1
	ModeStandalone
	ModeWorkspace
)

// SourceKind classifies how a ModuleSource participates in the source graph.
type SourceKind uint8

const (
	SourceOwned        SourceKind = iota + 1 // standalone root or pb.work use member
	SourceIncludeRoot                        // manifest-free -I root or target directory
	SourceLocalReplace                       // local directory replacement (`replace => ./dir`)
	SourceExternal                           // fetched/cached external module or module@version replacement
)

// ModuleSource holds one root/module's `.proto` and `*.rules.yaml` file set in the unified source graph.
type ModuleSource struct {
	Kind          SourceKind
	Module        string // declared module path, or "" for consumer manifests / -I roots
	Version       string // selected MVS version for external/replaced deps; "" for owned/include roots
	SourceModule  string // actual fetched module path for module@version replacements
	SourceVersion string // actual fetched version for module@version replacements
	Label         string // deterministic human-readable label for diagnostics
	RelDir        string // "." or workspace use subpath for owned members
	ModuleDir     string // absolute directory containing pb.yaml, -I root, or extracted cache .dir
	IncludeDir    string // absolute <ModuleDir>/<Root>
	Root          string // "." or clean relative subdirectory
	Synthesized   bool
	Manifest      *config.Manifest
	ProtoFiles    map[string][]byte // <Root>-relative '/' import path -> source bytes (never contains 14 WKTs)
	ProtoHostPath map[string]string // <Root>-relative '/' import path -> host/cache file path
	RuleFiles     map[string][]byte // <Root>-relative '/' path -> *.rules.yaml bytes
	RuleHostPath  map[string]string
}

// SortedProtos returns all non-WKT `.proto` import paths provided by `s` in lexical order.
func (s ModuleSource) SortedProtos() []string {
	return slices.Sorted(maps.Keys(s.ProtoFiles))
}

// IsOwned reports whether `s` is an owned module/consumer or manifest-free include root.
func (s ModuleSource) IsOwned() bool {
	return s.Kind == SourceOwned || s.Kind == SourceIncludeRoot
}

// IsReplaced reports whether `s` stands for a replaced dependency (`replace` directive).
func (s ModuleSource) IsReplaced() bool {
	if s.Kind == SourceLocalReplace {
		return true
	}
	return s.Kind == SourceExternal && s.SourceModule != "" &&
		(s.SourceModule != s.Module || s.SourceVersion != s.Version)
}

// World holds the resolved unified source graph (`REQ-schema-worlds`).
type World struct {
	Mode                   WorldMode
	WorkingDir             string
	RootDir                string // resolution root directory in standalone/workspace mode
	ActiveMember           string // "." or enclosing `use` member in workspace mode
	Work                   *config.WorkFile
	EffectiveTrust         *config.TrustConfig
	LockPath               string
	Lock                   *config.LockFile
	Sources                []ModuleSource
	Replacements           map[string]mod.ResolvedReplace
	BuildList              []mod.Requirement
	Edges                  []mod.Edge
	Unpinned               []mod.Requirement // populated in OfflineOnly mode when deps lack pb.lock/cache entries
	ProtectedDirs          []string          // owned workspace/module/include directories protected against export overwrite
	overlay                *Overlay          // immutable snapshot overlay layered over disk for this world
	hasExplicitIncludes    bool              // true when `-I` include roots were passed explicitly
	defaultManifestEntries []string          // explicit file targets when manifest-free mode omitted -I
}

// WorldOptions configures unified source-graph loading (`REQ-schema-worlds`).
type WorldOptions struct {
	WorkingDir        string               // defaults to os.Getwd()
	IncludeDirs       []string             // explicit `-I <dir>` roots; enters ModeManifestFree when non-empty
	ForceManifestFree bool                 // enter ModeManifestFree even when an ancestor holds pb.yaml/pb.work
	Targets           []string             // optional target args (used in manifest-free mode without -I)
	Overlay           *Overlay             // optional immutable editor snapshot overlay
	Cache             *fetch.Cache         // module cache (defaults to DefaultCacheDir when needed)
	Client            *fetch.Client        // optional pre-built fetch client
	ClientOptions     *fetch.ClientOptions // optional template options cloned per world with TrustConfig + Replacements
	TrustedRoot       *provenance.TrustedRoot
	Locked            bool // --locked: fail closed if pb.lock is missing or out of date
	OfflineOnly       bool // pb lsp mode: never fetch unpinned modules over network or mutate pb.lock
	SkipExternalDeps  bool // pb ls-files mode: load owned/include roots only without MVS/network
}

// DiscoverWithOverlay performs upward project discovery (`REQ-cfg-discovery`) over `overlay` + disk,
// delegating to `config.DiscoverWithReader` so disk and overlay discovery share one canonical implementation.
func DiscoverWithOverlay(startDir string, overlay *Overlay) (*config.ProjectLayout, bool, error) {
	return config.DiscoverWithReader(startDir, overlay.ReadRegularFile)
}

// LoadWorld builds the unified source graph across manifest-free (`-I` or target dir),
// standalone `pb.yaml`, or `pb.work` workspace modes (`REQ-schema-worlds`).
func LoadWorld(ctx context.Context, opts WorldOptions) (*World, error) {
	workDir := opts.WorkingDir
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		workDir = wd
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	absWorkDir, err = config.EvalExistingPath(absWorkDir)
	if err != nil {
		return nil, err
	}

	if len(opts.IncludeDirs) > 0 || opts.ForceManifestFree {
		return loadManifestFreeWorld(absWorkDir, opts)
	}

	layout, found, err := DiscoverWithOverlay(absWorkDir, opts.Overlay)
	if err != nil {
		return nil, err
	}
	if !found {
		return loadManifestFreeWorld(absWorkDir, opts)
	}
	return loadProjectWorld(ctx, absWorkDir, layout, opts)
}

func loadManifestFreeWorld(absWorkDir string, opts WorldOptions) (*World, error) {
	w := &World{
		Mode:                ModeManifestFree,
		WorkingDir:          absWorkDir,
		overlay:             opts.Overlay,
		hasExplicitIncludes: len(opts.IncludeDirs) > 0,
	}

	type rootSpec struct {
		absDir string
		label  string
	}
	var specs []rootSpec
	seenDirs := make(map[string]bool)
	addRoot := func(absDir, label string) {
		clean := filepath.Clean(absDir)
		if seenDirs[clean] {
			return
		}
		seenDirs[clean] = true
		specs = append(specs, rootSpec{absDir: clean, label: label})
	}

	if len(opts.IncludeDirs) > 0 {
		for _, rawInc := range opts.IncludeDirs {
			if strings.TrimSpace(rawInc) == "" {
				return nil, errors.New("schema: -I include directory must not be empty")
			}
			incAbs := rawInc
			if !filepath.IsAbs(incAbs) {
				incAbs = filepath.Join(absWorkDir, incAbs)
			}
			incAbs, err := config.EvalExistingPath(incAbs)
			if err != nil {
				return nil, fmt.Errorf("schema: -I %s: %w", rawInc, err)
			}
			st, stErr := os.Stat(incAbs)
			if stErr != nil {
				if !(errors.Is(stErr, fs.ErrNotExist) && opts.Overlay.HasOverlayFilesUnder(incAbs)) {
					return nil, fmt.Errorf("schema: -I %s: %w", rawInc, stErr)
				}
			} else if !st.IsDir() {
				return nil, fmt.Errorf("schema: -I %s is not a directory", rawInc)
			}
			addRoot(incAbs, "-I "+filepath.ToSlash(rawInc))
		}
	} else if len(opts.Targets) == 0 {
		// Manifest-free mode with -I omitted and no explicit targets: use WorkingDir directly (zero upward/downward guessing).
		addRoot(absWorkDir, ".")
	} else {
		// Manifest-free mode with -I omitted and explicit targets: use target directory directly (zero upward/downward guessing).
		var explicitProtoFiles []string
		for _, rawT := range opts.Targets {
			slashT := filepath.ToSlash(rawT)
			if IsWellKnownImport(slashT) {
				explicitProtoFiles = append(explicitProtoFiles, slashT)
				continue
			}
			tAbs := rawT
			if !filepath.IsAbs(tAbs) {
				tAbs = filepath.Join(absWorkDir, tAbs)
			}
			tFileClean, fErr := cleanAbsFilePath(tAbs)
			if fErr != nil {
				return nil, fmt.Errorf("schema: target %s: %w", rawT, fErr)
			}
			if exists, _ := opts.Overlay.RegularFileExists(tFileClean); exists || strings.HasSuffix(tFileClean, ".proto") {
				if !exists {
					if st, err := os.Stat(tFileClean); err == nil && st.IsDir() {
						dirClean, _ := config.EvalExistingPath(tFileClean)
						addRoot(dirClean, filepath.ToSlash(rawT))
						continue
					}
					return nil, fmt.Errorf("schema: target %s: %w", rawT, fs.ErrNotExist)
				}
				dirAbs := filepath.Dir(tFileClean)
				label := "."
				if rel, rErr := filepath.Rel(absWorkDir, dirAbs); rErr == nil {
					label = filepath.ToSlash(rel)
				}
				addRoot(dirAbs, label)
				explicitProtoFiles = append(explicitProtoFiles, tFileClean)
				continue
			}
			tDirClean, dErr := config.EvalExistingPath(tAbs)
			if dErr != nil {
				return nil, fmt.Errorf("schema: target %s: %w", rawT, dErr)
			}
			st, stErr := os.Stat(tDirClean)
			if stErr != nil {
				if !(errors.Is(stErr, fs.ErrNotExist) && opts.Overlay.HasOverlayFilesUnder(tDirClean)) {
					return nil, fmt.Errorf("schema: target %s: %w", rawT, stErr)
				}
			} else if !st.IsDir() {
				return nil, fmt.Errorf("schema: target %s is not a directory or .proto file", rawT)
			}
			addRoot(tDirClean, filepath.ToSlash(rawT))
		}
		if len(specs) == 0 {
			addRoot(absWorkDir, ".")
		}
		w.defaultManifestEntries = explicitProtoFiles
	}

	for _, sp := range specs {
		src, err := loadIncludeRootSource(sp.absDir, sp.label, opts.Overlay)
		if err != nil {
			return nil, err
		}
		w.Sources = append(w.Sources, src)
		w.ProtectedDirs = append(w.ProtectedDirs, sp.absDir)
	}
	return w, nil
}

func loadIncludeRootSource(absDir, label string, overlay *Overlay) (ModuleSource, error) {
	walked, err := overlay.WalkRegularFiles(absDir, func(_, relSlash string) (bool, error) {
		base := filepath.Base(filepath.FromSlash(relSlash))
		if base == ".git" || base == "@v" {
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return ModuleSource{}, err
	}
	protos := make(map[string][]byte)
	protoHosts := make(map[string]string)
	rules := make(map[string][]byte)
	ruleHosts := make(map[string]string)
	for relSlash, f := range walked {
		switch {
		case strings.HasSuffix(relSlash, ".proto") && len(filepath.Base(relSlash)) > len(".proto"):
			if IsWellKnownImport(relSlash) {
				continue // `REQ-schema-wkt-authority`: embedded WKTs cannot be shadowed or rendered ambiguous
			}
			protos[relSlash] = f.Data
			protoHosts[relSlash] = f.HostPath
		case strings.HasSuffix(relSlash, ".rules.yaml") && len(filepath.Base(relSlash)) > len(".rules.yaml"):
			rules[relSlash] = f.Data
			ruleHosts[relSlash] = f.HostPath
		}
	}
	return ModuleSource{
		Kind:          SourceIncludeRoot,
		Label:         label,
		ModuleDir:     absDir,
		IncludeDir:    absDir,
		Root:          ".",
		ProtoFiles:    protos,
		ProtoHostPath: protoHosts,
		RuleFiles:     rules,
		RuleHostPath:  ruleHosts,
	}, nil
}

func loadOwnedModuleSource(moduleDir, relDir string, m *config.Manifest, overlay *Overlay) (ModuleSource, error) {
	normRoot, err := config.ValidateRootSubdir(m.Root)
	if err != nil {
		return ModuleSource{}, err
	}
	includeDir := moduleDir
	if normRoot != "." {
		includeDir = filepath.Join(moduleDir, filepath.FromSlash(normRoot))
	}
	if resolvedMod, rErr := config.EvalExistingPath(moduleDir); rErr == nil {
		moduleDir = resolvedMod
	}
	if resolvedInc, rErr := config.EvalExistingPath(includeDir); rErr == nil {
		includeDir = resolvedInc
	}

	isDeclaredModule := m.Module != ""
	walked, err := overlay.WalkRegularFiles(includeDir, func(absSubdir, relSlash string) (bool, error) {
		base := filepath.Base(absSubdir)
		if base == ".git" || base == "@v" {
			return true, nil
		}
		if strings.EqualFold(base, config.ManifestFileName) {
			if isDeclaredModule {
				return false, fmt.Errorf("%w: directory %q inside %s collides with %s",
					mod.ErrNestedManifest, relSlash, includeDir, config.ManifestFileName)
			}
			return true, nil
		}
		subManifest := filepath.Join(absSubdir, config.ManifestFileName)
		_, hasSub, subSym, sErr := overlay.ReadRegularFile(subManifest)
		if sErr != nil {
			return false, sErr
		}
		if hasSub || subSym {
			if isDeclaredModule {
				return false, fmt.Errorf("%w: nested %s at %q lies strictly inside module %s root (%s)",
					mod.ErrNestedManifest, config.ManifestFileName, relSlash+"/"+config.ManifestFileName, m.Module, normRoot)
			}
			// Consumer manifest without `module`: skip nested module directories (e.g. sibling `pb.work` `use` members).
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return ModuleSource{}, err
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
					return ModuleSource{}, fmt.Errorf("%w: manifest must be lowercase %s, got %q", mod.ErrArchiveEntry, config.ManifestFileName, leaf)
				}
				continue
			}
			if isDeclaredModule {
				return ModuleSource{}, fmt.Errorf("%w: nested %q inside module %s root (%s)", mod.ErrNestedManifest, relSlash, m.Module, normRoot)
			}
			continue
		}
		if isDeclaredModule {
			relPaths = append(relPaths, relSlash)
		}
		switch {
		case strings.HasSuffix(leaf, ".proto") && len(leaf) > len(".proto"):
			if !isDeclaredModule || IsWellKnownImport(relSlash) {
				continue
			}
			protos[relSlash] = f.Data
			protoHosts[relSlash] = f.HostPath
		case strings.HasSuffix(leaf, ".rules.yaml") && len(leaf) > len(".rules.yaml"):
			rules[relSlash] = f.Data
			ruleHosts[relSlash] = f.HostPath
		}
	}
	if isDeclaredModule && len(relPaths) > 0 {
		if err := mod.ValidatePaths(relPaths); err != nil {
			return ModuleSource{}, fmt.Errorf("module %s: %w", m.Module, err)
		}
	}

	label := m.Module
	if label == "" {
		label = relDir
	}
	return ModuleSource{
		Kind:          SourceOwned,
		Module:        m.Module,
		Label:         label,
		RelDir:        relDir,
		ModuleDir:     moduleDir,
		IncludeDir:    includeDir,
		Root:          normRoot,
		Manifest:      m,
		ProtoFiles:    protos,
		ProtoHostPath: protoHosts,
		RuleFiles:     rules,
		RuleHostPath:  ruleHosts,
	}, nil
}

func loadLocalReplacedSource(modPath, verStr string, rr mod.ResolvedReplace, overlay *Overlay) (ModuleSource, []mod.Requirement, error) {
	absReplaceDir, err := config.EvalExistingPath(rr.AbsDir)
	if err != nil {
		return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, err)
	}
	st, err := os.Stat(absReplaceDir)
	if err != nil {
		if !(errors.Is(err, fs.ErrNotExist) && overlay.HasOverlayFilesUnder(absReplaceDir)) {
			return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, err)
		}
	} else if !st.IsDir() {
		return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %s is not a directory", modPath, rr.RawDir, absReplaceDir)
	}

	manifestPath := filepath.Join(absReplaceDir, config.ManifestFileName)
	mb, hasManifest, isSym, err := overlay.ReadRegularFile(manifestPath)
	if err != nil {
		return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, err)
	}
	if isSym {
		return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %s must not be a symbolic link", modPath, rr.RawDir, config.ManifestFileName)
	}

	normRoot := "."
	synthesized := !hasManifest
	var reqs []mod.Requirement
	if hasManifest {
		ext, pErr := config.ParseExternalManifest(mb)
		if pErr != nil {
			return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, pErr)
		}
		normRoot = ext.Root
		reqs, pErr = parseDepsMapToRequirements(ext.Deps)
		if pErr != nil {
			return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, pErr)
		}
	}

	includeDir := absReplaceDir
	if normRoot != "." {
		includeDir = filepath.Join(absReplaceDir, filepath.FromSlash(normRoot))
		if resolvedInc, rErr := config.EvalExistingPath(includeDir); rErr == nil {
			includeDir = resolvedInc
		}
	}
	walked, err := overlay.WalkRegularFiles(includeDir, func(absSubdir, relSlash string) (bool, error) {
		base := filepath.Base(absSubdir)
		if base == ".git" || base == "@v" {
			return true, nil
		}
		subM := filepath.Join(absSubdir, config.ManifestFileName)
		_, hasSub, subSym, sErr := overlay.ReadRegularFile(subM)
		if sErr != nil {
			return false, sErr
		}
		if hasSub || subSym {
			if hasManifest {
				return false, fmt.Errorf("%w: nested %s inside replaced module %s (%s)", mod.ErrNestedManifest, relSlash+"/"+config.ManifestFileName, modPath, rr.RawDir)
			}
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return ModuleSource{}, nil, err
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
				continue
			}
			if hasManifest {
				return ModuleSource{}, nil, fmt.Errorf("%w: nested %q inside replaced module %s", mod.ErrNestedManifest, relSlash, modPath)
			}
			continue
		}
		relPaths = append(relPaths, relSlash)
		switch {
		case strings.HasSuffix(leaf, ".proto") && len(leaf) > len(".proto"):
			if IsWellKnownImport(relSlash) {
				continue
			}
			protos[relSlash] = f.Data
			protoHosts[relSlash] = f.HostPath
		case strings.HasSuffix(leaf, ".rules.yaml") && len(leaf) > len(".rules.yaml"):
			rules[relSlash] = f.Data
			ruleHosts[relSlash] = f.HostPath
		}
	}
	if len(relPaths) > 0 {
		if err := mod.ValidatePaths(relPaths); err != nil {
			return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, err)
		}
	}

	label := modPath + "@" + verStr + " => " + rr.RawDir
	if verStr == "" {
		label = modPath + " => " + rr.RawDir
	}
	return ModuleSource{
		Kind:          SourceLocalReplace,
		Module:        modPath,
		Version:       verStr,
		Label:         label,
		ModuleDir:     absReplaceDir,
		IncludeDir:    includeDir,
		Root:          normRoot,
		Synthesized:   synthesized,
		ProtoFiles:    protos,
		ProtoHostPath: protoHosts,
		RuleFiles:     rules,
		RuleHostPath:  ruleHosts,
	}, reqs, nil
}

func parseDepsMapToRequirements(deps map[string]string) ([]mod.Requirement, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	out := make([]mod.Requirement, 0, len(deps))
	for p, vs := range deps {
		v, err := mod.ParseVersion(vs)
		if err != nil {
			return nil, fmt.Errorf("deps[%s]: %w", p, err)
		}
		out = append(out, mod.Requirement{Path: p, Version: v})
	}
	slices.SortFunc(out, func(a, b mod.Requirement) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func loadProjectWorld(ctx context.Context, absWorkDir string, layout *config.ProjectLayout, opts WorldOptions) (*World, error) {
	mode := ModeStandalone
	members := layout.Members
	if layout.Mode == config.ModeWorkspace {
		mode = ModeWorkspace
	} else {
		members = []config.MemberManifest{{UseDir: ".", Manifest: layout.RootManifest}}
	}

	replacements, err := mod.ComposeReplacements(layout.RootDir, layout.Work, members)
	if err != nil {
		return nil, err
	}

	w := &World{
		Mode:           mode,
		WorkingDir:     absWorkDir,
		RootDir:        layout.RootDir,
		ActiveMember:   layout.ActiveMember,
		Work:           layout.Work,
		EffectiveTrust: layout.EffectiveTrust,
		LockPath:       layout.LockPath,
		Replacements:   replacements,
		ProtectedDirs:  []string{layout.RootDir},
		overlay:        opts.Overlay,
	}
	addProtected := func(dir string) {
		clean := filepath.Clean(dir)
		if !slices.Contains(w.ProtectedDirs, clean) {
			w.ProtectedDirs = append(w.ProtectedDirs, clean)
		}
	}

	ownedModules := make(map[string]bool, len(members))
	var rootModules []mod.RootModule

	for _, mm := range members {
		memberDir := filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir))
		src, lErr := loadOwnedModuleSource(memberDir, mm.UseDir, mm.Manifest, opts.Overlay)
		if lErr != nil {
			return nil, lErr
		}
		w.Sources = append(w.Sources, src)
		addProtected(src.ModuleDir)
		addProtected(src.IncludeDir)
		if mm.Manifest.Module != "" {
			ownedModules[mm.Manifest.Module] = true
		}
		reqs, rErr := parseDepsMapToRequirements(mm.Manifest.Deps)
		if rErr != nil {
			return nil, fmt.Errorf("member %s: %w", mm.UseDir, rErr)
		}
		ownerName := mm.Manifest.Module
		if ownerName == "" {
			ownerName = mm.UseDir
		}
		rootModules = append(rootModules, mod.RootModule{
			Name:         ownerName,
			Requirements: reqs,
		})
	}

	if opts.SkipExternalDeps {
		return w, nil
	}

	// Read existing pb.lock if present.
	var existingLock *config.LockFile
	lockPinsByKey := make(map[string]config.ModulePin)
	lockRaw, hasLock, lockSym, err := opts.Overlay.ReadRegularFile(layout.LockPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", layout.LockPath, err)
	}
	if lockSym {
		return nil, fmt.Errorf("%s must be a regular file, not a symbolic link", layout.LockPath)
	}
	if hasLock {
		lf, pErr := config.ParseLock(lockRaw)
		if pErr != nil {
			if opts.Locked {
				return nil, fmt.Errorf("%w: %v", fetch.ErrLockedDrift, pErr)
			}
			return nil, pErr
		}
		existingLock = lf
		for _, pin := range lf.Modules {
			lockPinsByKey[pin.Path+"@"+pin.Version] = pin
		}
	}

	hasAnyRootDeps := false
	for _, rm := range rootModules {
		for _, r := range rm.Requirements {
			if !ownedModules[r.Path] {
				hasAnyRootDeps = true
				break
			}
		}
	}
	if !hasAnyRootDeps {
		expected := &config.LockFile{Version: 1}
		if existingLock != nil {
			expected.Rulesets = existingLock.Rulesets
			expected.Plugins = existingLock.Plugins
		}
		if opts.Locked {
			if err := checkLockedBytes(layout.LockPath, lockRaw, hasLock, expected); err != nil {
				return nil, err
			}
		}
		w.Lock = expected
		return w, nil
	}

	cache := opts.Cache
	client := opts.Client
	tr := opts.TrustedRoot
	if tr == nil {
		tr, err = fetch.EmbeddedTrustedRoot()
		if err != nil {
			return nil, err
		}
	}
	ensureCache := func() (*fetch.Cache, error) {
		if cache != nil {
			return cache, nil
		}
		defDir, dErr := fetch.DefaultCacheDir(runtime.GOOS, os.Getenv)
		if dErr != nil {
			return nil, dErr
		}
		c, cErr := fetch.NewCache(defDir)
		if cErr != nil {
			return nil, cErr
		}
		cache = c
		return cache, nil
	}
	ensureClient := func() (*fetch.Client, error) {
		if client != nil {
			return client, nil
		}
		c, cErr := ensureCache()
		if cErr != nil {
			return nil, cErr
		}
		var co fetch.ClientOptions
		if opts.ClientOptions != nil {
			co = *opts.ClientOptions
		}
		co.Cache = c
		if co.TrustedRoot == nil {
			co.TrustedRoot = tr
		}
		if co.TrustConfig == nil {
			co.TrustConfig = layout.EffectiveTrust
		}
		if co.Replacements == nil {
			co.Replacements = replacements
		}
		cl, nErr := fetch.NewClient(co)
		if nErr != nil {
			return nil, nErr
		}
		client = cl
		return client, nil
	}

	type cachedNode struct {
		src  ModuleSource
		reqs []mod.Requirement
		pin  *config.ModulePin
	}
	memo := make(map[string]cachedNode)
	unpinnedSeen := make(map[string]bool)

	loadNode := func(modPath string, ver mod.Version) (cachedNode, error) {
		key := modPath + "@" + ver.String()
		if hit, ok := memo[key]; ok {
			return hit, nil
		}

		if rr, replaced := replacements[modPath]; replaced {
			if rr.IsDir() {
				src, reqs, lErr := loadLocalReplacedSource(modPath, ver.String(), rr, opts.Overlay)
				if lErr != nil {
					return cachedNode{}, lErr
				}
				cn := cachedNode{src: src, reqs: reqs}
				memo[key] = cn
				return cn, nil
			}
			// `module@version` replacement (`REQ-mod-replacements`).
			fetchKey := rr.Module + "@" + rr.Version.String()
			var existingPin *config.ModulePin
			if p, ok := lockPinsByKey[fetchKey]; ok {
				pCopy := p
				existingPin = &pCopy
			}
			if opts.Locked && existingPin == nil {
				return cachedNode{}, fmt.Errorf("%w: %s (replacing %s@%s) is missing from %s",
					fetch.ErrLockedDrift, fetchKey, modPath, ver, layout.LockPath)
			}
			if opts.OfflineOnly {
				if existingPin == nil {
					if !unpinnedSeen[fetchKey] {
						unpinnedSeen[fetchKey] = true
						w.Unpinned = append(w.Unpinned, mod.Requirement{Path: rr.Module, Version: rr.Version})
					}
					return cachedNode{}, nil
				}
				c, cErr := ensureCache()
				if cErr != nil {
					return cachedNode{}, cErr
				}
				art, dir, lErr := c.LoadVerified(ctx, modPath, *existingPin, layout.EffectiveTrust, tr, extraOriginalPaths(replacements, *existingPin)...)
				if errors.Is(lErr, os.ErrNotExist) {
					if !unpinnedSeen[fetchKey] {
						unpinnedSeen[fetchKey] = true
						w.Unpinned = append(w.Unpinned, mod.Requirement{Path: rr.Module, Version: rr.Version})
					}
					return cachedNode{}, nil
				}
				if lErr != nil {
					return cachedNode{}, lErr
				}
				src, reqs, uErr := buildExternalModuleSource(modPath, ver.String(), rr.Module, rr.Version.String(), art, dir)
				if uErr != nil {
					return cachedNode{}, uErr
				}
				pinCopy := *existingPin
				cn := cachedNode{src: src, reqs: reqs, pin: &pinCopy}
				memo[key] = cn
				return cn, nil
			}

			cl, clErr := ensureClient()
			if clErr != nil {
				return cachedNode{}, clErr
			}
			art, dir, pin, fErr := cl.Fetch(ctx, fetch.FetchRequest{
				ModulePath:         rr.Module,
				OriginalModulePath: modPath,
				Version:            rr.Version,
				ExistingPin:        existingPin,
			})
			if fErr != nil {
				return cachedNode{}, fErr
			}
			src, reqs, uErr := buildExternalModuleSource(modPath, ver.String(), rr.Module, rr.Version.String(), art, dir)
			if uErr != nil {
				return cachedNode{}, uErr
			}
			cn := cachedNode{src: src, reqs: reqs, pin: &pin}
			memo[key] = cn
			return cn, nil
		}

		// Standard unreplaced external module.
		var existingPin *config.ModulePin
		if p, ok := lockPinsByKey[key]; ok {
			pCopy := p
			existingPin = &pCopy
		}
		if opts.Locked && existingPin == nil {
			return cachedNode{}, fmt.Errorf("%w: %s is missing from %s", fetch.ErrLockedDrift, key, layout.LockPath)
		}
		if opts.OfflineOnly {
			if existingPin == nil {
				if !unpinnedSeen[key] {
					unpinnedSeen[key] = true
					w.Unpinned = append(w.Unpinned, mod.Requirement{Path: modPath, Version: ver})
				}
				return cachedNode{}, nil
			}
			c, cErr := ensureCache()
			if cErr != nil {
				return cachedNode{}, cErr
			}
			art, dir, lErr := c.LoadVerified(ctx, "", *existingPin, layout.EffectiveTrust, tr, extraOriginalPaths(replacements, *existingPin)...)
			if errors.Is(lErr, os.ErrNotExist) {
				if !unpinnedSeen[key] {
					unpinnedSeen[key] = true
					w.Unpinned = append(w.Unpinned, mod.Requirement{Path: modPath, Version: ver})
				}
				return cachedNode{}, nil
			}
			if lErr != nil {
				return cachedNode{}, lErr
			}
			src, reqs, uErr := buildExternalModuleSource(modPath, ver.String(), modPath, ver.String(), art, dir)
			if uErr != nil {
				return cachedNode{}, uErr
			}
			pinCopy := *existingPin
			cn := cachedNode{src: src, reqs: reqs, pin: &pinCopy}
			memo[key] = cn
			return cn, nil
		}

		cl, clErr := ensureClient()
		if clErr != nil {
			return cachedNode{}, clErr
		}
		art, dir, pin, fErr := cl.Fetch(ctx, fetch.FetchRequest{
			ModulePath:  modPath,
			Version:     ver,
			ExistingPin: existingPin,
		})
		if fErr != nil {
			return cachedNode{}, fErr
		}
		src, reqs, uErr := buildExternalModuleSource(modPath, ver.String(), modPath, ver.String(), art, dir)
		if uErr != nil {
			return cachedNode{}, uErr
		}
		cn := cachedNode{src: src, reqs: reqs, pin: &pin}
		memo[key] = cn
		return cn, nil
	}

	buildList, edges, err := mod.BuildList(rootModules, ownedModules, func(p string, v mod.Version) ([]mod.Requirement, error) {
		cn, lErr := loadNode(p, v)
		if lErr != nil {
			return nil, lErr
		}
		return cn.reqs, nil
	})
	if err != nil {
		return nil, err
	}
	w.BuildList = buildList
	w.Edges = edges

	pinsByCoord := make(map[string]config.ModulePin)
	for _, r := range buildList {
		cn, lErr := loadNode(r.Path, r.Version)
		if lErr != nil {
			return nil, lErr
		}
		if cn.src.Module != "" {
			w.Sources = append(w.Sources, cn.src)
		}
		if cn.pin != nil {
			pinsByCoord[cn.pin.Path+"@"+cn.pin.Version] = *cn.pin
		}
	}

	sortedPins := make([]config.ModulePin, 0, len(pinsByCoord))
	for _, pin := range pinsByCoord {
		sortedPins = append(sortedPins, pin)
	}
	slices.SortFunc(sortedPins, func(a, b config.ModulePin) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Version, b.Version)
	})

	expectedLock := &config.LockFile{
		Version: 1,
		Modules: sortedPins,
	}
	if existingLock != nil {
		expectedLock.Rulesets = existingLock.Rulesets
		expectedLock.Plugins = existingLock.Plugins
	}
	if opts.Locked {
		if err := checkLockedBytes(layout.LockPath, lockRaw, hasLock, expectedLock); err != nil {
			return nil, err
		}
	}
	w.Lock = expectedLock
	return w, nil
}

func checkLockedBytes(lockPath string, lockRaw []byte, hasLock bool, expected *config.LockFile) error {
	if !hasLock {
		return fmt.Errorf("%w: %s does not exist (--locked requires an up-to-date lockfile)", fetch.ErrLockedDrift, lockPath)
	}
	wantBytes, err := config.FormatLock(expected)
	if err != nil {
		return err
	}
	if !bytes.Equal(lockRaw, wantBytes) {
		return fmt.Errorf("%w: %s is out of date (--locked forbids lockfile drift)", fetch.ErrLockedDrift, lockPath)
	}
	return nil
}

func extraOriginalPaths(reps map[string]mod.ResolvedReplace, pin config.ModulePin) []string {
	var out []string
	for orig, rr := range reps {
		if !rr.IsDir() && rr.Module == pin.Path && rr.Version.String() == pin.Version {
			out = append(out, orig)
		}
	}
	slices.Sort(out)
	return out
}

func buildExternalModuleSource(
	modPath, verStr, srcModPath, srcVerStr string,
	art *fetch.FetchedArtifact,
	extractedDir string,
) (ModuleSource, []mod.Requirement, error) {
	regFiles, err := mod.ZipRegularFiles(bytes.NewReader(art.ZipBytes), int64(len(art.ZipBytes)))
	if err != nil {
		return ModuleSource{}, nil, err
	}
	normRoot := art.Root
	if normRoot == "" {
		normRoot = "."
	}
	includeDir := extractedDir
	if normRoot != "." {
		includeDir = filepath.Join(extractedDir, filepath.FromSlash(normRoot))
	}

	protos := make(map[string][]byte)
	protoHosts := make(map[string]string)
	rules := make(map[string][]byte)
	ruleHosts := make(map[string]string)

	for zipPath, data := range regFiles {
		if zipPath == config.ManifestFileName {
			continue
		}
		relSlash := zipPath
		if normRoot != "." {
			cut, ok := strings.CutPrefix(zipPath, normRoot+"/")
			if !ok || cut == "" {
				continue
			}
			relSlash = cut
		}
		hostPath := filepath.Join(extractedDir, filepath.FromSlash(zipPath))
		leaf := filepath.Base(zipPath)
		switch {
		case strings.HasSuffix(leaf, ".proto") && len(leaf) > len(".proto"):
			if IsWellKnownImport(relSlash) {
				continue
			}
			protos[relSlash] = data
			protoHosts[relSlash] = hostPath
		case strings.HasSuffix(leaf, ".rules.yaml") && len(leaf) > len(".rules.yaml"):
			rules[relSlash] = data
			ruleHosts[relSlash] = hostPath
		}
	}

	reqs, err := parseDepsMapToRequirements(art.Deps)
	if err != nil {
		return ModuleSource{}, nil, err
	}

	label := modPath + "@" + verStr
	if srcModPath != modPath || srcVerStr != verStr {
		label = modPath + "@" + verStr + " => " + srcModPath + "@" + srcVerStr
	}
	return ModuleSource{
		Kind:          SourceExternal,
		Module:        modPath,
		Version:       verStr,
		SourceModule:  srcModPath,
		SourceVersion: srcVerStr,
		Label:         label,
		ModuleDir:     extractedDir,
		IncludeDir:    includeDir,
		Root:          normRoot,
		Synthesized:   !art.HasModfile,
		ProtoFiles:    protos,
		ProtoHostPath: protoHosts,
		RuleFiles:     rules,
		RuleHostPath:  ruleHosts,
	}, reqs, nil
}

type selectedTarget struct {
	importPath string
	hostPath   string // empty for embedded WKTs
}

// SelectEntries resolves target arguments (or the active world's default targets per `REQ-cli-default-targets`)
// into deterministic `.proto` import paths.
func (w *World) SelectEntries(targets []string) ([]string, error) {
	sel, err := w.selectTargets(targets, false)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(sel))
	seen := make(map[string]bool, len(sel))
	for _, st := range sel {
		if !seen[st.importPath] {
			seen[st.importPath] = true
			out = append(out, st.importPath)
		}
	}
	return out, nil
}

// SelectOwnedHostPaths resolves target arguments (or the active world's default targets)
// directly to owned/include host `.proto` file paths (`REQ-schema-ls-files`), without
// round-tripping through bare import-path strings across untargeted roots.
func (w *World) SelectOwnedHostPaths(targets []string) ([]string, error) {
	sel, err := w.selectTargets(targets, true)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(sel))
	seen := make(map[string]bool, len(sel))
	for _, st := range sel {
		if st.hostPath != "" && !seen[st.hostPath] {
			seen[st.hostPath] = true
			out = append(out, st.hostPath)
		}
	}
	return out, nil
}

func (w *World) selectTargets(targets []string, ownedOnly bool) ([]selectedTarget, error) {
	implicitManifestDot := false
	if len(targets) == 0 {
		if w.Mode == ModeManifestFree {
			if len(w.defaultManifestEntries) > 0 {
				return w.mapExplicitHostOrWKTEntries(w.defaultManifestEntries, ownedOnly)
			}
			if w.hasExplicitIncludes {
				// `REQ-cli-default-targets`: absent explicit target args, target `.` under `-I` in manifest-free mode.
				targets = []string{"."}
				implicitManifestDot = true
			}
		}
		if len(targets) == 0 {
			var out []selectedTarget
			seenHost := make(map[string]bool)
			for _, s := range w.activeOwnedSources() {
				for _, p := range s.SortedProtos() {
					hp := filepath.Clean(s.ProtoHostPath[p])
					if !seenHost[hp] {
						seenHost[hp] = true
						out = append(out, selectedTarget{importPath: p, hostPath: hp})
					}
				}
			}
			return out, nil
		}
	}

	var out []selectedTarget
	seenHost := make(map[string]bool)
	seenImp := make(map[string]bool)

	addTarget := func(imp, hp string) {
		if hp != "" {
			cleanHP := filepath.Clean(hp)
			if seenHost[cleanHP] {
				return
			}
			seenHost[cleanHP] = true
			seenImp[imp] = true
			out = append(out, selectedTarget{importPath: imp, hostPath: cleanHP})
			return
		}
		if !seenImp[imp] {
			seenImp[imp] = true
			out = append(out, selectedTarget{importPath: imp})
		}
	}

	for _, rawT := range targets {
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(w.WorkingDir, tAbs)
		}
		tFileClean, _ := cleanAbsFilePath(tAbs)
		tDirClean, _ := config.EvalExistingPath(tAbs)
		if tFileClean == "" {
			tFileClean = filepath.Clean(tAbs)
		}
		if tDirClean == "" {
			tDirClean = filepath.Clean(tAbs)
		}

		// 1. Check exact host-file match first (owned/include sources before external sources)
		// so a real file like `proto/acme/v1/foo.proto` under `root: proto` always wins over an
		// external dependency whose import path happens to be `proto/acme/v1/foo.proto`.
		matchedFile := false
		for _, ownedPass := range []bool{true, false} {
			if !ownedPass && ownedOnly {
				break
			}
			for _, s := range w.Sources {
				if s.IsOwned() != ownedPass {
					continue
				}
				for imp, hp := range s.ProtoHostPath {
					cleanHP := filepath.Clean(hp)
					if cleanHP == tFileClean || cleanHP == tDirClean {
						addTarget(imp, cleanHP)
						matchedFile = true
						break
					}
				}
				if matchedFile {
					break
				}
			}
			if matchedFile {
				break
			}
		}
		if matchedFile {
			continue
		}

		// 2. Check directory prefix match over owned/include sources when `tDirClean` exists as a
		// directory on disk or in the overlay, deduplicating by physical host path (`seenHost`) so
		// overlapping `-I` roots (`-I . -I ..`) never select the same physical `.proto` file twice.
		isExistingDir := implicitManifestDot && tDirClean == w.WorkingDir
		if !isExistingDir {
			if st, stErr := os.Stat(tDirClean); stErr == nil && st.IsDir() {
				isExistingDir = true
			} else if w.overlay.HasOverlayFilesUnder(tDirClean) {
				isExistingDir = true
			}
		}
		if isExistingDir {
			sep := string(filepath.Separator)
			prefix := tDirClean + sep
			matchedDir := implicitManifestDot && tDirClean == w.WorkingDir
			for _, s := range w.Sources {
				if !s.IsOwned() {
					continue
				}
				modClean := filepath.Clean(s.ModuleDir)
				incClean := filepath.Clean(s.IncludeDir)
				if tDirClean == modClean || tDirClean == incClean ||
					strings.HasPrefix(tDirClean, incClean+sep) ||
					strings.HasPrefix(modClean, prefix) ||
					strings.HasPrefix(incClean, prefix) {
					matchedDir = true
				}
				for _, imp := range s.SortedProtos() {
					hp := filepath.Clean(s.ProtoHostPath[imp])
					if hp == tDirClean || strings.HasPrefix(hp, prefix) ||
						((tDirClean == modClean || strings.HasPrefix(modClean, prefix)) && strings.HasPrefix(hp, incClean+sep)) {
						addTarget(imp, hp)
					}
				}
			}
			if matchedDir {
				continue
			}
		}

		// 3. Fallback: direct import-path match (`google/protobuf/*.proto` or `-I` logical import path).
		slashT := filepath.ToSlash(rawT)
		if !ownedOnly && IsWellKnownImport(slashT) {
			addTarget(slashT, "")
			continue
		}
		matchedImport := false
		for _, ownedPass := range []bool{true, false} {
			if !ownedPass && ownedOnly {
				break
			}
			for _, s := range w.Sources {
				if s.IsOwned() != ownedPass {
					continue
				}
				if _, ok := s.ProtoFiles[slashT]; ok {
					addTarget(slashT, s.ProtoHostPath[slashT])
					matchedImport = true
					break
				}
			}
			if matchedImport {
				break
			}
		}
		if matchedImport {
			continue
		}

		return nil, fmt.Errorf("schema: target %q matches no .proto file or owned directory in the active project", rawT)
	}
	return out, nil
}

func (w *World) mapExplicitHostOrWKTEntries(items []string, ownedOnly bool) ([]selectedTarget, error) {
	var out []selectedTarget
	seenHost := make(map[string]bool)
	seenImp := make(map[string]bool)
	for _, it := range items {
		if IsWellKnownImport(it) {
			if !ownedOnly && !seenImp[it] {
				seenImp[it] = true
				out = append(out, selectedTarget{importPath: it})
			}
			continue
		}
		cleanIt := filepath.Clean(it)
		found := false
		for _, s := range w.Sources {
			if ownedOnly && !s.IsOwned() {
				continue
			}
			for imp, hp := range s.ProtoHostPath {
				cleanHP := filepath.Clean(hp)
				if cleanHP == cleanIt {
					if !seenHost[cleanHP] {
						seenHost[cleanHP] = true
						out = append(out, selectedTarget{importPath: imp, hostPath: cleanHP})
					}
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("schema: target %s not found in include roots", it)
		}
	}
	return out, nil
}

func (w *World) activeOwnedSources() []ModuleSource {
	var out []ModuleSource
	for _, s := range w.Sources {
		if !s.IsOwned() {
			continue
		}
		if w.Mode == ModeWorkspace && w.ActiveMember != "." && s.RelDir != w.ActiveMember {
			continue
		}
		out = append(out, s)
	}
	return out
}
