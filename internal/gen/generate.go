package gen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/greatliontech/provenance"
	"github.com/greatliontech/sandbox"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/schema"
)

// GenerateOptions configures `Generate` (`pb generate [--job <name>]`).
type GenerateOptions struct {
	World           *schema.World
	WorkingDir      string
	IncludeDirs     []string
	Targets         []string
	Job             string            // optional `--job <name>`
	ConfigOverride  *config.Manifest  // optional `--config <path>`
	ConfigDir       string            // base directory for `ConfigOverride`
	PluginOverrides map[string]string // `--plugin-override <ref>=<executable-or-oci-layout>`
	RunnerFlag      string            // `--runner` flag value
	RunnerFlagSet   bool
	PluginPullFlag  string // optional `plugin_pull` override
	PluginPullSet   bool
	MachineSettings *config.MachineSettings
	Limits          PluginLimits
	Overlay         *schema.Overlay
	CacheDir        string
	Cache           *fetch.Cache
	Client          *fetch.Client
	ClientOptions   *fetch.ClientOptions
	TrustedRoot     *provenance.TrustedRoot
	OCITransport    http.RoundTripper
	OCIAuth         map[string]authn.AuthConfig
	HostOS          string
	HostArch        string
	Getenv          func(string) string
	SandboxRunner   *SandboxRunner
	DockerRunner    *ContainerRunner
	PodmanRunner    *ContainerRunner
	Locked          bool
	UpdateLock      bool // write/update `pb.lock` when new module/plugin pins are acquired
}

// GenerateReport summarizes a completed `Generate` invocation.
type GenerateReport struct {
	WrittenFiles []string
	Pinned       []config.PluginPin
	PluginRuns   int
}

type generateUnit struct {
	baseDir        string
	manifest       *config.Manifest
	job            config.GenerateJob
	targets        []string
	ownedRelDir    string
	hasOwnedRelDir bool
}

type preparedPluginTask struct {
	spec     config.PluginSpec
	label    string
	req      *pluginpb.CodeGeneratorRequest
	reqBytes []byte
	resolved *ResolvedOCIPlugin
	override *LoadedOverride
}

type preparedUnitPlan struct {
	unit    generateUnit
	inputs  *CompiledInputs
	staging *OutputStaging
	tasks   []preparedPluginTask
}

// Generate executes `pb generate [--job <name>]` end-to-end (`REQ-codegen-inputs`,
// `REQ-codegen-overrides`, `REQ-codegen-request`, `REQ-codegen-oci-verify`,
// `REQ-codegen-sandbox-runner`, `REQ-codegen-container-and-local`,
// `REQ-codegen-atomic-output`, `REQ-trust-oci-evidence`).
func Generate(ctx context.Context, opts GenerateOptions) (*GenerateReport, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	hostOS := opts.HostOS
	if hostOS == "" {
		hostOS = runtime.GOOS
	}
	hostArch := opts.HostArch
	if hostArch == "" {
		hostArch = runtime.GOARCH
	}

	ms := opts.MachineSettings
	if ms == nil {
		loadedMS, err := config.LoadMachineSettingsWithEnv(runtime.GOOS, getenv)
		if err != nil {
			return nil, err
		}
		ms = loadedMS
	}

	runnerMode, err := ResolveRunnerMode(ms, opts.RunnerFlag, opts.RunnerFlagSet)
	if err != nil {
		return nil, err
	}
	pullRes, err := ms.Resolve(config.KeyPluginPull, opts.PluginPullFlag, opts.PluginPullSet)
	if err != nil {
		return nil, err
	}
	pullPolicy, err := ParsePullPolicy(pullRes.Value)
	if err != nil {
		return nil, err
	}

	tr := opts.TrustedRoot
	if tr == nil {
		trRes, tErr := ms.Resolve(config.KeyTrustedRoot, "", false)
		if tErr != nil {
			return nil, tErr
		}
		tr, err = fetch.LoadTrustedRoot(trRes.Value)
		if err != nil {
			return nil, err
		}
	}

	cacheDir := opts.CacheDir
	if cacheDir == "" && opts.Cache != nil {
		cacheDir = opts.Cache.Root()
	}
	if cacheDir == "" {
		cRes, cErr := ms.Resolve(config.KeyCache, "", false)
		if cErr != nil {
			return nil, cErr
		}
		if cRes.Value != "" {
			cacheDir = cRes.Value
		} else {
			cacheDir, err = config.DefaultCacheDir(runtime.GOOS, getenv)
			if err != nil {
				return nil, err
			}
		}
	}

	world := opts.World
	if world == nil {
		modCache := opts.Cache
		if modCache == nil {
			modCache, err = fetch.NewCache(cacheDir)
			if err != nil {
				return nil, err
			}
		}
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:    opts.WorkingDir,
			IncludeDirs:   opts.IncludeDirs,
			Targets:       opts.Targets,
			Overlay:       opts.Overlay,
			Cache:         modCache,
			Client:        opts.Client,
			ClientOptions: opts.ClientOptions,
			TrustedRoot:   tr,
			Locked:        opts.Locked,
		})
		if err != nil {
			return nil, err
		}
	}

	effTrust := resolveEffectiveTrust(world, opts.ConfigOverride)
	minTier, err := ParseMinTier(effTrust)
	if err != nil {
		return nil, err
	}

	units, err := resolveGenerateUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Job, opts.Targets)
	if err != nil {
		return nil, err
	}

	// Validate and load any invocation-only `--plugin-override <ref>=<path>` flags (`REQ-codegen-oci-verify`).
	loadedOverrides := make(map[string]*LoadedOverride, len(opts.PluginOverrides))
	defer func() {
		for _, lo := range loadedOverrides {
			lo.Cleanup()
		}
	}()
	overrideBaseDir := world.WorkingDir
	if overrideBaseDir == "" && len(units) > 0 {
		overrideBaseDir = units[0].baseDir
	}
	for _, ref := range sortedKeys(opts.PluginOverrides) {
		lo, oErr := LoadPluginOverride(ctx, ref, opts.PluginOverrides[ref], overrideBaseDir)
		if oErr != nil {
			return nil, oErr
		}
		loadedOverrides[ref] = lo
	}

	// Build OutputSafetyGuards shared facts from `world`.
	worldResRoots, worldSubtreeRoots, worldProtectedFiles := collectWorldSafetyGuards(world)

	plans := make([]preparedUnitPlan, 0, len(units))
	var neededOCIRefs []string
	seenOCIRef := make(map[string]bool)
	multiUnitCLI := len(units) > 1 && len(opts.Targets) > 0
	globalMatched := make([]bool, len(opts.Targets))

	checkLocalAllowed := func(plugins []config.PluginSpec) error {
		for _, p := range plugins {
			if len(p.Local) > 0 && (effTrust == nil || !effTrust.AllowLocal) {
				return fmt.Errorf("%w: local plugin %q is forbidden unless trust.allow_local: true is set", fetch.ErrTrustPolicy, strings.Join(p.Local, " "))
			}
		}
		return nil
	}

	for _, u := range units {
		// Enforce `trust.allow_local: true` before compiling or acquiring anything (`REQ-codegen-container-and-local`).
		if !multiUnitCLI {
			if err := checkLocalAllowed(u.job.Plugins); err != nil {
				return nil, err
			}
		}

		inputs, iErr := ResolveInputs(ctx, InputOptions{
			World:              world,
			BaseDir:            u.baseDir,
			Manifest:           u.manifest,
			Inputs:             u.job.Inputs,
			Targets:            u.targets,
			Overlay:            opts.Overlay,
			OwnedRelDir:        u.ownedRelDir,
			HasOwnedRelDir:     u.hasOwnedRelDir,
			MultiUnitWorkspace: multiUnitCLI,
		})
		if iErr != nil {
			return nil, iErr
		}
		for k, ok := range inputs.MatchedCLITargets {
			if ok && k < len(globalMatched) {
				globalMatched[k] = true
			}
		}
		if multiUnitCLI && len(inputs.Targets) == 0 {
			continue
		}
		if multiUnitCLI {
			if err := checkLocalAllowed(u.job.Plugins); err != nil {
				return nil, err
			}
		}
		if err := ApplyOverrides(inputs, u.job.Overrides); err != nil {
			return nil, err
		}

		guards := OutputSafetyGuards{
			BaseDir:         u.baseDir,
			ResolutionRoots: slices.Clone(worldResRoots),
			SubtreeRoots:    slices.Clone(worldSubtreeRoots),
			ProtectedFiles:  append(slices.Clone(worldProtectedFiles), inputs.ProtectedPaths...),
		}
		for _, pp := range inputs.ProtectedPaths {
			if st, sErr := os.Stat(pp); sErr == nil && st.IsDir() {
				guards.SubtreeRoots = append(guards.SubtreeRoots, pp)
			}
		}

		// Always validate `pb.yaml`'s full plugin/clean layout up front (`REQ-codegen-atomic-output`).
		staging, sErr := NewOutputStaging(guards, u.job.Clean, u.job.Plugins)
		if sErr != nil {
			return nil, sErr
		}

		var tasks []preparedPluginTask
		var activeSpecs []config.PluginSpec
		for _, p := range u.job.Plugins {
			req, rErr := BuildCodeGeneratorRequest(inputs, p)
			if rErr != nil {
				return nil, rErr
			}
			if len(opts.Targets) > 0 && len(req.GetFileToGenerate()) == 0 {
				// Under explicit CLI target narrowing, skip plugins whose `files` globs do not
				// intersect the narrowed targets so their `clean` directories are preserved untouched.
				continue
			}
			reqBytes, mErr := (proto.MarshalOptions{Deterministic: true}).Marshal(req)
			if mErr != nil {
				return nil, fmt.Errorf("%w: marshaling CodeGeneratorRequest: %v", ErrRequest, mErr)
			}
			label := p.Ref
			if label == "" {
				label = strings.Join(p.Local, " ")
			}
			t := preparedPluginTask{
				spec:     p,
				label:    label,
				req:      req,
				reqBytes: reqBytes,
			}
			if p.Ref != "" {
				if ov, ok := loadedOverrides[p.Ref]; ok {
					t.override = ov
				} else if !seenOCIRef[p.Ref] {
					seenOCIRef[p.Ref] = true
					neededOCIRefs = append(neededOCIRefs, p.Ref)
				}
			}
			activeSpecs = append(activeSpecs, p)
			tasks = append(tasks, t)
		}

		if len(opts.Targets) > 0 {
			if len(tasks) == 0 {
				continue
			}
			if len(activeSpecs) != len(u.job.Plugins) {
				staging, sErr = NewOutputStaging(guards, u.job.Clean, activeSpecs)
				if sErr != nil {
					return nil, sErr
				}
			}
		}

		plans = append(plans, preparedUnitPlan{
			unit:    u,
			inputs:  inputs,
			staging: staging,
			tasks:   tasks,
		})
	}

	if multiUnitCLI {
		for k, ok := range globalMatched {
			if !ok {
				return nil, fmt.Errorf("%w: target %q matched zero files in generation inputs", ErrConfig, opts.Targets[k])
			}
		}
	}

	unitStagings := make([]*OutputStaging, len(plans))
	for pi := range plans {
		unitStagings[pi] = plans[pi].staging
	}
	if err := ValidateCrossUnitStaging(unitStagings); err != nil {
		return nil, err
	}

	// Resolve, verify, and pin all non-overridden OCI plugins in `pb.lock` BEFORE any plugin runs (`REQ-codegen-oci-verify`).
	var acquirer *Acquirer
	resolvedByRef := make(map[string]*ResolvedOCIPlugin, len(neededOCIRefs))
	var pinnedList []config.PluginPin

	existingLock, onDiskLockBytes, hasDiskLock, err := readProjectLock(world, opts.Overlay, opts.Locked)
	if err != nil {
		return nil, err
	}
	// Re-evaluate all existing locked plugin pins against active trust policy (`REQ-trust-no-downgrade`).
	if existingLock != nil {
		for _, pin := range existingLock.Plugins {
			if _, overridden := loadedOverrides[pin.Ref]; overridden {
				continue
			}
			if err := fetch.VerifyLockedPluginPin(effTrust, pin); err != nil {
				return nil, err
			}
		}
	}

	if len(neededOCIRefs) > 0 {
		acquirer, err = NewAcquirer(AcquirerOptions{
			CacheDir:    cacheDir,
			PullPolicy:  pullPolicy,
			TrustConfig: effTrust,
			TrustedRoot: tr,
			Transport:   opts.OCITransport,
			Auth:        opts.OCIAuth,
			HostOS:      hostOS,
			HostArch:    hostArch,
		})
		if err != nil {
			return nil, err
		}
		defer func() { _ = acquirer.Close() }()

		existingByRef := make(map[string]config.PluginPin)
		if existingLock != nil {
			for _, p := range existingLock.Plugins {
				existingByRef[p.Ref] = p
			}
		}

		slices.Sort(neededOCIRefs)
		for _, ref := range neededOCIRefs {
			var prevPin *config.PluginPin
			if p, ok := existingByRef[ref]; ok {
				cp := p
				prevPin = &cp
			}
			if opts.Locked && prevPin == nil {
				return nil, fmt.Errorf("%w: plugin %s is missing from %s", fetch.ErrLockedDrift, ref, world.LockPath)
			}
			res, rErr := acquirer.ResolvePlugin(ctx, ref, prevPin, false)
			if rErr != nil {
				return nil, rErr
			}
			resolvedByRef[ref] = res
			pinnedList = append(pinnedList, res.Pin)
		}

		for pi := range plans {
			for ti := range plans[pi].tasks {
				ref := plans[pi].tasks[ti].spec.Ref
				if ref != "" && plans[pi].tasks[ti].override == nil {
					plans[pi].tasks[ti].resolved = resolvedByRef[ref]
				}
			}
		}
	}

	if err := syncGenerateLockfile(world, existingLock, onDiskLockBytes, hasDiskLock, pinnedList, opts.Locked, opts.UpdateLock); err != nil {
		return nil, err
	}

	sbRunner := opts.SandboxRunner
	if sbRunner == nil {
		sbRunner = &SandboxRunner{}
	}
	dockerRunner := opts.DockerRunner
	if dockerRunner == nil {
		dockerRunner = &ContainerRunner{Engine: RunnerDocker}
	}
	podmanRunner := opts.PodmanRunner
	if podmanRunner == nil {
		podmanRunner = &ContainerRunner{Engine: RunnerPodman}
	}

	totalRuns := 0
	for pi := range plans {
		for ti, task := range plans[pi].tasks {
			res, runErr := executePluginTask(
				ctx,
				task,
				plans[pi].unit.baseDir,
				runnerMode,
				minTier,
				opts.Limits,
				hostOS,
				hostArch,
				getenv,
				acquirer,
				sbRunner,
				dockerRunner,
				podmanRunner,
			)
			if runErr != nil {
				return nil, runErr
			}
			totalRuns++
			if err := plans[pi].staging.RecordPluginResponse(ti, task.label, task.req, res.Stdout); err != nil {
				return nil, err
			}
		}
	}

	// Validate cross-workspace output uniqueness & case-folding BEFORE committing any unit (`REQ-codegen-atomic-output`).
	if err := ValidateCrossUnitOutputs(world.RootDir, unitStagings); err != nil {
		return nil, err
	}

	// Commit all staged output trees atomically ONLY AFTER every plugin across every unit succeeded (`REQ-codegen-atomic-output`).
	writtenPerUnit, cErr := CommitAllStagings(unitStagings)
	if cErr != nil {
		return nil, cErr
	}
	var allWritten []string
	for pi, written := range writtenPerUnit {
		for _, w := range written {
			if len(units) > 1 {
				abs := filepath.Join(plans[pi].unit.baseDir, filepath.FromSlash(w))
				if rel, rErr := filepath.Rel(world.RootDir, abs); rErr == nil {
					allWritten = append(allWritten, filepath.ToSlash(rel))
					continue
				}
			}
			allWritten = append(allWritten, w)
		}
	}
	slices.Sort(allWritten)
	return &GenerateReport{
		WrittenFiles: allWritten,
		Pinned:       pinnedList,
		PluginRuns:   totalRuns,
	}, nil
}

func executePluginTask(
	ctx context.Context,
	task preparedPluginTask,
	baseDir string,
	runnerMode RunnerMode,
	minTier sandbox.Isolation,
	limits PluginLimits,
	hostOS, hostArch string,
	getenv func(string) string,
	acquirer *Acquirer,
	sbRunner *SandboxRunner,
	dockerRunner *ContainerRunner,
	podmanRunner *ContainerRunner,
) (*RunResult, error) {
	// 1. `local` plugin command (`REQ-codegen-container-and-local`).
	if len(task.spec.Local) > 0 {
		return sbRunner.RunLocal(ctx, task.label, task.spec.Local, baseDir, minTier, limits, getenv, task.reqBytes)
	}

	// 2. `--plugin-override <ref>=<executable>` (`REQ-codegen-oci-verify`).
	if task.override != nil && task.override.Kind == OverrideExecutable {
		return sbRunner.RunLocal(ctx, task.label, []string{task.override.Executable}, baseDir, minTier, limits, getenv, task.reqBytes)
	}

	// Helper abstracting materialization across normal OCI plugins and `--plugin-override <ref>=<oci-layout>`.
	hasPlat := func(osName, arch string) bool {
		if task.override != nil {
			for _, p := range task.override.Platforms {
				if p.OS == osName && p.Architecture == arch {
					return true
				}
			}
			return false
		}
		return task.resolved.HasPlatform(osName, arch)
	}
	linuxOnly := func() bool {
		if task.override != nil {
			if len(task.override.Platforms) == 0 {
				return false
			}
			for _, p := range task.override.Platforms {
				if p.OS != "linux" {
					return false
				}
			}
			return true
		}
		return task.resolved.PublishesLinuxOnly()
	}
	materialize := func(osName, arch string, exportRootfs bool) (*AcquiredOCIImage, error) {
		if task.override != nil {
			return task.override.Materialize(ctx, osName, arch, exportRootfs)
		}
		return acquirer.MaterializeOCIPlugin(ctx, task.resolved, osName, arch, exportRootfs)
	}

	runOnContainer := func(eng *ContainerRunner) (*RunResult, error) {
		info, pErr := eng.Probe(ctx, hostArch)
		if pErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrRunner, pErr)
		}
		img, mErr := materialize("linux", hostArch, false)
		if mErr != nil {
			return nil, mErr
		}
		defer func() { _ = img.Release(context.WithoutCancel(ctx)) }()
		return eng.RunOCI(ctx, info, img, limits, task.reqBytes)
	}

	runAutoContainerFallback := func(existingHeld *AcquiredOCIImage, nativeReason error) (*RunResult, error) {
		for _, eng := range []*ContainerRunner{dockerRunner, podmanRunner} {
			info, pErr := eng.Probe(ctx, hostArch)
			if pErr != nil {
				continue
			}
			if existingHeld != nil && existingHeld.Platform.OS == "linux" && existingHeld.Platform.Architecture == hostArch {
				return eng.RunOCI(ctx, info, existingHeld, limits, task.reqBytes)
			}
			img, mErr := materialize("linux", hostArch, false)
			if mErr != nil {
				return nil, mErr
			}
			defer func() { _ = img.Release(context.WithoutCancel(ctx)) }()
			return eng.RunOCI(ctx, info, img, limits, task.reqBytes)
		}
		return nil, fmt.Errorf("%w (and neither docker nor podman is reachable for linux/%s container fallback)", nativeReason, hostArch)
	}

	switch runnerMode {
	case RunnerDocker:
		return runOnContainer(dockerRunner)

	case RunnerPodman:
		return runOnContainer(podmanRunner)

	case RunnerNative:
		img, mErr := materialize(hostOS, hostArch, true)
		if mErr != nil {
			return nil, mErr
		}
		defer func() { _ = img.Release(context.WithoutCancel(ctx)) }()
		return sbRunner.RunOCI(ctx, img, minTier, limits, task.reqBytes)

	case RunnerAuto:
		if hostOS != "linux" {
			if task.override == nil && task.resolved != nil && !task.resolved.IsIndex {
				img, mErr := materialize(hostOS, hostArch, true)
				if mErr == nil {
					defer func() { _ = img.Release(context.WithoutCancel(ctx)) }()
					return sbRunner.RunOCI(ctx, img, minTier, limits, task.reqBytes)
				}
				if linuxImg, lErr := materialize("linux", hostArch, false); lErr == nil {
					defer func() { _ = linuxImg.Release(context.WithoutCancel(ctx)) }()
					return runAutoContainerFallback(linuxImg, mErr)
				}
				return nil, mErr
			}
			if hasPlat(hostOS, hostArch) {
				img, mErr := materialize(hostOS, hostArch, true)
				if mErr != nil {
					return nil, mErr
				}
				defer func() { _ = img.Release(context.WithoutCancel(ctx)) }()
				return sbRunner.RunOCI(ctx, img, minTier, limits, task.reqBytes)
			}
			if linuxOnly() && hasPlat("linux", hostArch) {
				return runAutoContainerFallback(nil, fmt.Errorf("%w: plugin %s publishes linux/* images only on %s/%s", ErrRunner, task.label, hostOS, hostArch))
			}
			// Trigger strict platform error (e.g. wrong architecture -> zero silent CPU emulation!).
			img, mErr := materialize(hostOS, hostArch, true)
			if mErr != nil {
				return nil, mErr
			}
			_ = img.Release(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("%w: plugin %s has no supported platform for %s/%s", ErrRunner, task.label, hostOS, hostArch)
		}

		// Linux host under `auto`: try native `sandbox` first; fall back to `docker`/`podman` ONLY when
		// Linux user namespaces are unavailable (`reached == sandbox.OS`) and the OCI image requires a full `/` rootfs (`sandbox.ErrUndeliverable`).
		img, mErr := materialize("linux", hostArch, true)
		if mErr != nil {
			return nil, mErr
		}
		defer func() { _ = img.Release(context.WithoutCancel(ctx)) }()

		res, runErr := sbRunner.RunOCI(ctx, img, minTier, limits, task.reqBytes)
		if runErr == nil {
			return res, nil
		}
		if errors.Is(runErr, sandbox.ErrUndeliverable) {
			if reached, _, rErr := sbRunner.reach(ctx, sandbox.Spec{}); rErr == nil && reached == sandbox.OS {
				return runAutoContainerFallback(img, runErr)
			}
		}
		return nil, runErr

	default:
		return nil, fmt.Errorf("%w: unsupported runner mode %q", ErrConfig, runnerMode)
	}
}

func resolveEffectiveTrust(world *schema.World, override *config.Manifest) *config.TrustConfig {
	if override != nil && override.Trust != nil {
		return override.Trust
	}
	if world != nil && world.EffectiveTrust != nil {
		return world.EffectiveTrust
	}
	return &config.TrustConfig{Posture: config.PostureAllowUnsigned}
}

func resolveGenerateUnits(
	world *schema.World,
	override *config.Manifest,
	overrideDir string,
	jobName string,
	cliTargets []string,
) ([]generateUnit, error) {
	selectJob := func(m *config.Manifest) (config.GenerateJob, bool) {
		if m == nil || m.Generate == nil {
			return config.GenerateJob{}, false
		}
		if jobName == "" {
			if len(m.Generate.Plugins) == 0 {
				return config.GenerateJob{}, false
			}
			return m.Generate.GenerateJob, true
		}
		j, ok := m.Generate.Jobs[jobName]
		if !ok || len(j.Plugins) == 0 {
			return config.GenerateJob{}, false
		}
		return j, true
	}

	if override != nil {
		job, ok := selectJob(override)
		if !ok {
			if jobName != "" {
				return nil, fmt.Errorf("%w: generate.jobs.%s is not defined in config override", ErrConfig, jobName)
			}
			return nil, fmt.Errorf("%w: no generate.plugins configured in config override", ErrConfig)
		}
		dir := overrideDir
		if dir == "" {
			dir = world.WorkingDir
		}
		return []generateUnit{{
			baseDir:  dir,
			manifest: override,
			job:      job,
			targets:  cliTargets,
		}}, nil
	}

	if world.Mode == schema.ModeManifestFree {
		return nil, fmt.Errorf("%w: pb generate requires pb.yaml or --config <path>", ErrConfig)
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

	var units []generateUnit
	for _, s := range owned {
		job, ok := selectJob(s.Manifest)
		if !ok {
			continue
		}
		units = append(units, generateUnit{
			baseDir:        s.ModuleDir,
			manifest:       s.Manifest,
			job:            job,
			targets:        cliTargets,
			ownedRelDir:    s.RelDir,
			hasOwnedRelDir: true,
		})
	}
	if len(units) == 0 {
		if jobName != "" {
			return nil, fmt.Errorf("%w: generate.jobs.%s is not defined in active project", ErrConfig, jobName)
		}
		return nil, fmt.Errorf("%w: no generate.plugins configured in active project", ErrConfig)
	}
	return units, nil
}

func collectWorldSafetyGuards(world *schema.World) (resRoots, subtreeRoots, protectedFiles []string) {
	if world == nil {
		return nil, nil, nil
	}
	if world.RootDir != "" {
		resRoots = append(resRoots, world.RootDir)
		protectedFiles = append(protectedFiles,
			filepath.Join(world.RootDir, config.ManifestFileName),
			filepath.Join(world.RootDir, config.WorkFileName),
			filepath.Join(world.RootDir, config.LockFileName),
		)
	}
	if world.LockPath != "" {
		protectedFiles = append(protectedFiles, world.LockPath)
	}
	for _, s := range world.Sources {
		if !s.IsOwned() && s.Kind != schema.SourceLocalReplace {
			continue
		}
		if s.ModuleDir != "" {
			resRoots = append(resRoots, s.ModuleDir)
			protectedFiles = append(protectedFiles, filepath.Join(s.ModuleDir, config.ManifestFileName))
		}
		if s.Root != "" && s.Root != "." && s.IncludeDir != "" {
			subtreeRoots = append(subtreeRoots, s.IncludeDir)
		}
		for _, hp := range s.ProtoHostPath {
			if hp != "" {
				protectedFiles = append(protectedFiles, hp)
			}
		}
		for _, hp := range s.RuleHostPath {
			if hp != "" {
				protectedFiles = append(protectedFiles, hp)
			}
		}
	}
	return resRoots, subtreeRoots, protectedFiles
}

func readProjectLock(world *schema.World, overlay *schema.Overlay, locked bool) (*config.LockFile, []byte, bool, error) {
	if world == nil || world.Mode == schema.ModeManifestFree || world.LockPath == "" {
		return nil, nil, false, nil
	}
	raw, exists, isSym, err := overlay.ReadRegularFile(world.LockPath)
	if err != nil {
		return nil, nil, false, fmt.Errorf("reading %s: %w", world.LockPath, err)
	}
	if isSym {
		return nil, nil, false, fmt.Errorf("%s must be a regular file, not a symbolic link", world.LockPath)
	}
	if !exists {
		return world.Lock, nil, false, nil
	}
	lf, err := config.ParseLock(raw)
	if err != nil {
		if locked {
			return nil, nil, true, fmt.Errorf("%w: %v", fetch.ErrLockedDrift, err)
		}
		return nil, nil, true, err
	}
	return lf, raw, true, nil
}

func syncGenerateLockfile(
	world *schema.World,
	existingLock *config.LockFile,
	onDiskRaw []byte,
	hasDiskLock bool,
	newPins []config.PluginPin,
	locked bool,
	updateLock bool,
) error {
	if world == nil || world.Mode == schema.ModeManifestFree || world.LockPath == "" {
		return nil
	}

	merged := &config.LockFile{Version: 1}
	if world.Lock != nil {
		merged.Modules = slices.Clone(world.Lock.Modules)
		merged.Rulesets = slices.Clone(world.Lock.Rulesets)
		merged.Plugins = slices.Clone(world.Lock.Plugins)
	} else if existingLock != nil {
		merged.Modules = slices.Clone(existingLock.Modules)
		merged.Rulesets = slices.Clone(existingLock.Rulesets)
		merged.Plugins = slices.Clone(existingLock.Plugins)
	}

	byRef := make(map[string]config.PluginPin, len(merged.Plugins)+len(newPins))
	for _, p := range merged.Plugins {
		byRef[p.Ref] = p
	}
	for _, p := range newPins {
		byRef[p.Ref] = p
	}
	merged.Plugins = make([]config.PluginPin, 0, len(byRef))
	for _, k := range sortedKeys(byRef) {
		merged.Plugins = append(merged.Plugins, byRef[k])
	}

	hasAnyLockEntries := len(merged.Modules) > 0 || len(merged.Rulesets) > 0 || len(merged.Plugins) > 0
	if !hasAnyLockEntries && !hasDiskLock {
		return nil
	}

	wantBytes, err := config.FormatLock(merged)
	if err != nil {
		return err
	}

	if locked {
		if !hasDiskLock || !bytes.Equal(onDiskRaw, wantBytes) {
			return fmt.Errorf("%w: %s is missing or out of date (--locked forbids plugin lockfile drift)", fetch.ErrLockedDrift, world.LockPath)
		}
		return nil
	}

	if updateLock && (!hasDiskLock || !bytes.Equal(onDiskRaw, wantBytes)) {
		if err := writeAtomicRegularFile(world.LockPath, wantBytes); err != nil {
			return err
		}
	}
	world.Lock = merged
	return nil
}

// CollectManifestOCIRefs returns all sorted unique `oci` plugin references
// declared across `m.Generate` (default recipe + all `generate.jobs.*` entries).
func CollectManifestOCIRefs(m *config.Manifest) []string {
	if m == nil || m.Generate == nil {
		return nil
	}
	seen := make(map[string]bool)
	for _, p := range m.Generate.Plugins {
		if p.Ref != "" {
			seen[p.Ref] = true
		}
	}
	for _, jName := range sortedKeys(m.Generate.Jobs) {
		for _, p := range m.Generate.Jobs[jName].Plugins {
			if p.Ref != "" {
				seen[p.Ref] = true
			}
		}
	}
	return sortedKeys(seen)
}

// Unused import guard for v1 if needed by callers inspecting ResolvedOCIPlugin.Platforms.
var _ = v1.Platform{}
