package dep

import (
	"cmp"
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

// Options configures `Get`, `Update`, `Outdated`, and `Verify` operations over a
// standalone `pb.yaml` or `pb.work` workspace.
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
	OCITagLister    fetch.OCITagLister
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
	withSchema := append([]byte(config.ManifestSchemaHeader), formatted...)
	if err := config.WriteAtomicRegularFileMkdir(dest, withSchema, 0o644); err != nil {
		return "", err
	}
	return modPath, nil
}

type manifestBackup struct {
	path    string
	data    []byte
	existed bool
}

// writeUpdatedManifestWithBackup atomically rewrites an existing `pb.yaml`
// manifest while recording its pre-mutation bytes in `backups` (once per path)
// so a subsequent verification/ratchet failure can roll disk state back cleanly.
func writeUpdatedManifestWithBackup(manifestPath string, m *config.Manifest, backups *[]manifestBackup) error {
	var prevSrc []byte
	existed := false
	st, err := os.Lstat(manifestPath)
	if err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", config.ErrSymlinkTarget, manifestPath)
		}
		if st.IsDir() || !st.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", config.ErrNotRegularFile, manifestPath)
		}
		raw, rErr := os.ReadFile(manifestPath)
		if rErr != nil {
			return rErr
		}
		prevSrc = raw
		existed = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	formatted, err := config.FormatManifestWithSource(m, prevSrc)
	if err != nil {
		return err
	}
	if existed {
		err = config.WriteAtomicExistingRegularFile(manifestPath, formatted, 0)
	} else {
		err = config.WriteAtomicRegularFileMkdir(manifestPath, formatted, 0o644)
	}
	if err != nil {
		return err
	}
	if backups != nil {
		alreadySaved := false
		for _, b := range *backups {
			if b.path == manifestPath {
				alreadySaved = true
				break
			}
		}
		if !alreadySaved {
			*backups = append(*backups, manifestBackup{
				path:    manifestPath,
				data:    prevSrc,
				existed: existed,
			})
		}
	}
	return nil
}

func restoreManifestBackups(backups []manifestBackup) {
	for i := len(backups) - 1; i >= 0; i-- {
		b := backups[i]
		if b.existed {
			_ = config.WriteAtomicExistingRegularFile(b.path, b.data, 0)
		} else {
			_ = os.Remove(b.path)
		}
	}
}

func resolveEnvAndLayout(opts Options) (*fetch.BootstrappedEnv, *config.ProjectLayout, func(string) string, string, error) {
	getenv := opts.Getenv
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
func Get(ctx context.Context, opts Options, args []string) (retErr error) {
	var backups []manifestBackup
	defer func() {
		if retErr != nil {
			restoreManifestBackups(backups)
		}
	}()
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

	loader := newModuleLoader(ctx, client, replacements, existingModPins, existingRulePins, nil, true, false)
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
	if err := writeUpdatedManifestWithBackup(targetManifestPath, targetManifest, &backups); err != nil {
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

// shouldAdvanceVersion reports whether an untargeted or tagless `pb dep update`
// should replace `cur` with `candidate`. It only advances under SemVer ordering
// so a newer untagged pseudo-version or prerelease is never silently downgraded
// to an older release tag (`REQ-mod-minimal-deps`).
func shouldAdvanceVersion(cur string, candidate mod.Version) bool {
	if cur == "" {
		return true
	}
	curV, err := mod.ParseVersion(cur)
	if err != nil {
		return candidate.String() != cur
	}
	return mod.Compare(candidate, curV) > 0
}

type manifestUnit struct {
	manifestPath string
	manifest     *config.Manifest
}

type projectScope struct {
	units        []manifestUnit
	members      []config.MemberManifest
	ownedModules map[string]bool
	replacements map[string]mod.ResolvedReplace
}

func resolveProjectScope(layout *config.ProjectLayout) (*projectScope, error) {
	var units []manifestUnit
	var members []config.MemberManifest
	if layout.Mode == config.ModeStandalone {
		members = []config.MemberManifest{{UseDir: ".", Manifest: layout.RootManifest}}
		units = []manifestUnit{{
			manifestPath: filepath.Join(layout.RootDir, config.ManifestFileName),
			manifest:     layout.RootManifest,
		}}
	} else {
		members = layout.Members
		for _, mm := range layout.Members {
			if layout.ActiveMember != "." && mm.UseDir != layout.ActiveMember {
				continue
			}
			units = append(units, manifestUnit{
				manifestPath: filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir), config.ManifestFileName),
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

// OutdatedKind classifies a checked dependency entry reported by `Outdated`.
type OutdatedKind string

const (
	OutdatedKindModule  OutdatedKind = "module"
	OutdatedKindRuleset OutdatedKind = "ruleset"
	OutdatedKindPlugin  OutdatedKind = "plugin"
)

// OutdatedItem describes the current and latest available version for a single
// checked direct `.proto` module, external ruleset, or version-tagged OCI plugin.
type OutdatedItem struct {
	Kind     OutdatedKind `json:"kind"`
	Name     string       `json:"name"`
	Current  string       `json:"current"`
	Latest   string       `json:"latest,omitempty"`
	Outdated bool         `json:"outdated"`
}

func outdatedKindOrder(k OutdatedKind) int {
	switch k {
	case OutdatedKindModule:
		return 0
	case OutdatedKindRuleset:
		return 1
	case OutdatedKindPlugin:
		return 2
	default:
		return 3
	}
}

func compareOutdatedVersions(kind OutdatedKind, a, b string) int {
	if kind == OutdatedKindPlugin {
		if c, ok := fetch.ComparePluginVersionTag(a, b); ok {
			return c
		}
	} else {
		va, ea := mod.ParseVersion(a)
		vb, eb := mod.ParseVersion(b)
		if ea == nil && eb == nil {
			return mod.Compare(va, vb)
		}
	}
	return strings.Compare(a, b)
}

// Outdated queries upstream sources read-only for newer available versions across
// direct `.proto` modules, external rulesets, and version-tagged OCI plugins in
// the active manifest or workspace (`REQ-mod-minimal-deps`). It never mutates
// `pb.yaml`, `pb.work`, or `pb.lock` and returns all checked entries sorted
// deterministically by `(kind, name, current)`.
func Outdated(ctx context.Context, opts Options) ([]OutdatedItem, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	env, layout, getenv, _, err := resolveEnvAndLayout(opts)
	if err != nil {
		return nil, err
	}
	scope, err := resolveProjectScope(layout)
	if err != nil {
		return nil, err
	}
	pullRes, err := env.MachineSettings.Resolve(config.KeyPluginPull, "", false)
	if err != nil {
		return nil, err
	}
	if _, err := fetch.ParsePullPolicy(pullRes.Value); err != nil {
		return nil, err
	}

	type candidate struct {
		kind    OutdatedKind
		name    string
		current string
	}
	seen := make(map[candidate]bool)
	var candidates []candidate
	add := func(kind OutdatedKind, name, current string) {
		c := candidate{kind: kind, name: name, current: current}
		if !seen[c] {
			seen[c] = true
			candidates = append(candidates, c)
		}
	}

	hasModOrRuleset := false
	hasPlugin := false
	for _, u := range scope.units {
		if u.manifest == nil {
			continue
		}
		for depPath, curVer := range u.manifest.Deps {
			if scope.ownedModules[depPath] {
				continue
			}
			if _, replaced := scope.replacements[depPath]; replaced {
				continue
			}
			add(OutdatedKindModule, depPath, curVer)
			hasModOrRuleset = true
		}
		for _, imp := range u.manifest.RulesetImports() {
			p := imp.Path
			if config.IsLocalOrAbsPath(p) || scope.ownedModules[p] {
				continue
			}
			if _, replaced := scope.replacements[p]; replaced {
				continue
			}
			if imp.Version == "" {
				return nil, fmt.Errorf("external ruleset %q requires an explicit version", p)
			}
			add(OutdatedKindRuleset, p, imp.Version)
			hasModOrRuleset = true
		}
		if u.manifest.Generate != nil {
			collectPlugins := func(jc config.GenerateJob) error {
				for _, pl := range jc.Plugins {
					if pl.Ref == "" {
						continue
					}
					repo, tag, sErr := fetch.SplitOCIPluginRef(pl.Ref)
					if sErr != nil {
						return sErr
					}
					if !fetch.IsPluginVersionTag(tag) {
						continue
					}
					add(OutdatedKindPlugin, repo, tag)
					hasPlugin = true
				}
				return nil
			}
			if err := collectPlugins(u.manifest.Generate.GenerateJob); err != nil {
				return nil, err
			}
			jobNames := make([]string, 0, len(u.manifest.Generate.Jobs))
			for name := range u.manifest.Generate.Jobs {
				jobNames = append(jobNames, name)
			}
			slices.Sort(jobNames)
			for _, name := range jobNames {
				if err := collectPlugins(u.manifest.Generate.Jobs[name]); err != nil {
					return nil, err
				}
			}
		}
	}

	if len(candidates) == 0 {
		return nil, nil
	}

	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := cmp.Compare(outdatedKindOrder(a.kind), outdatedKindOrder(b.kind)); c != 0 {
			return c
		}
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return compareOutdatedVersions(a.kind, a.current, b.current)
	})

	var client *fetch.Client
	if hasModOrRuleset {
		client = opts.Client
		if client == nil {
			client, err = fetch.NewClientFromSettings(
				env.MachineSettings, env.Cache, env.TrustedRoot, layout.EffectiveTrust, scope.replacements, opts.ClientOptions, getenv,
			)
			if err != nil {
				return nil, err
			}
		}
	}

	var tagLister fetch.OCITagLister
	if hasPlugin {
		tagLister = opts.OCITagLister
		if tagLister == nil {
			if pullRes.Value == "never" {
				return nil, errors.New("OCI tag listing disabled by plugin_pull=never")
			}
			tagLister = fetch.NewOCITagLister(opts.OCITransport, opts.OCIAuth, getenv)
		}
	}

	latestModCache := make(map[string]mod.Version)
	pluginHighestCache := make(map[string]string)
	items := make([]OutdatedItem, 0, len(candidates))

	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch c.kind {
		case OutdatedKindModule, OutdatedKindRuleset:
			latestVer, ok := latestModCache[c.name]
			if !ok {
				vi, lErr := client.Latest(ctx, c.name)
				if lErr != nil {
					return nil, fmt.Errorf("%s %s: %w", c.kind, c.name, lErr)
				}
				latestVer = vi.Version
				latestModCache[c.name] = latestVer
			}
			items = append(items, OutdatedItem{
				Kind:     c.kind,
				Name:     c.name,
				Current:  c.current,
				Latest:   latestVer.String(),
				Outdated: shouldAdvanceVersion(c.current, latestVer),
			})
		case OutdatedKindPlugin:
			highest, ok := pluginHighestCache[c.name]
			if !ok {
				tags, lErr := tagLister(ctx, c.name)
				if lErr != nil {
					return nil, fmt.Errorf("plugin %s: %w", c.name, lErr)
				}
				highest = fetch.HighestPluginVersionTag(tags)
				pluginHighestCache[c.name] = highest
			}
			items = append(items, OutdatedItem{
				Kind:     c.kind,
				Name:     c.name,
				Current:  c.current,
				Latest:   highest,
				Outdated: fetch.ShouldAdvancePluginTag(c.current, highest),
			})
		}
	}
	return items, nil
}

// Update advances named or all direct modules/rulesets to their highest SemVer
// release or explicitly re-resolves a named `<path>@<version>` or OCI plugin
// `<ref>`, updating manifests and `pb.lock` (`REQ-mod-minimal-deps`).
func Update(ctx context.Context, opts Options, args []string) (retErr error) {
	var backups []manifestBackup
	defer func() {
		if retErr != nil {
			restoreManifestBackups(backups)
		}
	}()
	env, layout, getenv, workDir, err := resolveEnvAndLayout(opts)
	if err != nil {
		return err
	}
	scope, err := resolveProjectScope(layout)
	if err != nil {
		return err
	}
	units := scope.units
	members := scope.members
	replacements := scope.replacements
	ownedModules := scope.ownedModules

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
	var mustResolveNonDirect []string
	pullFlag := ""
	pullSet := false

	if len(args) == 0 {
		// Bulk `pb dep update` advances direct modules/rulesets forward and re-checks
		// OCI plugin registries with `plugin_pull: always`, without bypassing
		// `REQ-trust-no-downgrade` (which requires an explicit named target).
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
				if shouldAdvanceVersion(curVer, vi.Version) {
					u.manifest.Deps[depPath] = vi.Version.String()
					changed = true
				}
			}
			rsAliases := make([]string, 0, len(u.manifest.Rulesets))
			for alias := range u.manifest.Rulesets {
				rsAliases = append(rsAliases, alias)
			}
			slices.Sort(rsAliases)
			for _, alias := range rsAliases {
				target := u.manifest.Rulesets[alias]
				p := target.Path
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
				if shouldAdvanceVersion(target.Version, vi.Version) {
					target.Version = vi.Version.String()
					u.manifest.Rulesets[alias] = target
					changed = true
				}
			}
			if changed {
				if wErr := writeUpdatedManifestWithBackup(u.manifestPath, u.manifest, &backups); wErr != nil {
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
			if ownedModules[modPath] {
				return fmt.Errorf("cannot update %q: owned workspace module", modPath)
			}
			if rr, isRep := replacements[modPath]; isRep {
				if rr.IsDir() {
					return fmt.Errorf("cannot update %q: replaced by local directory %s", modPath, rr.RawDir)
				}
				if hasAt && query != "" && query != rr.Version.String() {
					return fmt.Errorf("cannot update %q to %q: pinned to %s@%s by replace directive", modPath, query, rr.Module, rr.Version)
				}
				refreshMods[modPath+"@"+rr.Version.String()] = true
				refreshMods[rr.Module+"@"+rr.Version.String()] = true
				continue
			}

			isDirect := false
			for _, u := range units {
				if _, ok := u.manifest.Deps[modPath]; ok {
					isDirect = true
					break
				}
				for _, target := range u.manifest.Rulesets {
					if target.Path == modPath {
						isDirect = true
						break
					}
				}
				if isDirect {
					break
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
				if len(lockedVersions) > 0 {
					if !hasAt || query == "" {
						refreshMods[modPath] = true
						continue
					}
					if v, vErr := mod.ParseVersion(query); vErr == nil {
						coord := modPath + "@" + v.String()
						refreshMods[coord] = true
						mustResolveNonDirect = append(mustResolveNonDirect, coord)
						continue
					}
				}
			}

			if !isDirect {
				return fmt.Errorf("target %q is not a declared module or ruleset dependency", modPath)
			}

			explicitQuery := hasAt && query != ""
			if !explicitQuery {
				query = "latest"
			}
			vi, rErr := client.ResolveQuery(ctx, modPath, query)
			if rErr != nil {
				return rErr
			}

			shouldSet := func(cur string) bool {
				if explicitQuery {
					return cur != vi.Version.String()
				}
				return shouldAdvanceVersion(cur, vi.Version)
			}

			for _, u := range units {
				changed := false
				if curVer, ok := u.manifest.Deps[modPath]; ok {
					effVer := curVer
					if shouldSet(curVer) {
						effVer = vi.Version.String()
						u.manifest.Deps[modPath] = effVer
						changed = true
					}
					if effVer != "" {
						refreshMods[modPath+"@"+effVer] = true
					}
				}
				for alias, target := range u.manifest.Rulesets {
					if target.Path == modPath {
						effVer := target.Version
						if shouldSet(target.Version) {
							effVer = vi.Version.String()
							target.Version = effVer
							u.manifest.Rulesets[alias] = target
							changed = true
						}
						if effVer != "" {
							refreshMods[modPath+"@"+effVer] = true
						}
					}
				}
				if changed {
					if wErr := writeUpdatedManifestWithBackup(u.manifestPath, u.manifest, &backups); wErr != nil {
						return wErr
					}
				}
			}
		}
	}

	var prevLockBytes []byte
	prevLockExisted := false
	if len(mustResolveNonDirect) > 0 && layout.LockPath != "" {
		if raw, rErr := os.ReadFile(layout.LockPath); rErr == nil {
			prevLockBytes = raw
			prevLockExisted = true
		}
	}

	lf, err := TidyProject(ctx, TidyOptions{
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
	if err != nil {
		return err
	}
	if len(mustResolveNonDirect) > 0 {
		resolvedCoords := make(map[string]bool)
		if lf != nil {
			for _, mp := range lf.Modules {
				resolvedCoords[mp.Path+"@"+mp.Version] = true
			}
			for _, rp := range lf.Rulesets {
				resolvedCoords[rp.Path+"@"+rp.Version] = true
			}
		}
		for _, coord := range mustResolveNonDirect {
			if !resolvedCoords[coord] {
				if layout.LockPath != "" {
					if prevLockExisted {
						_ = config.WriteAtomicRegularFile(layout.LockPath, prevLockBytes, 0o644)
					} else {
						_ = os.Remove(layout.LockPath)
					}
				}
				return fmt.Errorf("target %q is not selected by the project or workspace", coord)
			}
		}
	}
	return nil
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

	ownProtos := make(map[string][]string)
	ownedProtoByImport := make(map[string]string)
	ownedImportByHost := make(map[string]string)
	if m.Module != "" {
		scannedOwn, hostPaths, _, err := scanModuleDir(moduleDir, m.Root, true, true, false, true)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.Module, err)
		}
		ownProtos = scannedOwn
		for imp := range ownProtos {
			ownedProtoByImport[imp] = m.Module
			if hp := hostPaths[imp]; hp != "" {
				ownedImportByHost[canonicalHostFilePath(hp)] = imp
			}
		}
	}

	sibProtosByMod := make(map[string]map[string][]string)
	for _, mm := range members {
		if mm.Manifest == nil || mm.Manifest.Module == "" || mm.Manifest.Module == m.Module {
			continue
		}
		sibDir := filepath.Join(rootDir, filepath.FromSlash(mm.UseDir))
		sibProtos, sibHosts, _, sErr := scanModuleDir(sibDir, mm.Manifest.Root, true, false, false, true)
		if sErr != nil {
			return nil, fmt.Errorf("%s: %w", mm.Manifest.Module, sErr)
		}
		sibProtosByMod[mm.Manifest.Module] = sibProtos
		for imp := range sibProtos {
			ownedProtoByImport[imp] = mm.Manifest.Module
			if hp := sibHosts[imp]; hp != "" {
				ownedImportByHost[canonicalHostFilePath(hp)] = imp
			}
		}
	}

	unitAux, err := scanUnitLocalInputs(moduleDir, m, ownedImportByHost)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ownerName, err)
	}
	if len(ownProtos) == 0 && len(unitAux.entries) == 0 {
		return directUsed, nil
	}

	unitPathFiles := make(map[string]auxFileDeps, len(unitAux.pathFiles))
	for p, afd := range unitAux.pathFiles {
		if ownedProtoByImport[p] == "" {
			unitPathFiles[p] = afd
		}
	}
	workspaceDSFiles := make(map[string]auxFileDeps, len(unitAux.dsFiles))
	for p, afd := range unitAux.dsFiles {
		if ownedProtoByImport[p] == "" {
			workspaceDSFiles[p] = afd
		}
	}
	for _, mm := range members {
		if mm.Manifest == nil {
			continue
		}
		sibDir := filepath.Join(rootDir, filepath.FromSlash(mm.UseDir))
		sibAux, sErr := scanUnitLocalInputs(sibDir, mm.Manifest, ownedImportByHost)
		if sErr != nil || sibAux == nil {
			continue
		}
		for p, afd := range sibAux.dsFiles {
			if ownedProtoByImport[p] == "" {
				workspaceDSFiles[p] = mergeAuxFileDeps(workspaceDSFiles[p], afd)
			}
		}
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

	for sibMod, sibProtos := range sibProtosByMod {
		if !noneSet[sibMod] {
			for imp := range sibProtos {
				addActive(imp, sibMod)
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
		if bErr != nil && isPrunableDeadDepErr(bErr) {
			var kept []mod.Requirement
			prunedAny := false
			for _, r := range currentReqs {
				if !ownedModules[r.Path] {
					if _, lErr := loader.mvsLoad(r.Path, r.Version); lErr != nil && isPrunableDeadDepErr(lErr) {
						prunedAny = true
						continue
					}
				}
				kept = append(kept, r)
			}
			if prunedAny {
				preCandList, _, bErr = mod.BuildList([]mod.RootModule{{Name: ownerName, Requirements: kept}}, ownedModules, loader.mvsLoad)
			}
		}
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

	type auxItem struct {
		path          string
		allowUnitPath bool
	}
	var auxQueue []auxItem
	visitedAux := make(map[auxItem]bool)
	enqueueAux := func(p string, allowUP bool) {
		if p == "" {
			return
		}
		it := auxItem{path: p, allowUnitPath: allowUP}
		if !visitedAux[it] {
			visitedAux[it] = true
			auxQueue = append(auxQueue, it)
		}
	}

	resolveDirectImport := func(imp string, allowUnitPath bool) error {
		if _, isOwn := ownProtos[imp]; isOwn || schema.IsWellKnownImport(imp) {
			return nil
		}
		provs := activeProviders[imp]
		if len(provs) > 1 {
			slices.Sort(provs)
			return fmt.Errorf("ambiguous import %q provided by %s", imp, strings.Join(provs, ", "))
		}
		if len(provs) == 1 {
			directUsed[provs[0]] = true
			return nil
		}
		if len(noneSet) > 0 {
			fb, fErr := ensureFallbackProviders()
			if fErr != nil {
				return fErr
			}
			fbProvs := fb[imp]
			if len(fbProvs) > 1 {
				slices.Sort(fbProvs)
				return fmt.Errorf("ambiguous import %q provided by %s", imp, strings.Join(fbProvs, ", "))
			}
			if len(fbProvs) == 1 {
				directUsed[fbProvs[0]] = true
				return nil
			}
		}
		if allowUnitPath {
			if _, inPath := unitPathFiles[imp]; inPath {
				enqueueAux(imp, true)
				return nil
			}
		}
		if _, inDS := workspaceDSFiles[imp]; inDS {
			_, inOwnDS := unitAux.dsFiles[imp]
			enqueueAux(imp, allowUnitPath && inOwnDS)
		}
		return nil
	}

	for _, imps := range ownProtos {
		for _, imp := range imps {
			if err := resolveDirectImport(imp, true); err != nil {
				return nil, err
			}
		}
	}
	for _, ae := range unitAux.entries {
		if _, isOwn := ownProtos[ae]; isOwn || schema.IsWellKnownImport(ae) {
			continue
		}
		if sibOwner := ownedProtoByImport[ae]; sibOwner != "" {
			if sibOwner != m.Module {
				directUsed[sibOwner] = true
			}
			continue
		}
		enqueueAux(ae, true)
	}
	for head := 0; head < len(auxQueue); head++ {
		curAux := auxQueue[head]
		var afd auxFileDeps
		if curAux.allowUnitPath {
			if pf, inPath := unitPathFiles[curAux.path]; inPath {
				afd = pf
			} else {
				afd = workspaceDSFiles[curAux.path]
			}
		} else {
			afd = workspaceDSFiles[curAux.path]
		}
		for _, imp := range afd.reqDeps {
			if err := resolveDirectImport(imp, curAux.allowUnitPath); err != nil {
				return nil, err
			}
		}
		for _, optImp := range afd.optDeps {
			if err := resolveDirectImport(optImp, curAux.allowUnitPath); err != nil {
				return nil, err
			}
		}
	}
	return directUsed, nil
}
