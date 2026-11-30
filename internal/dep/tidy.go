// Package dep implements pb's module, ruleset, and OCI plugin dependency
// lifecycle (`pb dep {get, update, tidy, download, verify, graph, why}` and
// post-migration lockfile resolution; docs/specs/modules.md).
package dep

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/greatliontech/provenance"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

// TidyOptions configures `TidyProject` (`pb dep tidy`, `pb dep download`,
// post-`get`/`update` lock reconciliation, and the final step of `pb migrate`).
type TidyOptions struct {
	WorkingDir                string
	CacheDir                  string
	Cache                     *fetch.Cache
	Client                    *fetch.Client
	ClientOptions             *fetch.ClientOptions
	MachineSettings           *config.MachineSettings
	TrustedRoot               *provenance.TrustedRoot
	OCITransport              http.RoundTripper
	OCIAuth                   map[string]authn.AuthConfig
	PluginPullFlag            string
	PluginPullSet             bool
	DownloadOnly              bool            // `pb dep download` / post-`get`/`update`: keep `pb.yaml` `deps` untouched while populating cache & `pb.lock`
	Locked                    bool            // `--locked`: fail closed if `pb.yaml` or `pb.lock` would change
	RefreshModules            map[string]bool // `pb dep update`: module/ruleset paths (`"*"` for all) permitted to re-resolve pins
	RefreshPlugins            map[string]bool // `pb dep update`: OCI plugin refs (`"*"` for all) permitted to re-resolve and advance digest pins
	PruneUnreachableOverrides bool            // set by `pb migrate` to prune `generate.overrides` referencing unused deps dropped by `tidy`
	Getenv                    func(string) string
}

// TidyProject reconciles owned `.proto` imports and `inputs` module references across a standalone
// `pb.yaml` or `pb.work` workspace, minimizes `pb.yaml` `deps` via pure MVS (`mod.MinimalDeps`),
// resolves and verifies all reachable external `modules`, transitive `rulesets`, and OCI `plugins`,
// and writes canonical `pb.lock` (`REQ-mod-minimal-deps`, `REQ-mig-invocation`).
func TidyProject(ctx context.Context, opts TidyOptions) (*config.LockFile, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	workDir := opts.WorkingDir
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		workDir = wd
	}

	layout, err := config.Discover(workDir)
	if err != nil {
		return nil, err
	}

	env, err := fetch.BootstrapEnv(fetch.BootstrapOptions{
		MachineSettings: opts.MachineSettings,
		TrustedRoot:     opts.TrustedRoot,
		Cache:           opts.Cache,
		CacheDir:        opts.CacheDir,
		Getenv:          getenv,
	})
	if err != nil {
		return nil, err
	}
	ms := env.MachineSettings
	tr := env.TrustedRoot
	cacheDir := env.CacheDir
	modCache := env.Cache

	// Collect owned units and compose replacements.
	type tidyUnit struct {
		useDir       string
		manifestDir  string
		manifestPath string
		manifest     *config.Manifest
	}
	var units []tidyUnit
	var replacements map[string]mod.ResolvedReplace
	if layout.Mode == config.ModeStandalone {
		units = []tidyUnit{{
			useDir:       ".",
			manifestDir:  layout.RootDir,
			manifestPath: filepath.Join(layout.RootDir, config.ManifestFileName),
			manifest:     layout.RootManifest,
		}}
		replacements, err = mod.ComposeReplacements(layout.RootDir, nil, []config.MemberManifest{{
			UseDir:   ".",
			Manifest: layout.RootManifest,
		}})
	} else {
		for _, mm := range layout.Members {
			mDir := filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir))
			units = append(units, tidyUnit{
				useDir:       mm.UseDir,
				manifestDir:  mDir,
				manifestPath: filepath.Join(mDir, config.ManifestFileName),
				manifest:     mm.Manifest,
			})
		}
		replacements, err = mod.ComposeReplacements(layout.RootDir, layout.Work, layout.Members)
	}
	if err != nil {
		return nil, err
	}

	client := opts.Client
	if client == nil {
		client, err = fetch.NewClientFromSettings(ms, modCache, tr, layout.EffectiveTrust, replacements, opts.ClientOptions, getenv)
		if err != nil {
			return nil, err
		}
	}

	// Read existing `pb.lock` if present so no-downgrade and existing pins hold (`REQ-trust-no-downgrade`).
	existingModPins := make(map[string]config.ModulePin)
	existingRulePins := make(map[string]config.ModulePin)
	existingPluginPins := make(map[string]config.PluginPin)
	if prevLock, hasLock, lErr := config.ReadOptionalLockFile(layout.LockPath); lErr != nil {
		return nil, lErr
	} else if hasLock {
		for _, mp := range prevLock.Modules {
			existingModPins[mp.Path+"@"+mp.Version] = mp
		}
		for _, rp := range prevLock.Rulesets {
			existingRulePins[rp.Path+"@"+rp.Version] = rp
		}
		for _, pp := range prevLock.Plugins {
			existingPluginPins[pp.Ref] = pp
		}
	}

	ownedModules := make(map[string]bool)
	ownedProtoByImport := make(map[string]string)   // importPath -> owning modulePath
	unitProtos := make(map[int]map[string][]string) // unitIdx -> importPath -> parsed imports

	for idx, u := range units {
		unitProtos[idx] = make(map[string][]string)
		if u.manifest.Module == "" {
			continue
		}
		ownedModules[u.manifest.Module] = true
		protos, _, sErr := scanModuleDir(u.manifestDir, u.manifest.Root, true, true, false, true)
		if sErr != nil {
			return nil, fmt.Errorf("%s: %w", u.manifest.Module, sErr)
		}
		for _, imp := range slices.Sorted(maps.Keys(protos)) {
			unitProtos[idx][imp] = protos[imp]
			if prevOwner, dup := ownedProtoByImport[imp]; dup && prevOwner != u.manifest.Module {
				return nil, fmt.Errorf("duplicate owned .proto import path %q in %s and %s", imp, prevOwner, u.manifest.Module)
			}
			ownedProtoByImport[imp] = u.manifest.Module
		}
	}

	loader := newModuleLoader(ctx, client, replacements, existingModPins, existingRulePins, opts.RefreshModules, true)
	mvsLoad := loader.mvsLoad

	buildRootModules := func() ([]mod.RootModule, error) {
		roots := make([]mod.RootModule, 0, len(units))
		for _, u := range units {
			name := u.manifest.Module
			if name == "" {
				name = u.useDir
			}
			reqs, vErr := mod.DepsToRequirements(u.manifest.Deps)
			if vErr != nil {
				return nil, fmt.Errorf("%s: %w", u.manifestPath, vErr)
			}
			roots = append(roots, mod.RootModule{Name: name, Requirements: reqs})
		}
		return roots, nil
	}

	initialRoots, err := buildRootModules()
	if err != nil {
		return nil, err
	}
	initialBuildList, _, err := mod.BuildList(initialRoots, ownedModules, mvsLoad)
	if err != nil {
		return nil, err
	}

	selectedVer := make(map[string]mod.Version, len(initialBuildList))
	extProtoProviders := make(map[string][]string) // importPath -> []modulePath
	extProtoImports := make(map[string]map[string][]string)

	for _, req := range initialBuildList {
		selectedVer[req.Path] = req.Version
		det, lErr := loader.load(req.Path, req.Version)
		if lErr != nil {
			return nil, lErr
		}
		extProtoImports[req.Path] = det.protos
		for imp := range det.protos {
			extProtoProviders[imp] = append(extProtoProviders[imp], req.Path)
		}
	}

	resolveProvider := func(imp, selfMod string) (string, error) {
		if schema.IsWellKnownImport(imp) {
			return "", nil
		}
		var providers []string
		if owner, ok := ownedProtoByImport[imp]; ok {
			providers = append(providers, owner)
		}
		for _, ep := range extProtoProviders[imp] {
			if !slices.Contains(providers, ep) {
				providers = append(providers, ep)
			}
		}
		slices.Sort(providers)
		if len(providers) == 0 {
			return "", fmt.Errorf("unsatisfied import %q", imp)
		}
		if len(providers) > 1 {
			return "", fmt.Errorf("ambiguous import %q provided by %s", imp, strings.Join(providers, ", "))
		}
		if providers[0] == selfMod {
			return "", nil
		}
		return providers[0], nil
	}

	// Reconcile minimal `deps` for each owned unit (`REQ-mod-minimal-deps`) unless `DownloadOnly` is set.
	if !opts.DownloadOnly {
		for idx, u := range units {
			ownerName := u.manifest.Module
			if name := ownerName; name == "" {
				ownerName = u.useDir
			}

			ownedSiblingVers := make(map[string]mod.Version)
			for depPath, verStr := range u.manifest.Deps {
				if ownedModules[depPath] {
					if v, vErr := mod.ParseVersion(verStr); vErr == nil {
						ownedSiblingVers[depPath] = v
					}
				}
			}

			var directImports []string
			addDirect := func(modPath string) {
				if modPath != "" && modPath != u.manifest.Module && !slices.Contains(directImports, modPath) {
					directImports = append(directImports, modPath)
				}
			}

			type fileItem struct {
				modPath string
				impPath string
			}
			var queue []fileItem
			visitedFiles := make(map[fileItem]bool)
			enqueueFile := func(mp, ip string) {
				fi := fileItem{modPath: mp, impPath: ip}
				if !visitedFiles[fi] {
					visitedFiles[fi] = true
					queue = append(queue, fi)
				}
			}

			// 1. Owned `.proto` imports.
			for _, ownFile := range slices.Sorted(maps.Keys(unitProtos[idx])) {
				for _, imp := range unitProtos[idx][ownFile] {
					if _, selfHas := unitProtos[idx][imp]; selfHas || schema.IsWellKnownImport(imp) {
						continue
					}
					prov, pErr := resolveProvider(imp, u.manifest.Module)
					if pErr != nil {
						return nil, fmt.Errorf("%s (%s): %w", ownerName, ownFile, pErr)
					}
					addDirect(prov)
					enqueueFile(prov, imp)
				}
			}

			// 2. Explicit `inputs` referencing external or sibling modules (`lint`, `breaking`, `generate`, `generate.jobs.*`).
			for _, expMod := range collectExplicitInputModules(u.manifest) {
				if expMod == u.manifest.Module {
					continue
				}
				if !ownedModules[expMod] {
					if _, ok := selectedVer[expMod]; !ok {
						return nil, fmt.Errorf("%s: inputs references module %q which is not in deps", ownerName, expMod)
					}
					addDirect(expMod)
					for imp := range extProtoImports[expMod] {
						enqueueFile(expMod, imp)
					}
				} else if _, declaredInDeps := ownedSiblingVers[expMod]; declaredInDeps {
					addDirect(expMod)
				}
			}

			// 3. Walk reachable `.proto` import closure across `extProtoImports` and `ownedModules`.
			closureSelected := make(map[string]mod.Version)
			for _, di := range directImports {
				if !ownedModules[di] {
					closureSelected[di] = selectedVer[di]
				}
			}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				if !ownedModules[cur.modPath] {
					closureSelected[cur.modPath] = selectedVer[cur.modPath]
					for _, childImp := range extProtoImports[cur.modPath][cur.impPath] {
						if _, sameMod := extProtoImports[cur.modPath][childImp]; sameMod {
							enqueueFile(cur.modPath, childImp)
							continue
						}
						if schema.IsWellKnownImport(childImp) {
							continue
						}
						prov, pErr := resolveProvider(childImp, cur.modPath)
						if pErr != nil {
							return nil, fmt.Errorf("%s@%s (%s): %w", cur.modPath, selectedVer[cur.modPath], cur.impPath, pErr)
						}
						if prov != "" {
							enqueueFile(prov, childImp)
						}
					}
				} else {
					// Owned sibling module: expand its `.proto` file's imports as well.
					for sibIdx, sibUnit := range units {
						if sibUnit.manifest.Module == cur.modPath {
							for _, childImp := range unitProtos[sibIdx][cur.impPath] {
								if _, sameSib := unitProtos[sibIdx][childImp]; sameSib || schema.IsWellKnownImport(childImp) {
									continue
								}
								prov, pErr := resolveProvider(childImp, cur.modPath)
								if pErr != nil {
									return nil, fmt.Errorf("%s (%s): %w", cur.modPath, cur.impPath, pErr)
								}
								if prov != "" {
									enqueueFile(prov, childImp)
								}
							}
						}
					}
				}
			}

			slices.Sort(directImports)
			minDeps, mErr := mod.MinimalDeps(ownerName, directImports, closureSelected, ownedSiblingVers, ownedModules, mvsLoad)
			if mErr != nil {
				return nil, mErr
			}
			if len(minDeps) == 0 {
				minDeps = nil
			}
			if !maps.Equal(u.manifest.Deps, minDeps) {
				if opts.Locked {
					return nil, fmt.Errorf("%w: %s deps are out of date (--locked forbids manifest drift)", fetch.ErrLockedDrift, u.manifestPath)
				}
				u.manifest.Deps = minDeps
				formatted, fErr := config.FormatManifest(u.manifest)
				if fErr != nil {
					return nil, fErr
				}
				if wErr := config.WriteAtomicRegularFileMkdir(u.manifestPath, formatted, 0o644); wErr != nil {
					return nil, wErr
				}
			}
		}
	}

	// Recompute final MVS build list and requirement graph over reconciled `deps` so `pb.lock.modules`
	// pins every non-local `(path, version)` node visited during MVS resolution (`REQ-cfg-lock-schema`, `REQ-mod-proxy-protocol`).
	finalRoots, err := buildRootModules()
	if err != nil {
		return nil, err
	}
	finalBuildList, finalEdges, err := mod.BuildList(finalRoots, ownedModules, mvsLoad)
	if err != nil {
		return nil, err
	}

	activeBuildMods := maps.Clone(ownedModules)
	for _, req := range finalBuildList {
		activeBuildMods[req.Path] = true
	}

	var modulePins []config.ModulePin
	seenModPin := make(map[string]bool)
	for _, e := range finalEdges {
		if ownedModules[e.Path] {
			continue
		}
		det, lErr := loader.load(e.Path, e.Version)
		if lErr != nil {
			return nil, lErr
		}
		if det.isLocal || det.pin == nil {
			continue
		}
		k := det.pin.Path + "@" + det.pin.Version
		if !seenModPin[k] {
			seenModPin[k] = true
			modulePins = append(modulePins, *det.pin)
		}
	}

	if opts.PruneUnreachableOverrides {
		for _, u := range units {
			if u.manifest.Generate == nil {
				continue
			}
			if pruneGenerateOverrides(u.manifest.Generate, activeBuildMods) {
				formatted, fErr := config.FormatManifest(u.manifest)
				if fErr != nil {
					return nil, fErr
				}
				if wErr := config.WriteAtomicRegularFileMkdir(u.manifestPath, formatted, 0o644); wErr != nil {
					return nil, wErr
				}
			}
		}
	}

	// Resolve and pin all reachable external `rulesets` (`lint`, `breaking`, and transitive `*.rules.yaml` `imports`).
	type rsNode struct {
		path    string
		version string
		baseDir string // base directory for relative `./` or `../` ruleset paths
	}
	var rsQueue []rsNode
	visitedRS := make(map[string]bool)
	enqueueRS := func(imp config.RulesetImport, baseDir string) {
		if baseDir != "" {
			if eval, eErr := config.EvalExistingPath(baseDir); eErr == nil {
				baseDir = eval
			}
		}
		key := imp.Path + "@" + imp.Version
		if config.IsLocalOrAbsPath(imp.Path) {
			if baseDir == "" {
				key = "local-from-external:" + imp.Path
			} else {
				abs := imp.Path
				if !filepath.IsAbs(abs) {
					abs = filepath.Join(baseDir, filepath.FromSlash(imp.Path))
				}
				clean := filepath.Clean(abs)
				if eval, eErr := config.EvalExistingPath(clean); eErr == nil {
					clean = eval
				}
				key = "local:" + clean
			}
		}
		if !visitedRS[key] {
			visitedRS[key] = true
			rsQueue = append(rsQueue, rsNode{path: imp.Path, version: imp.Version, baseDir: baseDir})
		}
	}

	for _, u := range units {
		if u.manifest.Lint != nil {
			for _, rs := range u.manifest.Lint.Rulesets {
				enqueueRS(rs, u.manifestDir)
			}
		}
		if u.manifest.Breaking != nil {
			for _, rs := range u.manifest.Breaking.Rulesets {
				enqueueRS(rs, u.manifestDir)
			}
		}
		// Also scan owned `*.rules.yaml` files inside `<manifestDir>/<root>` (excluding nested declared local
		// ruleset directories) and standalone `*.rules.yaml` files in `manifestDir` outside `<root>` (`REQ-mod-minimal-deps`, parity with `check`).
		ownRules, incDir, rErr := scanLocalRulesFiles(u.manifestDir, u.manifest.Root, u.manifest)
		if rErr != nil {
			return nil, rErr
		}
		for _, rf := range ownRules {
			for _, imp := range rf.Imports {
				enqueueRS(imp, u.manifestDir)
			}
		}
		extraRules, eErr := schema.DiscoverExtraModuleRuleFiles(u.manifestDir, incDir, u.manifest, u.manifestDir, nil)
		if eErr != nil {
			return nil, eErr
		}
		for _, er := range extraRules {
			rf, pErr := config.ParseRuleFile(er.Data)
			if pErr != nil {
				return nil, fmt.Errorf("%s: %w", er.RelPath, pErr)
			}
			for _, imp := range rf.Imports {
				enqueueRS(imp, er.BaseDir)
			}
		}
	}

	var rulesetPins []config.ModulePin
	seenRulePin := make(map[string]bool)
	for len(rsQueue) > 0 {
		cur := rsQueue[0]
		rsQueue = rsQueue[1:]

		if config.IsLocalOrAbsPath(cur.path) {
			if cur.baseDir == "" {
				return nil, fmt.Errorf("external ruleset cannot import local filesystem path %q", cur.path)
			}
			dir := cur.path
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(cur.baseDir, filepath.FromSlash(cur.path))
			}
			rfs, resolvedDir, lErr := readLocalRulesetDir(dir)
			if lErr != nil {
				return nil, fmt.Errorf("ruleset %s: %w", cur.path, lErr)
			}
			for _, rf := range rfs {
				for _, imp := range rf.Imports {
					enqueueRS(imp, resolvedDir)
				}
			}
			continue
		}

		if ownedModules[cur.path] {
			for _, u := range units {
				if u.manifest.Module == cur.path {
					rfs, _, lErr := scanLocalRulesFiles(u.manifestDir, u.manifest.Root, u.manifest)
					if lErr != nil {
						return nil, lErr
					}
					for _, rf := range rfs {
						for _, imp := range rf.Imports {
							enqueueRS(imp, u.manifestDir)
						}
					}
				}
			}
			continue
		}

		if rr, replaced := replacements[cur.path]; replaced && rr.IsDir() {
			det, lErr := readLocalDirModule(rr.AbsDir, true)
			if lErr != nil {
				return nil, fmt.Errorf("ruleset %s (replaced by %s): %w", cur.path, rr.RawDir, lErr)
			}
			for _, rf := range det.rules {
				for _, imp := range rf.Imports {
					enqueueRS(imp, det.resolvedDir)
				}
			}
			continue
		}

		var ver mod.Version
		if rr, replaced := replacements[cur.path]; replaced && !rr.IsDir() {
			ver = rr.Version
		} else {
			if cur.version == "" {
				return nil, fmt.Errorf("external ruleset %q requires an explicit version", cur.path)
			}
			var vErr error
			ver, vErr = mod.ParseVersion(cur.version)
			if vErr != nil {
				return nil, fmt.Errorf("ruleset %s@%s: %w", cur.path, cur.version, vErr)
			}
		}

		det, lErr := loader.load(cur.path, ver)
		if lErr != nil {
			return nil, fmt.Errorf("ruleset %s@%s: %w", cur.path, ver, lErr)
		}
		if det.pin != nil {
			k := det.pin.Path + "@" + det.pin.Version
			if !seenRulePin[k] {
				seenRulePin[k] = true
				rulesetPins = append(rulesetPins, *det.pin)
			}
		}
		for _, rf := range det.rules {
			for _, imp := range rf.Imports {
				enqueueRS(imp, "")
			}
		}
	}

	// Resolve and pin all reachable OCI `plugins` across default `generate` and `generate.jobs.*`.
	var ociRefs []string
	seenOCIRef := make(map[string]bool)
	collectJobPlugins := func(job config.GenerateJob) {
		for _, p := range job.Plugins {
			if p.Ref != "" && !seenOCIRef[p.Ref] {
				seenOCIRef[p.Ref] = true
				ociRefs = append(ociRefs, p.Ref)
			}
		}
	}
	for _, u := range units {
		if u.manifest.Generate == nil {
			continue
		}
		collectJobPlugins(u.manifest.Generate.GenerateJob)
		for _, name := range slices.Sorted(maps.Keys(u.manifest.Generate.Jobs)) {
			collectJobPlugins(u.manifest.Generate.Jobs[name])
		}
	}
	slices.Sort(ociRefs)

	var pluginPins []config.PluginPin
	if len(ociRefs) > 0 {
		pullRes, pErr := ms.Resolve(config.KeyPluginPull, opts.PluginPullFlag, opts.PluginPullSet)
		if pErr != nil {
			return nil, pErr
		}
		pullPolicy, pErr := fetch.ParsePullPolicy(pullRes.Value)
		if pErr != nil {
			return nil, pErr
		}
		acquirer, aErr := fetch.NewAcquirer(fetch.AcquirerOptions{
			CacheDir:    cacheDir,
			PullPolicy:  pullPolicy,
			TrustConfig: layout.EffectiveTrust,
			TrustedRoot: tr,
			Transport:   opts.OCITransport,
			Auth:        opts.OCIAuth,
			Getenv:      getenv,
		})
		if aErr != nil {
			return nil, aErr
		}
		defer func() { _ = acquirer.Close() }()

		var refreshAcquirer *fetch.Acquirer
		if len(opts.RefreshPlugins) > 0 {
			alwaysPol, _ := fetch.ParsePullPolicy("always")
			refreshAcquirer, aErr = fetch.NewAcquirer(fetch.AcquirerOptions{
				CacheDir:    cacheDir,
				PullPolicy:  alwaysPol,
				TrustConfig: layout.EffectiveTrust,
				TrustedRoot: tr,
				Transport:   opts.OCITransport,
				Auth:        opts.OCIAuth,
				Getenv:      getenv,
			})
			if aErr != nil {
				return nil, aErr
			}
			defer func() { _ = refreshAcquirer.Close() }()
		}

		for _, ref := range ociRefs {
			var existing *config.PluginPin
			if ep, ok := existingPluginPins[ref]; ok {
				cp := ep
				existing = &cp
			}
			allowUpdate := opts.RefreshPlugins["*"] || opts.RefreshPlugins[ref]
			acq := acquirer
			if allowUpdate && refreshAcquirer != nil {
				acq = refreshAcquirer
			}
			resolved, rErr := acq.ResolvePlugin(ctx, ref, existing, allowUpdate)
			if rErr != nil {
				return nil, rErr
			}
			pluginPins = append(pluginPins, resolved.Pin)
		}
	}

	config.SortModulePins(modulePins)
	config.SortModulePins(rulesetPins)
	slices.SortFunc(pluginPins, func(a, b config.PluginPin) int {
		if c := strings.Compare(a.Ref, b.Ref); c != 0 {
			return c
		}
		return strings.Compare(a.Scheme, b.Scheme)
	})

	lf := &config.LockFile{
		Version:  1,
		Modules:  modulePins,
		Rulesets: rulesetPins,
		Plugins:  pluginPins,
	}
	if opts.Locked {
		if err := fetch.CheckLockedFile(layout.LockPath, lf); err != nil {
			return nil, err
		}
		return lf, nil
	}
	lockBytes, err := config.FormatLock(lf)
	if err != nil {
		return nil, err
	}
	if err := config.WriteAtomicRegularFileMkdir(layout.LockPath, lockBytes, 0o644); err != nil {
		return nil, err
	}
	return lf, nil
}

type cachedExtMod struct {
	reqs        []mod.Requirement
	protos      map[string][]string // importPath -> parsed imports
	rules       map[string]*config.RuleFile
	pin         *config.ModulePin
	resolvedDir string
	isLocal     bool
}

type moduleLoader struct {
	ctx            context.Context
	client         *fetch.Client
	replacements   map[string]mod.ResolvedReplace
	existingMod    map[string]config.ModulePin
	existingRule   map[string]config.ModulePin
	refreshModules map[string]bool
	parseRules     bool
	cache          map[string]*cachedExtMod
}

func newModuleLoader(
	ctx context.Context,
	client *fetch.Client,
	replacements map[string]mod.ResolvedReplace,
	existingMod map[string]config.ModulePin,
	existingRule map[string]config.ModulePin,
	refreshModules map[string]bool,
	parseRules bool,
) *moduleLoader {
	return &moduleLoader{
		ctx:            ctx,
		client:         client,
		replacements:   replacements,
		existingMod:    existingMod,
		existingRule:   existingRule,
		refreshModules: refreshModules,
		parseRules:     parseRules,
		cache:          make(map[string]*cachedExtMod),
	}
}

func (l *moduleLoader) load(modPath string, ver mod.Version) (*cachedExtMod, error) {
	cacheKey := modPath + "@" + ver.String()
	if hit, ok := l.cache[cacheKey]; ok {
		return hit, nil
	}
	if rr, replaced := l.replacements[modPath]; replaced && rr.IsDir() {
		ext, rErr := readLocalDirModule(rr.AbsDir, l.parseRules)
		if rErr != nil {
			return nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, rErr)
		}
		l.cache[cacheKey] = ext
		return ext, nil
	}

	fetchModPath := modPath
	fetchVer := ver
	origModPath := ""
	if rr, replaced := l.replacements[modPath]; replaced && !rr.IsDir() {
		fetchModPath = rr.Module
		fetchVer = rr.Version
		origModPath = modPath
	}
	pinKey := fetchModPath + "@" + fetchVer.String()
	var existingPin *config.ModulePin
	if ep, ok := l.existingMod[pinKey]; ok {
		cp := ep
		existingPin = &cp
	} else if ep, ok := l.existingRule[pinKey]; ok {
		cp := ep
		existingPin = &cp
	}
	if l.client == nil {
		return nil, fmt.Errorf("cannot fetch %s@%s: no fetch client configured", fetchModPath, fetchVer)
	}
	allowModUpdate := l.refreshModules["*"] || l.refreshModules[modPath] || l.refreshModules[fetchModPath]
	art, extractedDir, pin, fErr := l.client.Fetch(l.ctx, fetch.FetchRequest{
		ModulePath:         fetchModPath,
		OriginalModulePath: origModPath,
		Version:            fetchVer,
		ExistingPin:        existingPin,
		AllowPinUpdate:     allowModUpdate,
	})
	if fErr != nil {
		return nil, fErr
	}
	reqs, vErr := mod.DepsToRequirements(art.Deps)
	if vErr != nil {
		return nil, fmt.Errorf("%s@%s: %w", fetchModPath, fetchVer, vErr)
	}

	protos, rules, sErr := scanModuleDir(extractedDir, art.Root, art.HasModfile, false, l.parseRules, false)
	if sErr != nil {
		return nil, fmt.Errorf("%s@%s: %w", fetchModPath, fetchVer, sErr)
	}
	pinCopy := pin
	res := &cachedExtMod{
		reqs:   reqs,
		protos: protos,
		rules:  rules,
		pin:    &pinCopy,
	}
	l.cache[cacheKey] = res
	return res, nil
}

func (l *moduleLoader) mvsLoad(modPath string, ver mod.Version) ([]mod.Requirement, error) {
	det, err := l.load(modPath, ver)
	if err != nil {
		return nil, err
	}
	return det.reqs, nil
}

func readLocalDirModule(absDir string, parseRules bool) (*cachedExtMod, error) {
	res, err := schema.ReadLocalDir(absDir, schema.LocalDirOptions{
		CollectProtos:       true,
		ValidatePaths:       true,
		StrictNestedAlways:  true,
		AllowMissingRootSub: true,
	})
	if err != nil {
		return nil, err
	}
	protos, rules, err := parseScannedTree(res.Tree, false, parseRules)
	if err != nil {
		return nil, err
	}
	return &cachedExtMod{
		reqs:        res.Requirements,
		protos:      protos,
		rules:       rules,
		resolvedDir: res.ModuleDir,
		isLocal:     true,
	}, nil
}

func readLocalRulesetDir(absDir string) (map[string]*config.RuleFile, string, error) {
	res, err := schema.ReadLocalDir(absDir, schema.LocalDirOptions{
		AllowMissingRootSub: true,
	})
	if err != nil {
		return nil, "", err
	}
	_, rules, err := parseScannedTree(res.Tree, false, true)
	if err != nil {
		return nil, "", err
	}
	return rules, res.ModuleDir, nil
}

func scanModuleDir(
	baseDir, rootSubdir string,
	declaredManifest, strictProtoParse, parseRules, skipAtV bool,
) (map[string][]string, map[string]*config.RuleFile, error) {
	tree, _, err := schema.ScanModuleTree(baseDir, schema.ScanOptions{
		RootSubdir:          rootSubdir,
		DeclaredManifest:    declaredManifest,
		SkipNestedManifests: !declaredManifest,
		ValidatePaths:       declaredManifest,
		CollectProtos:       true,
		SkipAtV:             skipAtV,
		AllowMissingDir:     true,
	})
	if err != nil {
		return nil, nil, err
	}
	return parseScannedTree(tree, strictProtoParse, parseRules)
}

func scanLocalRulesFiles(baseDir, rootSubdir string, manifest *config.Manifest) (map[string]*config.RuleFile, string, error) {
	tree, incDir, err := schema.ScanModuleTree(baseDir, schema.ScanOptions{
		RootSubdir:          rootSubdir,
		SkipNestedManifests: true,
		SkipAtV:             true,
		AllowMissingDir:     true,
	})
	if err != nil {
		return nil, "", err
	}
	excludedDirs := schema.DeclaredLocalRulesetDirs(manifest, baseDir, incDir)
	tree.RuleFiles, tree.RuleHostPath = schema.FilterRootRuleFiles(incDir, tree.RuleFiles, tree.RuleHostPath, excludedDirs)
	_, rules, err := parseScannedTree(tree, false, true)
	if err != nil {
		return nil, "", err
	}
	return rules, incDir, nil
}

func parseScannedTree(
	tree *schema.ScannedTree,
	strictProtoParse, parseRules bool,
) (map[string][]string, map[string]*config.RuleFile, error) {
	protos := make(map[string][]string, len(tree.ProtoFiles))
	for _, rel := range slices.Sorted(maps.Keys(tree.ProtoFiles)) {
		imps, pErr := schema.ParseProtoImports(rel, tree.ProtoFiles[rel])
		if pErr != nil {
			if strictProtoParse {
				return nil, nil, fmt.Errorf("(%s): %w", rel, pErr)
			}
			// External unimported broken `.proto` files must not fail MVS/tidy (`REQ-schema-closure-compile`).
			protos[rel] = nil
			continue
		}
		protos[rel] = imps
	}
	var rules map[string]*config.RuleFile
	if parseRules {
		rules = make(map[string]*config.RuleFile, len(tree.RuleFiles))
		for _, rel := range slices.Sorted(maps.Keys(tree.RuleFiles)) {
			rf, pErr := config.ParseRuleFile(tree.RuleFiles[rel])
			if pErr != nil {
				return nil, nil, fmt.Errorf("%s: %w", rel, pErr)
			}
			rules[rel] = rf
		}
	}
	return protos, rules, nil
}

func pruneOverrideSlice(in []config.OverrideSpec, active map[string]bool) ([]config.OverrideSpec, bool) {
	if len(in) == 0 {
		return nil, false
	}
	var out []config.OverrideSpec
	changed := false
	for _, ov := range in {
		if ov.Module != "" && !active[ov.Module] {
			changed = true
			continue
		}
		if len(ov.Except) > 0 {
			var kept []string
			for _, ex := range ov.Except {
				if active[ex] {
					kept = append(kept, ex)
				} else {
					changed = true
				}
			}
			ov.Except = kept
		}
		out = append(out, ov)
	}
	return out, changed
}

func pruneGenerateOverrides(gc *config.GenerateConfig, active map[string]bool) bool {
	if gc == nil {
		return false
	}
	changed := false
	if next, ch := pruneOverrideSlice(gc.Overrides, active); ch {
		gc.Overrides = next
		changed = true
	}
	for _, jn := range slices.Sorted(maps.Keys(gc.Jobs)) {
		job := gc.Jobs[jn]
		if next, ch := pruneOverrideSlice(job.Overrides, active); ch {
			job.Overrides = next
			gc.Jobs[jn] = job
			changed = true
		}
	}
	return changed
}

func collectExplicitInputModules(m *config.Manifest) []string {
	if m == nil {
		return nil
	}
	var out []string
	add := func(specs []config.InputSpec) {
		for _, in := range specs {
			if in.Module != "" && !slices.Contains(out, in.Module) {
				out = append(out, in.Module)
			}
		}
	}
	if m.Lint != nil {
		add(m.Lint.Inputs)
	}
	if m.Breaking != nil {
		add(m.Breaking.Inputs)
	}
	if m.Generate != nil {
		add(m.Generate.Inputs)
		for _, jn := range slices.Sorted(maps.Keys(m.Generate.Jobs)) {
			add(m.Generate.Jobs[jn].Inputs)
		}
	}
	return out
}
