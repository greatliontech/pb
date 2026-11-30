package dep

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/greatliontech/ocifs"
	"github.com/greatliontech/provenance"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

// Options configures `Get`, `Update`, and `Verify` operations over a standalone
// `pb.yaml` or `pb.work` workspace.
type Options struct {
	WorkingDir      string
	CacheDir        string
	Cache           *fetch.Cache
	Client          *fetch.Client
	ClientOptions   *fetch.ClientOptions
	MachineSettings *config.MachineSettings
	TrustedRoot     *provenance.TrustedRoot
	OCITransport    http.RoundTripper
	OCIAuth         map[string]authn.AuthConfig
	Getenv          func(string) string
}

// InitManifest initializes a canonical `pb.yaml` inside `dir` using `explicitModule`
// (or deriving the module path from the enclosing Git repository's `origin` remote when
// `explicitModule` is empty), refusing to overwrite an existing `pb.yaml` (`REQ-cli-command-surface`).
func InitManifest(ctx context.Context, dir, explicitModule string, getenv func(string) string) (string, error) {
	dest := filepath.Join(dir, config.ManifestFileName)
	if _, stErr := os.Lstat(dest); stErr == nil {
		return "", fmt.Errorf("%s already exists in %s", config.ManifestFileName, dir)
	} else if !errors.Is(stErr, os.ErrNotExist) {
		return "", stErr
	}

	var modPath string
	if strings.TrimSpace(explicitModule) != "" {
		modPath = strings.TrimSpace(explicitModule)
		if err := config.ValidateModulePath(modPath); err != nil {
			return "", err
		}
	} else {
		var err error
		modPath, err = fetch.OriginPath(ctx, dir, getenv)
		if err != nil {
			return "", fmt.Errorf("cannot derive module path from Git origin (pass `pb init <module-path>` explicitly): %w", err)
		}
	}

	formatted, err := config.FormatManifest(&config.Manifest{Module: modPath})
	if err != nil {
		return "", err
	}
	if err := config.WriteAtomicRegularFileMkdir(dest, formatted, 0o644); err != nil {
		return "", err
	}
	return modPath, nil
}

func resolveEnvAndLayout(opts Options) (*fetch.BootstrappedEnv, *config.ProjectLayout, func(string) string, string, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	workDir := opts.WorkingDir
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
	env, err := fetch.BootstrapEnv(fetch.BootstrapOptions{
		MachineSettings: opts.MachineSettings,
		TrustedRoot:     opts.TrustedRoot,
		Cache:           opts.Cache,
		CacheDir:        opts.CacheDir,
		Getenv:          getenv,
	})
	if err != nil {
		return nil, nil, nil, "", err
	}
	return env, layout, getenv, workDir, nil
}

// Verify recomputes cached digests and provenance offline against `pb.lock`
// and the active `trust` policy (`REQ-mod-minimal-deps`).
func Verify(ctx context.Context, opts Options) error {
	env, layout, getenv, _, err := resolveEnvAndLayout(opts)
	if err != nil {
		return err
	}
	lf, hasLock, err := config.ReadOptionalLockFile(layout.LockPath)
	if err != nil {
		return err
	}
	if !hasLock {
		return fmt.Errorf("%s does not exist (run `pb dep tidy` or `pb dep download` first)", layout.LockPath)
	}

	members := layout.Members
	if layout.Mode == config.ModeStandalone {
		members = []config.MemberManifest{{UseDir: ".", Manifest: layout.RootManifest}}
	}
	replacements, err := mod.ComposeReplacements(layout.RootDir, layout.Work, members)
	if err != nil {
		return err
	}

	client := opts.Client
	if client == nil {
		client, err = fetch.NewClientFromSettings(
			env.MachineSettings, env.Cache, env.TrustedRoot, layout.EffectiveTrust, replacements, opts.ClientOptions, getenv,
		)
		if err != nil {
			return err
		}
	}
	if err := client.VerifyLock(ctx, lf); err != nil {
		return err
	}

	if len(lf.Plugins) > 0 {
		acq, aErr := fetch.NewAcquirer(fetch.AcquirerOptions{
			CacheDir:    env.CacheDir,
			PullPolicy:  ocifs.PullNever,
			TrustConfig: layout.EffectiveTrust,
			TrustedRoot: env.TrustedRoot,
			Transport:   opts.OCITransport,
			Auth:        opts.OCIAuth,
			Getenv:      getenv,
		})
		if aErr != nil {
			return aErr
		}
		defer func() { _ = acq.Close() }()
		for _, pp := range lf.Plugins {
			cp := pp
			if _, rErr := acq.ResolvePlugin(ctx, pp.Ref, &cp, false); rErr != nil {
				return fmt.Errorf("plugins %s: %w", pp.Ref, rErr)
			}
		}
	}
	return nil
}

// Graph loads the project's MVS requirement graph and returns deterministic
// `<requirer> <required>@<version>` lines (`REQ-mod-minimal-deps`).
func Graph(ctx context.Context, wOpts schema.WorldOptions) ([]string, error) {
	world, err := schema.LoadWorld(ctx, wOpts)
	if err != nil {
		return nil, err
	}
	owned := make(map[string]bool)
	for _, s := range world.Sources {
		if s.IsOwned() && s.Module != "" {
			owned[s.Module] = true
		}
	}
	return mod.GraphLines(world.Edges, owned), nil
}

// Why loads the project's MVS requirement graph and returns the shortest
// deterministic requirement chain to `target` (`REQ-mod-minimal-deps`).
func Why(ctx context.Context, wOpts schema.WorldOptions, target string) (string, error) {
	target = strings.TrimSpace(target)
	if err := config.ValidateModulePath(target); err != nil {
		return "", err
	}
	world, err := schema.LoadWorld(ctx, wOpts)
	if err != nil {
		return "", err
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
		return "", fmt.Errorf("module %s is not required by the active workspace or module", target)
	}
	return strings.Join(chain, " -> "), nil
}

// Get adds, upgrades, downgrades, or removes (`@none`) module dependencies on
// the active manifest via pure MVS (`mod.ApplyGet` + `mod.MinimalDeps`), then
// populates the local cache and `pb.lock` (`REQ-mod-minimal-deps`).
func Get(ctx context.Context, opts Options, args []string) error {
	env, layout, getenv, workDir, err := resolveEnvAndLayout(opts)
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

	client := opts.Client
	if client == nil {
		client, err = fetch.NewClientFromSettings(
			env.MachineSettings, env.Cache, env.TrustedRoot, layout.EffectiveTrust, replacements, opts.ClientOptions, getenv,
		)
		if err != nil {
			return err
		}
	}

	existingModPins := make(map[string]config.ModulePin)
	existingRulePins := make(map[string]config.ModulePin)
	if lf, hasLock, lErr := config.ReadOptionalLockFile(layout.LockPath); lErr != nil {
		return lErr
	} else if hasLock {
		for _, mp := range lf.Modules {
			existingModPins[mp.Path+"@"+mp.Version] = mp
		}
		for _, rp := range lf.Rulesets {
			existingRulePins[rp.Path+"@"+rp.Version] = rp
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

	loader := newModuleLoader(ctx, client, replacements, existingModPins, existingRulePins, nil, false)
	mvsLoad := loader.mvsLoad

	currentReqs, err := mod.DepsToRequirements(targetManifest.Deps)
	if err != nil {
		return fmt.Errorf("%s: %w", targetManifestPath, err)
	}

	ownerName := targetManifest.Module
	if ownerName == "" {
		ownerName = layout.ActiveMember
		if ownerName == "" {
			ownerName = "."
		}
	}

	directUsed, err := computeDirectUsedModules(
		layout.RootDir, members, filepath.Dir(targetManifestPath), targetManifest, ownerName,
		currentReqs, getReqs, ownedModules, loader,
	)
	if err != nil {
		return err
	}

	updatedReqs, err := mod.ApplyGet(ownerName, currentReqs, directUsed, getReqs, ownedModules, mvsLoad)
	if err != nil {
		return err
	}

	// Minimize `updatedReqs` while keeping explicitly requested non-`@none` direct additions.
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
	if err := config.WriteAtomicRegularFileMkdir(targetManifestPath, formatted, 0o644); err != nil {
		return err
	}

	_, err = TidyProject(ctx, TidyOptions{
		WorkingDir:      workDir,
		CacheDir:        env.CacheDir,
		Cache:           env.Cache,
		Client:          opts.Client,
		ClientOptions:   opts.ClientOptions,
		MachineSettings: env.MachineSettings,
		TrustedRoot:     env.TrustedRoot,
		OCITransport:    opts.OCITransport,
		OCIAuth:         opts.OCIAuth,
		DownloadOnly:    true,
		Getenv:          getenv,
	})
	return err
}

// Update advances named or all direct modules/rulesets to their highest SemVer
// release or explicitly re-resolves a named `<path>@<version>` or OCI plugin
// `<ref>`, updating manifests and `pb.lock` (`REQ-mod-minimal-deps`).
func Update(ctx context.Context, opts Options, args []string) error {
	env, layout, getenv, workDir, err := resolveEnvAndLayout(opts)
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

	client := opts.Client
	if client == nil {
		client, err = fetch.NewClientFromSettings(
			env.MachineSettings, env.Cache, env.TrustedRoot, layout.EffectiveTrust, replacements, opts.ClientOptions, getenv,
		)
		if err != nil {
			return err
		}
	}

	var existingLock *config.LockFile
	if parsed, hasLock, lErr := config.ReadOptionalLockFile(layout.LockPath); lErr != nil {
		return lErr
	} else if hasLock {
		existingLock = parsed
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
				if wErr := config.WriteAtomicRegularFileMkdir(u.manifestPath, formatted, 0o644); wErr != nil {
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
					if wErr := config.WriteAtomicRegularFileMkdir(u.manifestPath, formatted, 0o644); wErr != nil {
						return wErr
					}
				}
			}
		}
	}

	_, err = TidyProject(ctx, TidyOptions{
		WorkingDir:      workDir,
		CacheDir:        env.CacheDir,
		Cache:           env.Cache,
		Client:          opts.Client,
		ClientOptions:   opts.ClientOptions,
		MachineSettings: env.MachineSettings,
		TrustedRoot:     env.TrustedRoot,
		OCITransport:    opts.OCITransport,
		OCIAuth:         opts.OCIAuth,
		PluginPullFlag:  pullFlag,
		PluginPullSet:   pullSet,
		DownloadOnly:    true,
		RefreshModules:  refreshMods,
		RefreshPlugins:  refreshPlugins,
		Getenv:          getenv,
	})
	return err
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

func computeDirectUsedModules(
	rootDir string,
	members []config.MemberManifest,
	moduleDir string,
	m *config.Manifest,
	ownerName string,
	currentReqs []mod.Requirement,
	getReqs []mod.GetRequest,
	ownedModules map[string]bool,
	loader *moduleLoader,
) (map[string]bool, error) {
	directUsed := make(map[string]bool)

	// Any explicit `inputs[].module` in `m` counts as direct usage.
	for _, inMod := range collectExplicitInputModules(m) {
		if inMod != m.Module {
			directUsed[inMod] = true
		}
	}

	// Consumer manifests without `module` own zero `.proto` files (`REQ-cfg-manifest-schema`).
	if m.Module == "" {
		return directUsed, nil
	}

	ownProtos, _, err := scanModuleDir(moduleDir, m.Root, true, true, false, true)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", m.Module, err)
	}
	if len(ownProtos) == 0 {
		return directUsed, nil
	}

	noneSet := make(map[string]bool)
	for _, gr := range getReqs {
		if gr.None {
			noneSet[gr.Path] = true
		}
	}

	// Build post-`@none` candidate graph (`currentReqs` minus `noneSet`, plus non-`None` `getReqs`)
	// so provider migrations (`pb dep get old@none new@v1.0.0`) and removals of dead/unreachable
	// unimported modules (`pb dep get dead@none`) do not collide with or fetch `@none` targets.
	postMerged := make(map[string]mod.Version, len(currentReqs)+len(getReqs))
	for _, r := range currentReqs {
		if !noneSet[r.Path] {
			postMerged[r.Path] = r.Version
		}
	}
	for _, gr := range getReqs {
		if !gr.None {
			postMerged[gr.Path] = gr.Version
		}
	}
	var postRoots []mod.Requirement
	for p, v := range postMerged {
		postRoots = append(postRoots, mod.Requirement{Path: p, Version: v})
	}
	postCandList, _, err := mod.BuildList([]mod.RootModule{{Name: ownerName, Requirements: postRoots}}, ownedModules, loader.mvsLoad)
	if err != nil {
		return nil, err
	}

	activeProviders := make(map[string][]string)
	addActive := func(imp, modPath string) {
		if !slices.Contains(activeProviders[imp], modPath) {
			activeProviders[imp] = append(activeProviders[imp], modPath)
		}
	}

	sibProtosByMod := make(map[string]map[string][]string)
	for _, mm := range members {
		if mm.Manifest == nil || mm.Manifest.Module == "" || mm.Manifest.Module == m.Module {
			continue
		}
		sibDir := filepath.Join(rootDir, filepath.FromSlash(mm.UseDir))
		sibProtos, _, sErr := scanModuleDir(sibDir, mm.Manifest.Root, true, false, false, true)
		if sErr != nil {
			return nil, fmt.Errorf("%s: %w", mm.Manifest.Module, sErr)
		}
		sibProtosByMod[mm.Manifest.Module] = sibProtos
		if !noneSet[mm.Manifest.Module] {
			for imp := range sibProtos {
				addActive(imp, mm.Manifest.Module)
			}
		}
	}
	for _, req := range postCandList {
		if noneSet[req.Path] {
			continue
		}
		det, lErr := loader.load(req.Path, req.Version)
		if lErr != nil {
			return nil, lErr
		}
		for imp := range det.protos {
			addActive(imp, req.Path)
		}
	}

	var fallbackProviders map[string][]string
	ensureFallbackProviders := func() (map[string][]string, error) {
		if fallbackProviders != nil {
			return fallbackProviders, nil
		}
		fallbackProviders = make(map[string][]string)
		addFallback := func(imp, modPath string) {
			if !slices.Contains(fallbackProviders[imp], modPath) {
				fallbackProviders[imp] = append(fallbackProviders[imp], modPath)
			}
		}
		for modPath, sibProtos := range sibProtosByMod {
			for imp := range sibProtos {
				addFallback(imp, modPath)
			}
		}
		preCandList, _, bErr := mod.BuildList([]mod.RootModule{{Name: ownerName, Requirements: currentReqs}}, ownedModules, loader.mvsLoad)
		if bErr != nil {
			return nil, bErr
		}
		for _, req := range preCandList {
			det, lErr := loader.load(req.Path, req.Version)
			if lErr != nil {
				return nil, lErr
			}
			for imp := range det.protos {
				addFallback(imp, req.Path)
			}
		}
		return fallbackProviders, nil
	}

	for _, imps := range ownProtos {
		for _, imp := range imps {
			if _, isOwn := ownProtos[imp]; isOwn || schema.IsWellKnownImport(imp) {
				continue
			}
			provs := activeProviders[imp]
			if len(provs) > 1 {
				slices.Sort(provs)
				return nil, fmt.Errorf("ambiguous import %q provided by %s", imp, strings.Join(provs, ", "))
			}
			if len(provs) == 1 {
				directUsed[provs[0]] = true
				continue
			}
			if len(noneSet) > 0 {
				fb, fErr := ensureFallbackProviders()
				if fErr != nil {
					return nil, fErr
				}
				fbProvs := fb[imp]
				if len(fbProvs) > 1 {
					slices.Sort(fbProvs)
					return nil, fmt.Errorf("ambiguous import %q provided by %s", imp, strings.Join(fbProvs, ", "))
				}
				if len(fbProvs) == 1 {
					directUsed[fbProvs[0]] = true
				}
			}
		}
	}
	return directUsed, nil
}
