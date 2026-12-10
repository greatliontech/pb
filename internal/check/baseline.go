package check

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/glob"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/provenance"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

// BaselineKind identifies how `--against <target>` or `breaking.against` is disambiguated (`REQ-rule-breaking-alignment`).
type BaselineKind uint8

const (
	BaselineDescriptorSet BaselineKind = iota + 1 // `*.binpb`
	BaselineRemoteModule                          // `<module-path>@<version>` or `pinned`
	BaselineLocalDir                              // `./...`, `../...`, or OS root/volume prefix
	BaselineRemoteGit                             // `*/*.git#<ref>`
	BaselineLocalGitRev                           // in-process `git-go` revision expression
)

// String returns a human-readable label for `k`.
func (k BaselineKind) String() string {
	switch k {
	case BaselineDescriptorSet:
		return "descriptor-set"
	case BaselineRemoteModule:
		return "remote-module"
	case BaselineLocalDir:
		return "local-dir"
	case BaselineRemoteGit:
		return "remote-git"
	case BaselineLocalGitRev:
		return "local-git-rev"
	default:
		return "unknown"
	}
}

// ClassifyAgainst deterministically disambiguates a `--against <target>` or `breaking.against` string
// into one of the five canonical baseline kinds (`REQ-rule-breaking-alignment`).
func ClassifyAgainst(raw string) (BaselineKind, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("%w: breaking baseline is required (specify --against or breaking.against)", ErrBaseline)
	}
	if strings.HasSuffix(s, ".binpb") {
		return BaselineDescriptorSet, nil
	}
	if s == "pinned" {
		return BaselineRemoteModule, nil
	}
	if !config.IsLocalOrAbsPath(s) && !strings.Contains(s, ".git#") {
		if modPath, verStr, ok := strings.Cut(s, "@"); ok &&
			config.ValidateModulePath(modPath) == nil &&
			config.ValidateVersionString(verStr) == nil {
			return BaselineRemoteModule, nil
		}
	}
	if config.IsLocalOrAbsPath(s) {
		return BaselineLocalDir, nil
	}
	if idx := strings.Index(s, ".git#"); idx >= 0 {
		repoPart := s[:idx+4]
		refPart := s[idx+5:]
		if repoPart == ".git" || strings.TrimSpace(refPart) == "" {
			return 0, fmt.Errorf("%w: invalid remote Git baseline %q (expected <repo>.git#<ref>)", ErrBaseline, raw)
		}
		return BaselineRemoteGit, nil
	}
	return BaselineLocalGitRev, nil
}

// Population holds a compiled `*Set`, the sorted `.proto` import paths to be judged,
// raw source bytes lookup for spans and `// pb:ignore`, and owned host file mappings for `--fix`.
type Population struct {
	Set          *Set
	CheckedPaths []string
	SrcLookup    SourceLookup
	HostByImport map[string]string
}

// ResolveInputPopulation compiles and selects either `world`'s default owned `.proto` files
// (when `inputs` is empty) or the explicit `inputs` population (`module`, `path`, `descriptor_set`
// with optional `files` globs where any zero-match glob fails closed) (`REQ-rule-selection-and-inputs`).
func ResolveInputPopulation(
	ctx context.Context,
	world *schema.World,
	baseDir string,
	overlay *schema.Overlay,
	inputs []config.InputSpec,
	cliTargets []string,
) (*Population, error) {
	return resolveInputPopulationScoped(ctx, world, baseDir, overlay, inputs, cliTargets, "", false, nil)
}

// DefaultOwnedImportPaths returns the sorted owned `.proto` logical import paths
// selected by default when `lint.inputs` and CLI `targets` are empty.
func DefaultOwnedImportPaths(world *schema.World) ([]string, error) {
	if world == nil {
		return nil, fmt.Errorf("%w: nil schema world", ErrConfig)
	}
	checked, _, err := defaultOwnedCheckedPaths(world, nil, "", false)
	return checked, err
}

func resolveInputPopulationScoped(
	ctx context.Context,
	world *schema.World,
	baseDir string,
	overlay *schema.Overlay,
	inputs []config.InputSpec,
	cliTargets []string,
	ownedRelDir string,
	hasOwnedRelDir bool,
	precompiled *Set,
) (*Population, error) {
	if world == nil {
		return nil, fmt.Errorf("%w: nil schema world", ErrConfig)
	}
	if baseDir == "" {
		baseDir = world.WorkingDir
	}

	// Default population: owned files only (`REQ-rule-selection-and-inputs`).
	if len(inputs) == 0 {
		return defaultOwnedPopulation(ctx, world, cliTargets, ownedRelDir, hasOwnedRelDir, precompiled)
	}

	// Explicit `inputs` population (`REQ-rule-selection-and-inputs`, matching `generate.inputs`).
	resolved, err := schema.ResolveInputSpecs(schema.InputSpecOptions{
		World:     world,
		BaseDir:   baseDir,
		Overlay:   overlay,
		Inputs:    inputs,
		ConfigErr: ErrConfig,
	})
	if err != nil {
		return nil, err
	}

	set, err := compileCombinedInputs(ctx, resolved.SourceBytes, resolved.ProtoTargets, resolved.DescSets, resolved.AllTargets, resolved.FileModule)
	if err != nil {
		return nil, err
	}

	allChecked := slices.Clone(resolved.AllTargets)
	sort.Strings(allChecked)

	if len(cliTargets) > 0 {
		allChecked, _, err = schema.NarrowInputTargets(
			allChecked,
			resolved.HostByImport,
			baseDir,
			world.WorkingDir,
			overlay,
			cliTargets,
			false,
			false,
			nil,
		)
		if err != nil {
			return nil, err
		}
		sort.Strings(allChecked)
	}

	return &Population{
		Set:          set,
		CheckedPaths: allChecked,
		SrcLookup: func(p string) ([]byte, error) {
			if raw, ok := resolved.SourceBytes[p]; ok {
				return raw, nil
			}
			return nil, fs.ErrNotExist
		},
		HostByImport: resolved.HostByImport,
	}, nil
}

func defaultOwnedCheckedPaths(
	world *schema.World,
	cliTargets []string,
	ownedRelDir string,
	hasOwnedRelDir bool,
) ([]string, map[string]string, error) {
	ownedHostPaths, err := world.SelectOwnedHostPaths(cliTargets)
	if err != nil {
		return nil, nil, err
	}
	hostSet := make(map[string]bool, len(ownedHostPaths))
	for _, hp := range ownedHostPaths {
		hostSet[filepath.Clean(hp)] = true
	}
	hostByImport := make(map[string]string, len(ownedHostPaths))
	var checked []string
	seenImp := make(map[string]bool, len(ownedHostPaths))
	for _, src := range world.Sources {
		if !src.IsOwned() {
			continue
		}
		if hasOwnedRelDir && src.RelDir != ownedRelDir {
			continue
		}
		for _, imp := range src.SortedProtos() {
			hp := filepath.Clean(src.ProtoHostPath[imp])
			if hostSet[hp] && !seenImp[imp] {
				seenImp[imp] = true
				checked = append(checked, imp)
				hostByImport[imp] = hp
			}
		}
	}
	sort.Strings(checked)
	return checked, hostByImport, nil
}

func defaultOwnedPopulation(
	ctx context.Context,
	world *schema.World,
	cliTargets []string,
	ownedRelDir string,
	hasOwnedRelDir bool,
	precompiled *Set,
) (*Population, error) {
	checked, hostByImport, err := defaultOwnedCheckedPaths(world, cliTargets, ownedRelDir, hasOwnedRelDir)
	if err != nil {
		return nil, err
	}

	var set *Set
	if precompiled != nil && precompiled.matchesEntryClosure(checked) {
		set = precompiled
	} else {
		res, cErr := world.CompileEntries(ctx, checked)
		if cErr != nil {
			return nil, cErr
		}
		set = NewSetFromResult(res)
	}
	providers, err := world.Providers()
	if err != nil {
		return nil, err
	}
	return &Population{
		Set:          set,
		CheckedPaths: checked,
		SrcLookup: func(p string) ([]byte, error) {
			if idx, ok := providers[p]; ok {
				return world.Sources[idx].ProtoFiles[p], nil
			}
			return nil, fs.ErrNotExist
		},
		HostByImport: hostByImport,
	}, nil
}

func compileCombinedInputs(
	ctx context.Context,
	sourceBytes map[string][]byte,
	protoEntries []string,
	descSets []*descriptorpb.FileDescriptorSet,
	allTargets []string,
	fileModule map[string]string,
) (*Set, error) {
	linked, err := schema.LinkCombinedInputs(ctx, sourceBytes, protoEntries, descSets, allTargets, fileModule, ErrConfig)
	if err != nil {
		return nil, err
	}
	if len(descSets) == 0 {
		if len(linked.Order) == 0 {
			return NewSet(nil), nil
		}
		return NewSetFromFilesRegistry(linked.Order, linked.FilesReg, linked.RawByPath)
	}
	merged := &descriptorpb.FileDescriptorSet{
		File: make([]*descriptorpb.FileDescriptorProto, 0, len(linked.Order)),
	}
	for _, p := range linked.Order {
		if fdp := linked.RawByPath[p]; fdp != nil {
			merged.File = append(merged.File, fdp)
		}
	}
	return NewSetFromDescriptorSet(merged)
}

func compileProtoByteMap(ctx context.Context, sourceBytes map[string][]byte, entries []string) (*descriptor.Set, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	resolver, err := source.NewMap(sourceBytes)
	if err != nil {
		return nil, err
	}
	res, err := compile.Compile(entries, compile.Options{
		Resolver:               resolver,
		IncludeStandardImports: true,
		IncludeImports:         true,
		IncludeSourceInfo:      true,
		RetainSourceOptions:    true,
	})
	if err != nil {
		return nil, err
	}
	return res.Set(), nil
}

// --- Baseline Materialization (`REQ-rule-breaking-alignment`) ---

// BaselineOptions configures `MaterializeBaseline`.
type BaselineOptions struct {
	Against        string
	BaseDir        string
	IncludeDirs    []string
	Targets        []string
	OwnedRelDir    string
	HasOwnedRelDir bool
	World          *schema.World
	Manifest       *config.Manifest
	NewSet         *Set
	NewChecked     []string
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	OfflineOnly    bool
	Getenv         func(string) string // defaults to os.Getenv (`GIT_CEILING_DIRECTORIES`, `PBNETRC`, `PBSSH`, etc.)
	RemoteGitDial  func(ctx context.Context, rawRepoURL string) (transport.Peer, error)
}

// MaterializeBaseline materializes the `old` baseline schema and its checked file population
// for `--against <target>` or `breaking.against` (`REQ-rule-breaking-alignment`), failing closed
// on any missing, invalid, or uncompilable baseline without ever degrading to an empty schema.
func MaterializeBaseline(ctx context.Context, opts BaselineOptions) (*Population, error) {
	kind, err := ClassifyAgainst(opts.Against)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(opts.Against)
	baseDir := opts.BaseDir
	if baseDir == "" && opts.World != nil {
		baseDir = opts.World.WorkingDir
	}
	if baseDir == "" {
		wd, gErr := os.Getwd()
		if gErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrBaseline, gErr)
		}
		baseDir = wd
	}

	var pop *Population
	switch kind {
	case BaselineDescriptorSet:
		pop, err = materializeDescriptorSetBaseline(raw, baseDir, opts)
	case BaselineRemoteModule:
		pop, err = materializeRemoteModuleBaseline(ctx, raw, opts)
	case BaselineLocalDir:
		pop, err = materializeLocalDirBaseline(ctx, raw, baseDir, opts)
	case BaselineRemoteGit:
		pop, err = materializeRemoteGitBaseline(ctx, raw, opts)
	case BaselineLocalGitRev:
		pop, err = materializeLocalGitBaseline(ctx, raw, baseDir, opts)
	default:
		return nil, fmt.Errorf("%w: unsupported baseline kind for %q", ErrBaseline, raw)
	}
	if err != nil {
		return nil, err
	}
	narrowBaselineCheckedPaths(pop, kind, baseDir, opts)
	return pop, nil
}

func narrowBaselineCheckedPaths(pop *Population, kind BaselineKind, baseDir string, opts BaselineOptions) {
	if pop == nil || len(pop.CheckedPaths) == 0 {
		return
	}
	newCheckedMap := make(map[string]bool, len(opts.NewChecked))
	for _, p := range opts.NewChecked {
		newCheckedMap[p] = true
	}

	unitUnscopedImports := make(map[string]bool)
	nonOwnedInWorld := make(map[string]bool)
	var includeDirs []string

	hasExplicitInputs := opts.Manifest != nil && opts.Manifest.Breaking != nil && len(opts.Manifest.Breaking.Inputs) > 0
	if opts.World != nil {
		for _, src := range opts.World.Sources {
			if !src.IsOwned() {
				for p := range src.ProtoFiles {
					nonOwnedInWorld[p] = true
				}
				continue
			}
			if opts.HasOwnedRelDir && src.RelDir != opts.OwnedRelDir {
				continue
			}
			if !hasExplicitInputs {
				for p := range src.ProtoFiles {
					unitUnscopedImports[p] = true
				}
			}
			if src.IncludeDir != "" {
				includeDirs = append(includeDirs, src.IncludeDir)
			}
		}
	}
	if hasExplicitInputs {
		var worldProviders map[string]int
		if opts.World != nil {
			worldProviders, _ = opts.World.Providers()
		}
		for _, in := range opts.Manifest.Breaking.Inputs {
			switch {
			case in.Module != "" && opts.World != nil:
				for _, src := range opts.World.Sources {
					if src.Module == in.Module {
						for p := range src.ProtoFiles {
							unitUnscopedImports[p] = true
						}
						if src.IsOwned() && src.IncludeDir != "" {
							includeDirs = append(includeDirs, src.IncludeDir)
						}
						break
					}
				}
			case in.Path != "":
				absPath := in.Path
				if !filepath.IsAbs(absPath) {
					absPath = filepath.Join(baseDir, filepath.FromSlash(in.Path))
				}
				if loaded, pErr := schema.LoadExplicitPathInput(absPath, in.Path, opts.World, worldProviders, opts.Overlay); pErr == nil {
					for _, p := range loaded.Candidates {
						unitUnscopedImports[p] = true
					}
				}
				if st, sErr := os.Stat(absPath); sErr == nil && st.IsDir() {
					includeDirs = append(includeDirs, absPath)
				} else if opts.Overlay.HasOverlayFilesUnder(absPath) {
					includeDirs = append(includeDirs, absPath)
				}
			case in.DescriptorSet != "":
				dsPath := in.DescriptorSet
				if !filepath.IsAbs(dsPath) {
					dsPath = filepath.Join(baseDir, filepath.FromSlash(in.DescriptorSet))
				}
				if raw, exists, isSym, rErr := opts.Overlay.ReadRegularFile(dsPath); rErr == nil && exists && !isSym {
					if fds, uErr := schema.UnmarshalIsolatedDescriptorSet(raw); uErr == nil {
						for _, fp := range fds.GetFile() {
							if p := fp.GetName(); p != "" && !schema.IsWellKnownImport(p) {
								unitUnscopedImports[p] = true
							}
						}
					}
				}
			}
		}
	}
	if len(includeDirs) == 0 && baseDir != "" {
		includeDirs = []string{baseDir}
	}

	// Build optional `breaking.inputs` glob matchers when every active `InputSpec` narrows via `files`.
	var inputMatchers []*glob.Pattern
	enforceInputGlobs := false
	if hasExplicitInputs {
		allHaveFiles := true
		for _, in := range opts.Manifest.Breaking.Inputs {
			if len(in.Files) == 0 {
				allHaveFiles = false
				break
			}
			for _, pat := range in.Files {
				clean := strings.TrimPrefix(strings.TrimSpace(pat), "./")
				if m, err := glob.Compile(clean); err == nil {
					inputMatchers = append(inputMatchers, m)
				}
			}
		}
		enforceInputGlobs = allHaveFiles && len(inputMatchers) > 0
	}

	workDir := baseDir
	if opts.World != nil && opts.World.WorkingDir != "" {
		workDir = opts.World.WorkingDir
	}

	hasNewSide := opts.NewSet != nil || opts.NewChecked != nil
	var narrowed []string
	for _, p := range pop.CheckedPaths {
		if newCheckedMap[p] {
			narrowed = append(narrowed, p)
			continue
		}
		if hasNewSide {
			if kind == BaselineDescriptorSet {
				// `.binpb` baselines may include transitive dependency descriptors alongside owned files.
				if unitUnscopedImports[p] || nonOwnedInWorld[p] || (opts.World == nil && opts.NewSet != nil && opts.NewSet.HasFile(p)) {
					continue
				}
			} else if unitUnscopedImports[p] {
				// Forms 2–5: `p` still belongs to this check unit's unscoped inputs, so it was not deleted —
				// it was excluded from `newChecked` by `Targets` or `breaking.inputs` `files:` globs.
				continue
			}
		}
		if enforceInputGlobs {
			matchedGlob := false
			for _, m := range inputMatchers {
				if m.Match(p) {
					matchedGlob = true
					break
				}
			}
			if !matchedGlob {
				continue
			}
		}
		if len(opts.Targets) > 0 && !baselineImportMatchesTargets(p, workDir, includeDirs, opts.Targets) {
			continue
		}
		narrowed = append(narrowed, p)
	}
	pop.CheckedPaths = narrowed
}

func baselineImportMatchesTargets(imp, workDir string, includeDirs, targets []string) bool {
	for _, rawT := range targets {
		slashT := strings.TrimPrefix(filepath.ToSlash(rawT), "./")
		slashT = strings.TrimSuffix(slashT, "/")
		if slashT == "." || slashT == "" {
			return true
		}
		if imp == slashT || (!strings.HasSuffix(slashT, ".proto") && strings.HasPrefix(imp, slashT+"/")) {
			return true
		}
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(workDir, tAbs)
		}
		tClean := filepath.Clean(tAbs)
		if eval, err := config.EvalExistingPath(tClean); err == nil {
			tClean = eval
		}
		for _, inc := range includeDirs {
			incClean := filepath.Clean(inc)
			if eval, err := config.EvalExistingPath(incClean); err == nil {
				incClean = eval
			}
			if tClean == incClean {
				return true
			}
			if rel, rErr := filepath.Rel(incClean, tClean); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				relSlash := filepath.ToSlash(rel)
				if imp == relSlash || (!strings.HasSuffix(relSlash, ".proto") && strings.HasPrefix(imp, relSlash+"/")) {
					return true
				}
			}
			// Target is an ancestor directory containing `incClean` (e.g., workspace/module directory).
			if relUp, rErr := filepath.Rel(tClean, incClean); rErr == nil && relUp != ".." && !strings.HasPrefix(relUp, ".."+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

func materializeDescriptorSetBaseline(raw, baseDir string, opts BaselineOptions) (*Population, error) {
	dsPath := raw
	if !filepath.IsAbs(dsPath) {
		dsPath = filepath.Join(baseDir, filepath.FromSlash(raw))
	}
	data, exists, isSym, err := opts.Overlay.ReadRegularFile(dsPath)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %q: %v", ErrBaseline, raw, err)
	}
	if isSym {
		return nil, fmt.Errorf("%w: baseline %q must not be a symbolic link", ErrBaseline, raw)
	}
	if !exists {
		return nil, fmt.Errorf("%w: baseline %q: %v", ErrBaseline, raw, fs.ErrNotExist)
	}
	fds, err := schema.UnmarshalIsolatedDescriptorSet(data)
	if err != nil {
		return nil, fmt.Errorf("%w: decoding %q: %v", ErrBaseline, raw, err)
	}
	set, err := NewSetFromDescriptorSet(fds)
	if err != nil {
		return nil, fmt.Errorf("%w: linking %q: %v", ErrBaseline, raw, err)
	}

	// Exclude transitive non-owned dependency files when `.binpb` was built with imports included.
	newCheckedMap := make(map[string]bool, len(opts.NewChecked))
	for _, p := range opts.NewChecked {
		newCheckedMap[p] = true
	}
	nonOwnedInWorld := make(map[string]bool)
	if opts.World != nil {
		for _, src := range opts.World.Sources {
			if !src.IsOwned() {
				for p := range src.ProtoFiles {
					nonOwnedInWorld[p] = true
				}
			}
		}
	}

	var oldChecked []string
	for _, p := range sortedPathsFromSet(set) {
		if opts.NewSet != nil && opts.NewSet.HasFile(p) && !newCheckedMap[p] {
			continue
		}
		if nonOwnedInWorld[p] && !newCheckedMap[p] {
			continue
		}
		oldChecked = append(oldChecked, p)
	}

	return &Population{
		Set:          set,
		CheckedPaths: oldChecked,
	}, nil
}

func materializeRemoteModuleBaseline(ctx context.Context, raw string, opts BaselineOptions) (*Population, error) {
	var lf *config.LockFile
	if opts.World != nil && opts.World.LockPath != "" {
		parsedLF, _, _, lErr := schema.ReadProjectLock(opts.World.LockPath, opts.Overlay, false, false)
		if lErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrBaseline, lErr)
		}
		lf = parsedLF
	}
	if lf == nil && opts.World != nil {
		lf = opts.World.Lock
	}

	var modPath, verStr string
	if raw == "pinned" {
		targetMod := ""
		if opts.Manifest != nil && opts.Manifest.Module != "" {
			targetMod = opts.Manifest.Module
		} else if opts.Manifest != nil && opts.Manifest.Breaking != nil {
			for _, in := range opts.Manifest.Breaking.Inputs {
				if in.Module != "" {
					targetMod = in.Module
					break
				}
			}
		}
		if targetMod == "" {
			return nil, fmt.Errorf("%w: against \"pinned\" requires module in pb.yaml (or a module entry in breaking.inputs)", ErrBaseline)
		}
		if lf == nil {
			return nil, fmt.Errorf("%w: against \"pinned\": pb.lock does not exist", ErrBaseline)
		}
		var bestVer *mod.Version
		for _, pin := range lf.Modules {
			if pin.Path == targetMod {
				if v, pErr := mod.ParseVersion(pin.Version); pErr == nil {
					if bestVer == nil || mod.Compare(v, *bestVer) > 0 {
						cp := v
						bestVer = &cp
					}
				}
			}
		}
		if bestVer == nil {
			return nil, fmt.Errorf("%w: against \"pinned\": module %s is not pinned in pb.lock", ErrBaseline, targetMod)
		}
		modPath = targetMod
		verStr = bestVer.String()
	} else {
		modPath, verStr, _ = strings.Cut(raw, "@")
	}

	// Synthesize an ephemeral consumer directory requiring `modPath@verStr` (carrying forward any
	// active `trust` policy from `opts.World`) so `schema.LoadWorld` resolves `modPath@verStr` +
	// its transitive MVS closure identically.
	tmpDir, err := os.MkdirTemp("", "pb-against-mod-*")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	defer os.RemoveAll(tmpDir)

	synthManifest := &config.Manifest{
		Deps: map[string]string{modPath: verStr},
	}
	var effTrust *config.TrustConfig
	var mergedReps map[string]mod.ResolvedReplace
	if opts.World != nil {
		effTrust = opts.World.EffectiveTrust
		if len(opts.World.Replacements) > 0 {
			mergedReps = maps.Clone(opts.World.Replacements)
		}
	}
	overrideBaseDir := opts.BaseDir
	if overrideBaseDir == "" && opts.World != nil {
		overrideBaseDir = opts.World.WorkingDir
	}
	if trustOv, repOv, oErr := overridesFromManifest(opts.Manifest, overrideBaseDir); oErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, oErr)
	} else {
		if trustOv != nil {
			effTrust = trustOv
		}
		if len(repOv) > 0 {
			if mergedReps == nil {
				mergedReps = make(map[string]mod.ResolvedReplace, len(repOv))
			}
			maps.Copy(mergedReps, repOv)
		}
	}
	if effTrust != nil {
		cpTrust := *effTrust
		synthManifest.Trust = &cpTrust
	}
	if len(mergedReps) > 0 {
		reps := make(map[string]config.ReplaceTarget)
		for orig, rr := range mergedReps {
			if orig == modPath {
				continue
			}
			if rr.IsDir() {
				reps[orig] = config.ReplaceTarget{Dir: filepath.ToSlash(rr.AbsDir)}
			} else {
				reps[orig] = config.ReplaceTarget{Module: rr.Module, Version: rr.Version.String()}
			}
		}
		if len(reps) > 0 {
			synthManifest.Replace = reps
		}
	}
	if rawManifest, fErr := config.FormatManifest(synthManifest); fErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, fErr)
	} else if wErr := os.WriteFile(filepath.Join(tmpDir, config.ManifestFileName), rawManifest, 0o644); wErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, wErr)
	}

	// Seed matching existing pins from `pb.lock` so offline/verified loads succeed.
	if lf != nil && len(lf.Modules) > 0 {
		if lb, fErr := config.FormatLock(&config.LockFile{Version: 1, Modules: lf.Modules}); fErr == nil {
			_ = os.WriteFile(filepath.Join(tmpDir, config.LockFileName), lb, 0o644)
		}
	}

	baseWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    tmpDir,
		Cache:         opts.Cache,
		Client:        opts.Client,
		ClientOptions: opts.ClientOptions,
		TrustedRoot:   opts.TrustedRoot,
		OfflineOnly:   opts.OfflineOnly,
		Getenv:        opts.Getenv,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: resolving %s@%s: %v", ErrBaseline, modPath, verStr, err)
	}
	if opts.OfflineOnly && len(baseWorld.Unpinned) > 0 {
		return nil, fmt.Errorf("%w: %w: baseline %s@%s has uncached dependencies", ErrBaseline, ErrOfflineUnpinned, modPath, verStr)
	}

	var targetSrc *schema.ModuleSource
	for i := range baseWorld.Sources {
		if baseWorld.Sources[i].Module == modPath {
			targetSrc = &baseWorld.Sources[i]
			break
		}
	}
	if targetSrc == nil {
		return nil, fmt.Errorf("%w: baseline module %s@%s not found in resolved world", ErrBaseline, modPath, verStr)
	}

	checked := targetSrc.SortedProtos()
	res, err := baseWorld.CompileEntries(ctx, checked)
	if err != nil {
		return nil, fmt.Errorf("%w: compiling %s@%s: %v", ErrBaseline, modPath, verStr, err)
	}
	providers, err := baseWorld.Providers()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	srcCopy := make(map[string][]byte, len(providers))
	for p, idx := range providers {
		srcCopy[p] = baseWorld.Sources[idx].ProtoFiles[p]
	}

	return &Population{
		Set:          NewSetFromResult(res),
		CheckedPaths: checked,
		SrcLookup: func(p string) ([]byte, error) {
			if b, ok := srcCopy[p]; ok {
				return b, nil
			}
			return nil, fs.ErrNotExist
		},
	}, nil
}

func materializeLocalDirBaseline(ctx context.Context, raw, baseDir string, opts BaselineOptions) (*Population, error) {
	absDir := raw
	if !filepath.IsAbs(absDir) {
		absDir = filepath.Join(baseDir, filepath.FromSlash(raw))
	}
	absDir, err := config.EvalExistingPath(absDir)
	if err != nil {
		return nil, fmt.Errorf("%w: local directory %q: %v", ErrBaseline, raw, err)
	}
	st, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("%w: local directory %q: %v", ErrBaseline, raw, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%w: baseline path %q is not a directory", ErrBaseline, raw)
	}

	oldWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    absDir,
		Cache:         opts.Cache,
		Client:        opts.Client,
		ClientOptions: opts.ClientOptions,
		TrustedRoot:   opts.TrustedRoot,
		OfflineOnly:   opts.OfflineOnly,
		Getenv:        opts.Getenv,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: loading baseline directory %q: %v", ErrBaseline, raw, err)
	}
	if opts.OfflineOnly && len(oldWorld.Unpinned) > 0 {
		return nil, fmt.Errorf("%w: %w: baseline directory %q has unpinned dependencies", ErrBaseline, ErrOfflineUnpinned, raw)
	}

	pop, err := resolveHistoricalWorldPopulation(ctx, oldWorld, absDir, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: compiling baseline directory %q: %v", ErrBaseline, raw, err)
	}
	return pop, nil
}

func resolveHistoricalWorldPopulation(ctx context.Context, oldWorld *schema.World, workDir string, opts BaselineOptions) (*Population, error) {
	if oldWorld.Mode == schema.ModeWorkspace {
		wantRel := ""
		hasWantRel := false
		if opts.HasOwnedRelDir {
			wantRel = opts.OwnedRelDir
			hasWantRel = true
		} else if oldWorld.ActiveMember != "." {
			wantRel = oldWorld.ActiveMember
			hasWantRel = true
		}
		if hasWantRel {
			for _, src := range oldWorld.Sources {
				if src.IsOwned() && src.RelDir == wantRel {
					var oldInputs []config.InputSpec
					if src.Manifest != nil && src.Manifest.Breaking != nil {
						oldInputs = src.Manifest.Breaking.Inputs
					}
					return resolveInputPopulationScoped(ctx, oldWorld, src.ModuleDir, nil, oldInputs, nil, wantRel, true, nil)
				}
			}
			// Member was newly added in `new` and did not exist in the historical workspace.
			return &Population{Set: NewSet(nil)}, nil
		}
	}
	var oldInputs []config.InputSpec
	if oldM := singleActiveManifest(oldWorld); oldM != nil && oldM.Breaking != nil {
		oldInputs = oldM.Breaking.Inputs
	} else if oldWorld.Mode == schema.ModeManifestFree && len(opts.IncludeDirs) == 0 &&
		opts.Manifest != nil && opts.Manifest.Breaking != nil && len(opts.Manifest.Breaking.Inputs) > 0 {
		if relInputs, ok := filterHistoricalRelativeInputs(workDir, opts.Manifest.Breaking.Inputs); ok {
			if len(relInputs) == 0 {
				return &Population{Set: NewSet(nil)}, nil
			}
			oldInputs = relInputs
		}
	}
	return ResolveInputPopulation(ctx, oldWorld, workDir, nil, oldInputs, nil)
}

func filterHistoricalRelativeInputs(workDir string, inputs []config.InputSpec) ([]config.InputSpec, bool) {
	var out []config.InputSpec
	cleanWork := filepath.Clean(workDir)
	for _, in := range inputs {
		if in.Module != "" {
			return nil, false
		}
		rawRel := cmp.Or(in.Path, in.DescriptorSet)
		if rawRel == "" || filepath.IsAbs(rawRel) {
			return nil, false
		}
		joined := filepath.Clean(filepath.Join(cleanWork, filepath.FromSlash(rawRel)))
		rel, err := filepath.Rel(cleanWork, joined)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, false
		}
		if _, err := os.Lstat(joined); err != nil {
			continue
		}
		if len(in.Files) == 0 {
			out = append(out, in)
			continue
		}
		var cands []string
		if in.Path != "" {
			if loaded, lErr := schema.LoadExplicitPathInput(joined, in.Path, nil, nil, nil); lErr == nil && loaded != nil {
				cands = loaded.Candidates
			}
		} else if raw, rErr := os.ReadFile(joined); rErr == nil {
			if fds, uErr := schema.UnmarshalIsolatedDescriptorSet(raw); uErr == nil {
				for _, fp := range fds.GetFile() {
					if p := fp.GetName(); p != "" && !schema.IsWellKnownImport(p) {
						cands = append(cands, p)
					}
				}
			}
		}
		if len(cands) == 0 {
			continue
		}
		var livePatterns []string
		for _, pat := range in.Files {
			if matched, fErr := schema.FilterGlobFilesAllowEmpty(cands, []string{pat}, "", nil); fErr == nil && len(matched) > 0 {
				livePatterns = append(livePatterns, pat)
			}
		}
		if len(livePatterns) == 0 {
			continue
		}
		cp := in
		cp.Files = livePatterns
		out = append(out, cp)
	}
	return out, true
}

func isDirInsideOrEqual(child, parent string) bool {
	return config.IsPathInsideOrEqual(child, parent)
}

func manifestFreeCheckedHostDirs(world *schema.World, checked []string) []string {
	if world == nil || len(checked) == 0 {
		return nil
	}
	checkedSet := make(map[string]bool, len(checked))
	for _, p := range checked {
		checkedSet[p] = true
	}
	var dirs []string
	seen := make(map[string]bool)
	for _, src := range world.Sources {
		if !src.IsOwned() {
			continue
		}
		for _, imp := range src.SortedProtos() {
			if !checkedSet[imp] {
				continue
			}
			hp := src.ProtoHostPath[imp]
			if hp == "" {
				continue
			}
			dir := filepath.Dir(filepath.Clean(hp))
			if eval, err := config.EvalExistingPath(dir); err == nil {
				dir = eval
			}
			if !seen[dir] {
				seen[dir] = true
				dirs = append(dirs, dir)
			}
		}
	}
	return dirs
}

func resolveFirstTargetExistingDir(targets []string, baseDir string) string {
	for _, rawT := range targets {
		slashT := filepath.ToSlash(rawT)
		if schema.IsWellKnownImport(slashT) {
			continue
		}
		tAbs := rawT
		if !filepath.IsAbs(tAbs) && baseDir != "" {
			tAbs = filepath.Join(baseDir, rawT)
		}
		if eval, err := config.EvalExistingPath(tAbs); err == nil {
			if st, sErr := os.Stat(eval); sErr == nil {
				if st.IsDir() {
					return eval
				}
				return filepath.Dir(eval)
			}
		}
		parent := filepath.Dir(filepath.Clean(tAbs))
		if evalParent, err := config.EvalExistingPath(parent); err == nil {
			return evalParent
		}
	}
	return ""
}

func materializeLocalGitBaseline(ctx context.Context, rev, baseDir string, opts BaselineOptions) (*Population, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	absDir, err := config.EvalExistingPath(baseDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	var wd string
	if opts.World != nil && opts.World.WorkingDir != "" {
		if evalWD, wErr := config.EvalExistingPath(opts.World.WorkingDir); wErr == nil {
			wd = evalWD
		}
	}

	hasExplicitBreakingInputs := opts.Manifest != nil && opts.Manifest.Breaking != nil && len(opts.Manifest.Breaking.Inputs) > 0
	isManifestFreeDefault := !hasExplicitBreakingInputs && opts.World != nil && opts.World.Mode == schema.ModeManifestFree

	anchorDir := absDir
	discoverStart := absDir
	var checkedDirs []string
	if !isManifestFreeDefault {
		if wd != "" && isDirInsideOrEqual(wd, anchorDir) {
			discoverStart = wd
		}
	} else {
		checkedDirs = manifestFreeCheckedHostDirs(opts.World, opts.NewChecked)
		switch {
		case len(checkedDirs) > 0:
			discoverStart = checkedDirs[0]
			if wd != "" && isDirInsideOrEqual(wd, discoverStart) {
				discoverStart = wd
			}
		case len(opts.Targets) > 0:
			if td := resolveFirstTargetExistingDir(opts.Targets, cmp.Or(wd, absDir)); td != "" {
				discoverStart = td
			} else if wd != "" {
				discoverStart = wd
			}
		default:
			if wd != "" {
				discoverStart = wd
			} else if len(opts.World.Sources) > 0 && opts.World.Sources[0].ModuleDir != "" {
				if srcDir, sErr := config.EvalExistingPath(opts.World.Sources[0].ModuleDir); sErr == nil {
					discoverStart = srcDir
				}
			}
		}
		anchorDir = discoverStart
	}

	discOpts, err := fetch.ResolveGitDiscoveryOptions(ctx, getenv)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}

	layout, err := git.Discover(ctx, discoverStart, discOpts)
	if err != nil {
		return nil, fmt.Errorf("%w: discovering Git repository at %s: %v", ErrBaseline, discoverStart, err)
	}
	repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		return nil, fmt.Errorf("%w: opening Git repository: %v", ErrBaseline, err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	relSubdir := "."
	wtRoot := ""
	if layout.WorktreeRoot != "" {
		wClean, wErr := config.EvalExistingPath(layout.WorktreeRoot)
		if wErr != nil {
			wClean = filepath.Clean(layout.WorktreeRoot)
		}
		wtRoot = wClean
		if isManifestFreeDefault {
			for _, cd := range checkedDirs {
				if !isDirInsideOrEqual(cd, wtRoot) {
					return nil, fmt.Errorf("%w: checked file directory %s lies outside Git worktree %s", ErrBaseline, cd, wtRoot)
				}
			}
			if len(opts.IncludeDirs) == 0 && len(opts.Targets) > 0 {
				for _, src := range opts.World.Sources {
					if !src.IsOwned() || src.ModuleDir == "" {
						continue
					}
					srcDir := filepath.Clean(src.ModuleDir)
					if eval, sErr := config.EvalExistingPath(srcDir); sErr == nil {
						srcDir = eval
					}
					if !isDirInsideOrEqual(srcDir, wtRoot) {
						return nil, fmt.Errorf("%w: target directory %s lies outside Git worktree %s", ErrBaseline, srcDir, wtRoot)
					}
				}
			}
			switch {
			case len(opts.IncludeDirs) > 0:
				if len(opts.Targets) == 0 && wd != "" && isDirInsideOrEqual(wd, wtRoot) {
					anchorDir = wd
				} else {
					anchorDir = wtRoot
				}
			case len(opts.World.Sources) == 1 && opts.World.Sources[0].ModuleDir != "":
				anchorDir = wtRoot
				if srcDir, sErr := config.EvalExistingPath(opts.World.Sources[0].ModuleDir); sErr == nil && isDirInsideOrEqual(srcDir, wtRoot) {
					anchorDir = srcDir
				}
			case len(opts.World.Sources) > 1:
				anchorDir = wtRoot
			default:
				if wd != "" && isDirInsideOrEqual(wd, wtRoot) {
					anchorDir = wd
				} else {
					anchorDir = wtRoot
				}
			}
		}
		if r, rErr := filepath.Rel(wtRoot, anchorDir); rErr == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			relSubdir = filepath.ToSlash(r)
		}
	}

	dateParser := gitdate.NewDateParser(time.Now())

	parseOpts := revparse.DefaultParseOptions()
	parseOpts.DateParser = dateParser
	expr, err := revparse.ParseWithOptions(repo.Format(), rev, parseOpts)
	if err != nil {
		return nil, fmt.Errorf("%w: parsing Git revision %q: %v", ErrBaseline, rev, err)
	}

	resOpts := revparse.DefaultResolveOptions()
	resOpts.History = revparse.HistoryFromReferences(repo.References())
	resOpts.DateParser = dateParser

	resolved, err := revparse.ResolveObject(ctx, repo.Objects(), repo.References(), expr, resOpts)
	if err != nil {
		return nil, fmt.Errorf("%w: resolving Git revision %q: %v", ErrBaseline, rev, err)
	}
	obj, err := repo.Objects().Object(ctx, resolved.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: reading Git object %s for %q: %v", ErrBaseline, resolved.ID, rev, err)
	}
	rootTree, err := revision.PeelToTree(ctx, obj)
	if err != nil {
		return nil, fmt.Errorf("%w: peeling Git revision %q to tree: %v", ErrBaseline, rev, err)
	}

	treeFS := object.NewTreeFS(ctx, rootTree)
	return materializeTreeFSBaseline(ctx, treeFS, relSubdir, wtRoot, rev, opts)
}

func materializeRemoteGitBaseline(ctx context.Context, raw string, opts BaselineOptions) (*Population, error) {
	if opts.OfflineOnly {
		return nil, fmt.Errorf("%w: %w: remote Git baseline %q cannot be fetched", ErrBaseline, ErrOfflineUnpinned, raw)
	}
	idx := strings.Index(raw, ".git#")
	repoURL := raw[:idx+4]
	fragment := raw[idx+5:]

	refSpec := fragment
	relSubdir := "."
	if before, after, hasOpt := strings.Cut(fragment, ","); hasOpt {
		refSpec = before
		for kv := range strings.SplitSeq(after, ",") {
			if sub, ok := strings.CutPrefix(kv, "subdir="); ok && sub != "" {
				cleanSub, vErr := config.ValidateRootSubdir(sub)
				if vErr != nil {
					return nil, fmt.Errorf("%w: invalid subdir in %q: %v", ErrBaseline, raw, vErr)
				}
				relSubdir = cleanSub
			} else {
				return nil, fmt.Errorf("%w: unsupported option %q in remote Git baseline %q", ErrBaseline, kv, raw)
			}
		}
	}
	// When no explicit `,subdir=` was given and the active project sits inside a Git subdirectory
	// matching the same layout, default to `.` at the remote root unless `pb.yaml` sets `root`.
	if strings.TrimSpace(refSpec) == "" {
		return nil, fmt.Errorf("%w: empty ref in remote Git baseline %q", ErrBaseline, raw)
	}

	peer, err := dialRemoteGitBaseline(ctx, repoURL, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: dialing %s: %v", ErrBaseline, repoURL, err)
	}
	defer peer.Close()

	lopts := transport.DefaultListRefsOptions()
	lopts.RefPrefixes = []string{"HEAD", "refs/heads/", "refs/tags/"}
	listing, err := peer.ListRefs(ctx, lopts)
	if err != nil {
		return nil, fmt.Errorf("%w: listing refs on %s: %v", ErrBaseline, repoURL, err)
	}
	if listing.Recognition != transport.RecognitionPresent {
		return nil, fmt.Errorf("%w: remote Git repository %s not found", ErrBaseline, repoURL)
	}

	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format: listing.Format,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	defer quar.Discard()

	targetID, directReady, err := resolveOrFetchRemoteSkeleton(ctx, peer, &listing, quar, refSpec, repoURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
	}
	if !directReady {
		// Round 1: shallow `blob:none` commit + tree skeleton fetch (`REQ-mod-private-transport`).
		if err := fetch.FetchSkeleton(ctx, peer, &listing, quar, []object.ID{targetID}, true); err != nil {
			// Fallback for remotes rejecting non-tip direct OID wants: fetch `blob:none` skeleton from advertised tips.
			if tipErr := fetch.FetchAllTipsSkeleton(ctx, peer, &listing, quar); tipErr != nil {
				return nil, fmt.Errorf("%w: fetching tree skeleton for %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
			}
		}
	}

	reader := quar.UnionView()
	rootObj, err := reader.Object(ctx, targetID)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s from %s: %v", ErrBaseline, targetID, repoURL, err)
	}
	rootObj = object.BindReader(rootObj, reader)
	rootTree, err := revision.PeelToTree(ctx, rootObj)
	if err != nil {
		return nil, fmt.Errorf("%w: peeling %s#%s to tree: %v", ErrBaseline, repoURL, refSpec, err)
	}

	// Collect ONLY the blob IDs required to reconstruct `pb.work`, `pb.yaml`, `pb.lock`, `*.proto`, and `*.binpb`.
	blobIDs, err := collectSchemaBlobIDs(ctx, reader, rootTree)
	if err != nil {
		return nil, fmt.Errorf("%w: walking tree of %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
	}
	if len(blobIDs) > 0 {
		if err := fetch.FetchBlobs(ctx, peer, &listing, quar, blobIDs); err != nil {
			return nil, fmt.Errorf("%w: fetching schema blobs for %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
		}
	}

	boundTree, _ := object.BindReader(rootTree, reader).(object.Tree)
	treeFS := object.NewTreeFS(ctx, boundTree)
	return materializeTreeFSBaseline(ctx, treeFS, relSubdir, "", raw, opts)
}

func dialRemoteGitBaseline(ctx context.Context, rawRepoURL string, opts BaselineOptions) (transport.Peer, error) {
	if opts.RemoteGitDial != nil {
		return opts.RemoteGitDial(ctx, rawRepoURL)
	}
	return fetch.DialRemoteRepo(ctx, rawRepoURL, opts.ClientOptions, opts.Getenv)
}

func resolveOrFetchRemoteSkeleton(
	ctx context.Context,
	peer transport.Peer,
	listing *transport.ListResult,
	quar *transport.FetchQuarantine,
	refSpec, repoURL string,
) (object.ID, bool, error) {
	byName := make(map[string]transport.ServedRef, len(listing.Refs))
	for _, r := range listing.Refs {
		if !r.Unborn && r.ID.IsSet() {
			byName[r.Name.String()] = r
		}
	}
	for _, cand := range []string{
		refSpec,
		"refs/heads/" + refSpec,
		"refs/tags/" + refSpec,
	} {
		if r, ok := byName[cand]; ok {
			return r.ID, false, nil
		}
	}
	if id, err := object.ParseID(listing.Format, refSpec); err == nil {
		return id, false, nil
	}
	if normPrefix, pErr := object.AdmitResolvePrefix(ctx, listing.Format, object.MinAbbrevLen, refSpec); pErr == nil {
		var tipMatches []object.ID
		seenTip := make(map[object.ID]bool)
		for _, r := range listing.Refs {
			if !r.Unborn && r.ID.IsSet() && !seenTip[r.ID] && object.MatchesPrefix(r.ID, normPrefix) {
				seenTip[r.ID] = true
				tipMatches = append(tipMatches, r.ID)
			}
		}
		if len(tipMatches) == 1 {
			return tipMatches[0], false, nil
		}
		// Fetch `blob:none` commit+tree skeleton across advertised tips and resolve prefix in quarantine.
		if err := fetch.FetchAllTipsSkeleton(ctx, peer, listing, quar); err != nil {
			return object.ID{}, false, fmt.Errorf("fetching commit skeleton to resolve %q on %s: %v", refSpec, repoURL, err)
		}
		union := quar.UnionView()
		if pr, ok := object.UnwrapAs[object.PrefixResolver](union); ok {
			id, rErr := pr.ResolvePrefix(ctx, normPrefix)
			if rErr != nil {
				return object.ID{}, false, rErr
			}
			return id, true, nil
		}
	}
	return object.ID{}, false, fmt.Errorf("reference %q not found on remote", refSpec)
}

func collectSchemaBlobIDs(ctx context.Context, r object.Reader, tr object.Tree) ([]object.ID, error) {
	var out []object.ID
	seen := make(map[object.ID]bool)
	var walk func(t object.Tree) error
	walk = func(t object.Tree) error {
		entries, err := t.Entries(ctx)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.Mode() == object.ModeDir {
				if name == ".git" || name == "@v" {
					continue
				}
				subObj, sErr := r.Object(ctx, ent.TargetID())
				if sErr != nil {
					return sErr
				}
				subTree, ok := subObj.(object.Tree)
				if !ok {
					return fmt.Errorf("entry %q is not a tree", name)
				}
				if err := walk(subTree); err != nil {
					return err
				}
				continue
			}
			if ent.Mode() != object.ModeRegular && ent.Mode() != object.ModeExecutable && ent.Mode() != object.ModeDeprecatedGroupWritable {
				continue
			}
			if isHistoricalSchemaFilename(name) && !seen[ent.TargetID()] {
				seen[ent.TargetID()] = true
				out = append(out, ent.TargetID())
			}
		}
		return nil
	}
	if err := walk(tr); err != nil {
		return nil, err
	}
	return out, nil
}

func isHistoricalSchemaFilename(name string) bool {
	return config.IsConfigFileName(name) ||
		config.IsProtoFileName(name) ||
		(strings.HasSuffix(name, ".binpb") && len(name) > len(".binpb"))
}

func hasASCIIDrivePrefix(s string) bool {
	return len(s) >= 2 && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) && s[1] == ':'
}

func joinHistoricalRepoRel(baseDir, raw string) (string, bool) {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") || hasASCIIDrivePrefix(raw) || filepath.IsAbs(raw) {
		return "", false
	}
	base := path.Clean(baseDir)
	if base == "" {
		base = "."
	}
	cleaned := path.Clean(path.Join(base, strings.ReplaceAll(raw, "\\", "/")))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	if cleaned == "" {
		cleaned = "."
	}
	return cleaned, true
}

func resolveHistoricalWorkRef(wtRoot string, opts BaselineOptions) string {
	if wtRoot != "" {
		return wtRoot
	}
	if opts.World != nil && opts.World.WorkingDir != "" {
		if eval, err := config.EvalExistingPath(opts.World.WorkingDir); err == nil {
			return eval
		}
		return filepath.Clean(opts.World.WorkingDir)
	}
	return ""
}

func mapHistoricalHostToRepo(hostPath, start, wtRoot, workRef string, opts BaselineOptions) (repoRel string, absHost string, inRepo bool) {
	abs := hostPath
	if !filepath.IsAbs(abs) && opts.World != nil && opts.World.WorkingDir != "" {
		abs = filepath.Join(opts.World.WorkingDir, abs)
	}
	if eval, err := config.EvalExistingPath(abs); err == nil {
		abs = eval
	} else {
		abs = filepath.Clean(abs)
	}
	if wtRoot != "" {
		if rel, err := filepath.Rel(wtRoot, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return path.Clean(filepath.ToSlash(rel)), abs, true
		}
		return "", abs, false
	}
	if workRef != "" {
		if rel, err := filepath.Rel(workRef, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if joined, ok := joinHistoricalRepoRel(start, rel); ok {
				return joined, abs, true
			}
		}
	}
	return "", abs, false
}

func collapseHistoricalRoots(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	dedup := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, r := range in {
		c := path.Clean(r)
		if c == "" {
			c = "."
		}
		if !seen[c] {
			seen[c] = true
			dedup = append(dedup, c)
		}
	}
	if seen["."] {
		return []string{"."}
	}
	sort.Slice(dedup, func(i, j int) bool {
		if len(dedup[i]) != len(dedup[j]) {
			return len(dedup[i]) < len(dedup[j])
		}
		return dedup[i] < dedup[j]
	})
	var kept []string
	for _, cand := range dedup {
		covered := false
		for _, prev := range kept {
			if cand == prev || strings.HasPrefix(cand, prev+"/") {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, cand)
		}
	}
	sort.Strings(kept)
	return kept
}

func collectHistoricalScope(
	treeFS *object.TreeFS,
	relSubdir, wtRoot, workRef string,
	isManifestFreeDefault bool,
	opts BaselineOptions,
) ([]string, []string, map[string][]byte, error) {
	start := path.Clean(filepath.ToSlash(relSubdir))
	if start == "" {
		start = "."
	}

	dirCache := make(map[string][]fs.DirEntry)
	readDirCached := func(dir string) ([]fs.DirEntry, error) {
		if ents, ok := dirCache[dir]; ok {
			return ents, nil
		}
		ents, err := fs.ReadDir(treeFS, dir)
		if err != nil {
			return nil, err
		}
		dirCache[dir] = ents
		return ents, nil
	}
	cachedRaw := make(map[string][]byte)
	readFileCached := func(p string) ([]byte, error) {
		if raw, ok := cachedRaw[p]; ok {
			return raw, nil
		}
		raw, err := treeFS.ReadFile(p)
		if err != nil {
			return nil, err
		}
		cachedRaw[p] = raw
		return raw, nil
	}
	lookupEntry := func(p string) (fs.DirEntry, bool, error) {
		p = path.Clean(p)
		if p == "." {
			return nil, true, nil
		}
		parts := strings.Split(p, "/")
		cur := "."
		for idx, part := range parts {
			ents, err := readDirCached(cur)
			if err != nil {
				return nil, false, err
			}
			var found fs.DirEntry
			for _, e := range ents {
				if e.Name() == part {
					found = e
					break
				}
			}
			if found == nil {
				return nil, false, nil
			}
			if idx == len(parts)-1 {
				return found, true, nil
			}
			if !found.IsDir() {
				return nil, false, nil
			}
			if cur == "." {
				cur = part
			} else {
				cur = cur + "/" + part
			}
		}
		return nil, false, nil
	}

	var explicitFiles []string
	explicitSeen := make(map[string]bool)
	addFile := func(p string) {
		p = path.Clean(p)
		if !explicitSeen[p] {
			explicitSeen[p] = true
			explicitFiles = append(explicitFiles, p)
		}
	}

	var roots []string
	addTarget := func(p string) error {
		p = path.Clean(p)
		if p == "." {
			roots = append(roots, ".")
			return nil
		}
		ent, ok, err := lookupEntry(p)
		if err != nil || !ok {
			return err
		}
		if ent.IsDir() {
			roots = append(roots, p)
			return nil
		}
		if ent.Type()&fs.ModeSymlink != 0 {
			if config.IsConfigFileName(ent.Name()) {
				return fmt.Errorf("historical %s at %s must not be a symbolic link", ent.Name(), p)
			}
			return nil
		}
		if ent.Type().IsRegular() && isHistoricalSchemaFilename(ent.Name()) {
			addFile(p)
		}
		return nil
	}

	addInputSpec := func(baseDir string, in config.InputSpec) error {
		if in.Path != "" {
			if p, ok := joinHistoricalRepoRel(baseDir, in.Path); ok {
				if err := addTarget(p); err != nil {
					return err
				}
			}
		}
		if in.DescriptorSet != "" {
			if p, ok := joinHistoricalRepoRel(baseDir, in.DescriptorSet); ok {
				if err := addTarget(p); err != nil {
					return err
				}
			}
		}
		return nil
	}

	// Explicit `-I` flags force `ModeManifestFree` over `histIncludeDirs`, so materialize
	// strictly the mapped in-repo include roots (plus active local breaking inputs, if any).
	if len(opts.IncludeDirs) > 0 {
		for _, inc := range opts.IncludeDirs {
			if p, _, ok := mapHistoricalHostToRepo(inc, start, wtRoot, workRef, opts); ok {
				if err := addTarget(p); err != nil {
					return nil, nil, nil, err
				}
			}
		}
		if opts.Manifest != nil && opts.Manifest.Breaking != nil {
			for _, in := range opts.Manifest.Breaking.Inputs {
				if err := addInputSpec(start, in); err != nil {
					return nil, nil, nil, err
				}
			}
		}
		sort.Strings(explicitFiles)
		return explicitFiles, collapseHistoricalRoots(roots), cachedRaw, nil
	}

	// Record ancestor control manifests (`pb.work`, `pb.yaml`, `pb.lock`) up to repo root
	// using directory listings only (zero unrelated sibling blob reads).
	nearestWork := ""
	nearestManifest := ""
	for cur := start; ; {
		ents, err := readDirCached(cur)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, e := range ents {
			name := e.Name()
			if !config.IsConfigFileName(name) {
				continue
			}
			fp := name
			if cur != "." {
				fp = cur + "/" + name
			}
			if e.Type()&fs.ModeSymlink != 0 {
				return nil, nil, nil, fmt.Errorf("historical %s at %s must not be a symbolic link", name, fp)
			}
			if !e.Type().IsRegular() {
				continue
			}
			addFile(fp)
			if name == config.WorkFileName && nearestWork == "" {
				nearestWork = cur
			}
			if name == config.ManifestFileName && nearestManifest == "" {
				nearestManifest = cur
			}
		}
		if cur == "." {
			break
		}
		cur = path.Dir(cur)
	}

	inspectManifest := func(modDir string, workReplace map[string]config.ReplaceTarget) error {
		modDir = path.Clean(modDir)
		if modDir != "." {
			ent, ok, err := lookupEntry(modDir)
			if err != nil || !ok || !ent.IsDir() {
				return err
			}
		}
		ents, err := readDirCached(modDir)
		if err != nil {
			return err
		}
		manifestPath := ""
		for _, e := range ents {
			name := e.Name()
			if !config.IsConfigFileName(name) {
				continue
			}
			fp := name
			if modDir != "." {
				fp = modDir + "/" + name
			}
			if e.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("historical %s at %s must not be a symbolic link", name, fp)
			}
			if !e.Type().IsRegular() {
				continue
			}
			addFile(fp)
			if name == config.ManifestFileName {
				manifestPath = fp
			}
		}
		if manifestPath == "" {
			return nil
		}
		raw, rErr := readFileCached(manifestPath)
		if rErr != nil {
			return rErr
		}
		m, pErr := config.ParseManifest(raw)
		if pErr != nil {
			// Leave malformed manifest materialized in `explicitFiles` so schema.LoadWorld reports its canonical error.
			return nil
		}
		if m.Module != "" {
			protoRoot := modDir
			if m.Root != "" && m.Root != "." {
				if p, ok := joinHistoricalRepoRel(modDir, m.Root); ok {
					protoRoot = p
				}
			}
			if err := addTarget(protoRoot); err != nil {
				return err
			}
		}
		for modPath, rt := range m.Replace {
			if _, overridden := workReplace[modPath]; overridden {
				continue
			}
			if rt.IsDir() {
				if p, ok := joinHistoricalRepoRel(modDir, rt.Dir); ok {
					if err := addTarget(p); err != nil {
						return err
					}
				}
			}
		}
		var inputErr error
		m.ForEachInputSpec(func(in config.InputSpec) {
			if inputErr != nil {
				return
			}
			inputErr = addInputSpec(modDir, in)
		})
		return inputErr
	}

	switch {
	case nearestWork != "":
		wp := config.WorkFileName
		if nearestWork != "." {
			wp = nearestWork + "/" + config.WorkFileName
		}
		raw, rErr := readFileCached(wp)
		if rErr != nil {
			return nil, nil, nil, rErr
		}
		if wf, pErr := config.ParseWork(raw); pErr == nil {
			for _, rt := range wf.Replace {
				if rt.IsDir() {
					if p, ok := joinHistoricalRepoRel(nearestWork, rt.Dir); ok {
						if err := addTarget(p); err != nil {
							return nil, nil, nil, err
						}
					}
				}
			}
			for _, u := range wf.Use {
				if p, ok := joinHistoricalRepoRel(nearestWork, u); ok {
					if err := inspectManifest(p, wf.Replace); err != nil {
						return nil, nil, nil, err
					}
				}
			}
		}

	case nearestManifest != "":
		if err := inspectManifest(nearestManifest, nil); err != nil {
			return nil, nil, nil, err
		}

	default:
		// Manifest-free at the historical revision.
		if isManifestFreeDefault && wtRoot != "" && opts.World != nil && len(opts.World.Sources) > 1 {
			for _, src := range opts.World.Sources {
				if !src.IsOwned() || src.ModuleDir == "" {
					continue
				}
				if p, _, ok := mapHistoricalHostToRepo(src.ModuleDir, start, wtRoot, workRef, opts); ok {
					if err := addTarget(p); err != nil {
						return nil, nil, nil, err
					}
				}
			}
		} else {
			walkStart := start
			if opts.Manifest != nil && opts.Manifest.Root != "" && opts.Manifest.Root != "." {
				if cand, ok := joinHistoricalRepoRel(start, opts.Manifest.Root); ok {
					if ent, exists, err := lookupEntry(cand); err != nil {
						return nil, nil, nil, err
					} else if exists && (cand == "." || ent.IsDir()) {
						walkStart = cand
					}
				}
			}
			if err := addTarget(walkStart); err != nil {
				return nil, nil, nil, err
			}
		}
		if opts.Manifest != nil && opts.Manifest.Breaking != nil {
			for _, in := range opts.Manifest.Breaking.Inputs {
				if err := addInputSpec(start, in); err != nil {
					return nil, nil, nil, err
				}
			}
		}
	}

	sort.Strings(explicitFiles)
	return explicitFiles, collapseHistoricalRoots(roots), cachedRaw, nil
}

func materializeTreeFSBaseline(ctx context.Context, treeFS *object.TreeFS, relSubdir, wtRoot, label string, opts BaselineOptions) (*Population, error) {
	isManifestFreeDefault := !(opts.Manifest != nil && opts.Manifest.Breaking != nil && len(opts.Manifest.Breaking.Inputs) > 0) &&
		opts.World != nil && opts.World.Mode == schema.ModeManifestFree

	st, err := treeFS.Stat(relSubdir)
	if err != nil {
		if isManifestFreeDefault && errors.Is(err, fs.ErrNotExist) {
			return &Population{Set: NewSet(nil)}, nil
		}
		return nil, fmt.Errorf("%w: directory %q absent in baseline %q: %v", ErrBaseline, relSubdir, label, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%w: %q is not a directory in baseline %q", ErrBaseline, relSubdir, label)
	}

	tmpDir, err := os.MkdirTemp("", "pb-against-git-*")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	defer os.RemoveAll(tmpDir)

	histWorkDir := filepath.Join(tmpDir, filepath.FromSlash(relSubdir))
	if err := os.MkdirAll(histWorkDir, 0o755); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}

	startRel := path.Clean(filepath.ToSlash(relSubdir))
	if startRel == "" {
		startRel = "."
	}
	if wtRoot != "" {
		if eval, eErr := config.EvalExistingPath(wtRoot); eErr == nil {
			wtRoot = eval
		} else {
			wtRoot = filepath.Clean(wtRoot)
		}
	}
	workRef := resolveHistoricalWorkRef(wtRoot, opts)

	// Materialize ONLY the scoped historical subtrees reachable from `relSubdir`
	// (ancestor control manifests, declared `<root>` / `pb.work` `use` members,
	// active in-repo local `replace` targets, local `inputs`, and in-repo
	// `-I`/multi-target roots), so unrelated directories (including missing
	// promisor blobs in sparse/partial monorepo clones) are never read. Reject
	// symlinks on control manifests (`REQ-mod-archive-format`).
	explicitFiles, walkRoots, cachedRaw, sErr := collectHistoricalScope(treeFS, startRel, wtRoot, workRef, isManifestFreeDefault, opts)
	if sErr != nil {
		return nil, fmt.Errorf("%w: materializing historical tree for %q: %v", ErrBaseline, label, sErr)
	}
	written := make(map[string]bool, len(explicitFiles))
	writeTreeFile := func(p string) error {
		if written[p] {
			return nil
		}
		raw, ok := cachedRaw[p]
		if !ok {
			var rErr error
			raw, rErr = treeFS.ReadFile(p)
			if rErr != nil {
				return rErr
			}
		}
		dest := filepath.Join(tmpDir, filepath.FromSlash(p))
		if mkErr := os.MkdirAll(filepath.Dir(dest), 0o755); mkErr != nil {
			return mkErr
		}
		if wErr := os.WriteFile(dest, raw, 0o644); wErr != nil {
			return wErr
		}
		written[p] = true
		return nil
	}
	for _, fp := range explicitFiles {
		if err := writeTreeFile(fp); err != nil {
			return nil, fmt.Errorf("%w: materializing historical tree for %q: %v", ErrBaseline, label, err)
		}
	}
	for _, root := range walkRoots {
		wErr := fs.WalkDir(treeFS, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := d.Name()
			if d.IsDir() {
				if name == ".git" || name == "@v" {
					return fs.SkipDir
				}
				return os.MkdirAll(filepath.Join(tmpDir, filepath.FromSlash(p)), 0o755)
			}
			if d.Type()&fs.ModeSymlink != 0 {
				if config.IsConfigFileName(name) {
					return fmt.Errorf("historical %s at %s must not be a symbolic link", name, p)
				}
				return nil
			}
			if !d.Type().IsRegular() || !isHistoricalSchemaFilename(name) {
				return nil
			}
			return writeTreeFile(p)
		})
		if wErr != nil {
			return nil, fmt.Errorf("%w: materializing historical tree for %q: %v", ErrBaseline, label, wErr)
		}
	}

	var histIncludeDirs []string
	sawInRepoInc := false
	mappedInRepoInc := false
	for _, inc := range opts.IncludeDirs {
		if repoRel, incAbs, inRepo := mapHistoricalHostToRepo(inc, startRel, wtRoot, workRef, opts); inRepo {
			sawInRepoInc = true
			mapped := filepath.Join(tmpDir, filepath.FromSlash(repoRel))
			if stInc, sErr := os.Stat(mapped); sErr == nil && stInc.IsDir() {
				histIncludeDirs = append(histIncludeDirs, mapped)
				mappedInRepoInc = true
			}
		} else {
			histIncludeDirs = append(histIncludeDirs, incAbs)
		}
	}
	if sawInRepoInc && !mappedInRepoInc {
		return &Population{Set: NewSet(nil)}, nil
	}

	// In multi-target `ModeManifestFree` without `-I` (`pb breaking --against HEAD dir1 dir2`),
	// map each owned target root inside `wtRoot` that existed at `rev` into `histIncludeDirs`.
	if len(opts.IncludeDirs) == 0 && isManifestFreeDefault && wtRoot != "" && len(opts.World.Sources) > 1 && !hasControlManifestUpTo(histWorkDir, tmpDir) {
		for _, src := range opts.World.Sources {
			if !src.IsOwned() || src.ModuleDir == "" {
				continue
			}
			if repoRel, _, inRepo := mapHistoricalHostToRepo(src.ModuleDir, startRel, wtRoot, workRef, opts); inRepo {
				mapped := filepath.Join(tmpDir, filepath.FromSlash(repoRel))
				if stSrc, sErr := os.Stat(mapped); sErr == nil && stSrc.IsDir() && !slices.Contains(histIncludeDirs, mapped) {
					histIncludeDirs = append(histIncludeDirs, mapped)
				}
			}
		}
		if len(histIncludeDirs) == 0 {
			return &Population{Set: NewSet(nil)}, nil
		}
	}

	// If `histWorkDir` and its ancestors up to `tmpDir` predate `pb.yaml` / `pb.work` and the active
	// uncommitted `pb.yaml` declares `root: <subdir>`, root historical manifest-free discovery at
	// `<histWorkDir>/<root>` so import paths align 1:1 even in monorepos with unrelated sibling manifests.
	if len(histIncludeDirs) == 0 && !hasControlManifestUpTo(histWorkDir, tmpDir) && opts.Manifest != nil && opts.Manifest.Root != "" && opts.Manifest.Root != "." {
		candRoot := filepath.Join(histWorkDir, filepath.FromSlash(opts.Manifest.Root))
		if stRoot, sErr := os.Stat(candRoot); sErr == nil && stRoot.IsDir() {
			histIncludeDirs = []string{candRoot}
		}
	}

	oldWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    histWorkDir,
		IncludeDirs:   histIncludeDirs,
		Cache:         opts.Cache,
		Client:        opts.Client,
		ClientOptions: opts.ClientOptions,
		TrustedRoot:   opts.TrustedRoot,
		OfflineOnly:   opts.OfflineOnly,
		Getenv:        opts.Getenv,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: loading historical project at %q: %v", ErrBaseline, label, err)
	}
	if opts.OfflineOnly && len(oldWorld.Unpinned) > 0 {
		return nil, fmt.Errorf("%w: %w: historical project at %q has uncached dependencies", ErrBaseline, ErrOfflineUnpinned, label)
	}

	pop, err := resolveHistoricalWorldPopulation(ctx, oldWorld, histWorkDir, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: compiling historical schema at %q: %v", ErrBaseline, label, err)
	}
	return pop, nil
}

func hasControlManifestUpTo(startDir, stopDir string) bool {
	cur := filepath.Clean(startDir)
	stop := filepath.Clean(stopDir)
	for {
		if _, err := os.Stat(filepath.Join(cur, config.ManifestFileName)); err == nil {
			return true
		}
		if _, err := os.Stat(filepath.Join(cur, config.WorkFileName)); err == nil {
			return true
		}
		if cur == stop {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func singleActiveManifest(w *schema.World) *config.Manifest {
	if w == nil {
		return nil
	}
	var active *config.Manifest
	count := 0
	for _, src := range w.Sources {
		if !src.IsOwned() || src.Manifest == nil {
			continue
		}
		if w.Mode == schema.ModeWorkspace && w.ActiveMember != "." && src.RelDir != w.ActiveMember {
			continue
		}
		active = src.Manifest
		count++
	}
	if count == 1 {
		return active
	}
	return nil
}

// --- High-Level `Lint`, `Breaking`, and `Check` Entry Points ---

// LintOptions configures `Lint` (`pb lint [--fix]`).
type LintOptions struct {
	World          *schema.World
	WorkingDir     string
	IncludeDirs    []string
	Targets        []string
	ConfigOverride *config.Manifest // optional `--config <path>` override
	ConfigDir      string           // base directory of `ConfigOverride`
	PrecompiledSet *Set             // optional pre-compiled owned closure when Targets and lint.inputs are empty
	Fix            bool             // `pb lint --fix`
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	Locked         bool
	OfflineOnly    bool
	UpdateLock     bool
	Getenv         func(string) string
}

// BreakingOptions configures `Breaking` (`pb breaking [--against <ref>]`).
type BreakingOptions struct {
	World          *schema.World
	WorkingDir     string
	IncludeDirs    []string
	Targets        []string
	Against        string           // `--against <target>`, overriding `breaking.against`
	ConfigOverride *config.Manifest // optional `--config <path>` override
	ConfigDir      string
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	Locked         bool
	OfflineOnly    bool
	UpdateLock     bool
	Getenv         func(string) string
	RemoteGitDial  func(ctx context.Context, rawRepoURL string) (transport.Peer, error)
}

// CheckOptions configures `Check` (`pb check [--against <ref>]`).
type CheckOptions struct {
	World          *schema.World
	WorkingDir     string
	IncludeDirs    []string
	Targets        []string
	Against        string           // `--against <target>`, overriding `breaking.against`
	ConfigOverride *config.Manifest // optional `--config <path>` override
	ConfigDir      string
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	Locked         bool
	OfflineOnly    bool
	UpdateLock     bool
	Getenv         func(string) string
	RemoteGitDial  func(ctx context.Context, rawRepoURL string) (transport.Peer, error)
}

type checkUnit struct {
	baseDir        string
	manifest       *config.Manifest
	targets        []string
	ownedRelDir    string
	hasOwnedRelDir bool
}

func resolveCheckUnits(world *schema.World, override *config.Manifest, overrideDir string, cliTargets []string) ([]checkUnit, error) {
	if override != nil {
		dir := overrideDir
		if dir == "" {
			dir = world.WorkingDir
		}
		dirClean := filepath.Clean(dir)
		if eval, err := config.EvalExistingPath(dirClean); err == nil {
			dirClean = eval
		}
		var ownedRel string
		hasRel := false
		for _, s := range world.Sources {
			modClean := filepath.Clean(s.ModuleDir)
			if eval, err := config.EvalExistingPath(modClean); err == nil {
				modClean = eval
			}
			if s.IsOwned() && modClean == dirClean {
				ownedRel = s.RelDir
				hasRel = true
				break
			}
		}
		return []checkUnit{{baseDir: dirClean, manifest: override, targets: cliTargets, ownedRelDir: ownedRel, hasOwnedRelDir: hasRel}}, nil
	}
	if world.Mode == schema.ModeManifestFree {
		return []checkUnit{{baseDir: world.WorkingDir, manifest: &config.Manifest{}, targets: cliTargets}}, nil
	}

	var owned []schema.ModuleSource
	for _, s := range world.Sources {
		if !s.IsOwned() {
			continue
		}
		if world.Mode == schema.ModeWorkspace && len(cliTargets) == 0 && world.ActiveMember != "." && s.RelDir != world.ActiveMember {
			continue
		}
		owned = append(owned, s)
	}
	if len(owned) <= 1 {
		if len(owned) == 0 {
			return []checkUnit{{baseDir: world.WorkingDir, manifest: &config.Manifest{}, targets: cliTargets}}, nil
		}
		return []checkUnit{{
			baseDir:        owned[0].ModuleDir,
			manifest:       owned[0].Manifest,
			targets:        cliTargets,
			ownedRelDir:    owned[0].RelDir,
			hasOwnedRelDir: true,
		}}, nil
	}

	// Workspace with multiple active `use` members (`use: [".", "sub"]` safe via `ownedRelDir`).
	if len(cliTargets) == 0 {
		units := make([]checkUnit, 0, len(owned))
		for _, s := range owned {
			units = append(units, checkUnit{
				baseDir:        s.ModuleDir,
				manifest:       s.Manifest,
				ownedRelDir:    s.RelDir,
				hasOwnedRelDir: true,
			})
		}
		return units, nil
	}

	// Partition explicit CLI targets across `use` members while preserving directory target strings
	// (so deleted-file breaking checks inside targeted member directories continue to match `[base]`).
	if _, err := world.SelectOwnedHostPaths(cliTargets); err != nil {
		return nil, err
	}
	targetsByMember := partitionWorkspaceTargets(world, owned, cliTargets)
	var units []checkUnit
	for i, s := range owned {
		if len(targetsByMember[i]) > 0 {
			units = append(units, checkUnit{
				baseDir:        s.ModuleDir,
				manifest:       s.Manifest,
				targets:        targetsByMember[i],
				ownedRelDir:    s.RelDir,
				hasOwnedRelDir: true,
			})
		}
	}
	return units, nil
}

func partitionWorkspaceTargets(world *schema.World, owned []schema.ModuleSource, cliTargets []string) [][]string {
	out := make([][]string, len(owned))

	canonDir := func(p string) string {
		c := filepath.Clean(p)
		if eval, err := config.EvalExistingPath(c); err == nil {
			return eval
		}
		return c
	}
	modDirs := make([]string, len(owned))
	incDirs := make([]string, len(owned))
	for i, s := range owned {
		modDirs[i] = canonDir(s.ModuleDir)
		incDirs[i] = canonDir(s.IncludeDir)
	}

	for _, rawT := range cliTargets {
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(world.WorkingDir, rawT)
		}
		tClean := canonDir(tAbs)

		// 1. Exact owned host-file match.
		matchedExactFile := false
		for i, s := range owned {
			for _, hp := range s.ProtoHostPath {
				if canonDir(hp) == tClean {
					out[i] = append(out[i], rawT)
					matchedExactFile = true
					break
				}
			}
		}
		if matchedExactFile {
			continue
		}

		// 2. Directory / path containment:
		//    - Any member whose `ModuleDir` or `IncludeDir` lies at or inside `tClean` (e.g. `.` / `wsDir`
		//      enclosing all members, or `sub` targeting member `sub` even when `sub` sets `root: subpkg`)
		//      receives `rawT`.
		//    - When `tClean` is not itself a member's `ModuleDir`, also bind to the deepest enclosing member
		//      if `tClean` lies inside its `IncludeDir` (or inside its `ModuleDir` when no enclosed member matched).
		matchedMember := make([]bool, len(owned))
		isExactMemberDir := false
		matchedAny := false
		for i := range owned {
			if tClean == modDirs[i] {
				isExactMemberDir = true
			}
			if config.IsPathInsideOrEqual(modDirs[i], tClean) || config.IsPathInsideOrEqual(incDirs[i], tClean) {
				matchedMember[i] = true
				matchedAny = true
			}
		}
		if !isExactMemberDir {
			bestIdx := -1
			bestModLen := -1
			for i := range owned {
				if config.IsPathInsideOrEqual(tClean, incDirs[i]) || (!matchedAny && config.IsPathInsideOrEqual(tClean, modDirs[i])) {
					if len(modDirs[i]) > bestModLen {
						bestModLen = len(modDirs[i])
						bestIdx = i
					}
				}
			}
			if bestIdx >= 0 {
				matchedMember[bestIdx] = true
				matchedAny = true
			}
		}
		if matchedAny {
			for i := range owned {
				if matchedMember[i] {
					out[i] = append(out[i], rawT)
				}
			}
			continue
		}

		// 3. Logical import-path match (`acme/v1/foo.proto`).
		slashT := strings.TrimPrefix(filepath.ToSlash(rawT), "./")
		for i, s := range owned {
			if _, ok := s.ProtoFiles[slashT]; ok {
				out[i] = append(out[i], rawT)
			}
		}
	}
	return out
}

// Lint executes `pb lint [--fix]` (`REQ-rule-selection-and-inputs`, `REQ-rule-params-and-fixes`, `REQ-rule-suppressions`).
func Lint(ctx context.Context, opts LintOptions) (*Report, error) {
	if opts.Fix && opts.Overlay != nil {
		return nil, fmt.Errorf("%w: --fix cannot be combined with an in-memory editor overlay", ErrConfig)
	}
	world := opts.World
	if world == nil {
		var err error
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:     opts.WorkingDir,
			IncludeDirs:    opts.IncludeDirs,
			ConfigOverride: opts.ConfigOverride,
			ConfigDir:      opts.ConfigDir,
			Targets:        opts.Targets,
			Overlay:        opts.Overlay,
			Cache:          opts.Cache,
			Client:         opts.Client,
			ClientOptions:  opts.ClientOptions,
			TrustedRoot:    opts.TrustedRoot,
			Locked:         opts.Locked,
			OfflineOnly:    opts.OfflineOnly,
			Getenv:         opts.Getenv,
		})
		if err != nil {
			return nil, err
		}
	}
	if opts.Locked {
		trustOv, repOv, oErr := overridesFromManifest(opts.ConfigOverride, cmp.Or(opts.ConfigDir, world.WorkingDir))
		if oErr != nil {
			return nil, oErr
		}
		if err := verifyProjectLockedRulesets(ctx, world, RulesetLoadOptions{
			World:                world,
			TrustOverride:        trustOv,
			ReplacementsOverride: repOv,
			Overlay:              opts.Overlay,
			Cache:                opts.Cache,
			Client:               opts.Client,
			ClientOptions:        opts.ClientOptions,
			TrustedRoot:          opts.TrustedRoot,
			Locked:               true,
			OfflineOnly:          opts.OfflineOnly,
			Getenv:               opts.Getenv,
		}, opts.ConfigOverride, opts.ConfigDir); err != nil {
			return nil, err
		}
	}

	if !opts.Fix {
		report, _, _, _, _, err := runLintPass(ctx, world, opts)
		return report, err
	}

	// Converge quick-fixes iteratively in memory (`maxFixPasses` passes) before writing anything to disk
	// (`REQ-rule-params-and-fixes`), failing closed on oscillation, non-convergence, or broken syntax/schemas.
	origByHost := make(map[string][]byte)
	dirtyByHost := make(map[string][]byte)
	displayByHost := make(map[string]string)
	seenStates := map[[32]byte]bool{hashFixState(nil): true}
	allAppliedRules := make(map[string]bool)

	var finalReport *Report
	curWorld := world
	iterOpts := opts
	iterOpts.WorkingDir = world.WorkingDir

	for pass := 1; pass <= maxFixPasses; pass++ {
		rep, patchedPass, passOrig, passDisplay, applied, err := runLintPass(ctx, curWorld, iterOpts)
		if err != nil {
			if pass > 1 && len(allAppliedRules) > 0 {
				return nil, fmt.Errorf("--fix failed after pass %d (%s); no files were modified: %w",
					pass-1, strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", "), err)
			}
			return nil, err
		}
		if len(patchedPass) == 0 {
			finalReport = rep
			break
		}
		for _, r := range applied {
			allAppliedRules[r] = true
		}
		for hp, lbl := range passDisplay {
			if _, exists := displayByHost[hp]; !exists {
				displayByHost[hp] = lbl
			}
		}
		for hp, newBytes := range patchedPass {
			if _, recorded := origByHost[hp]; !recorded {
				origByHost[hp] = passOrig[hp]
			}
			if bytes.Equal(newBytes, origByHost[hp]) {
				delete(dirtyByHost, hp)
			} else {
				dirtyByHost[hp] = newBytes
			}
		}
		stateHash := hashFixState(dirtyByHost)
		if seenStates[stateHash] {
			return nil, fmt.Errorf("%w: quick-fix oscillated/cycled on pass %d (%s); no files were modified",
				ErrFixConflict, pass, strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", "))
		}
		seenStates[stateHash] = true

		ov := schema.NewOverlay()
		for _, hp := range slices.Sorted(maps.Keys(dirtyByHost)) {
			var ovErr error
			ov, ovErr = ov.WithFile(hp, dirtyByHost[hp])
			if ovErr != nil {
				return nil, ovErr
			}
		}
		iterOpts.World = nil
		iterOpts.PrecompiledSet = nil
		iterOpts.Overlay = ov
		iterOpts.UpdateLock = false
		nextWorld, lErr := schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:     iterOpts.WorkingDir,
			IncludeDirs:    iterOpts.IncludeDirs,
			ConfigOverride: iterOpts.ConfigOverride,
			ConfigDir:      iterOpts.ConfigDir,
			Targets:        iterOpts.Targets,
			Overlay:        ov,
			Cache:          iterOpts.Cache,
			Client:         iterOpts.Client,
			ClientOptions:  iterOpts.ClientOptions,
			TrustedRoot:    iterOpts.TrustedRoot,
			Locked:         iterOpts.Locked,
			OfflineOnly:    iterOpts.OfflineOnly,
			Getenv:         iterOpts.Getenv,
		})
		if lErr != nil {
			return nil, fmt.Errorf("--fix failed reloading workspace after pass %d (%s); no files were modified: %w",
				pass, strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", "), lErr)
		}
		curWorld = nextWorld

		if pass == maxFixPasses {
			checkRep, remPatched, _, _, remRules, cErr := runLintPass(ctx, curWorld, iterOpts)
			if cErr != nil {
				return nil, fmt.Errorf("--fix failed after pass %d (%s); no files were modified: %w",
					pass, strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", "), cErr)
			}
			if len(remPatched) > 0 {
				for _, r := range remRules {
					allAppliedRules[r] = true
				}
				return nil, fmt.Errorf("%w: quick-fix did not converge within %d passes (%s); no files were modified",
					ErrFixConflict, maxFixPasses, strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", "))
			}
			finalReport = checkRep
		}
	}

	if len(dirtyByHost) == 0 {
		return finalReport, nil
	}

	identityHostMap := make(map[string]string, len(dirtyByHost))
	var fixedLabels []string
	for hp := range dirtyByHost {
		identityHostMap[hp] = hp
		if lbl := displayByHost[hp]; lbl != "" {
			fixedLabels = append(fixedLabels, lbl)
		} else {
			fixedLabels = append(fixedLabels, hp)
		}
	}
	sort.Strings(fixedLabels)

	modifiedHost, err := ApplyFixesToDisk(dirtyByHost, identityHostMap)
	if err != nil {
		return nil, err
	}
	finalReport.FixedFiles = slices.Compact(fixedLabels)
	finalReport.ModifiedHost = modifiedHost
	return finalReport, nil
}

func runLintPass(ctx context.Context, world *schema.World, opts LintOptions) (*Report, map[string][]byte, map[string][]byte, map[string]string, []string, error) {
	units, err := resolveCheckUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Targets)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}

	var allFindings []Finding
	totalRules := 0

	var hostFixFindings []Finding
	hostSrcBytes := make(map[string][]byte)
	displayByHost := make(map[string]string)

	for _, u := range units {
		var lintCfg config.LintConfig
		if u.manifest != nil && u.manifest.Lint != nil {
			lintCfg = *u.manifest.Lint
		}

		var precompiled *Set
		if opts.World != nil && !opts.Fix && len(opts.Targets) == 0 && len(lintCfg.Inputs) == 0 && len(u.targets) == 0 && len(units) == 1 {
			precompiled = opts.PrecompiledSet
		}
		pop, pErr := resolveInputPopulationScoped(ctx, world, u.baseDir, opts.Overlay, lintCfg.Inputs, u.targets, u.ownedRelDir, u.hasOwnedRelDir, precompiled)
		if pErr != nil {
			return nil, nil, nil, nil, nil, pErr
		}

		trustOv, repOv, oErr := overridesFromManifest(opts.ConfigOverride, cmp.Or(opts.ConfigDir, u.baseDir))
		if oErr != nil {
			return nil, nil, nil, nil, nil, oErr
		}
		rulesets, _, rErr := LoadRulesets(ctx, RulesetLoadOptions{
			World:                world,
			BaseDir:              u.baseDir,
			TrustOverride:        trustOv,
			ReplacementsOverride: repOv,
			Overlay:              opts.Overlay,
			Cache:                opts.Cache,
			Client:               opts.Client,
			ClientOptions:        opts.ClientOptions,
			TrustedRoot:          opts.TrustedRoot,
			Locked:               opts.Locked,
			OfflineOnly:          opts.OfflineOnly,
			UpdateLock:           opts.UpdateLock && opts.ConfigOverride == nil,
			Getenv:               opts.Getenv,
		}, u.manifest.RulesetImports())
		if rErr != nil {
			return nil, nil, nil, nil, nil, rErr
		}

		selected, sErr := SelectRules(KindLint, rulesets, SelectionConfig{
			Enable:    lintCfg.Enable,
			HasEnable: lintCfg.HasEnable,
			Exclude:   lintCfg.Exclude,
			Severity:  lintCfg.Severity,
			Params:    lintCfg.Params,
		})
		if sErr != nil {
			return nil, nil, nil, nil, nil, sErr
		}
		totalRules += len(selected)
		supCfg := SuppressionConfig{
			Ignore:                 lintCfg.Ignore,
			DisallowCommentIgnores: lintCfg.DisallowCommentIgnores,
		}
		if len(selected) == 0 {
			// Validate `lint.ignore` globs and rule selectors even when 0 rules are enabled (`REQ-rule-suppressions`).
			if _, supErr := compileSuppressor(KindLint, rulesets, selected, supCfg); supErr != nil {
				return nil, nil, nil, nil, nil, supErr
			}
			continue
		}

		env, eErr := NewEnv(pop.Set, nil)
		if eErr != nil {
			return nil, nil, nil, nil, nil, eErr
		}

		rep, evalErr := EvaluateLint(env, pop.CheckedPaths, pop.SrcLookup, rulesets, selected, supCfg)
		if evalErr != nil {
			return nil, nil, nil, nil, nil, evalErr
		}
		allFindings = append(allFindings, rep.Findings...)

		if opts.Fix {
			for _, f := range rep.Findings {
				rawFixes := f.AllFixes()
				if len(rawFixes) == 0 {
					continue
				}
				mapped := make([]TextEdit, 0, len(rawFixes))
				mappedImports := make([]string, 0, len(rawFixes))
				allMapped := true
				for _, ed := range rawFixes {
					p := cmp.Or(ed.Path, f.Path)
					if p == "" {
						allMapped = false
						break
					}
					hp := pop.HostByImport[p]
					if hp == "" {
						allMapped = false
						break
					}
					edCopy := ed
					edCopy.Path = hp
					mapped = append(mapped, edCopy)
					mappedImports = append(mappedImports, p)
				}
				if !allMapped {
					continue
				}
				for i, ed := range mapped {
					hp := ed.Path
					p := mappedImports[i]
					if _, ok := hostSrcBytes[hp]; !ok {
						raw, sErr := pop.SrcLookup(p)
						if sErr != nil {
							return nil, nil, nil, nil, nil, sErr
						}
						hostSrcBytes[hp] = raw
					}
					if _, ok := displayByHost[hp]; !ok {
						displayByHost[hp] = p
					}
				}
				first := mapped[0]
				hf := Finding{
					Rule:     f.Rule,
					Severity: f.Severity,
					Message:  f.Message,
					Path:     first.Path,
					Line:     f.Line,
					Column:   f.Column,
					Fix:      &first,
				}
				if len(mapped) > 1 {
					hf.AdditionalFixes = mapped[1:]
				}
				hostFixFindings = append(hostFixFindings, hf)
			}
		}
	}

	var patchedByHost map[string][]byte
	var appliedRules []string
	if opts.Fix && len(hostFixFindings) > 0 {
		var fErr error
		patchedByHost, appliedRules, fErr = applyFixPass(hostFixFindings, func(hp string) ([]byte, error) {
			if raw, ok := hostSrcBytes[hp]; ok {
				return raw, nil
			}
			return nil, fs.ErrNotExist
		}, true)
		if fErr != nil {
			return nil, nil, nil, nil, nil, fErr
		}
	}

	Sort(allFindings)
	return &Report{
		Findings: allFindings,
		Rules:    totalRules,
	}, patchedByHost, hostSrcBytes, displayByHost, appliedRules, nil
}

// Breaking executes `pb breaking [--against <ref>]` (`REQ-rule-breaking-alignment`, `REQ-rule-selection-and-inputs`).
// Fails closed with `ErrBaseline` if neither `opts.Against` nor `breaking.against` is configured.
func Breaking(ctx context.Context, opts BreakingOptions) (*Report, error) {
	world := opts.World
	if world == nil {
		var err error
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:     opts.WorkingDir,
			IncludeDirs:    opts.IncludeDirs,
			ConfigOverride: opts.ConfigOverride,
			ConfigDir:      opts.ConfigDir,
			Targets:        opts.Targets,
			Overlay:        opts.Overlay,
			Cache:          opts.Cache,
			Client:         opts.Client,
			ClientOptions:  opts.ClientOptions,
			TrustedRoot:    opts.TrustedRoot,
			Locked:         opts.Locked,
			OfflineOnly:    opts.OfflineOnly,
			Getenv:         opts.Getenv,
		})
		if err != nil {
			return nil, err
		}
	}
	if opts.Locked {
		trustOv, repOv, oErr := overridesFromManifest(opts.ConfigOverride, cmp.Or(opts.ConfigDir, world.WorkingDir))
		if oErr != nil {
			return nil, oErr
		}
		if err := verifyProjectLockedRulesets(ctx, world, RulesetLoadOptions{
			World:                world,
			TrustOverride:        trustOv,
			ReplacementsOverride: repOv,
			Overlay:              opts.Overlay,
			Cache:                opts.Cache,
			Client:               opts.Client,
			ClientOptions:        opts.ClientOptions,
			TrustedRoot:          opts.TrustedRoot,
			Locked:               true,
			OfflineOnly:          opts.OfflineOnly,
			Getenv:               opts.Getenv,
		}, opts.ConfigOverride, opts.ConfigDir); err != nil {
			return nil, err
		}
	}

	units, err := resolveCheckUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Targets)
	if err != nil {
		return nil, err
	}

	var allFindings []Finding
	totalRules := 0

	for _, u := range units {
		var brkCfg config.BreakingConfig
		if u.manifest != nil && u.manifest.Breaking != nil {
			brkCfg = *u.manifest.Breaking
		}
		against := strings.TrimSpace(opts.Against)
		if against == "" {
			against = strings.TrimSpace(brkCfg.Against)
		}
		if against == "" {
			return nil, fmt.Errorf("%w: no breaking baseline configured (pass --against <target> or set breaking.against in pb.yaml)", ErrBaseline)
		}
		unitRep, uErr := runBreakingUnit(ctx, world, u, against, opts)
		if uErr != nil {
			return nil, uErr
		}
		allFindings = append(allFindings, unitRep.Findings...)
		totalRules += unitRep.Rules
	}

	Sort(allFindings)
	return &Report{
		Findings: allFindings,
		Rules:    totalRules,
	}, nil
}

func runBreakingUnit(
	ctx context.Context,
	world *schema.World,
	u checkUnit,
	against string,
	opts BreakingOptions,
) (*Report, error) {
	var brkCfg config.BreakingConfig
	if u.manifest != nil && u.manifest.Breaking != nil {
		brkCfg = *u.manifest.Breaking
	}

	newPop, pErr := resolveInputPopulationScoped(ctx, world, u.baseDir, opts.Overlay, brkCfg.Inputs, u.targets, u.ownedRelDir, u.hasOwnedRelDir, nil)
	if pErr != nil {
		return nil, pErr
	}

	oldPop, bErr := MaterializeBaseline(ctx, BaselineOptions{
		Against:        against,
		BaseDir:        u.baseDir,
		IncludeDirs:    opts.IncludeDirs,
		Targets:        u.targets,
		OwnedRelDir:    u.ownedRelDir,
		HasOwnedRelDir: u.hasOwnedRelDir,
		World:          world,
		Manifest:       u.manifest,
		NewSet:         newPop.Set,
		NewChecked:     newPop.CheckedPaths,
		Overlay:        opts.Overlay,
		Cache:          opts.Cache,
		Client:         opts.Client,
		ClientOptions:  opts.ClientOptions,
		TrustedRoot:    opts.TrustedRoot,
		OfflineOnly:    opts.OfflineOnly,
		Getenv:         opts.Getenv,
		RemoteGitDial:  opts.RemoteGitDial,
	})
	if bErr != nil {
		return nil, bErr
	}

	trustOv, repOv, oErr := overridesFromManifest(opts.ConfigOverride, cmp.Or(opts.ConfigDir, u.baseDir))
	if oErr != nil {
		return nil, oErr
	}
	rulesets, _, rErr := LoadRulesets(ctx, RulesetLoadOptions{
		World:                world,
		BaseDir:              u.baseDir,
		TrustOverride:        trustOv,
		ReplacementsOverride: repOv,
		Overlay:              opts.Overlay,
		Cache:                opts.Cache,
		Client:               opts.Client,
		ClientOptions:        opts.ClientOptions,
		TrustedRoot:          opts.TrustedRoot,
		Locked:               opts.Locked,
		OfflineOnly:          opts.OfflineOnly,
		UpdateLock:           opts.UpdateLock && opts.ConfigOverride == nil,
		Getenv:               opts.Getenv,
	}, u.manifest.RulesetImports())
	if rErr != nil {
		return nil, rErr
	}

	selected, sErr := SelectRules(KindBreaking, rulesets, SelectionConfig{
		Enable:    brkCfg.Enable,
		HasEnable: brkCfg.HasEnable,
		Exclude:   brkCfg.Exclude,
		Severity:  brkCfg.Severity,
		Params:    brkCfg.Params,
	})
	if sErr != nil {
		return nil, sErr
	}
	supCfg := SuppressionConfig{
		Ignore:                 brkCfg.Ignore,
		DisallowCommentIgnores: brkCfg.DisallowCommentIgnores,
	}
	if len(selected) == 0 {
		// Validate `breaking.ignore` globs and rule selectors even when 0 rules are enabled (`REQ-rule-suppressions`).
		if _, supErr := compileSuppressor(KindBreaking, rulesets, selected, supCfg); supErr != nil {
			return nil, supErr
		}
		return &Report{Rules: 0}, nil
	}

	env, eErr := NewEnv(newPop.Set, oldPop.Set)
	if eErr != nil {
		return nil, eErr
	}

	return EvaluateBreaking(env, oldPop.CheckedPaths, newPop.CheckedPaths, newPop.SrcLookup, oldPop.SrcLookup, rulesets, selected, supCfg)
}

// Check executes `pb check [--against <ref>]` (`REQ-rule-selection-and-inputs`):
// runs `lint` plus `breaking` when `--against` or `breaking.against` is present, and `lint` alone when neither is set.
func Check(ctx context.Context, opts CheckOptions) (*Report, error) {
	world := opts.World
	if world == nil {
		var err error
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:     opts.WorkingDir,
			IncludeDirs:    opts.IncludeDirs,
			ConfigOverride: opts.ConfigOverride,
			ConfigDir:      opts.ConfigDir,
			Targets:        opts.Targets,
			Overlay:        opts.Overlay,
			Cache:          opts.Cache,
			Client:         opts.Client,
			ClientOptions:  opts.ClientOptions,
			TrustedRoot:    opts.TrustedRoot,
			Locked:         opts.Locked,
			OfflineOnly:    opts.OfflineOnly,
			Getenv:         opts.Getenv,
		})
		if err != nil {
			return nil, err
		}
	}

	lintRep, err := Lint(ctx, LintOptions{
		World:          world,
		Targets:        opts.Targets,
		ConfigOverride: opts.ConfigOverride,
		ConfigDir:      opts.ConfigDir,
		Overlay:        opts.Overlay,
		Cache:          opts.Cache,
		Client:         opts.Client,
		ClientOptions:  opts.ClientOptions,
		TrustedRoot:    opts.TrustedRoot,
		Locked:         opts.Locked,
		OfflineOnly:    opts.OfflineOnly,
		UpdateLock:     opts.UpdateLock,
		Getenv:         opts.Getenv,
	})
	if err != nil {
		return nil, err
	}

	// Determine which check units have `--against` or `breaking.against` configured.
	units, err := resolveCheckUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Targets)
	if err != nil {
		return nil, err
	}

	combined := slices.Clone(lintRep.Findings)
	totalRules := lintRep.Rules

	for _, u := range units {
		against := strings.TrimSpace(opts.Against)
		if against == "" && u.manifest != nil && u.manifest.Breaking != nil {
			against = strings.TrimSpace(u.manifest.Breaking.Against)
		}
		if against == "" {
			continue
		}
		brkRep, bErr := runBreakingUnit(ctx, world, u, against, BreakingOptions{
			World:          world,
			IncludeDirs:    opts.IncludeDirs,
			ConfigOverride: opts.ConfigOverride,
			ConfigDir:      opts.ConfigDir,
			Overlay:        opts.Overlay,
			Cache:          opts.Cache,
			Client:         opts.Client,
			ClientOptions:  opts.ClientOptions,
			TrustedRoot:    opts.TrustedRoot,
			Locked:         opts.Locked,
			OfflineOnly:    opts.OfflineOnly,
			UpdateLock:     opts.UpdateLock,
			Getenv:         opts.Getenv,
			RemoteGitDial:  opts.RemoteGitDial,
		})
		if bErr != nil {
			return nil, bErr
		}
		combined = append(combined, brkRep.Findings...)
		totalRules += brkRep.Rules
	}

	Sort(combined)
	return &Report{
		Findings: combined,
		Rules:    totalRules,
	}, nil
}
