package schema

import (
	"bytes"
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
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/provenance"
)

// WorldMode classifies the active schema entry world (`REQ-schema-worlds`).
type WorldMode uint8

// Supported WorldMode values.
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
	ProtoFiles    map[string][]byte // <Root>-relative '/' import path -> source bytes (never contains 20 WKTs)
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
	PreExistingLock        *config.LockFile // immutable on-disk/overlay pb.lock read before updating Lock
	PreExistingLockLoaded  bool             // true once LoadWorld checked disk/overlay for pb.lock
	Sources                []ModuleSource
	Replacements           map[string]mod.ResolvedReplace
	BuildList              []mod.Requirement
	Edges                  []mod.Edge
	Unpinned               []mod.Requirement // populated in OfflineOnly mode when deps lack pb.lock/cache entries
	ProtectedDirs          []string          // owned workspace/module/include directories protected against export overwrite
	overlay                *Overlay          // immutable snapshot overlay layered over disk for this world
	cfgOverride            *config.Manifest  // optional --config manifest override carried from WorldOptions
	cfgDir                 string            // base directory of cfgOverride
	hasExplicitIncludes    bool              // true when `-I` include roots were passed explicitly
	defaultManifestEntries []string          // explicit file targets when manifest-free mode omitted -I
}

// HasConfigOverride reports whether this world was loaded with an explicit `--config` override.
func (w *World) HasConfigOverride() bool {
	return w != nil && w.cfgOverride != nil
}

// WorldOptions configures unified source-graph loading (`REQ-schema-worlds`).
type WorldOptions struct {
	WorkingDir        string               // defaults to os.Getwd()
	IncludeDirs       []string             // explicit `-I <dir>` roots; enters ModeManifestFree when non-empty
	ForceManifestFree bool                 // enter ModeManifestFree even when an ancestor holds pb.yaml/pb.work
	ConfigOverride    *config.Manifest     // optional `--config <path>` manifest override
	ConfigDir         string               // directory containing ConfigOverride (defaults to WorkingDir)
	Targets           []string             // optional target args (used in manifest-free mode without -I)
	Overlay           *Overlay             // optional immutable editor snapshot overlay
	Cache             *fetch.Cache         // module cache (resolved via BootstrapEnv when needed)
	Client            *fetch.Client        // optional pre-built fetch client
	ClientOptions     *fetch.ClientOptions // optional template options cloned per world with TrustConfig + Replacements
	TrustedRoot       *provenance.TrustedRoot
	Getenv            func(string) string
	Locked            bool  // --locked: fail closed if pb.lock is missing or out of date
	OfflineOnly       bool  // pb lsp mode: never fetch unpinned modules over network or mutate pb.lock
	SkipExternalDeps  bool  // pb ls-files mode: load owned/include roots only without MVS/network
	MaxFileBytes      int64 // optional per-file read limit during local tree walks (0 = unlimited)
}

// DiscoverWithOverlay performs upward project discovery (`REQ-cfg-discovery`) over `overlay` + disk,
// delegating to `config.DiscoverWithReader` so disk and overlay discovery share one canonical implementation.
func DiscoverWithOverlay(startDir string, overlay *Overlay) (*config.ProjectLayout, bool, error) {
	return config.DiscoverWithReader(startDir, overlay.ReadRegularFile)
}

func resolveConfigOverrideDir(absWorkDir, rawConfigDir string) (string, error) {
	if rawConfigDir == "" {
		return absWorkDir, nil
	}
	absCfgDir, err := filepath.Abs(rawConfigDir)
	if err != nil {
		return "", err
	}
	if eval, eErr := config.EvalExistingPath(absCfgDir); eErr == nil {
		return eval, nil
	}
	return filepath.Clean(absCfgDir), nil
}

// LoadWorld builds the unified source graph across manifest-free (`-I`, `--config`, or target dir),
// standalone `pb.yaml`, or `pb.work` workspace modes (`REQ-schema-worlds`).
func LoadWorld(ctx context.Context, opts WorldOptions) (*World, error) {
	for _, rawT := range opts.Targets {
		if strings.TrimSpace(rawT) == "" {
			return nil, errors.New("schema: target argument must not be empty")
		}
	}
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

	if opts.ConfigOverride != nil && len(opts.IncludeDirs) == 0 && opts.ConfigOverride.Module != "" {
		cfgDir, cErr := resolveConfigOverrideDir(absWorkDir, opts.ConfigDir)
		if cErr != nil {
			return nil, cErr
		}
		effTrust := opts.ConfigOverride.Trust
		if effTrust == nil {
			effTrust = &config.TrustConfig{Posture: config.PostureAllowUnsigned}
		}
		return loadProjectWorld(ctx, absWorkDir, &config.ProjectLayout{
			Mode:           config.ModeStandalone,
			RootDir:        cfgDir,
			ActiveMember:   ".",
			RootManifest:   opts.ConfigOverride,
			EffectiveTrust: effTrust,
			LockPath:       filepath.Join(cfgDir, config.LockFileName),
		}, opts)
	}

	if len(opts.IncludeDirs) > 0 || opts.ForceManifestFree || opts.ConfigOverride != nil {
		return loadManifestFreeWorld(ctx, absWorkDir, opts)
	}

	layout, found, err := DiscoverWithOverlay(absWorkDir, opts.Overlay)
	if err != nil {
		return nil, err
	}
	if !found {
		return loadManifestFreeWorld(ctx, absWorkDir, opts)
	}
	return loadProjectWorld(ctx, absWorkDir, layout, opts)
}

func loadManifestFreeWorld(ctx context.Context, absWorkDir string, opts WorldOptions) (*World, error) {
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
				incAbs = filepath.Join(absWorkDir, rawInc)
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
		addRoot(absWorkDir, ".")
	} else {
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
		src, err := loadIncludeRootSource(ctx, sp.absDir, sp.label, opts.Overlay, opts.MaxFileBytes)
		if err != nil {
			return nil, err
		}
		w.Sources = append(w.Sources, src)
		w.ProtectedDirs = append(w.ProtectedDirs, sp.absDir)
	}

	if opts.ConfigOverride != nil {
		cfgDir, cErr := resolveConfigOverrideDir(absWorkDir, opts.ConfigDir)
		if cErr != nil {
			return nil, cErr
		}
		w.cfgOverride = opts.ConfigOverride
		w.cfgDir = cfgDir
		effTrust := opts.ConfigOverride.Trust
		if effTrust == nil {
			effTrust = &config.TrustConfig{Posture: config.PostureAllowUnsigned}
		}
		w.EffectiveTrust = effTrust
		replacements, rErr := mod.ComposeReplacements(cfgDir, nil, []config.MemberManifest{{
			UseDir:   ".",
			Manifest: opts.ConfigOverride,
		}})
		if rErr != nil {
			return nil, rErr
		}
		w.Replacements = replacements
		w.LockPath = filepath.Join(cfgDir, config.LockFileName)
		if !opts.SkipExternalDeps {
			reqs, dErr := mod.DepsToRequirements(opts.ConfigOverride.Deps)
			if dErr != nil {
				return nil, dErr
			}
			if err := resolveExternalModules(ctx, w, []mod.RootModule{{Name: ".", Requirements: reqs}}, nil, effTrust, replacements, w.LockPath, opts); err != nil {
				return nil, err
			}
		}
	}
	return w, nil
}

func loadIncludeRootSource(ctx context.Context, absDir, label string, overlay *Overlay, maxFileBytes int64) (ModuleSource, error) {
	tree, _, err := ScanModuleTree(absDir, ScanOptions{
		Context:       ctx,
		RootSubdir:    ".",
		CollectProtos: true,
		SkipAtV:       true,
		MaxFileBytes:  maxFileBytes,
		Overlay:       overlay,
	})
	if err != nil {
		return ModuleSource{}, err
	}
	return ModuleSource{
		Kind:          SourceIncludeRoot,
		Label:         label,
		ModuleDir:     absDir,
		IncludeDir:    absDir,
		Root:          ".",
		ProtoFiles:    tree.ProtoFiles,
		ProtoHostPath: tree.ProtoHostPath,
		RuleFiles:     tree.RuleFiles,
		RuleHostPath:  tree.RuleHostPath,
	}, nil
}

func loadOwnedModuleSource(ctx context.Context, moduleDir, relDir string, m *config.Manifest, overlay *Overlay, maxFileBytes int64) (ModuleSource, error) {
	normRoot, err := config.ValidateRootSubdir(m.Root)
	if err != nil {
		return ModuleSource{}, err
	}
	if resolvedMod, rErr := config.EvalExistingPath(moduleDir); rErr == nil {
		moduleDir = resolvedMod
	}
	isDeclaredModule := m.Module != ""
	var modLabel string
	if isDeclaredModule {
		modLabel = "module " + m.Module
	}
	tree, includeDir, err := ScanModuleTree(moduleDir, ScanOptions{
		Context:             ctx,
		RootSubdir:          normRoot,
		DeclaredManifest:    isDeclaredModule,
		SkipNestedManifests: !isDeclaredModule,
		ValidatePaths:       isDeclaredModule,
		CollectProtos:       isDeclaredModule,
		SkipAtV:             true,
		MaxFileBytes:        maxFileBytes,
		ModuleLabel:         modLabel,
		Overlay:             overlay,
	})
	if err != nil {
		return ModuleSource{}, err
	}

	label := cmp.Or(m.Module, relDir)
	return ModuleSource{
		Kind:          SourceOwned,
		Module:        m.Module,
		Label:         label,
		RelDir:        relDir,
		ModuleDir:     moduleDir,
		IncludeDir:    includeDir,
		Root:          normRoot,
		Manifest:      m,
		ProtoFiles:    tree.ProtoFiles,
		ProtoHostPath: tree.ProtoHostPath,
		RuleFiles:     tree.RuleFiles,
		RuleHostPath:  tree.RuleHostPath,
	}, nil
}

func loadLocalReplacedSource(modPath, verStr string, rr mod.ResolvedReplace, overlay *Overlay) (ModuleSource, []mod.Requirement, error) {
	res, err := ReadLocalDir(rr.AbsDir, LocalDirOptions{
		CollectProtos:      true,
		ValidatePaths:      true,
		StrictNestedAlways: true,
		Overlay:            overlay,
	})
	if err != nil {
		return ModuleSource{}, nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, err)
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
		ModuleDir:     res.ModuleDir,
		IncludeDir:    res.IncludeDir,
		Root:          res.Root,
		Synthesized:   !res.HasManifest,
		ProtoFiles:    res.Tree.ProtoFiles,
		ProtoHostPath: res.Tree.ProtoHostPath,
		RuleFiles:     res.Tree.RuleFiles,
		RuleHostPath:  res.Tree.RuleHostPath,
	}, res.Requirements, nil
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
	if opts.ConfigOverride != nil {
		w.cfgOverride = opts.ConfigOverride
		w.cfgDir = layout.RootDir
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
		src, lErr := loadOwnedModuleSource(ctx, memberDir, mm.UseDir, mm.Manifest, opts.Overlay, opts.MaxFileBytes)
		if lErr != nil {
			return nil, lErr
		}
		w.Sources = append(w.Sources, src)
		addProtected(src.ModuleDir)
		addProtected(src.IncludeDir)
		if mm.Manifest.Module != "" {
			ownedModules[mm.Manifest.Module] = true
		}
		reqs, rErr := mod.DepsToRequirements(mm.Manifest.Deps)
		if rErr != nil {
			return nil, fmt.Errorf("member %s: %w", mm.UseDir, rErr)
		}
		ownerName := cmp.Or(mm.Manifest.Module, mm.UseDir)
		rootModules = append(rootModules, mod.RootModule{
			Name:         ownerName,
			Requirements: reqs,
		})
	}

	if opts.SkipExternalDeps {
		return w, nil
	}

	if err := resolveExternalModules(ctx, w, rootModules, ownedModules, layout.EffectiveTrust, replacements, layout.LockPath, opts); err != nil {
		return nil, err
	}
	return w, nil
}

func resolveExternalModules(
	ctx context.Context,
	w *World,
	rootModules []mod.RootModule,
	ownedModules map[string]bool,
	effectiveTrust *config.TrustConfig,
	replacements map[string]mod.ResolvedReplace,
	lockPath string,
	opts WorldOptions,
) error {
	existingLock, lockRaw, hasLock, err := ReadProjectLock(lockPath, opts.Overlay, opts.Locked, false)
	if err != nil {
		return err
	}
	w.PreExistingLock = existingLock
	w.PreExistingLockLoaded = true
	lockPinsByKey := make(map[string]config.ModulePin)
	crossSectionPinsByKey := make(map[string]config.ModulePin)
	if existingLock != nil {
		for _, pin := range existingLock.Modules {
			lockPinsByKey[pin.Path+"@"+pin.Version] = pin
		}
		for _, pin := range existingLock.Rulesets {
			crossSectionPinsByKey[pin.Path+"@"+pin.Version] = pin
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
			if err := fetch.CheckLockedBytes(lockPath, lockRaw, hasLock, expected); err != nil {
				return err
			}
		}
		w.Lock = expected
		return nil
	}

	cache := opts.Cache
	client := opts.Client
	tr := opts.TrustedRoot
	var boot *fetch.BootstrappedEnv
	ensureBootstrap := func() (*fetch.BootstrappedEnv, error) {
		if boot != nil {
			return boot, nil
		}
		b, bErr := fetch.BootstrapEnv(fetch.BootstrapOptions{
			TrustedRoot: tr,
			Cache:       cache,
			Getenv:      opts.Getenv,
		})
		if bErr != nil {
			return nil, bErr
		}
		boot = b
		cache = b.Cache
		tr = b.TrustedRoot
		return boot, nil
	}
	ensureCache := func() (*fetch.Cache, error) {
		if cache != nil && tr != nil {
			return cache, nil
		}
		b, bErr := ensureBootstrap()
		if bErr != nil {
			return nil, bErr
		}
		return b.Cache, nil
	}
	ensureClient := func() (*fetch.Client, error) {
		if client != nil {
			return client, nil
		}
		if opts.ClientOptions != nil && cache != nil {
			co := *opts.ClientOptions
			co.Cache = cache
			if co.TrustedRoot == nil {
				if tr == nil {
					var tErr error
					tr, tErr = fetch.EmbeddedTrustedRoot()
					if tErr != nil {
						return nil, tErr
					}
				}
				co.TrustedRoot = tr
			}
			if co.TrustConfig == nil {
				co.TrustConfig = effectiveTrust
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
		b, bErr := ensureBootstrap()
		if bErr != nil {
			return nil, bErr
		}
		cl, nErr := fetch.NewClientFromSettings(b.MachineSettings, b.Cache, b.TrustedRoot, effectiveTrust, replacements, opts.ClientOptions, opts.Getenv)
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

		fetchMod := modPath
		fetchVer := ver
		origMod := ""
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
			fetchMod = rr.Module
			fetchVer = rr.Version
			origMod = modPath
		}

		fetchKey := fetchMod + "@" + fetchVer.String()
		var existingPin *config.ModulePin
		if p, ok := lockPinsByKey[fetchKey]; ok {
			pCopy := p
			existingPin = &pCopy
		}
		if opts.Locked && existingPin == nil {
			if origMod != "" {
				return cachedNode{}, fmt.Errorf("%w: %s (replacing %s@%s) is missing from %s",
					fetch.ErrLockedDrift, fetchKey, modPath, ver, lockPath)
			}
			return cachedNode{}, fmt.Errorf("%w: %s is missing from %s", fetch.ErrLockedDrift, fetchKey, lockPath)
		}
		if opts.OfflineOnly {
			if existingPin == nil {
				if !unpinnedSeen[fetchKey] {
					unpinnedSeen[fetchKey] = true
					w.Unpinned = append(w.Unpinned, mod.Requirement{Path: fetchMod, Version: fetchVer})
				}
				return cachedNode{}, nil
			}
			c, cErr := ensureCache()
			if cErr != nil {
				return cachedNode{}, cErr
			}
			art, dir, lErr := c.LoadVerified(ctx, origMod, *existingPin, effectiveTrust, tr, fetch.ReplacedOriginalPaths(replacements, *existingPin)...)
			if errors.Is(lErr, os.ErrNotExist) {
				if !unpinnedSeen[fetchKey] {
					unpinnedSeen[fetchKey] = true
					w.Unpinned = append(w.Unpinned, mod.Requirement{Path: fetchMod, Version: fetchVer})
				}
				return cachedNode{}, nil
			}
			if lErr != nil {
				return cachedNode{}, lErr
			}
			src, reqs, uErr := buildExternalModuleSource(modPath, ver.String(), fetchMod, fetchVer.String(), art, dir)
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
		fetchExistingPin := existingPin
		if fetchExistingPin == nil {
			if cp, ok := crossSectionPinsByKey[fetchKey]; ok {
				cpCopy := cp
				fetchExistingPin = &cpCopy
			}
		}
		art, dir, pin, fErr := cl.Fetch(ctx, fetch.FetchRequest{
			ModulePath:         fetchMod,
			OriginalModulePath: origMod,
			Version:            fetchVer,
			ExistingPin:        fetchExistingPin,
		})
		if fErr != nil {
			return cachedNode{}, fErr
		}
		src, reqs, uErr := buildExternalModuleSource(modPath, ver.String(), fetchMod, fetchVer.String(), art, dir)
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
		return err
	}
	w.BuildList = buildList
	w.Edges = edges

	for _, r := range buildList {
		cn, lErr := loadNode(r.Path, r.Version)
		if lErr != nil {
			return lErr
		}
		if cn.pin != nil {
			if rErr := fetch.VerifyModulePinRatchet(effectiveTrust, existingLock, *cn.pin, false, false); rErr != nil {
				return rErr
			}
		}
		if cn.src.Module != "" {
			w.Sources = append(w.Sources, cn.src)
		}
	}

	pinsByCoord := make(map[string]config.ModulePin)
	for _, e := range edges {
		if ownedModules[e.Path] {
			continue
		}
		cn, lErr := loadNode(e.Path, e.Version)
		if lErr != nil {
			return lErr
		}
		if cn.pin != nil {
			pinsByCoord[cn.pin.Path+"@"+cn.pin.Version] = *cn.pin
		}
	}

	sortedPins := make([]config.ModulePin, 0, len(pinsByCoord))
	for _, pin := range pinsByCoord {
		sortedPins = append(sortedPins, pin)
	}
	config.SortModulePins(sortedPins)

	expectedLock := &config.LockFile{
		Version: 1,
		Modules: sortedPins,
	}
	if existingLock != nil {
		expectedLock.Rulesets = existingLock.Rulesets
		expectedLock.Plugins = existingLock.Plugins
	}
	if opts.Locked {
		if err := fetch.CheckLockedBytes(lockPath, lockRaw, hasLock, expectedLock); err != nil {
			return err
		}
	}
	w.Lock = expectedLock
	return nil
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
	normRoot := cmp.Or(art.Root, ".")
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
		switch {
		case config.IsProtoFileName(zipPath):
			if IsWellKnownImport(relSlash) {
				continue
			}
			protos[relSlash] = data
			protoHosts[relSlash] = hostPath
		case config.IsRuleFileName(zipPath):
			rules[relSlash] = data
			ruleHosts[relSlash] = hostPath
		}
	}

	reqs, err := mod.DepsToRequirements(art.Deps)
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
		if strings.TrimSpace(rawT) == "" {
			return nil, errors.New("schema: target argument must not be empty")
		}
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

		isExistingDir := implicitManifestDot && tDirClean == w.WorkingDir
		if !isExistingDir {
			if st, stErr := os.Stat(tDirClean); stErr == nil && st.IsDir() {
				isExistingDir = true
			} else if w.overlay.HasOverlayFilesUnder(tDirClean) {
				isExistingDir = true
			}
		}
		if isExistingDir {
			matchedDir := implicitManifestDot && tDirClean == w.WorkingDir
			for _, s := range w.Sources {
				if !s.IsOwned() {
					continue
				}
				modClean := filepath.Clean(s.ModuleDir)
				incClean := filepath.Clean(s.IncludeDir)
				if config.IsPathInsideOrEqual(tDirClean, incClean) ||
					config.IsPathInsideOrEqual(modClean, tDirClean) ||
					config.IsPathInsideOrEqual(incClean, tDirClean) {
					matchedDir = true
				}
				for _, imp := range s.SortedProtos() {
					hp := filepath.Clean(s.ProtoHostPath[imp])
					if config.IsPathInsideOrEqual(hp, tDirClean) ||
						(config.IsPathInsideOrEqual(modClean, tDirClean) && config.IsPathInsideOrEqual(hp, incClean)) {
						addTarget(imp, hp)
					}
				}
			}
			if matchedDir {
				continue
			}
		}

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
