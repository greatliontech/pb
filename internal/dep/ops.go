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
			return "", fmt.Errorf("%w (pass `pb init <module-path>` explicitly)", err)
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

	scope, err := resolveProjectScope(layout, true)
	if err != nil {
		return err
	}

	client := opts.Client
	if client == nil {
		client, err = fetch.NewClientFromSettings(
			env.MachineSettings, env.Cache, env.TrustedRoot, layout.EffectiveTrust, scope.replacements, opts.ClientOptions, getenv,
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

	scope, err := resolveProjectScope(layout, true)
	if err != nil {
		return err
	}
	targetIdx, err := selectTargetUnitIndexForGet(layout, scope.units)
	if err != nil {
		return err
	}
	targetUnit := scope.units[targetIdx]
	targetManifest := targetUnit.manifest
	targetManifestPath := targetUnit.manifestPath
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

	loader := newModuleLoader(ctx, client, replacements, existingModPins, existingRulePins, nil, true, false)
	mvsLoad := loader.mvsLoad

	currentReqs, err := mod.DepsToRequirements(targetManifest.Deps)
	if err != nil {
		return fmt.Errorf("%s: %w", targetManifestPath, err)
	}

	var getReqs []mod.GetRequest
	var unversionedDirReplaces []string
	seenArgs := make(map[string]bool, len(args))
	for _, rawSpec := range args {
		spec := strings.TrimSpace(rawSpec)
		modPath, query, hasAt := strings.Cut(spec, "@")
		if err := config.ValidateModulePath(modPath); err != nil {
			return err
		}
		if hasAt && query == "" {
			return fmt.Errorf("%w: missing version or query after '@' in %q", mod.ErrInvalidVersion, rawSpec)
		}
		if targetManifest.Module != "" && modPath == targetManifest.Module {
			return fmt.Errorf("%w: module %q cannot depend on itself", config.ErrInvalidSchema, modPath)
		}
		if seenArgs[modPath] {
			return fmt.Errorf("duplicate module argument %q", modPath)
		}
		seenArgs[modPath] = true

		if hasAt && query == "none" {
			getReqs = append(getReqs, mod.GetRequest{Path: modPath, None: true})
			continue
		}
		if !hasAt {
			query = "latest"
		}
		if v, vErr := mod.ParseVersion(query); vErr == nil {
			getReqs = append(getReqs, mod.GetRequest{Path: modPath, Version: v})
			continue
		}
		if rr, ok := replacements[modPath]; ok && rr.IsDir() {
			if query != "latest" {
				return fmt.Errorf("cannot resolve query %q for %q: replaced by local directory %s (pass an explicit version such as %s@v0.0.0)", query, modPath, rr.RawDir, modPath)
			}
			unversionedDirReplaces = append(unversionedDirReplaces, modPath)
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

	ownerName := targetUnit.ownerName()

	// Seed unversioned local dir-replace targets at `v0.0.0` in the candidate
	// graph used for direct-import discovery (local dir-replace loading ignores
	// version), then run `ApplyGet` on explicit requests first so redundant
	// indirect floors are pruned BEFORE deriving the post-request workspace MVS
	// floor for each unversioned dir-replaced target.
	candGetReqs := slices.Clone(getReqs)
	v0, _ := mod.ParseVersion("v0.0.0")
	for _, p := range unversionedDirReplaces {
		candGetReqs = append(candGetReqs, mod.GetRequest{Path: p, Version: v0})
	}
	directUsed, err := computeDirectUsedModules(
		scope.units, targetIdx,
		currentReqs, candGetReqs, ownedModules, loader,
	)
	if err != nil {
		return err
	}

	updatedReqs, err := mod.ApplyGet(ownerName, currentReqs, directUsed, getReqs, ownedModules, mvsLoad)
	if err != nil {
		return err
	}

	if len(unversionedDirReplaces) > 0 {
		targetMerged := make(map[string]mod.Version, len(updatedReqs)+len(unversionedDirReplaces))
		for _, r := range updatedReqs {
			targetMerged[r.Path] = r.Version
		}
		for _, p := range unversionedDirReplaces {
			if _, exists := targetMerged[p]; !exists {
				targetMerged[p] = v0
			}
		}
		targetPostReqs := make([]mod.Requirement, 0, len(targetMerged))
		for _, p := range slices.Sorted(maps.Keys(targetMerged)) {
			targetPostReqs = append(targetPostReqs, mod.Requirement{Path: p, Version: targetMerged[p]})
		}
		wsPostRoots := make([]mod.RootModule, 0, len(scope.units))
		for i, u := range scope.units {
			reqs := targetPostReqs
			if i != targetIdx {
				var rErr error
				reqs, rErr = mod.DepsToRequirements(u.manifest.Deps)
				if rErr != nil {
					return fmt.Errorf("%s: %w", u.manifestPath, rErr)
				}
			}
			wsPostRoots = append(wsPostRoots, mod.RootModule{Name: u.ownerName(), Requirements: reqs})
		}
		postList, _, bErr := mod.BuildList(wsPostRoots, ownedModules, mvsLoad)
		if bErr != nil {
			return bErr
		}
		postSelected := make(map[string]mod.Version, len(postList))
		for _, r := range postList {
			postSelected[r.Path] = r.Version
		}
		for _, p := range unversionedDirReplaces {
			ver := postSelected[p]
			if !ver.IsValid() {
				ver = v0
			}
			getReqs = append(getReqs, mod.GetRequest{Path: p, Version: ver})
		}
		updatedReqs, err = mod.ApplyGet(ownerName, updatedReqs, directUsed, getReqs, ownedModules, mvsLoad)
		if err != nil {
			return err
		}
	}

	// In multi-member workspaces, verify that no sibling member forces any
	// requested downgrade or `@none` target above its requested version before
	// mutating `pb.yaml` (`REQ-mod-minimal-deps`).
	if len(scope.units) > 1 {
		wsRoots := make([]mod.RootModule, 0, len(scope.units))
		for i, u := range scope.units {
			reqs := updatedReqs
			if i != targetIdx {
				var rErr error
				reqs, rErr = mod.DepsToRequirements(u.manifest.Deps)
				if rErr != nil {
					return fmt.Errorf("%s: %w", u.manifestPath, rErr)
				}
			}
			wsRoots = append(wsRoots, mod.RootModule{
				Name:         u.ownerName(),
				Requirements: reqs,
			})
		}
		if err := mod.VerifyGetAcrossRoots(wsRoots, getReqs, ownedModules, mvsLoad); err != nil {
			return err
		}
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
	scope, err := resolveProjectScope(layout, false)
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
		var pluginErr error
		u.manifest.ForEachPluginSpec(func(pl config.PluginSpec) {
			if pluginErr != nil || pl.Ref == "" {
				return
			}
			repo, tag, sErr := fetch.SplitOCIPluginRef(pl.Ref)
			if sErr != nil {
				pluginErr = sErr
				return
			}
			if !fetch.IsPluginVersionTag(tag) {
				return
			}
			add(OutdatedKindPlugin, repo, tag)
			hasPlugin = true
		})
		if pluginErr != nil {
			return nil, pluginErr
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
	scope, err := resolveProjectScope(layout, false)
	if err != nil {
		return err
	}
	units := scope.units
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
	for _, mm := range scope.members {
		mm.Manifest.ForEachPluginSpec(func(pl config.PluginSpec) {
			if pl.Ref != "" {
				declaredPlugins[pl.Ref] = true
			}
		})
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

		latestCache := make(map[string]mod.Version)
		resolveLatest := func(modPath string) (mod.Version, error) {
			if v, ok := latestCache[modPath]; ok {
				return v, nil
			}
			vi, lErr := client.Latest(ctx, modPath)
			if lErr != nil {
				return mod.Version{}, lErr
			}
			latestCache[modPath] = vi.Version
			return vi.Version, nil
		}

		for _, u := range units {
			changed := false
			for _, depPath := range slices.Sorted(maps.Keys(u.manifest.Deps)) {
				curVer := u.manifest.Deps[depPath]
				if ownedModules[depPath] {
					continue
				}
				if _, ok := replacements[depPath]; ok {
					continue
				}
				latestVer, lErr := resolveLatest(depPath)
				if lErr != nil {
					return lErr
				}
				if shouldAdvanceVersion(curVer, latestVer) {
					u.manifest.Deps[depPath] = latestVer.String()
					changed = true
				}
			}
			for _, alias := range slices.Sorted(maps.Keys(u.manifest.Rulesets)) {
				target := u.manifest.Rulesets[alias]
				p := target.Path
				if config.IsLocalOrAbsPath(p) || ownedModules[p] {
					continue
				}
				if _, ok := replacements[p]; ok {
					continue
				}
				latestVer, lErr := resolveLatest(p)
				if lErr != nil {
					return lErr
				}
				if shouldAdvanceVersion(target.Version, latestVer) {
					target.Version = latestVer.String()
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
			modPath, query, hasAt := strings.Cut(arg, "@")
			// Any target with `:` before `@` (e.g. `<registry>/<repo>:<tag>` or `<repo>:<tag>@sha256:...`)
			// names an OCI plugin ref rather than a module path (`REQ-mod-path-syntax`).
			if strings.Contains(modPath, ":") {
				if err := config.ValidateOCIPluginRef(arg); err != nil {
					return err
				}
				if !declaredPlugins[arg] {
					return fmt.Errorf("plugin %q is not a declared generate plugin", arg)
				}
				refreshPlugins[arg] = true
				continue
			}
			if err := config.ValidateModulePath(modPath); err != nil {
				return err
			}
			if hasAt && query == "" {
				return fmt.Errorf("%w: missing version or query after '@' in %q", mod.ErrInvalidVersion, rawArg)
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

func selectTargetUnitIndexForGet(layout *config.ProjectLayout, units []projectUnit) (int, error) {
	if layout.Mode == config.ModeStandalone {
		return 0, nil
	}
	if layout.ActiveMember == "." {
		for i, u := range units {
			if u.useDir == "." {
				return i, nil
			}
		}
		return -1, errors.New("run `pb dep get` inside a specific workspace member directory")
	}
	for i, u := range units {
		if u.useDir == layout.ActiveMember {
			return i, nil
		}
	}
	return -1, fmt.Errorf("active workspace member %q not found", layout.ActiveMember)
}

func computeDirectUsedModules(
	units []projectUnit,
	targetIdx int,
	currentReqs []mod.Requirement,
	getReqs []mod.GetRequest,
	ownedModules map[string]bool,
	loader *moduleLoader,
) (map[string]bool, error) {
	targetUnit := units[targetIdx]
	m := targetUnit.manifest
	ownerName := targetUnit.ownerName()

	directUsed := make(map[string]bool)

	// Any explicit `inputs[].module` in `m` counts as direct usage.
	for _, inMod := range collectExplicitInputModules(m) {
		if inMod != m.Module {
			directUsed[inMod] = true
		}
	}

	wsIdx, err := scanWorkspaceProtos(units, targetIdx)
	if err != nil {
		return nil, err
	}
	if len(wsIdx.unitProtos[targetIdx]) == 0 && len(wsIdx.unitAux[targetIdx].entries) == 0 {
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

	for imp, ownerMod := range wsIdx.ownedProtoByImport {
		if ownerMod != m.Module && !noneSet[ownerMod] {
			addActive(imp, ownerMod)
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
		fb := make(map[string][]string)
		addFallback := func(imp, modPath string) {
			if !slices.Contains(fb[imp], modPath) {
				fb[imp] = append(fb[imp], modPath)
			}
		}
		for imp, ownerMod := range wsIdx.ownedProtoByImport {
			if ownerMod != m.Module {
				addFallback(imp, ownerMod)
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
		fallbackProviders = fb
		return fallbackProviders, nil
	}

	resolveForGet := func(imp string, unitPathIdx int, isOptional bool) (string, bool, bool, error) {
		provs := activeProviders[imp]
		if len(provs) > 1 {
			slices.Sort(provs)
			return "", false, false, fmt.Errorf("%w %q provided by %s", errAmbiguousImport, imp, strings.Join(provs, ", "))
		}
		if len(provs) == 1 {
			return provs[0], false, false, nil
		}
		if len(noneSet) > 0 {
			fb, fErr := ensureFallbackProviders()
			if fErr != nil {
				return "", false, false, fErr
			}
			fbProvs := fb[imp]
			if len(fbProvs) > 1 {
				slices.Sort(fbProvs)
				return "", false, false, fmt.Errorf("%w %q provided by %s", errAmbiguousImport, imp, strings.Join(fbProvs, ", "))
			}
			if len(fbProvs) == 1 {
				return fbProvs[0], false, false, nil
			}
		}
		if unitPathIdx >= 0 {
			if _, inPath := wsIdx.unitPathFiles[unitPathIdx][imp]; inPath {
				return "", true, false, nil
			}
		}
		if _, inDS := wsIdx.workspaceDSFiles[imp]; inDS {
			return "", false, true, nil
		}
		if !isOptional && wsIdx.siblingDSErr != nil {
			return "", false, false, wsIdx.siblingDSErr
		}
		return "", false, false, nil
	}

	err = wsIdx.walkUnitDirectClosure(
		targetIdx,
		targetUnit,
		resolveForGet,
		func(modPath, _ string) {
			directUsed[modPath] = true
		},
		func(sibMod, _ string) {
			directUsed[sibMod] = true
		},
	)
	if err != nil {
		return nil, err
	}
	return directUsed, nil
}
