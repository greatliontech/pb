package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bufbuild/protocompile/ast"
	"github.com/bufbuild/protocompile/parser"
	"github.com/bufbuild/protocompile/reporter"
	"github.com/greatliontech/ocifs"
	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/gen"
	"github.com/greatliontech/pb/internal/migrate"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

func depCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dep",
		Short: "Manage module, ruleset, and OCI plugin dependencies and pb.lock",
	}
	cmd.AddCommand(
		depGetCmd(env),
		depUpdateCmd(env),
		depTidyCmd(env),
		depDownloadCmd(env),
		depVerifyCmd(env),
		depGraphCmd(env),
		depWhyCmd(env),
	)
	return cmd
}

func depTidyCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "tidy",
		Short: "Reconcile minimal pb.yaml deps and pin all reachable modules, rulesets, and plugins in pb.lock",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, err = migrate.TidyProject(c.Context(), migrate.TidyOptions{
				WorkingDir:      mc.workDir,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				ClientOptions:   mc.clientOpts,
				MachineSettings: mc.ms,
				TrustedRoot:     mc.trustedRoot,
				OCITransport:    env.ociTransport,
				Locked:          locked,
				Getenv:          env.envFunc(),
			})
			return err
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.yaml or pb.lock would change")
	return cmd
}

func depDownloadCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "download",
		Short: "Download and verify all declared modules, rulesets, and OCI plugins into the local cache",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, err = migrate.TidyProject(c.Context(), migrate.TidyOptions{
				WorkingDir:      mc.workDir,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				ClientOptions:   mc.clientOpts,
				MachineSettings: mc.ms,
				TrustedRoot:     mc.trustedRoot,
				OCITransport:    env.ociTransport,
				DownloadOnly:    true,
				Locked:          locked,
				Getenv:          env.envFunc(),
			})
			return err
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func depVerifyCmd(env *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "verify",
		Short: "Verify cached digests and provenance offline against pb.lock and active trust policy",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			layout, err := config.Discover(mc.workDir)
			if err != nil {
				return err
			}
			rawLock, err := os.ReadFile(layout.LockPath)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("%s does not exist (run `pb dep tidy` or `pb dep download` first)", layout.LockPath)
				}
				return err
			}
			lf, err := config.ParseLock(rawLock)
			if err != nil {
				return err
			}

			members := layout.Members
			if layout.Mode == config.ModeStandalone {
				members = []config.MemberManifest{{UseDir: ".", Manifest: layout.RootManifest}}
			}
			replacements, err := mod.ComposeReplacements(layout.RootDir, layout.Work, members)
			if err != nil {
				return err
			}

			client, err := migrate.BuildFetchClient(
				mc.ms, mc.cache, mc.trustedRoot, layout.EffectiveTrust, replacements, mc.clientOpts, env.envFunc(),
			)
			if err != nil {
				return err
			}
			if err := client.VerifyLock(c.Context(), lf); err != nil {
				return err
			}

			if len(lf.Plugins) > 0 {
				acq, aErr := gen.NewAcquirer(gen.AcquirerOptions{
					CacheDir:    mc.cacheDir,
					PullPolicy:  ocifs.PullNever,
					TrustConfig: layout.EffectiveTrust,
					TrustedRoot: mc.trustedRoot,
					Transport:   env.ociTransport,
				})
				if aErr != nil {
					return aErr
				}
				defer func() { _ = acq.Close() }()
				for _, pp := range lf.Plugins {
					cp := pp
					if _, rErr := acq.ResolvePlugin(c.Context(), pp.Ref, &cp, false); rErr != nil {
						return fmt.Errorf("plugins %s: %w", pp.Ref, rErr)
					}
				}
			}
			_, _ = fmt.Fprintln(c.OutOrStdout(), "all dependencies verified")
			return nil
		},
	}
}

func depGraphCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "graph",
		Short: "Print deterministic MVS module requirement edges",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			world, err := schema.LoadWorld(c.Context(), mc.worldOptions(nil, locked))
			if err != nil {
				return err
			}
			owned := make(map[string]bool)
			for _, s := range world.Sources {
				if s.IsOwned() && s.Module != "" {
					owned[s.Module] = true
				}
			}
			for _, line := range mod.GraphLines(world.Edges, owned) {
				if _, err := fmt.Fprintln(c.OutOrStdout(), line); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func depWhyCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "why <module-path>",
		Short: "Print the shortest dependency chain requiring <module-path>",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			target := strings.TrimSpace(args[0])
			if err := config.ValidateModulePath(target); err != nil {
				return err
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			world, err := schema.LoadWorld(c.Context(), mc.worldOptions(nil, locked))
			if err != nil {
				return err
			}
			var roots []string
			for _, s := range world.Sources {
				if s.IsOwned() {
					if s.Module != "" {
						roots = append(roots, s.Module)
					} else {
						roots = append(roots, s.RelDir)
					}
				}
			}
			chain := mod.WhyChain(roots, world.Edges, target)
			if len(chain) == 0 {
				return fmt.Errorf("module %s is not required by the active workspace or module", target)
			}
			_, err = fmt.Fprintln(c.OutOrStdout(), strings.Join(chain, " -> "))
			return err
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func depGetCmd(env *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "get <module>[@<version|latest|branch|commit|none>]...",
		Short: "Add, upgrade, downgrade, or remove (@none) module dependencies",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			ctx := c.Context()
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			layout, err := config.Discover(mc.workDir)
			if err != nil {
				return err
			}

			targetManifest, targetManifestPath, members, err := selectTargetManifestForGet(layout)
			if err != nil {
				return err
			}
			replacements, err := mod.ComposeReplacements(layout.RootDir, layout.Work, members)
			if err != nil {
				return err
			}
			ownedModules := make(map[string]bool, len(members))
			for _, mm := range members {
				if mm.Manifest != nil && mm.Manifest.Module != "" {
					ownedModules[mm.Manifest.Module] = true
				}
			}

			client, err := migrate.BuildFetchClient(
				mc.ms, mc.cache, mc.trustedRoot, layout.EffectiveTrust, replacements, mc.clientOpts, env.envFunc(),
			)
			if err != nil {
				return err
			}

			existingModPins := make(map[string]config.ModulePin)
			if rawLock, rErr := os.ReadFile(layout.LockPath); rErr == nil {
				if lf, pErr := config.ParseLock(rawLock); pErr == nil {
					for _, mp := range lf.Modules {
						existingModPins[mp.Path+"@"+mp.Version] = mp
					}
				}
			}

			var getReqs []mod.GetRequest
			for _, rawSpec := range args {
				modPath, query, hasAt := strings.Cut(strings.TrimSpace(rawSpec), "@")
				if err := config.ValidateModulePath(modPath); err != nil {
					return err
				}
				if hasAt && query == "none" {
					getReqs = append(getReqs, mod.GetRequest{Path: modPath, None: true})
					continue
				}
				if !hasAt || query == "" {
					query = "latest"
				}
				if v, vErr := mod.ParseVersion(query); vErr == nil {
					getReqs = append(getReqs, mod.GetRequest{Path: modPath, Version: v})
					continue
				}
				queryModPath := modPath
				if rr, ok := replacements[modPath]; ok && !rr.IsDir() {
					queryModPath = rr.Module
				}
				vi, rErr := client.ResolveQuery(ctx, queryModPath, query)
				if rErr != nil {
					return rErr
				}
				getReqs = append(getReqs, mod.GetRequest{Path: modPath, Version: vi.Version})
			}

			mvsLoad := buildMVSLoader(ctx, client, replacements, existingModPins)

			var currentReqs []mod.Requirement
			for p, vStr := range targetManifest.Deps {
				v, vErr := mod.ParseVersion(vStr)
				if vErr != nil {
					return fmt.Errorf("%s deps.%s: %w", targetManifestPath, p, vErr)
				}
				currentReqs = append(currentReqs, mod.Requirement{Path: p, Version: v})
			}

			directUsed, err := computeDirectUsedModules(ctx, layout.RootDir, members, filepath.Dir(targetManifestPath), targetManifest, currentReqs, getReqs, ownedModules, replacements, client, existingModPins, mvsLoad)
			if err != nil {
				return err
			}

			ownerName := targetManifest.Module
			if ownerName == "" {
				ownerName = "."
			}
			updatedReqs, err := mod.ApplyGet(ownerName, currentReqs, directUsed, getReqs, ownedModules, mvsLoad)
			if err != nil {
				return err
			}

			// Minimize `updatedReqs` while keeping explicitly requested non-`@none` direct additions!
			explicitKeep := make([]string, 0, len(directUsed)+len(getReqs))
			for d := range directUsed {
				explicitKeep = append(explicitKeep, d)
			}
			for _, gr := range getReqs {
				if !gr.None && !slices.Contains(explicitKeep, gr.Path) {
					explicitKeep = append(explicitKeep, gr.Path)
				}
			}
			slices.Sort(explicitKeep)

			buildAfter, _, err := mod.BuildList([]mod.RootModule{{Name: ownerName, Requirements: updatedReqs}}, ownedModules, mvsLoad)
			if err != nil {
				return err
			}
			targetSelected := make(map[string]mod.Version, len(buildAfter))
			for _, r := range buildAfter {
				targetSelected[r.Path] = r.Version
			}
			ownedSibVers := make(map[string]mod.Version)
			for _, r := range updatedReqs {
				if ownedModules[r.Path] {
					ownedSibVers[r.Path] = r.Version
				}
			}
			minDeps, err := mod.MinimalDeps(ownerName, explicitKeep, targetSelected, ownedSibVers, ownedModules, mvsLoad)
			if err != nil {
				return err
			}
			if len(minDeps) == 0 {
				minDeps = nil
			}
			targetManifest.Deps = minDeps
			formatted, err := config.FormatManifest(targetManifest)
			if err != nil {
				return err
			}
			if err := migrate.AtomicWriteFile(targetManifestPath, formatted); err != nil {
				return err
			}

			_, err = migrate.TidyProject(ctx, migrate.TidyOptions{
				WorkingDir:      mc.workDir,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				ClientOptions:   mc.clientOpts,
				MachineSettings: mc.ms,
				TrustedRoot:     mc.trustedRoot,
				OCITransport:    env.ociTransport,
				DownloadOnly:    true,
				Getenv:          env.envFunc(),
			})
			return err
		},
	}
}

func depUpdateCmd(env *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "update [<module|ruleset|plugin-ref>[@<version>]...]",
		Short: "Advance direct modules/rulesets to latest releases or refresh OCI plugin pins",
		RunE: func(c *cobra.Command, args []string) error {
			ctx := c.Context()
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			layout, err := config.Discover(mc.workDir)
			if err != nil {
				return err
			}

			type unit struct {
				manifestPath string
				manifest     *config.Manifest
			}
			var units []unit
			var members []config.MemberManifest
			if layout.Mode == config.ModeStandalone {
				members = []config.MemberManifest{{UseDir: ".", Manifest: layout.RootManifest}}
				units = []unit{{
					manifestPath: filepath.Join(layout.RootDir, config.ManifestFileName),
					manifest:     layout.RootManifest,
				}}
			} else {
				members = layout.Members
				for _, mm := range layout.Members {
					if layout.ActiveMember != "." && mm.UseDir != layout.ActiveMember {
						continue
					}
					units = append(units, unit{
						manifestPath: filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir), config.ManifestFileName),
						manifest:     mm.Manifest,
					})
				}
			}

			replacements, err := mod.ComposeReplacements(layout.RootDir, layout.Work, members)
			if err != nil {
				return err
			}
			ownedModules := make(map[string]bool, len(members))
			for _, mm := range members {
				if mm.Manifest != nil && mm.Manifest.Module != "" {
					ownedModules[mm.Manifest.Module] = true
				}
			}

			client, err := migrate.BuildFetchClient(
				mc.ms, mc.cache, mc.trustedRoot, layout.EffectiveTrust, replacements, mc.clientOpts, env.envFunc(),
			)
			if err != nil {
				return err
			}

			var existingLock *config.LockFile
			if rawLock, rErr := os.ReadFile(layout.LockPath); rErr == nil {
				if parsed, pErr := config.ParseLock(rawLock); pErr == nil {
					existingLock = parsed
				}
			}
			declaredPlugins := make(map[string]bool)
			noteJobPlugins := func(jc config.GenerateJob) {
				for _, pl := range jc.Plugins {
					if pl.Ref != "" {
						declaredPlugins[pl.Ref] = true
					}
				}
			}
			for _, mm := range members {
				if mm.Manifest != nil && mm.Manifest.Generate != nil {
					noteJobPlugins(mm.Manifest.Generate.GenerateJob)
					for _, j := range mm.Manifest.Generate.Jobs {
						noteJobPlugins(j)
					}
				}
			}
			if existingLock != nil {
				for _, pp := range existingLock.Plugins {
					declaredPlugins[pp.Ref] = true
				}
			}

			refreshMods := make(map[string]bool)
			refreshPlugins := make(map[string]bool)
			pullFlag := ""
			pullSet := false

			if len(args) == 0 {
				refreshMods["*"] = true
				refreshPlugins["*"] = true
				pullFlag = "always"
				pullSet = true

				for _, u := range units {
					changed := false
					for depPath, curVer := range u.manifest.Deps {
						if ownedModules[depPath] {
							continue
						}
						if _, ok := replacements[depPath]; ok {
							continue
						}
						vi, lErr := client.Latest(ctx, depPath)
						if lErr != nil {
							return lErr
						}
						if vi.Version.String() != curVer {
							u.manifest.Deps[depPath] = vi.Version.String()
							changed = true
						}
					}
					updateRulesetSlice := func(imps []config.RulesetImport) error {
						for i := range imps {
							p := imps[i].Path
							if config.IsLocalOrAbsPath(p) || ownedModules[p] {
								continue
							}
							if _, ok := replacements[p]; ok {
								continue
							}
							vi, lErr := client.Latest(ctx, p)
							if lErr != nil {
								return lErr
							}
							if vi.Version.String() != imps[i].Version {
								imps[i].Version = vi.Version.String()
								changed = true
							}
						}
						return nil
					}
					if u.manifest.Lint != nil {
						if err := updateRulesetSlice(u.manifest.Lint.Rulesets); err != nil {
							return err
						}
					}
					if u.manifest.Breaking != nil {
						if err := updateRulesetSlice(u.manifest.Breaking.Rulesets); err != nil {
							return err
						}
					}
					if changed {
						formatted, fErr := config.FormatManifest(u.manifest)
						if fErr != nil {
							return fErr
						}
						if wErr := migrate.AtomicWriteFile(u.manifestPath, formatted); wErr != nil {
							return wErr
						}
					}
				}
			} else {
				for _, rawArg := range args {
					arg := strings.TrimSpace(rawArg)
					// Check if `arg` names an OCI plugin `<registry>/<repo>:<tag>`.
					if strings.Contains(arg, ":") && !strings.Contains(arg, "@") {
						if err := config.ValidateOCIPluginRef(arg); err != nil {
							return err
						}
						if !declaredPlugins[arg] {
							return fmt.Errorf("plugin %q is not a declared generate plugin", arg)
						}
						refreshPlugins[arg] = true
						continue
					}
					modPath, query, hasAt := strings.Cut(arg, "@")
					if err := config.ValidateModulePath(modPath); err != nil {
						return err
					}
					if rr, isRep := replacements[modPath]; isRep {
						if rr.IsDir() {
							return fmt.Errorf("cannot update %q: replaced by local directory %s", modPath, rr.RawDir)
						}
						if hasAt && query != "" && query != rr.Version.String() {
							return fmt.Errorf("cannot update %q to %q: pinned to %s@%s by replace directive", modPath, query, rr.Module, rr.Version)
						}
						refreshMods[modPath] = true
						refreshMods[rr.Module] = true
						continue
					}

					isDirect := false
					for _, u := range units {
						if _, ok := u.manifest.Deps[modPath]; ok {
							isDirect = true
							break
						}
						if u.manifest.Lint != nil {
							for _, imp := range u.manifest.Lint.Rulesets {
								if imp.Path == modPath {
									isDirect = true
									break
								}
							}
						}
						if u.manifest.Breaking != nil {
							for _, imp := range u.manifest.Breaking.Rulesets {
								if imp.Path == modPath {
									isDirect = true
									break
								}
							}
						}
					}

					if !isDirect && existingLock != nil {
						var lockedVersions []string
						for _, mp := range existingLock.Modules {
							if mp.Path == modPath {
								lockedVersions = append(lockedVersions, mp.Version)
							}
						}
						for _, rp := range existingLock.Rulesets {
							if rp.Path == modPath {
								lockedVersions = append(lockedVersions, rp.Version)
							}
						}
						if len(lockedVersions) > 0 && (!hasAt || query == "" || slices.Contains(lockedVersions, query)) {
							refreshMods[modPath] = true
							continue
						}
					}

					if !isDirect {
						return fmt.Errorf("target %q is not a declared module or ruleset dependency", modPath)
					}

					if !hasAt || query == "" {
						query = "latest"
					}
					vi, rErr := client.ResolveQuery(ctx, modPath, query)
					if rErr != nil {
						return rErr
					}
					refreshMods[modPath] = true

					for _, u := range units {
						changed := false
						if _, ok := u.manifest.Deps[modPath]; ok {
							if u.manifest.Deps[modPath] != vi.Version.String() {
								u.manifest.Deps[modPath] = vi.Version.String()
								changed = true
							}
						}
						updateRS := func(imps []config.RulesetImport) {
							for i := range imps {
								if imps[i].Path == modPath {
									if imps[i].Version != vi.Version.String() {
										imps[i].Version = vi.Version.String()
										changed = true
									}
								}
							}
						}
						if u.manifest.Lint != nil {
							updateRS(u.manifest.Lint.Rulesets)
						}
						if u.manifest.Breaking != nil {
							updateRS(u.manifest.Breaking.Rulesets)
						}
						if changed {
							formatted, fErr := config.FormatManifest(u.manifest)
							if fErr != nil {
								return fErr
							}
							if wErr := migrate.AtomicWriteFile(u.manifestPath, formatted); wErr != nil {
								return wErr
							}
						}
					}
				}
			}

			_, err = migrate.TidyProject(ctx, migrate.TidyOptions{
				WorkingDir:      mc.workDir,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				ClientOptions:   mc.clientOpts,
				MachineSettings: mc.ms,
				TrustedRoot:     mc.trustedRoot,
				OCITransport:    env.ociTransport,
				PluginPullFlag:  pullFlag,
				PluginPullSet:   pullSet,
				DownloadOnly:    true,
				RefreshModules:  refreshMods,
				RefreshPlugins:  refreshPlugins,
				Getenv:          env.envFunc(),
			})
			return err
		},
	}
}

func selectTargetManifestForGet(layout *config.ProjectLayout) (*config.Manifest, string, []config.MemberManifest, error) {
	if layout.Mode == config.ModeStandalone {
		return layout.RootManifest, filepath.Join(layout.RootDir, config.ManifestFileName), []config.MemberManifest{{
			UseDir:   ".",
			Manifest: layout.RootManifest,
		}}, nil
	}
	if layout.ActiveMember == "." {
		for _, mm := range layout.Members {
			if mm.UseDir == "." {
				return mm.Manifest, filepath.Join(layout.RootDir, config.ManifestFileName), layout.Members, nil
			}
		}
		return nil, "", nil, errors.New("run `pb dep get` inside a specific workspace member directory")
	}
	for _, mm := range layout.Members {
		if mm.UseDir == layout.ActiveMember {
			return mm.Manifest, filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir), config.ManifestFileName), layout.Members, nil
		}
	}
	return nil, "", nil, fmt.Errorf("active workspace member %q not found", layout.ActiveMember)
}

func buildMVSLoader(
	ctx context.Context,
	client *fetch.Client,
	replacements map[string]mod.ResolvedReplace,
	existingPins map[string]config.ModulePin,
) mod.LoadFunc {
	memo := make(map[string][]mod.Requirement)
	return func(modPath string, ver mod.Version) ([]mod.Requirement, error) {
		key := modPath + "@" + ver.String()
		if cached, ok := memo[key]; ok {
			return cached, nil
		}
		if rr, ok := replacements[modPath]; ok && rr.IsDir() {
			raw, err := os.ReadFile(filepath.Join(rr.AbsDir, config.ManifestFileName))
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					memo[key] = nil
					return nil, nil
				}
				return nil, err
			}
			ext, err := config.ParseExternalManifest(raw)
			if err != nil {
				return nil, err
			}
			var reqs []mod.Requirement
			for dp, dv := range ext.Deps {
				v, vErr := mod.ParseVersion(dv)
				if vErr != nil {
					return nil, vErr
				}
				reqs = append(reqs, mod.Requirement{Path: dp, Version: v})
			}
			memo[key] = reqs
			return reqs, nil
		}

		fetchMod := modPath
		fetchVer := ver
		origMod := ""
		if rr, ok := replacements[modPath]; ok && !rr.IsDir() {
			fetchMod = rr.Module
			fetchVer = rr.Version
			origMod = modPath
		}
		var existing *config.ModulePin
		if ep, ok := existingPins[fetchMod+"@"+fetchVer.String()]; ok {
			cp := ep
			existing = &cp
		}
		art, _, _, err := client.Fetch(ctx, fetch.FetchRequest{
			ModulePath:         fetchMod,
			OriginalModulePath: origMod,
			Version:            fetchVer,
			ExistingPin:        existing,
		})
		if err != nil {
			return nil, err
		}
		var reqs []mod.Requirement
		for dp, dv := range art.Deps {
			v, vErr := mod.ParseVersion(dv)
			if vErr != nil {
				return nil, vErr
			}
			reqs = append(reqs, mod.Requirement{Path: dp, Version: v})
		}
		memo[key] = reqs
		return reqs, nil
	}
}

func computeDirectUsedModules(
	ctx context.Context,
	rootDir string,
	members []config.MemberManifest,
	moduleDir string,
	m *config.Manifest,
	currentReqs []mod.Requirement,
	getReqs []mod.GetRequest,
	ownedModules map[string]bool,
	replacements map[string]mod.ResolvedReplace,
	client *fetch.Client,
	existingPins map[string]config.ModulePin,
	mvsLoad mod.LoadFunc,
) (map[string]bool, error) {
	directUsed := make(map[string]bool)

	// Any explicit `inputs[].module` in `m` counts as direct usage.
	noteInputs := func(ins []config.InputSpec) {
		for _, in := range ins {
			if in.Module != "" && in.Module != m.Module {
				directUsed[in.Module] = true
			}
		}
	}
	if m.Lint != nil {
		noteInputs(m.Lint.Inputs)
	}
	if m.Breaking != nil {
		noteInputs(m.Breaking.Inputs)
	}
	if m.Generate != nil {
		noteInputs(m.Generate.Inputs)
		for _, j := range m.Generate.Jobs {
			noteInputs(j.Inputs)
		}
	}

	// Scan owned `.proto` imports under `<moduleDir>/<root>`.
	incDir := moduleDir
	if m.Root != "" && m.Root != "." {
		incDir = filepath.Join(moduleDir, filepath.FromSlash(m.Root))
	}
	ownProtos := make(map[string][]string)
	_ = filepath.WalkDir(incDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != incDir {
				b := d.Name()
				if b == ".git" || b == "@v" {
					return fs.SkipDir
				}
				if _, stErr := os.Stat(filepath.Join(p, config.ManifestFileName)); stErr == nil {
					return fs.SkipDir
				}
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".proto") {
			return nil
		}
		rel, rErr := filepath.Rel(incDir, p)
		if rErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			return nil
		}
		ownProtos[relSlash] = extractProtoImports(relSlash, raw)
		return nil
	})
	if len(ownProtos) == 0 {
		return directUsed, nil
	}

	// Build candidate external provider map from `currentReqs` + non-none `getReqs`.
	merged := make(map[string]mod.Version, len(currentReqs)+len(getReqs))
	for _, r := range currentReqs {
		merged[r.Path] = r.Version
	}
	for _, gr := range getReqs {
		if !gr.None {
			merged[gr.Path] = gr.Version
		}
	}
	var candRoots []mod.Requirement
	for p, v := range merged {
		candRoots = append(candRoots, mod.Requirement{Path: p, Version: v})
	}
	candList, _, err := mod.BuildList([]mod.RootModule{{Name: m.Module, Requirements: candRoots}}, ownedModules, mvsLoad)
	if err != nil {
		return directUsed, nil
	}

	providerByImport := make(map[string]string)
	for _, mm := range members {
		if mm.Manifest == nil || mm.Manifest.Module == "" || mm.Manifest.Module == m.Module {
			continue
		}
		sibDir := filepath.Join(rootDir, filepath.FromSlash(mm.UseDir))
		if mm.Manifest.Root != "" && mm.Manifest.Root != "." {
			sibDir = filepath.Join(sibDir, filepath.FromSlash(mm.Manifest.Root))
		}
		for imp := range listDirProtos(sibDir) {
			providerByImport[imp] = mm.Manifest.Module
		}
	}
	for _, req := range candList {
		if rr, ok := replacements[req.Path]; ok && rr.IsDir() {
			scanDir := rr.AbsDir
			if rawM, rErr := os.ReadFile(filepath.Join(rr.AbsDir, config.ManifestFileName)); rErr == nil {
				if ext, pErr := config.ParseExternalManifest(rawM); pErr == nil && ext.Root != "" && ext.Root != "." {
					scanDir = filepath.Join(rr.AbsDir, filepath.FromSlash(ext.Root))
				}
			}
			for imp := range listDirProtos(scanDir) {
				providerByImport[imp] = req.Path
			}
			continue
		}
		fetchMod := req.Path
		fetchVer := req.Version
		origMod := ""
		if rr, ok := replacements[req.Path]; ok && !rr.IsDir() {
			fetchMod = rr.Module
			fetchVer = rr.Version
			origMod = req.Path
		}
		var existing *config.ModulePin
		if ep, ok := existingPins[fetchMod+"@"+fetchVer.String()]; ok {
			cp := ep
			existing = &cp
		}
		art, extDir, _, fErr := client.Fetch(ctx, fetch.FetchRequest{
			ModulePath:         fetchMod,
			OriginalModulePath: origMod,
			Version:            fetchVer,
			ExistingPin:        existing,
		})
		if fErr != nil {
			continue
		}
		scanDir := extDir
		if art.Root != "" && art.Root != "." {
			scanDir = filepath.Join(extDir, filepath.FromSlash(art.Root))
		}
		for imp := range listDirProtos(scanDir) {
			providerByImport[imp] = req.Path
		}
	}

	for _, imps := range ownProtos {
		for _, imp := range imps {
			if _, isOwn := ownProtos[imp]; isOwn || schema.IsWellKnownImport(imp) {
				continue
			}
			if prov := providerByImport[imp]; prov != "" {
				directUsed[prov] = true
			}
		}
	}
	return directUsed, nil
}

func listDirProtos(dir string) map[string]bool {
	out := make(map[string]bool)
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".proto") {
			return nil
		}
		if rel, rErr := filepath.Rel(dir, p); rErr == nil {
			out[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	return out
}

func extractProtoImports(name string, src []byte) []string {
	h := reporter.NewHandler(reporter.NewReporter(
		func(reporter.ErrorWithPos) error { return nil },
		func(reporter.ErrorWithPos) {},
	))
	f, _ := parser.Parse(name, bytes.NewReader(src), h)
	if f == nil {
		return nil
	}
	var out []string
	for _, d := range f.Decls {
		if imp, ok := d.(*ast.ImportNode); ok && imp.Name != nil {
			out = append(out, imp.Name.AsString())
		}
	}
	return out
}
