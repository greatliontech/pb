package dep

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

var (
	errAmbiguousImport   = errors.New("ambiguous import")
	errUnsatisfiedImport = errors.New("unsatisfied import")
)

type projectUnit struct {
	useDir       string
	manifestDir  string
	manifestPath string
	manifest     *config.Manifest
}

func (u projectUnit) ownerName() string {
	return cmp.Or(u.manifest.Module, u.useDir, ".")
}

type projectScope struct {
	units        []projectUnit
	members      []config.MemberManifest
	ownedModules map[string]bool
	replacements map[string]mod.ResolvedReplace
}

func resolveEnvAndLayoutWithBootstrap(workDir string, boot fetch.BootstrapOptions) (*fetch.BootstrappedEnv, *config.ProjectLayout, func(string) string, string, error) {
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, nil, nil, "", err
		}
		workDir = wd
	}
	layout, err := config.Discover(workDir)
	if err != nil {
		return nil, nil, nil, "", err
	}
	env, err := fetch.BootstrapEnv(boot)
	if err != nil {
		return nil, nil, nil, "", err
	}
	return env, layout, boot.Getenv, workDir, nil
}

func resolveEnvAndLayout(opts Options) (*fetch.BootstrappedEnv, *config.ProjectLayout, func(string) string, string, error) {
	return resolveEnvAndLayoutWithBootstrap(opts.WorkingDir, fetch.BootstrapOptions{
		MachineSettings: opts.MachineSettings,
		TrustedRoot:     opts.TrustedRoot,
		Cache:           opts.Cache,
		CacheDir:        opts.CacheDir,
		Getenv:          opts.Getenv,
	})
}

// resolveProjectScope loads the workspace/standalone units, composed replace
// directives, and owned module set. When `allMembers` is true, `units` always
// includes every workspace member; when false, `units` narrows to `ActiveMember`
// if invoked inside a specific workspace member directory.
func resolveProjectScope(layout *config.ProjectLayout, allMembers bool) (*projectScope, error) {
	var units []projectUnit
	var members []config.MemberManifest
	if layout.Mode == config.ModeStandalone {
		members = []config.MemberManifest{{UseDir: ".", Manifest: layout.RootManifest}}
		units = []projectUnit{{
			useDir:       ".",
			manifestDir:  layout.RootDir,
			manifestPath: filepath.Join(layout.RootDir, config.ManifestFileName),
			manifest:     layout.RootManifest,
		}}
	} else {
		members = layout.Members
		for _, mm := range layout.Members {
			if !allMembers && layout.ActiveMember != "." && mm.UseDir != layout.ActiveMember {
				continue
			}
			mDir := filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir))
			units = append(units, projectUnit{
				useDir:       mm.UseDir,
				manifestDir:  mDir,
				manifestPath: filepath.Join(mDir, config.ManifestFileName),
				manifest:     mm.Manifest,
			})
		}
	}

	replacements, err := mod.ComposeReplacements(layout.RootDir, layout.Work, members)
	if err != nil {
		return nil, err
	}
	ownedModules := make(map[string]bool, len(members))
	for _, mm := range members {
		if mm.Manifest != nil && mm.Manifest.Module != "" {
			ownedModules[mm.Manifest.Module] = true
		}
	}
	return &projectScope{
		units:        units,
		members:      members,
		ownedModules: ownedModules,
		replacements: replacements,
	}, nil
}

type auxFileDeps struct {
	reqDeps  []string
	optDeps  []string
	parseErr error
}

func mergeAuxFileDeps(a, b auxFileDeps) auxFileDeps {
	out := auxFileDeps{
		reqDeps:  slices.Clone(a.reqDeps),
		optDeps:  slices.Clone(a.optDeps),
		parseErr: a.parseErr,
	}
	if out.parseErr == nil {
		out.parseErr = b.parseErr
	}
	for _, r := range b.reqDeps {
		if !slices.Contains(out.reqDeps, r) {
			out.reqDeps = append(out.reqDeps, r)
		}
	}
	for _, o := range b.optDeps {
		if !slices.Contains(out.optDeps, o) {
			out.optDeps = append(out.optDeps, o)
		}
	}
	return out
}

type unitLocalInputs struct {
	dsFiles   map[string]auxFileDeps
	pathFiles map[string]auxFileDeps
	entries   []string
}

func canonicalHostFilePath(absPath string) string {
	if c, err := config.CanonicalFilePath(absPath); err == nil {
		return c
	}
	return filepath.Clean(absPath)
}

func collectExplicitInputModules(m *config.Manifest) []string {
	var out []string
	m.ForEachInputSpec(func(in config.InputSpec) {
		if in.Module != "" && !slices.Contains(out, in.Module) {
			out = append(out, in.Module)
		}
	})
	return out
}

// scanUnitLocalInputs scans local `descriptor_set` and (when `includePathInputs`
// is true) explicit `path` inputs declared in `m`, failing closed on missing,
// symlinked, unreadable, or corrupt local inputs so dependency reconciliation
// never silently prunes required deps.
func scanUnitLocalInputs(
	baseDir string,
	m *config.Manifest,
	ownedImportByHost map[string]string,
	includePathInputs bool,
) (*unitLocalInputs, error) {
	out := &unitLocalInputs{
		dsFiles:   make(map[string]auxFileDeps),
		pathFiles: make(map[string]auxFileDeps),
	}
	if m == nil {
		return out, nil
	}

	var specs []config.InputSpec
	m.ForEachInputSpec(func(in config.InputSpec) {
		specs = append(specs, in)
	})
	if len(specs) == 0 {
		return out, nil
	}

	seenEntry := make(map[string]bool)
	addEntry := func(p string) {
		if p != "" && !schema.IsWellKnownImport(p) && !seenEntry[p] {
			seenEntry[p] = true
			out.entries = append(out.entries, p)
		}
	}

	dsCache := make(map[string]*descriptorpb.FileDescriptorSet)
	pathCache := make(map[string]*schema.ExplicitPathInput)
	var firstDSErr error
	handleDSErr := func(err error) error {
		if includePathInputs {
			return err
		}
		if firstDSErr == nil {
			firstDSErr = err
		}
		return nil
	}

	for _, in := range specs {
		switch {
		case in.DescriptorSet != "":
			rawDSPath := in.DescriptorSet
			if !filepath.IsAbs(rawDSPath) {
				rawDSPath = filepath.Join(baseDir, filepath.FromSlash(in.DescriptorSet))
			}
			st, lErr := os.Lstat(rawDSPath)
			if lErr != nil {
				if err := handleDSErr(fmt.Errorf("descriptor_set %q: %w", in.DescriptorSet, lErr)); err != nil {
					return nil, err
				}
				continue
			}
			if st.Mode()&os.ModeSymlink != 0 {
				if err := handleDSErr(fmt.Errorf("descriptor_set %q must not be a symbolic link", in.DescriptorSet)); err != nil {
					return nil, err
				}
				continue
			}
			if !st.Mode().IsRegular() {
				if err := handleDSErr(fmt.Errorf("descriptor_set %q must be a regular file", in.DescriptorSet)); err != nil {
					return nil, err
				}
				continue
			}
			dsPath := canonicalHostFilePath(rawDSPath)
			fds, cached := dsCache[dsPath]
			if !cached {
				raw, rErr := os.ReadFile(rawDSPath)
				if rErr != nil {
					if err := handleDSErr(fmt.Errorf("descriptor_set %q: %w", in.DescriptorSet, rErr)); err != nil {
						return nil, err
					}
					continue
				}
				parsedFDS, uErr := schema.UnmarshalIsolatedDescriptorSet(raw)
				if uErr != nil {
					if err := handleDSErr(fmt.Errorf("descriptor_set %q: %w", in.DescriptorSet, uErr)); err != nil {
						return nil, err
					}
					continue
				}
				dsCache[dsPath] = parsedFDS
				fds = parsedFDS
				for _, fp := range fds.GetFile() {
					p := fp.GetName()
					if p == "" || schema.IsWellKnownImport(p) {
						continue
					}
					var reqs, opts []string
					for _, dep := range fp.GetDependency() {
						if dep != "" && !schema.IsWellKnownImport(dep) && !slices.Contains(reqs, dep) {
							reqs = append(reqs, dep)
						}
					}
					for _, optDep := range fp.GetOptionDependency() {
						if optDep != "" && !schema.IsWellKnownImport(optDep) && !slices.Contains(reqs, optDep) && !slices.Contains(opts, optDep) {
							opts = append(opts, optDep)
						}
					}
					out.dsFiles[p] = mergeAuxFileDeps(out.dsFiles[p], auxFileDeps{reqDeps: reqs, optDeps: opts})
				}
			}
			var candidates []string
			for _, fp := range fds.GetFile() {
				if p := fp.GetName(); p != "" && !schema.IsWellKnownImport(p) {
					candidates = append(candidates, p)
				}
			}
			matched, err := schema.FilterGlobFilesAllowEmpty(candidates, in.Files, "inputs.files", config.ErrInvalidSchema)
			if err != nil {
				if hErr := handleDSErr(err); hErr != nil {
					return nil, hErr
				}
				continue
			}
			for _, p := range matched {
				addEntry(p)
			}

		case in.Path != "":
			if !includePathInputs {
				continue
			}
			absPath := in.Path
			if !filepath.IsAbs(absPath) {
				absPath = filepath.Join(baseDir, filepath.FromSlash(in.Path))
			}
			cleanFile := canonicalHostFilePath(absPath)
			if ownedImp, isOwned := ownedImportByHost[cleanFile]; isOwned {
				matched, err := schema.FilterGlobFilesAllowEmpty([]string{ownedImp}, in.Files, "inputs.files", config.ErrInvalidSchema)
				if err != nil {
					return nil, err
				}
				for _, p := range matched {
					addEntry(p)
				}
				continue
			}
			cacheKey := filepath.Clean(absPath)
			loaded, cached := pathCache[cacheKey]
			if !cached {
				parsedLoaded, lErr := schema.LoadExplicitPathInput(absPath, in.Path, nil, nil, nil)
				if lErr != nil {
					return nil, fmt.Errorf("input path %q: %w", in.Path, lErr)
				}
				if parsedLoaded == nil {
					return nil, fmt.Errorf("input path %q produced no inputs", in.Path)
				}
				pathCache[cacheKey] = parsedLoaded
				loaded = parsedLoaded
				for _, imp := range slices.Sorted(maps.Keys(loaded.Protos)) {
					imps, pErr := schema.ParseProtoImports(imp, loaded.Protos[imp])
					var afd auxFileDeps
					if pErr != nil {
						afd.parseErr = pErr
					} else {
						for _, d := range imps {
							if d != "" && !schema.IsWellKnownImport(d) && !slices.Contains(afd.reqDeps, d) {
								afd.reqDeps = append(afd.reqDeps, d)
							}
						}
					}
					out.pathFiles[imp] = mergeAuxFileDeps(out.pathFiles[imp], afd)
				}
			}
			matched, err := schema.FilterGlobFilesAllowEmpty(loaded.Candidates, in.Files, "inputs.files", config.ErrInvalidSchema)
			if err != nil {
				return nil, err
			}
			for _, p := range matched {
				addEntry(p)
			}
		}
	}
	return out, firstDSErr
}

// workspaceProtoIndex holds the canonical scan of owned `.proto` files and
// auxiliary local `descriptor_set` / `path` inputs shared by `pb dep tidy`
// and `pb dep get`.
type workspaceProtoIndex struct {
	ownedProtoByImport map[string]string        // importPath -> owning modulePath
	ownedImportByHost  map[string]string        // cleaned host path -> importPath
	unitProtos         []map[string][]string    // unitIdx -> importPath -> parsed imports
	unitAux            []*unitLocalInputs       // unitIdx -> local descriptor_set & path inputs
	unitPathFiles      []map[string]auxFileDeps // unitIdx -> non-owned path files
	workspaceDSFiles   map[string]auxFileDeps   // workspace-wide non-owned descriptor_set files
	siblingDSErr       error                    // deferred sibling descriptor_set scan error when `onlyParseUnitIdx >= 0`
}

// scanWorkspaceProtos indexes all owned `.proto` files and auxiliary local
// inputs across `units`. When `onlyParseUnitIdx >= 0`, strict `.proto` parse
// errors and explicit local `path` inputs are enforced only for that unit,
// while sibling `.proto` files are scanned non-strictly and sibling
// `descriptor_set` errors are deferred onto `siblingDSErr` without discarding
// valid sibling `descriptor_set` entries.
func scanWorkspaceProtos(units []projectUnit, onlyParseUnitIdx int) (*workspaceProtoIndex, error) {
	ws := &workspaceProtoIndex{
		ownedProtoByImport: make(map[string]string),
		ownedImportByHost:  make(map[string]string),
		unitProtos:         make([]map[string][]string, len(units)),
		unitAux:            make([]*unitLocalInputs, len(units)),
		unitPathFiles:      make([]map[string]auxFileDeps, len(units)),
		workspaceDSFiles:   make(map[string]auxFileDeps),
	}

	for idx, u := range units {
		ws.unitProtos[idx] = make(map[string][]string)
		if u.manifest == nil || u.manifest.Module == "" {
			continue
		}
		parseImports := onlyParseUnitIdx < 0 || idx == onlyParseUnitIdx
		protos, hostPaths, _, sErr := scanModuleDir(u.manifestDir, u.manifest.Root, true, parseImports, false, true)
		if sErr != nil {
			return nil, fmt.Errorf("%s: %w", u.manifest.Module, sErr)
		}
		for _, imp := range slices.Sorted(maps.Keys(protos)) {
			ws.unitProtos[idx][imp] = protos[imp]
			if prevOwner, dup := ws.ownedProtoByImport[imp]; dup && prevOwner != u.manifest.Module {
				return nil, fmt.Errorf("duplicate owned .proto import path %q in %s and %s", imp, prevOwner, u.manifest.Module)
			}
			ws.ownedProtoByImport[imp] = u.manifest.Module
			if hp := hostPaths[imp]; hp != "" {
				ws.ownedImportByHost[canonicalHostFilePath(hp)] = imp
			}
		}
	}

	for idx, u := range units {
		isTarget := onlyParseUnitIdx < 0 || idx == onlyParseUnitIdx
		aux, aErr := scanUnitLocalInputs(u.manifestDir, u.manifest, ws.ownedImportByHost, isTarget)
		if aErr != nil {
			wrapped := fmt.Errorf("%s: %w", u.ownerName(), aErr)
			if isTarget {
				return nil, wrapped
			}
			if ws.siblingDSErr == nil {
				ws.siblingDSErr = wrapped
			}
		}
		if aux == nil {
			aux = &unitLocalInputs{
				dsFiles:   make(map[string]auxFileDeps),
				pathFiles: make(map[string]auxFileDeps),
			}
		}
		ws.unitAux[idx] = aux
		ws.unitPathFiles[idx] = make(map[string]auxFileDeps, len(aux.pathFiles))
		for p, afd := range aux.pathFiles {
			if ws.ownedProtoByImport[p] == "" {
				ws.unitPathFiles[idx][p] = afd
			}
		}
		for p, afd := range aux.dsFiles {
			if ws.ownedProtoByImport[p] == "" {
				ws.workspaceDSFiles[p] = mergeAuxFileDeps(ws.workspaceDSFiles[p], afd)
			}
		}
	}
	return ws, nil
}

func (ws *workspaceProtoIndex) auxDepsAt(path string, unitPathIdx int) (auxFileDeps, bool) {
	if unitPathIdx >= 0 && unitPathIdx < len(ws.unitPathFiles) {
		if pf, ok := ws.unitPathFiles[unitPathIdx][path]; ok {
			return pf, true
		}
	}
	afd, ok := ws.workspaceDSFiles[path]
	return afd, ok
}

func (ws *workspaceProtoIndex) dsScopeForImport(unitPathIdx int, imp string) int {
	if unitPathIdx >= 0 && unitPathIdx < len(ws.unitAux) {
		if _, inOwnDS := ws.unitAux[unitPathIdx].dsFiles[imp]; inOwnDS {
			return unitPathIdx
		}
	}
	return -1
}

type directImportResolver func(imp string, unitPathIdx int, isOptional bool) (provider string, usedPath bool, usedDS bool, err error)

type auxQueueItem struct {
	path        string
	unitPathIdx int // unit index when declared by that unit (`path` or `descriptor_set`), `-1` when from a sibling's `descriptor_set`
}

// walkUnitDirectClosure walks all direct `.proto` imports and reachable local
// auxiliary (`descriptor_set` / `path`) inputs for `units[unitIdx]`, invoking
// `onProvider(modPath, imp)` for every external or sibling module provider
// reached directly and `onOwnedAuxEntry(sibMod, imp)` for explicit local path
// entries pointing to an owned sibling `.proto` file.
func (ws *workspaceProtoIndex) walkUnitDirectClosure(
	unitIdx int,
	u projectUnit,
	resolve directImportResolver,
	onProvider func(modPath, imp string),
	onOwnedAuxEntry func(sibMod, imp string),
) error {
	ownerName := u.ownerName()
	ownProtos := ws.unitProtos[unitIdx]

	var auxQueue []auxQueueItem
	visitedAux := make(map[auxQueueItem]bool)
	enqueueAux := func(p string, upIdx int) {
		if p == "" {
			return
		}
		it := auxQueueItem{path: p, unitPathIdx: upIdx}
		if !visitedAux[it] {
			visitedAux[it] = true
			auxQueue = append(auxQueue, it)
		}
	}

	dispatch := func(imp string, sourceFile string, unitPathIdx int, isOptional bool) error {
		if _, selfHas := ownProtos[imp]; selfHas || schema.IsWellKnownImport(imp) {
			return nil
		}
		prov, usedPath, usedDS, pErr := resolve(imp, unitPathIdx, isOptional)
		if pErr != nil {
			if isOptional && errors.Is(pErr, errUnsatisfiedImport) {
				return nil
			}
			return fmt.Errorf("%s (%s): %w", ownerName, sourceFile, pErr)
		}
		if usedPath {
			enqueueAux(imp, unitPathIdx)
			return nil
		}
		if usedDS {
			enqueueAux(imp, ws.dsScopeForImport(unitPathIdx, imp))
			return nil
		}
		if prov != "" && onProvider != nil {
			onProvider(prov, imp)
		}
		return nil
	}

	// 1. Owned `.proto` imports.
	for _, ownFile := range slices.Sorted(maps.Keys(ownProtos)) {
		for _, imp := range ownProtos[ownFile] {
			if err := dispatch(imp, ownFile, unitIdx, false); err != nil {
				return err
			}
		}
	}

	// 2. Reachable closure of local `descriptor_set` and explicit `path` inputs.
	for _, ae := range ws.unitAux[unitIdx].entries {
		if _, selfHas := ownProtos[ae]; selfHas || schema.IsWellKnownImport(ae) {
			continue
		}
		if sibOwner := ws.ownedProtoByImport[ae]; sibOwner != "" {
			if sibOwner != u.manifest.Module && onOwnedAuxEntry != nil {
				onOwnedAuxEntry(sibOwner, ae)
			}
			continue
		}
		enqueueAux(ae, unitIdx)
	}
	for head := 0; head < len(auxQueue); head++ {
		curAux := auxQueue[head]
		afd, ok := ws.auxDepsAt(curAux.path, curAux.unitPathIdx)
		if !ok {
			continue
		}
		if afd.parseErr != nil {
			return fmt.Errorf("%s (%s): %w", ownerName, curAux.path, afd.parseErr)
		}
		for _, imp := range afd.reqDeps {
			if err := dispatch(imp, curAux.path, curAux.unitPathIdx, false); err != nil {
				return err
			}
		}
		for _, optImp := range afd.optDeps {
			if err := dispatch(optImp, curAux.path, curAux.unitPathIdx, true); err != nil {
				return err
			}
		}
	}
	return nil
}
