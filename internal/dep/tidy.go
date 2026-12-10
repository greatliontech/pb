// Package dep implements pb's module, ruleset, and OCI plugin dependency
// lifecycle (`pb dep {get, update, outdated, tidy, download, verify, graph, why}`
// and post-migration lockfile resolution; docs/specs/modules.md).
package dep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/provenance"
	"google.golang.org/protobuf/types/descriptorpb"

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
	RefreshModules            map[string]bool // `pb dep update <target>`: explicitly named module/ruleset paths authorized to rotate/re-pin provenance or digests
	RefreshPlugins            map[string]bool // `pb dep update`: `"*"` triggers `plugin_pull: always` re-resolution; explicitly named OCI plugin refs authorize digest/provenance rotation
	PruneUnreachableOverrides bool            // set by `pb migrate` to prune `generate.overrides` referencing unused deps dropped by `tidy`
	Getenv                    func(string) string
}

// TidyProject reconciles owned `.proto` imports and `inputs` module references across a standalone
// `pb.yaml` or `pb.work` workspace, minimizes `pb.yaml` `deps` via pure MVS (`mod.MinimalDeps`),
// resolves and verifies all reachable external `modules`, transitive `rulesets`, and OCI `plugins`,
// and writes canonical `pb.lock` (`REQ-mod-minimal-deps`, `REQ-mig-invocation`).
func TidyProject(ctx context.Context, opts TidyOptions) (retLock *config.LockFile, retErr error) {
	var manifestBackups []manifestBackup
	defer func() {
		if retErr != nil {
			restoreManifestBackups(manifestBackups)
		}
	}()
	getenv := opts.Getenv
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
	var prevLock *config.LockFile
	existingModPins := make(map[string]config.ModulePin)
	existingRulePins := make(map[string]config.ModulePin)
	existingPluginPins := make(map[string]config.PluginPin)
	if parsedLock, hasLock, lErr := config.ReadOptionalLockFile(layout.LockPath); lErr != nil {
		return nil, lErr
	} else if hasLock {
		prevLock = parsedLock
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
	ownedImportByHost := make(map[string]string)    // cleaned host path -> importPath
	unitProtos := make(map[int]map[string][]string) // unitIdx -> importPath -> parsed imports

	for idx, u := range units {
		unitProtos[idx] = make(map[string][]string)
		if u.manifest.Module != "" {
			ownedModules[u.manifest.Module] = true
			protos, hostPaths, _, sErr := scanModuleDir(u.manifestDir, u.manifest.Root, true, true, false, true)
			if sErr != nil {
				return nil, fmt.Errorf("%s: %w", u.manifest.Module, sErr)
			}
			for _, imp := range slices.Sorted(maps.Keys(protos)) {
				unitProtos[idx][imp] = protos[imp]
				if prevOwner, dup := ownedProtoByImport[imp]; dup && prevOwner != u.manifest.Module {
					return nil, fmt.Errorf("duplicate owned .proto import path %q in %s and %s", imp, prevOwner, u.manifest.Module)
				}
				ownedProtoByImport[imp] = u.manifest.Module
				if hp := hostPaths[imp]; hp != "" {
					ownedImportByHost[canonicalHostFilePath(hp)] = imp
				}
			}
		}
	}

	unitAux := make([]*unitLocalInputs, len(units))
	workspaceDSFiles := make(map[string]auxFileDeps)
	unitPathFiles := make([]map[string]auxFileDeps, len(units))
	for idx, u := range units {
		aux, aErr := scanUnitLocalInputs(u.manifestDir, u.manifest, ownedImportByHost)
		if aErr != nil {
			ownerName := cmp.Or(u.manifest.Module, u.useDir)
			return nil, fmt.Errorf("%s: %w", ownerName, aErr)
		}
		unitAux[idx] = aux
		unitPathFiles[idx] = make(map[string]auxFileDeps, len(aux.pathFiles))
		for p, afd := range aux.pathFiles {
			if ownedProtoByImport[p] == "" {
				unitPathFiles[idx][p] = afd
			}
		}
		for p, afd := range aux.dsFiles {
			if ownedProtoByImport[p] == "" {
				workspaceDSFiles[p] = mergeAuxFileDeps(workspaceDSFiles[p], afd)
			}
		}
	}

	for _, modPath := range slices.Sorted(maps.Keys(replacements)) {
		rr := replacements[modPath]
		if rr.IsDir() {
			if _, rErr := readLocalDirModule(rr.AbsDir, false); rErr != nil {
				return nil, fmt.Errorf("replace %s => %s: %w", modPath, rr.RawDir, rErr)
			}
		}
	}

	loader := newModuleLoader(ctx, client, replacements, existingModPins, existingRulePins, opts.RefreshModules, !opts.Locked, true)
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

	hasExternalDeclaredDeps := false
	for _, rm := range initialRoots {
		for _, r := range rm.Requirements {
			if !ownedModules[r.Path] {
				hasExternalDeclaredDeps = true
				break
			}
		}
		if hasExternalDeclaredDeps {
			break
		}
	}

	needsExternalResolution := opts.DownloadOnly || opts.Locked
	if !needsExternalResolution {
		for idx, u := range units {
			isAuxSatisfiedForUnit := func(imp string) bool {
				if _, ok := workspaceDSFiles[imp]; ok {
					return true
				}
				_, ok := unitPathFiles[idx][imp]
				return ok
			}
			var auxCheckQueue []string
			seenAuxCheck := make(map[string]bool)
			enqueueAuxCheck := func(p string) {
				if !seenAuxCheck[p] {
					seenAuxCheck[p] = true
					auxCheckQueue = append(auxCheckQueue, p)
				}
			}

			for _, imps := range unitProtos[idx] {
				for _, imp := range imps {
					if _, selfHas := unitProtos[idx][imp]; selfHas || schema.IsWellKnownImport(imp) || ownedProtoByImport[imp] != "" {
						continue
					}
					if !isAuxSatisfiedForUnit(imp) || hasExternalDeclaredDeps {
						needsExternalResolution = true
						break
					}
					enqueueAuxCheck(imp)
				}
				if needsExternalResolution {
					break
				}
			}
			if needsExternalResolution {
				break
			}

			for _, ae := range unitAux[idx].entries {
				if _, selfHas := unitProtos[idx][ae]; selfHas || ownedProtoByImport[ae] != "" {
					continue
				}
				enqueueAuxCheck(ae)
			}
			for head := 0; head < len(auxCheckQueue) && !needsExternalResolution; head++ {
				curAux := auxCheckQueue[head]
				afd, ok := unitPathFiles[idx][curAux]
				if !ok {
					afd = workspaceDSFiles[curAux]
				}
				for _, imp := range afd.reqDeps {
					if _, selfHas := unitProtos[idx][imp]; selfHas || schema.IsWellKnownImport(imp) || ownedProtoByImport[imp] != "" {
						continue
					}
					if !isAuxSatisfiedForUnit(imp) || hasExternalDeclaredDeps {
						needsExternalResolution = true
						break
					}
					enqueueAuxCheck(imp)
				}
				if needsExternalResolution {
					break
				}
				for _, optImp := range afd.optDeps {
					if _, selfHas := unitProtos[idx][optImp]; selfHas || schema.IsWellKnownImport(optImp) || ownedProtoByImport[optImp] != "" {
						continue
					}
					if isAuxSatisfiedForUnit(optImp) {
						if hasExternalDeclaredDeps {
							needsExternalResolution = true
							break
						}
						enqueueAuxCheck(optImp)
					} else if hasExternalDeclaredDeps {
						needsExternalResolution = true
						break
					}
				}
			}
			if needsExternalResolution {
				break
			}

			for _, expMod := range collectExplicitInputModules(u.manifest) {
				if expMod != u.manifest.Module && !ownedModules[expMod] {
					needsExternalResolution = true
					break
				}
			}
			if needsExternalResolution {
				break
			}
		}
	}

	var initialBuildList []mod.Requirement
	deadDepErrs := make(map[string]error)
	if needsExternalResolution {
		initialBuildList, _, err = mod.BuildList(initialRoots, ownedModules, mvsLoad)
		if err != nil {
			if !opts.DownloadOnly && !opts.Locked && isPrunableDeadDepErr(err) {
				filteredRoots := make([]mod.RootModule, len(initialRoots))
				prunedAnyDead := false
				for i, rm := range initialRoots {
					var kept []mod.Requirement
					for _, r := range rm.Requirements {
						if !ownedModules[r.Path] {
							if _, lErr := mvsLoad(r.Path, r.Version); lErr != nil && isPrunableDeadDepErr(lErr) {
								deadDepErrs[r.Path] = lErr
								prunedAnyDead = true
								continue
							}
						}
						kept = append(kept, r)
					}
					filteredRoots[i] = mod.RootModule{Name: rm.Name, Requirements: kept}
				}
				if prunedAnyDead {
					initialBuildList, _, err = mod.BuildList(filteredRoots, ownedModules, mvsLoad)
				}
			}
			if err != nil {
				return nil, err
			}
		}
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

	resolveProvider := func(imp, selfMod string, allowWorkspaceDS bool, unitPathIdx int) (string, bool, bool, error) {
		if schema.IsWellKnownImport(imp) {
			return "", false, false, nil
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
			if unitPathIdx >= 0 {
				if _, inPath := unitPathFiles[unitPathIdx][imp]; inPath {
					return "", true, false, nil
				}
			}
			if allowWorkspaceDS {
				if _, inDS := workspaceDSFiles[imp]; inDS {
					return "", false, true, nil
				}
			}
			if len(deadDepErrs) > 0 {
				deadPaths := slices.Sorted(maps.Keys(deadDepErrs))
				fmtParts := make([]string, 0, len(deadPaths))
				args := make([]any, 0, 1+len(deadPaths)+1)
				args = append(args, imp)
				for _, dp := range deadPaths {
					fmtParts = append(fmtParts, dp+": %w")
					args = append(args, deadDepErrs[dp])
				}
				args = append(args, schema.FormatUnsatisfiedImportHint(imp))
				return "", false, false, fmt.Errorf("unsatisfied import %q (while resolving "+strings.Join(fmtParts, "; ")+")%s", args...)
			}
			return "", false, false, fmt.Errorf("unsatisfied import %q%s", imp, schema.FormatUnsatisfiedImportHint(imp))
		}
		if len(providers) > 1 {
			return "", false, false, fmt.Errorf("ambiguous import %q provided by %s", imp, strings.Join(providers, ", "))
		}
		if providers[0] == selfMod {
			return "", false, false, nil
		}
		return providers[0], false, false, nil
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
				if mp == "" {
					return
				}
				fi := fileItem{modPath: mp, impPath: ip}
				if !visitedFiles[fi] {
					visitedFiles[fi] = true
					queue = append(queue, fi)
				}
			}

			type auxQueueItem struct {
				path        string
				unitPathIdx int // `idx` when declared by this unit (`path` or `descriptor_set`), `-1` when from a sibling's `descriptor_set`
			}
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

			// 1. Owned `.proto` imports.
			for _, ownFile := range slices.Sorted(maps.Keys(unitProtos[idx])) {
				for _, imp := range unitProtos[idx][ownFile] {
					if _, selfHas := unitProtos[idx][imp]; selfHas || schema.IsWellKnownImport(imp) {
						continue
					}
					prov, usedPath, usedDS, pErr := resolveProvider(imp, u.manifest.Module, true, idx)
					if pErr != nil {
						return nil, fmt.Errorf("%s (%s): %w", ownerName, ownFile, pErr)
					}
					if usedPath {
						enqueueAux(imp, idx)
						continue
					}
					if usedDS {
						upIdx := -1
						if _, inOwnDS := unitAux[idx].dsFiles[imp]; inOwnDS {
							upIdx = idx
						}
						enqueueAux(imp, upIdx)
						continue
					}
					addDirect(prov)
					enqueueFile(prov, imp)
				}
			}

			// 1b. Reachable closure of local `descriptor_set` and explicit `path` inputs declared by this unit.
			for _, ae := range unitAux[idx].entries {
				if _, selfHas := unitProtos[idx][ae]; selfHas || schema.IsWellKnownImport(ae) {
					continue
				}
				if sibOwner := ownedProtoByImport[ae]; sibOwner != "" {
					if sibOwner != u.manifest.Module {
						if _, declaredInDeps := ownedSiblingVers[sibOwner]; declaredInDeps {
							addDirect(sibOwner)
						}
						enqueueFile(sibOwner, ae)
					}
					continue
				}
				enqueueAux(ae, idx)
			}
			for head := 0; head < len(auxQueue); head++ {
				curAux := auxQueue[head]
				auxFile := curAux.path
				var afd auxFileDeps
				if curAux.unitPathIdx >= 0 {
					if pf, inPath := unitPathFiles[curAux.unitPathIdx][auxFile]; inPath {
						afd = pf
					} else {
						afd = workspaceDSFiles[auxFile]
					}
				} else {
					afd = workspaceDSFiles[auxFile]
				}
				if afd.parseErr != nil {
					return nil, fmt.Errorf("%s (%s): %w", ownerName, auxFile, afd.parseErr)
				}
				for _, imp := range afd.reqDeps {
					if _, selfHas := unitProtos[idx][imp]; selfHas || schema.IsWellKnownImport(imp) {
						continue
					}
					prov, usedPath, usedDS, pErr := resolveProvider(imp, u.manifest.Module, true, curAux.unitPathIdx)
					if pErr != nil {
						return nil, fmt.Errorf("%s (%s): %w", ownerName, auxFile, pErr)
					}
					if usedPath {
						enqueueAux(imp, curAux.unitPathIdx)
						continue
					}
					if usedDS {
						upIdx := -1
						if curAux.unitPathIdx >= 0 {
							if _, inOwnDS := unitAux[curAux.unitPathIdx].dsFiles[imp]; inOwnDS {
								upIdx = curAux.unitPathIdx
							}
						}
						enqueueAux(imp, upIdx)
						continue
					}
					addDirect(prov)
					enqueueFile(prov, imp)
				}
				for _, optImp := range afd.optDeps {
					if _, selfHas := unitProtos[idx][optImp]; selfHas || schema.IsWellKnownImport(optImp) {
						continue
					}
					prov, usedPath, usedDS, pErr := resolveProvider(optImp, u.manifest.Module, true, curAux.unitPathIdx)
					if pErr != nil {
						if strings.HasPrefix(pErr.Error(), "ambiguous import ") {
							return nil, fmt.Errorf("%s (%s): %w", ownerName, auxFile, pErr)
						}
						continue
					}
					if usedPath {
						enqueueAux(optImp, curAux.unitPathIdx)
						continue
					}
					if usedDS {
						upIdx := -1
						if curAux.unitPathIdx >= 0 {
							if _, inOwnDS := unitAux[curAux.unitPathIdx].dsFiles[optImp]; inOwnDS {
								upIdx = curAux.unitPathIdx
							}
						}
						enqueueAux(optImp, upIdx)
						continue
					}
					addDirect(prov)
					enqueueFile(prov, optImp)
				}
			}

			// 2. Explicit `inputs` referencing external or sibling modules (`lint`, `breaking`, `generate`, `generate.jobs.*`).
			for _, expMod := range collectExplicitInputModules(u.manifest) {
				if expMod == u.manifest.Module {
					continue
				}
				if !ownedModules[expMod] {
					if dErr, wasDead := deadDepErrs[expMod]; wasDead {
						return nil, fmt.Errorf("%s: inputs references module %q: %w", ownerName, expMod, dErr)
					}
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
			var sibAuxQueue []auxQueueItem
			visitedSibAux := make(map[auxQueueItem]bool)
			enqueueSibAux := func(p string, upIdx int) {
				if p == "" {
					return
				}
				it := auxQueueItem{path: p, unitPathIdx: upIdx}
				if !visitedSibAux[it] {
					visitedSibAux[it] = true
					sibAuxQueue = append(sibAuxQueue, it)
				}
			}
			for len(queue) > 0 || len(sibAuxQueue) > 0 {
				if len(queue) > 0 {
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
							prov, _, _, pErr := resolveProvider(childImp, cur.modPath, false, -1)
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
									prov, usedPath, usedDS, pErr := resolveProvider(childImp, cur.modPath, true, sibIdx)
									if pErr != nil {
										return nil, fmt.Errorf("%s (%s): %w", cur.modPath, cur.impPath, pErr)
									}
									if usedPath {
										enqueueSibAux(childImp, sibIdx)
										continue
									}
									if usedDS {
										upIdx := -1
										if _, inSibDS := unitAux[sibIdx].dsFiles[childImp]; inSibDS {
											upIdx = sibIdx
										}
										enqueueSibAux(childImp, upIdx)
										continue
									}
									if prov != "" {
										enqueueFile(prov, childImp)
									}
								}
							}
						}
					}
					continue
				}
				curSib := sibAuxQueue[0]
				sibAuxQueue = sibAuxQueue[1:]
				var afd auxFileDeps
				var hasAFD bool
				if curSib.unitPathIdx >= 0 {
					if pf, ok := unitPathFiles[curSib.unitPathIdx][curSib.path]; ok {
						afd, hasAFD = pf, true
					}
				}
				if !hasAFD {
					afd, hasAFD = workspaceDSFiles[curSib.path]
				}
				if !hasAFD {
					continue
				}
				if afd.parseErr != nil {
					return nil, fmt.Errorf("auxiliary input (%s): %w", curSib.path, afd.parseErr)
				}
				for _, childImp := range afd.reqDeps {
					if schema.IsWellKnownImport(childImp) {
						continue
					}
					if curSib.unitPathIdx >= 0 {
						if _, sameSib := unitProtos[curSib.unitPathIdx][childImp]; sameSib {
							continue
						}
					}
					prov, usedPath, usedDS, pErr := resolveProvider(childImp, "", true, curSib.unitPathIdx)
					if pErr != nil {
						return nil, fmt.Errorf("auxiliary input (%s): %w", curSib.path, pErr)
					}
					if usedPath {
						enqueueSibAux(childImp, curSib.unitPathIdx)
						continue
					}
					if usedDS {
						upIdx := -1
						if curSib.unitPathIdx >= 0 {
							if _, inSibDS := unitAux[curSib.unitPathIdx].dsFiles[childImp]; inSibDS {
								upIdx = curSib.unitPathIdx
							}
						}
						enqueueSibAux(childImp, upIdx)
						continue
					}
					if prov != "" {
						enqueueFile(prov, childImp)
					}
				}
				for _, optImp := range afd.optDeps {
					if schema.IsWellKnownImport(optImp) {
						continue
					}
					if curSib.unitPathIdx >= 0 {
						if _, sameSib := unitProtos[curSib.unitPathIdx][optImp]; sameSib {
							continue
						}
					}
					prov, usedPath, usedDS, pErr := resolveProvider(optImp, "", true, curSib.unitPathIdx)
					if pErr != nil {
						if strings.HasPrefix(pErr.Error(), "ambiguous import ") {
							return nil, fmt.Errorf("auxiliary input (%s): %w", curSib.path, pErr)
						}
						continue
					}
					if usedPath {
						enqueueSibAux(optImp, curSib.unitPathIdx)
						continue
					}
					if usedDS {
						upIdx := -1
						if curSib.unitPathIdx >= 0 {
							if _, inSibDS := unitAux[curSib.unitPathIdx].dsFiles[optImp]; inSibDS {
								upIdx = curSib.unitPathIdx
							}
						}
						enqueueSibAux(optImp, upIdx)
						continue
					}
					if prov != "" {
						enqueueFile(prov, optImp)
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
				if wErr := writeUpdatedManifestWithBackup(u.manifestPath, u.manifest, &manifestBackups); wErr != nil {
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
		if ownedModules[req.Path] {
			continue
		}
		det, lErr := loader.load(req.Path, req.Version)
		if lErr != nil {
			return nil, lErr
		}
		if det.isLocal || det.pin == nil {
			continue
		}
		allowDowngrade := isModuleRefreshAuthorized(opts.RefreshModules, req.Path, req.Version.String(), det.pin.Path, det.pin.Version)
		if rErr := fetch.VerifyModulePinRatchet(layout.EffectiveTrust, prevLock, *det.pin, false, allowDowngrade); rErr != nil {
			return nil, rErr
		}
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
				if opts.Locked {
					return nil, fmt.Errorf("%w: %s generate overrides are out of date (--locked forbids manifest drift)", fetch.ErrLockedDrift, u.manifestPath)
				}
				if wErr := writeUpdatedManifestWithBackup(u.manifestPath, u.manifest, &manifestBackups); wErr != nil {
					return nil, wErr
				}
			}
		}
	}

	// Resolve and pin all reachable external `rulesets` (top-level `rulesets` and transitive `*.rules.yaml` `imports`).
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
		for _, rs := range u.manifest.RulesetImports() {
			enqueueRS(rs, u.manifestDir)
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
			allowDowngrade := isModuleRefreshAuthorized(opts.RefreshModules, cur.path, ver.String(), det.pin.Path, det.pin.Version)
			if rErr := fetch.VerifyModulePinRatchet(layout.EffectiveTrust, prevLock, *det.pin, true, allowDowngrade); rErr != nil {
				return nil, fmt.Errorf("ruleset %s@%s: %w", cur.path, ver, rErr)
			}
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
			CacheDir:               cacheDir,
			PullPolicy:             pullPolicy,
			TrustConfig:            layout.EffectiveTrust,
			TrustedRoot:            tr,
			AllowProvenanceUpgrade: !opts.Locked,
			Transport:              opts.OCITransport,
			Auth:                   opts.OCIAuth,
			Getenv:                 getenv,
		})
		if aErr != nil {
			return nil, aErr
		}
		defer func() { _ = acquirer.Close() }()

		var refreshAcquirer *fetch.Acquirer
		if len(opts.RefreshPlugins) > 0 {
			alwaysPol, _ := fetch.ParsePullPolicy("always")
			refreshAcquirer, aErr = fetch.NewAcquirer(fetch.AcquirerOptions{
				CacheDir:               cacheDir,
				PullPolicy:             alwaysPol,
				TrustConfig:            layout.EffectiveTrust,
				TrustedRoot:            tr,
				AllowProvenanceUpgrade: !opts.Locked,
				Transport:              opts.OCITransport,
				Auth:                   opts.OCIAuth,
				Getenv:                 getenv,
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
			useRefresh := opts.RefreshPlugins["*"] || opts.RefreshPlugins[ref]
			allowExplicitUpdate := opts.RefreshPlugins[ref]
			acq := acquirer
			if useRefresh && refreshAcquirer != nil {
				acq = refreshAcquirer
			}
			resolved, rErr := acq.ResolvePlugin(ctx, ref, existing, allowExplicitUpdate)
			if rErr != nil {
				return nil, rErr
			}
			if rErr := fetch.VerifyPluginPinRatchet(layout.EffectiveTrust, prevLock, resolved.Pin, allowExplicitUpdate); rErr != nil {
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
	ctx              context.Context
	client           *fetch.Client
	replacements     map[string]mod.ResolvedReplace
	existingMod      map[string]config.ModulePin
	existingRule     map[string]config.ModulePin
	refreshModules   map[string]bool
	allowProvUpgrade bool
	parseRules       bool
	cache            map[string]*cachedExtMod
}

func newModuleLoader(
	ctx context.Context,
	client *fetch.Client,
	replacements map[string]mod.ResolvedReplace,
	existingMod map[string]config.ModulePin,
	existingRule map[string]config.ModulePin,
	refreshModules map[string]bool,
	allowProvUpgrade bool,
	parseRules bool,
) *moduleLoader {
	return &moduleLoader{
		ctx:              ctx,
		client:           client,
		replacements:     replacements,
		existingMod:      existingMod,
		existingRule:     existingRule,
		refreshModules:   refreshModules,
		allowProvUpgrade: allowProvUpgrade,
		parseRules:       parseRules,
		cache:            make(map[string]*cachedExtMod),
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
	allowModUpdate := isModuleRefreshAuthorized(l.refreshModules, modPath, ver.String(), fetchModPath, fetchVer.String())
	art, extractedDir, pin, fErr := l.client.Fetch(l.ctx, fetch.FetchRequest{
		ModulePath:             fetchModPath,
		OriginalModulePath:     origModPath,
		Version:                fetchVer,
		ExistingPin:            existingPin,
		AllowPinUpdate:         allowModUpdate,
		AllowProvenanceUpgrade: l.allowProvUpgrade,
	})
	if fErr != nil {
		return nil, fErr
	}
	reqs, vErr := mod.DepsToRequirements(art.Deps)
	if vErr != nil {
		return nil, fmt.Errorf("%s@%s: %w", fetchModPath, fetchVer, vErr)
	}

	protos, _, rules, sErr := scanModuleDir(extractedDir, art.Root, art.HasModfile, false, l.parseRules, false)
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
) (map[string][]string, map[string]string, map[string]*config.RuleFile, error) {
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
		return nil, nil, nil, err
	}
	protos, rules, err := parseScannedTree(tree, strictProtoParse, parseRules)
	if err != nil {
		return nil, nil, nil, err
	}
	return protos, tree.ProtoHostPath, rules, nil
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
	var out []string
	m.ForEachInputSpec(func(in config.InputSpec) {
		if in.Module != "" && !slices.Contains(out, in.Module) {
			out = append(out, in.Module)
		}
	})
	return out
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

func scanUnitLocalInputs(
	baseDir string,
	m *config.Manifest,
	ownedImportByHost map[string]string,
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

	for _, in := range specs {
		switch {
		case in.DescriptorSet != "":
			dsPath := in.DescriptorSet
			if !filepath.IsAbs(dsPath) {
				dsPath = filepath.Join(baseDir, filepath.FromSlash(in.DescriptorSet))
			}
			dsPath = canonicalHostFilePath(dsPath)
			fds, cached := dsCache[dsPath]
			if !cached {
				st, err := os.Lstat(dsPath)
				if err != nil || !st.Mode().IsRegular() {
					dsCache[dsPath] = nil
					continue
				}
				raw, err := os.ReadFile(dsPath)
				if err != nil {
					dsCache[dsPath] = nil
					continue
				}
				parsedFDS, err := schema.UnmarshalIsolatedDescriptorSet(raw)
				if err != nil {
					dsCache[dsPath] = nil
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
			if fds == nil {
				continue
			}
			var candidates []string
			for _, fp := range fds.GetFile() {
				if p := fp.GetName(); p != "" && !schema.IsWellKnownImport(p) {
					candidates = append(candidates, p)
				}
			}
			matched, err := schema.FilterGlobFilesAllowEmpty(candidates, in.Files, "inputs.files", config.ErrInvalidSchema)
			if err != nil {
				return nil, err
			}
			for _, p := range matched {
				addEntry(p)
			}

		case in.Path != "":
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
				parsedLoaded, err := schema.LoadExplicitPathInput(absPath, in.Path, nil, nil, nil)
				if err != nil || parsedLoaded == nil {
					pathCache[cacheKey] = nil
					continue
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
			if loaded == nil {
				continue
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
	return out, nil
}

func isModuleRefreshAuthorized(refresh map[string]bool, origPath, origVer, pinPath, pinVer string) bool {
	if len(refresh) == 0 {
		return false
	}
	return refresh[origPath] || refresh[pinPath] ||
		(origVer != "" && refresh[origPath+"@"+origVer]) ||
		(pinVer != "" && refresh[pinPath+"@"+pinVer])
}

func isPrunableDeadDepErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fetch.ErrTrustPolicy) ||
		errors.Is(err, fetch.ErrProvenanceRejected) ||
		errors.Is(err, fetch.ErrProvenanceEnvelope) ||
		errors.Is(err, fetch.ErrNoDowngrade) ||
		errors.Is(err, fetch.ErrProxyOff) ||
		errors.Is(err, mod.ErrDigestMismatch) ||
		errors.Is(err, config.ErrInvalidSchema) ||
		errors.Is(err, mod.ErrInvalidVersion) {
		return false
	}
	var hostKeyErr *tssh.HostKeyRejectedError
	if errors.As(err, &hostKeyErr) {
		return false
	}
	return errors.Is(err, fetch.ErrOriginNotFound) || errors.Is(err, fetch.ErrVersionNotFound)
}
