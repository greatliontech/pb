package gen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/provenance"
	"github.com/greatliontech/sandbox"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/schema"
)

// GenerateOptions configures `Generate` (`pb generate [--job <name>...] [--all-jobs] [--check] [-d|--diff]`).
type GenerateOptions struct {
	World           *schema.World
	WorkingDir      string
	IncludeDirs     []string
	Targets         []string
	Jobs            []string          // optional repeatable `--job <name>` (mutually exclusive with AllJobs)
	AllJobs         bool              // run default `generate` (when plugins non-empty) + all `generate.jobs.*` in lexical order
	ConfigOverride  *config.Manifest  // optional `--config <path>`
	ConfigDir       string            // base directory for `ConfigOverride`
	PluginOverrides map[string]string // `--plugin-override <ref>=<executable-or-oci-layout>`
	RunnerFlag      string            // `--runner` flag value
	RunnerFlagSet   bool
	PluginPullFlag  string // optional `plugin_pull` override
	PluginPullSet   bool
	MachineSettings *config.MachineSettings
	limits          pluginLimits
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
	sandboxRunner   *sandboxRunner
	dockerRunner    *containerRunner
	podmanRunner    *containerRunner
	Locked          bool
	UpdateLock      bool // write/update `pb.lock` when new module/plugin pins are acquired (ignored when Check or Diff is set)
	Check           bool // read-only drift check: compare staged outputs against disk with zero writes and return ErrDrift on drift
	Diff            bool // read-only dry-run diff: compare staged outputs against disk with zero writes (no ErrDrift unless Check is also set)
}

// GenerateReport summarizes a completed `Generate` invocation.
type GenerateReport struct {
	WrittenFiles []string
	Drifts       []OutputDrift // populated when Check or Diff is set, sorted lexically by Path
	Pinned       []config.PluginPin
	PluginRuns   int
}

type generateUnit struct {
	baseDir        string
	jobName        string // "" for default `generate`, otherwise `<name>` from `generate.jobs.<name>`
	manifest       *config.Manifest
	job            config.GenerateJob
	targets        []string
	ownedRelDir    string
	hasOwnedRelDir bool
}

func (u generateUnit) displayLabel() string {
	if u.jobName != "" {
		return fmt.Sprintf("%s (job %s)", u.baseDir, u.jobName)
	}
	return u.baseDir
}

type preparedPluginTask struct {
	spec            config.PluginSpec
	label           string
	req             *pluginpb.CodeGeneratorRequest
	filesToGenerate []*descriptor.File
	reqBytes        []byte
	resolved        *fetch.ResolvedOCIPlugin
	override        *loadedOverride
}

type preparedUnitPlan struct {
	unit    generateUnit
	inputs  *CompiledInputs
	staging *outputStaging
	tasks   []preparedPluginTask
}

// Generate executes `pb generate [--job <name>...] [--all-jobs] [--check] [-d|--diff]` end-to-end (`REQ-codegen-inputs`,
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

	runnerMode, err := resolveRunnerMode(ms, opts.RunnerFlag, opts.RunnerFlagSet)
	if err != nil {
		return nil, err
	}
	pullRes, err := ms.Resolve(config.KeyPluginPull, opts.PluginPullFlag, opts.PluginPullSet)
	if err != nil {
		return nil, err
	}
	pullPolicy, err := fetch.ParsePullPolicy(pullRes.Value)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}

	world := opts.World
	if world == nil {
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:     opts.WorkingDir,
			IncludeDirs:    opts.IncludeDirs,
			ConfigOverride: opts.ConfigOverride,
			ConfigDir:      opts.ConfigDir,
			Targets:        opts.Targets,
			Overlay:        opts.Overlay,
			Cache:          env.Cache,
			Client:         opts.Client,
			ClientOptions:  opts.ClientOptions,
			TrustedRoot:    tr,
			Locked:         opts.Locked,
			Getenv:         getenv,
		})
		if err != nil {
			return nil, err
		}
	}

	effTrust := resolveEffectiveTrust(world, opts.ConfigOverride)
	minTier, err := parseMinTier(effTrust)
	if err != nil {
		return nil, err
	}

	units, err := resolveGenerateUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Jobs, opts.AllJobs, opts.Targets)
	if err != nil {
		return nil, err
	}

	// Validate and load any invocation-only `--plugin-override <ref>=<path>` flags (`REQ-codegen-oci-verify`).
	loadedOverrides := make(map[string]*loadedOverride, len(opts.PluginOverrides))
	defer func() {
		for _, lo := range loadedOverrides {
			lo.Cleanup()
		}
	}()
	overrideBaseDir := world.WorkingDir
	if overrideBaseDir == "" && len(units) > 0 {
		overrideBaseDir = units[0].baseDir
	}
	for _, rawRef := range slices.Sorted(maps.Keys(opts.PluginOverrides)) {
		ref := strings.TrimSpace(rawRef)
		if _, dup := loadedOverrides[ref]; dup {
			return nil, fmt.Errorf("%w: duplicate --plugin-override for %q", ErrConfig, ref)
		}
		lo, oErr := loadPluginOverride(ctx, ref, opts.PluginOverrides[rawRef], overrideBaseDir, getenv("PATH"))
		if oErr != nil {
			return nil, oErr
		}
		loadedOverrides[ref] = lo
	}

	// Build OutputSafetyGuards shared facts from `world` (including declared `path` and
	// `descriptor_set` inputs across owned manifests and any `--config` override so one
	// unit's `clean: true` cannot delete a sibling unit's or job's inputs).
	worldResRoots, worldSubtreeRoots, worldProtectedFiles := collectWorldSafetyGuards(world)
	if opts.ConfigOverride != nil {
		overrideBase := opts.ConfigDir
		if overrideBase == "" {
			overrideBase = world.WorkingDir
		}
		appendManifestInputGuards(overrideBase, opts.ConfigOverride, &worldResRoots, &worldSubtreeRoots, &worldProtectedFiles)
	}

	multipleBaseDirs := false
	for i := 1; i < len(units); i++ {
		if units[i].baseDir != units[0].baseDir {
			multipleBaseDirs = true
			break
		}
	}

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
			World:                 world,
			BaseDir:               u.baseDir,
			Manifest:              u.manifest,
			Inputs:                u.job.Inputs,
			Targets:               u.targets,
			Overlay:               opts.Overlay,
			OwnedRelDir:           u.ownedRelDir,
			HasOwnedRelDir:        u.hasOwnedRelDir,
			MultiUnitWorkspace:    multipleBaseDirs && len(opts.Targets) > 0,
			AllowEmptyTargetMatch: multiUnitCLI,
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

		guards := outputSafetyGuards{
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
		staging, sErr := newOutputStaging(guards, u.job.Clean, u.job.Plugins)
		if sErr != nil {
			return nil, sErr
		}
		staging.label = u.displayLabel()

		var tasks []preparedPluginTask
		var activeSpecs []config.PluginSpec
		for _, p := range u.job.Plugins {
			req, targetFiles, rErr := buildCodeGeneratorRequestAndFiles(inputs, p)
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
				spec:            p,
				label:           label,
				req:             req,
				filesToGenerate: targetFiles,
				reqBytes:        reqBytes,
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
				staging, sErr = newOutputStaging(guards, u.job.Clean, activeSpecs)
				if sErr != nil {
					return nil, sErr
				}
				staging.label = u.displayLabel()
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

	unitStagings := make([]*outputStaging, len(plans))
	for pi := range plans {
		unitStagings[pi] = plans[pi].staging
	}
	if err := validateCrossUnitStaging(unitStagings); err != nil {
		return nil, err
	}

	// Resolve, verify, and pin all non-overridden OCI plugins in `pb.lock` BEFORE any plugin runs (`REQ-codegen-oci-verify`).
	var acquirer *fetch.Acquirer
	resolvedByRef := make(map[string]*fetch.ResolvedOCIPlugin, len(neededOCIRefs))
	var pinnedList []config.PluginPin

	existingLock, onDiskLockBytes, hasDiskLock, err := readProjectLock(world, opts.Overlay, opts.Locked)
	if err != nil {
		return nil, err
	}
	// Re-evaluate existing locked plugin pins against active trust policy (`REQ-trust-no-downgrade`).
	// When unlocked, skip unreferenced pins so explicit `allow-unsigned` cross-tag transitions are
	// governed by `VerifyPluginPinRatchet` rather than failing on superseded tags.
	if existingLock != nil {
		for _, pin := range existingLock.Plugins {
			if _, overridden := loadedOverrides[pin.Ref]; overridden {
				continue
			}
			if !opts.Locked && !seenOCIRef[pin.Ref] {
				continue
			}
			if err := fetch.VerifyLockedPluginPin(effTrust, pin); err != nil {
				return nil, err
			}
		}
	}

	if len(neededOCIRefs) > 0 {
		acquirer, err = fetch.NewAcquirer(fetch.AcquirerOptions{
			CacheDir:    cacheDir,
			PullPolicy:  pullPolicy,
			TrustConfig: effTrust,
			TrustedRoot: tr,
			Transport:   opts.OCITransport,
			Auth:        opts.OCIAuth,
			HostOS:      hostOS,
			HostArch:    hostArch,
			Getenv:      getenv,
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
			if rErr := fetch.VerifyPluginPinRatchet(effTrust, existingLock, res.Pin, false); rErr != nil {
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

	readOnly := opts.Check || opts.Diff
	if err := syncGenerateLockfile(world, opts.ConfigOverride, loadedOverrides, existingLock, onDiskLockBytes, hasDiskLock, pinnedList, opts.Locked, opts.UpdateLock && !readOnly); err != nil {
		return nil, err
	}

	sbRunner := opts.sandboxRunner
	if sbRunner == nil {
		sbRunner = &sandboxRunner{}
	}
	containerLookPath := func(file string) (string, error) {
		return lookupExecutableInPath(file, getenv("PATH"))
	}
	dockerRunner := opts.dockerRunner
	if dockerRunner == nil {
		dockerRunner = &containerRunner{Engine: runnerDocker, LookPath: containerLookPath}
	}
	podmanRunner := opts.podmanRunner
	if podmanRunner == nil {
		podmanRunner = &containerRunner{Engine: runnerPodman, LookPath: containerLookPath}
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
				opts.limits,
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
			if err := plans[pi].staging.recordPluginResponseWithFiles(ti, task.label, task.req, task.filesToGenerate, res.Stdout); err != nil {
				return nil, err
			}
		}
	}

	// Validate cross-unit output uniqueness & case-folding BEFORE checking or committing any unit (`REQ-codegen-atomic-output`).
	if err := validateCrossUnitOutputs(unitStagings); err != nil {
		return nil, err
	}

	if readOnly {
		driftsPerUnit, cErr := checkAllStagings(unitStagings)
		if cErr != nil {
			return nil, cErr
		}
		workDir := world.WorkingDir
		if workDir == "" {
			workDir = opts.WorkingDir
		}
		displayBase := selectDriftDisplayBase(plans, canonicalEvalDir(workDir), canonicalEvalDir(world.RootDir))
		var allDrifts []OutputDrift
		for pi, drifts := range driftsPerUnit {
			for _, d := range drifts {
				if d.AbsPath == "" {
					d.AbsPath = filepath.ToSlash(filepath.Join(plans[pi].staging.baseDir, filepath.FromSlash(d.Path)))
				}
				d.Path = displayDriftPath(displayBase, plans[pi].staging.baseDir, d.Path)
				allDrifts = append(allDrifts, d)
			}
		}
		slices.SortFunc(allDrifts, func(a, b OutputDrift) int {
			if c := strings.Compare(a.Path, b.Path); c != 0 {
				return c
			}
			return strings.Compare(a.AbsPath, b.AbsPath)
		})
		rep := &GenerateReport{
			Drifts:     allDrifts,
			Pinned:     pinnedList,
			PluginRuns: totalRuns,
		}
		if opts.Check && len(allDrifts) > 0 {
			return rep, ErrDrift
		}
		return rep, nil
	}

	// Commit all staged output trees atomically ONLY AFTER every plugin across every unit succeeded (`REQ-codegen-atomic-output`).
	writtenPerUnit, cErr := commitAllStagings(unitStagings)
	if cErr != nil {
		return nil, cErr
	}
	var allWritten []string
	for pi, written := range writtenPerUnit {
		for _, w := range written {
			if multipleBaseDirs && world.RootDir != "" {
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

func canonicalEvalDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	c := filepath.Clean(dir)
	if abs, err := filepath.Abs(c); err == nil {
		c = abs
	}
	if eval, err := config.EvalExistingPath(c); err == nil {
		c = eval
	}
	return c
}

func selectDriftDisplayBase(plans []preparedUnitPlan, evalWorkDir, evalRootDir string) string {
	if len(plans) == 0 {
		return ""
	}
	allInside := func(dir string) bool {
		if dir == "" {
			return false
		}
		for i := range plans {
			if !config.IsPathInsideOrEqual(plans[i].staging.baseDir, dir) {
				return false
			}
		}
		return true
	}
	if allInside(evalWorkDir) {
		return evalWorkDir
	}
	if allInside(evalRootDir) {
		return evalRootDir
	}
	single := plans[0].staging.baseDir
	for i := 1; i < len(plans); i++ {
		if plans[i].staging.baseDir != single {
			return ""
		}
	}
	return single
}

func displayDriftPath(displayBase, unitBaseDir, relSlash string) string {
	abs := filepath.Join(unitBaseDir, filepath.FromSlash(relSlash))
	if displayBase != "" {
		if rel, err := filepath.Rel(displayBase, abs); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(abs)
}

func executePluginTask(
	ctx context.Context,
	task preparedPluginTask,
	baseDir string,
	runnerMode runnerMode,
	minTier sandbox.Isolation,
	limits pluginLimits,
	hostOS, hostArch string,
	getenv func(string) string,
	acquirer *fetch.Acquirer,
	sbRunner *sandboxRunner,
	dockerRunner *containerRunner,
	podmanRunner *containerRunner,
) (*runResult, error) {
	// 1. `local` plugin command (`REQ-codegen-container-and-local`).
	if len(task.spec.Local) > 0 {
		return sbRunner.RunLocal(ctx, task.label, task.spec.Local, baseDir, minTier, limits, getenv, task.reqBytes)
	}

	// 2. `--plugin-override <ref>=<executable>` (`REQ-codegen-oci-verify`).
	if task.override != nil && task.override.Kind == overrideExecutable {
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
	materialize := func(osName, arch string, exportRootfs bool) (*fetch.AcquiredOCIImage, error) {
		if task.override != nil {
			return task.override.Materialize(ctx, osName, arch, exportRootfs)
		}
		return acquirer.MaterializeOCIPlugin(ctx, task.resolved, osName, arch, exportRootfs)
	}

	runOnContainer := func(eng *containerRunner) (*runResult, error) {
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

	runAutoContainerFallback := func(existingHeld *fetch.AcquiredOCIImage, nativeReason error) (*runResult, error) {
		for _, eng := range []*containerRunner{dockerRunner, podmanRunner} {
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
	case runnerDocker:
		return runOnContainer(dockerRunner)

	case runnerPodman:
		return runOnContainer(podmanRunner)

	case runnerNative:
		img, mErr := materialize(hostOS, hostArch, true)
		if mErr != nil {
			return nil, mErr
		}
		defer func() { _ = img.Release(context.WithoutCancel(ctx)) }()
		return sbRunner.RunOCI(ctx, img, minTier, limits, task.reqBytes)

	case runnerAuto:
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
	rawJobs []string,
	allJobs bool,
	cliTargets []string,
) ([]generateUnit, error) {
	if allJobs && len(rawJobs) > 0 {
		return nil, fmt.Errorf("%w: --job and --all-jobs are mutually exclusive", ErrConfig)
	}
	var jobs []string
	if len(rawJobs) > 0 {
		jobs = make([]string, 0, len(rawJobs))
		seenJob := make(map[string]bool, len(rawJobs))
		for _, raw := range rawJobs {
			name := strings.TrimSpace(raw)
			if name == "" {
				return nil, fmt.Errorf("%w: --job name must not be empty", ErrConfig)
			}
			if seenJob[name] {
				return nil, fmt.Errorf("%w: duplicate --job %q", ErrConfig, name)
			}
			seenJob[name] = true
			jobs = append(jobs, name)
		}
	}

	type candidateManifest struct {
		baseDir        string
		manifest       *config.Manifest
		ownedRelDir    string
		hasOwnedRelDir bool
	}

	var candidates []candidateManifest
	scopeLabel := "active project"
	if override != nil {
		scopeLabel = "config override"
		dir := overrideDir
		if dir == "" {
			dir = world.WorkingDir
		}
		dirClean := filepath.Clean(dir)
		if abs, aErr := filepath.Abs(dirClean); aErr == nil {
			dirClean = abs
		}
		if eval, eErr := config.EvalExistingPath(dirClean); eErr == nil {
			dirClean = eval
		}
		var ownedRel string
		hasRel := false
		for _, s := range world.Sources {
			modClean := filepath.Clean(s.ModuleDir)
			if eval, eErr := config.EvalExistingPath(modClean); eErr == nil {
				modClean = eval
			}
			if s.IsOwned() && modClean == dirClean {
				ownedRel = s.RelDir
				hasRel = true
				break
			}
		}
		candidates = []candidateManifest{{
			baseDir:        dirClean,
			manifest:       override,
			ownedRelDir:    ownedRel,
			hasOwnedRelDir: hasRel,
		}}
	} else {
		if world.Mode == schema.ModeManifestFree {
			return nil, fmt.Errorf("%w: pb generate requires pb.yaml or --config <path>", ErrConfig)
		}
		for _, s := range world.Sources {
			if !s.IsOwned() {
				continue
			}
			if world.Mode == schema.ModeWorkspace && len(cliTargets) == 0 && world.ActiveMember != "." && s.RelDir != world.ActiveMember {
				continue
			}
			candidates = append(candidates, candidateManifest{
				baseDir:        s.ModuleDir,
				manifest:       s.Manifest,
				ownedRelDir:    s.RelDir,
				hasOwnedRelDir: true,
			})
		}
	}

	makeUnit := func(c candidateManifest, jobName string, job config.GenerateJob) generateUnit {
		return generateUnit{
			baseDir:        c.baseDir,
			jobName:        jobName,
			manifest:       c.manifest,
			job:            job,
			targets:        cliTargets,
			ownedRelDir:    c.ownedRelDir,
			hasOwnedRelDir: c.hasOwnedRelDir,
		}
	}

	var units []generateUnit
	switch {
	case allJobs:
		for _, c := range candidates {
			if c.manifest == nil || c.manifest.Generate == nil {
				continue
			}
			if len(c.manifest.Generate.Plugins) > 0 {
				units = append(units, makeUnit(c, "", c.manifest.Generate.GenerateJob))
			}
			for _, name := range slices.Sorted(maps.Keys(c.manifest.Generate.Jobs)) {
				j := c.manifest.Generate.Jobs[name]
				if len(j.Plugins) > 0 {
					units = append(units, makeUnit(c, name, j))
				}
			}
		}
		if len(units) == 0 {
			return nil, fmt.Errorf("%w: no generate plugins or jobs configured in %s", ErrConfig, scopeLabel)
		}

	case len(jobs) > 0:
		for _, jobName := range jobs {
			matched := false
			for _, c := range candidates {
				if c.manifest == nil || c.manifest.Generate == nil {
					continue
				}
				j, ok := c.manifest.Generate.Jobs[jobName]
				if !ok || len(j.Plugins) == 0 {
					continue
				}
				units = append(units, makeUnit(c, jobName, j))
				matched = true
			}
			if !matched {
				return nil, fmt.Errorf("%w: generate.jobs.%s is not defined in %s", ErrConfig, jobName, scopeLabel)
			}
		}

	default:
		for _, c := range candidates {
			if c.manifest == nil || c.manifest.Generate == nil || len(c.manifest.Generate.Plugins) == 0 {
				continue
			}
			units = append(units, makeUnit(c, "", c.manifest.Generate.GenerateJob))
		}
		if len(units) == 0 {
			return nil, fmt.Errorf("%w: no generate.plugins configured in %s", ErrConfig, scopeLabel)
		}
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
		if s.IsOwned() && s.ModuleDir != "" && s.Manifest != nil {
			appendManifestInputGuards(s.ModuleDir, s.Manifest, &resRoots, &subtreeRoots, &protectedFiles)
		}
	}
	return resRoots, subtreeRoots, protectedFiles
}

func appendManifestInputGuards(baseDir string, m *config.Manifest, resRoots, subtreeRoots, protectedFiles *[]string) {
	if m == nil || baseDir == "" {
		return
	}
	cleanBase := filepath.Clean(baseDir)
	evalBase := cleanBase
	if e, err := config.EvalExistingPath(cleanBase); err == nil {
		evalBase = e
	}
	m.ForEachInputSpec(func(in config.InputSpec) {
		switch {
		case in.DescriptorSet != "":
			p := in.DescriptorSet
			if !filepath.IsAbs(p) {
				p = filepath.Join(cleanBase, filepath.FromSlash(p))
			}
			*protectedFiles = append(*protectedFiles, filepath.Clean(p))
		case in.Path != "":
			p := in.Path
			if !filepath.IsAbs(p) {
				p = filepath.Join(cleanBase, filepath.FromSlash(p))
			}
			cleanP := filepath.Clean(p)
			evalP := cleanP
			if e, err := config.EvalExistingPath(cleanP); err == nil {
				evalP = e
			}
			if cleanP == cleanBase || evalP == evalBase {
				*resRoots = append(*resRoots, cleanP)
				return
			}
			*protectedFiles = append(*protectedFiles, cleanP)
			if st, sErr := os.Stat(cleanP); sErr == nil && st.IsDir() {
				*subtreeRoots = append(*subtreeRoots, cleanP)
			}
		}
	})
}

func readProjectLock(world *schema.World, overlay *schema.Overlay, locked bool) (*config.LockFile, []byte, bool, error) {
	if world == nil || world.LockPath == "" {
		return nil, nil, false, nil
	}
	lf, raw, exists, err := schema.ReadProjectLock(world.LockPath, overlay, locked, false)
	if err != nil {
		return nil, raw, exists, err
	}
	if !exists {
		return world.Lock, nil, false, nil
	}
	return lf, raw, true, nil
}

func syncGenerateLockfile(
	world *schema.World,
	cfgOverride *config.Manifest,
	loadedOverrides map[string]*loadedOverride,
	existingLock *config.LockFile,
	onDiskRaw []byte,
	hasDiskLock bool,
	newPins []config.PluginPin,
	locked bool,
	updateLock bool,
) error {
	if world == nil || world.LockPath == "" {
		return nil
	}
	if !locked && (len(loadedOverrides) > 0 || cfgOverride != nil || world.HasConfigOverride()) {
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
	pruneStale := (updateLock || locked) &&
		cfgOverride == nil && !world.HasConfigOverride() && len(loadedOverrides) == 0 &&
		(world.Mode == schema.ModeStandalone || world.Mode == schema.ModeWorkspace)
	var declaredRefs map[string]bool
	var unresolvedRepos map[string]bool
	if pruneStale {
		declaredRefs = collectDeclaredOCIPluginRefs(world)
		if !locked {
			existingRefSet := make(map[string]bool, len(merged.Plugins))
			for _, p := range merged.Plugins {
				existingRefSet[p.Ref] = true
			}
			newRefSet := make(map[string]bool, len(newPins))
			for _, p := range newPins {
				newRefSet[p.Ref] = true
			}
			unresolvedRepos = make(map[string]bool)
			for dRef := range declaredRefs {
				if !newRefSet[dRef] && !existingRefSet[dRef] {
					unresolvedRepos[fetch.OCIRepositoryOf(dRef)] = true
				}
			}
		}
	}
	for _, p := range merged.Plugins {
		if pruneStale && !declaredRefs[p.Ref] && !unresolvedRepos[fetch.OCIRepositoryOf(p.Ref)] {
			continue
		}
		byRef[p.Ref] = p
	}
	for _, p := range newPins {
		byRef[p.Ref] = p
	}
	if locked && pruneStale {
		for _, dRef := range slices.Sorted(maps.Keys(declaredRefs)) {
			if _, ok := byRef[dRef]; !ok {
				return fmt.Errorf("%w: plugin %s is missing from %s", fetch.ErrLockedDrift, dRef, world.LockPath)
			}
		}
	}
	merged.Plugins = make([]config.PluginPin, 0, len(byRef))
	for _, k := range slices.Sorted(maps.Keys(byRef)) {
		merged.Plugins = append(merged.Plugins, byRef[k])
	}

	hasAnyLockEntries := len(merged.Modules) > 0 || len(merged.Rulesets) > 0 || len(merged.Plugins) > 0
	if !hasAnyLockEntries && !hasDiskLock {
		return nil
	}

	if locked {
		return fetch.CheckLockedBytes(world.LockPath, onDiskRaw, hasDiskLock, merged)
	}

	wantBytes, err := config.FormatLock(merged)
	if err != nil {
		return err
	}

	if updateLock && (!hasDiskLock || !bytes.Equal(onDiskRaw, wantBytes)) {
		if err := config.WriteAtomicRegularFile(world.LockPath, wantBytes, 0o644); err != nil {
			return err
		}
	}
	world.Lock = merged
	return nil
}

func collectDeclaredOCIPluginRefs(world *schema.World) map[string]bool {
	declared := make(map[string]bool)
	addManifest := func(m *config.Manifest) {
		if m == nil || m.Generate == nil {
			return
		}
		for _, pl := range m.Generate.Plugins {
			if pl.Ref != "" {
				declared[pl.Ref] = true
			}
		}
		for _, job := range m.Generate.Jobs {
			for _, pl := range job.Plugins {
				if pl.Ref != "" {
					declared[pl.Ref] = true
				}
			}
		}
	}
	if world != nil {
		for _, src := range world.Sources {
			if src.IsOwned() {
				addManifest(src.Manifest)
			}
		}
	}
	return declared
}
