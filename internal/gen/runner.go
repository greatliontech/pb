package gen

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/greatliontech/ocifs"
	"github.com/greatliontech/sandbox"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
)

// runnerMode names the configured plugin execution substrate (`REQ-codegen-sandbox-runner`).
type runnerMode string

const (
	runnerAuto   runnerMode = "auto"
	runnerNative runnerMode = "native"
	runnerDocker runnerMode = "docker"
	runnerPodman runnerMode = "podman"
)

// parseRunnerMode validates a runner mode string (`auto`, `native`, `docker`, or `podman`).
func parseRunnerMode(raw string) (runnerMode, error) {
	switch runnerMode(raw) {
	case "", runnerAuto:
		return runnerAuto, nil
	case runnerNative, runnerDocker, runnerPodman:
		return runnerMode(raw), nil
	default:
		return "", fmt.Errorf("%w: invalid runner %q (want auto, native, docker, or podman)", ErrConfig, raw)
	}
}

// resolveRunnerMode resolves `--runner > PBRUNNER > config.yaml runner > auto` (`REQ-codegen-sandbox-runner`).
func resolveRunnerMode(ms *config.MachineSettings, flagVal string, flagSet bool) (runnerMode, error) {
	if ms == nil {
		if flagSet {
			return parseRunnerMode(flagVal)
		}
		return runnerAuto, nil
	}
	res, err := ms.Resolve(config.KeyRunner, flagVal, flagSet)
	if err != nil {
		return "", err
	}
	return parseRunnerMode(res.Value)
}

// parseMinTier resolves `trust.min_tier` (`""` or `"OS"` -> `sandbox.OS`,
// `"Strong"` -> `sandbox.Strong`) (`REQ-codegen-sandbox-runner`).
func parseMinTier(tc *config.TrustConfig) (sandbox.Isolation, error) {
	if tc == nil || tc.MinTier == "" || tc.MinTier == "OS" {
		return sandbox.OS, nil
	}
	if tc.MinTier == "Strong" {
		return sandbox.Strong, nil
	}
	return sandbox.None, fmt.Errorf("%w: invalid trust.min_tier %q (want OS or Strong)", fetch.ErrTrustPolicy, tc.MinTier)
}

// pluginLimits bounds wall-clock time, memory, CPU time, and process/thread
// count for every plugin invocation (`REQ-codegen-sandbox-runner`).
type pluginLimits struct {
	Timeout     time.Duration
	MemoryBytes uint64
	CPUSeconds  uint64
	MaxProcs    uint64
}

// defaultPluginLimits returns pb's default per-plugin resource bounds.
func defaultPluginLimits() pluginLimits {
	return pluginLimits{
		Timeout:     2 * time.Minute,
		MemoryBytes: 2 << 30, // 2 GiB
		CPUSeconds:  120,
		MaxProcs:    256,
	}
}

func (l pluginLimits) withDefaults() pluginLimits {
	def := defaultPluginLimits()
	if l.Timeout <= 0 {
		l.Timeout = def.Timeout
	}
	if l.MemoryBytes == 0 {
		l.MemoryBytes = def.MemoryBytes
	}
	if l.CPUSeconds == 0 {
		l.CPUSeconds = def.CPUSeconds
	}
	if l.MaxProcs == 0 {
		l.MaxProcs = def.MaxProcs
	}
	return l
}

// ErrBoundExceeded classifies plugin termination due to timeout, memory, CPU, or PID bounds.
var ErrBoundExceeded = errors.New("plugin resource bound exceeded")

// runResult captures raw `CodeGeneratorResponse` stdout, stderr, and reported isolation facts.
type runResult struct {
	Stdout   []byte
	Stderr   []byte
	Runner   string // "native", "docker", or "podman"
	Tier     sandbox.Isolation
	ExitCode int
}

// --- Native `sandbox` Runner (`REQ-codegen-sandbox-runner`, `REQ-codegen-container-and-local`) ---

const sandboxPluginHostname = "pb-plugin"

// sandboxRunner executes `oci` rootfs exports and `local` commands inside
// `github.com/greatliontech/sandbox` across `{linux, darwin, windows} x {amd64, arm64}`.
type sandboxRunner struct {
	Create func(sandbox.Spec) (sandbox.Sandbox, error)
	Reach  func(context.Context, sandbox.Spec) (sandbox.Isolation, []string, error)
}

func (r *sandboxRunner) create(spec sandbox.Spec) (sandbox.Sandbox, error) {
	if r != nil && r.Create != nil {
		return r.Create(spec)
	}
	return sandbox.New(spec)
}

func (r *sandboxRunner) reach(ctx context.Context, spec sandbox.Spec) (sandbox.Isolation, []string, error) {
	if r != nil && r.Reach != nil {
		return r.Reach(ctx, spec)
	}
	return sandbox.Reach(ctx, spec)
}

// RunOCI executes an exported, verified OCI plugin rootfs inside `sandbox`
// (`REQ-codegen-sandbox-runner`).
func (r *sandboxRunner) RunOCI(
	ctx context.Context,
	img *fetch.AcquiredOCIImage,
	minTier sandbox.Isolation,
	limits pluginLimits,
	stdin []byte,
) (*runResult, error) {
	if img == nil || img.Rootfs == "" {
		return nil, fmt.Errorf("%w: missing verified OCI rootfs", ErrRunner)
	}
	limits = limits.withDefaults()

	reached, _, err := r.reach(ctx, sandbox.Spec{})
	if err != nil {
		return nil, fmt.Errorf("%w: probing sandbox tier: %w", ErrRunner, err)
	}

	env := make([]string, len(img.Env))
	copy(env, img.Env)

	var stdout, stderr bytes.Buffer
	spec := sandbox.Spec{
		Exec:    img.Argv[0],
		Args:    slices.Clone(img.Argv[1:]),
		Env:     env, // explicit non-nil slice: zero ambient host env variables leak
		WorkDir: img.WorkDir,
		Root:    img.Rootfs,
		Network: false,
		Limits: sandbox.Limits{
			MemoryBytes: limits.MemoryBytes,
			CPUSeconds:  limits.CPUSeconds,
			MaxProcs:    limits.MaxProcs,
		},
		MinTier: minTier,
		Stdin:   bytes.NewReader(stdin),
		Stdout:  &stdout,
		Stderr:  &stderr,
	}
	if reached == sandbox.Strong {
		spec.Hostname = sandboxPluginHostname
	}

	return r.execSandbox(ctx, img.Ref, spec, minTier, limits, &stdout, &stderr)
}

// RunLocal executes a `local` host plugin command or `--plugin-override`
// executable inside `sandbox` with network denied, ambient host environment
// scrubbed, an isolated empty working directory, and resource bounds enforced
// (`REQ-codegen-sandbox-runner`, `REQ-codegen-container-and-local`).
func (r *sandboxRunner) RunLocal(
	ctx context.Context,
	label string,
	argv []string,
	baseDir string,
	minTier sandbox.Isolation,
	limits pluginLimits,
	getenv func(string) string,
	stdin []byte,
) (*runResult, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, fmt.Errorf("%w: empty local plugin command", ErrRunner)
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	limits = limits.withDefaults()

	exePath, err := resolveHostExecutable(argv[0], baseDir, getenv("PATH"))
	if err != nil {
		return nil, fmt.Errorf("%w: resolving %s: %v", ErrRunner, label, err)
	}

	workDir, err := os.MkdirTemp("", "pb-plugin-work-*")
	if err != nil {
		return nil, fmt.Errorf("%w: creating isolated workdir: %v", ErrRunner, err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	if eval, eErr := config.EvalExistingPath(workDir); eErr == nil {
		workDir = eval
	}

	env := scrubbedLocalEnv(runtime.GOOS, getenv, workDir)
	var stdout, stderr bytes.Buffer
	spec := sandbox.Spec{
		Exec:    exePath,
		Args:    slices.Clone(argv[1:]),
		Env:     env,
		WorkDir: workDir,
		Root:    "",
		Network: false,
		PathGrants: []sandbox.PathGrant{
			{Path: workDir, Access: sandbox.ReadWrite},
		},
		Limits: sandbox.Limits{
			MemoryBytes: limits.MemoryBytes,
			CPUSeconds:  limits.CPUSeconds,
			MaxProcs:    limits.MaxProcs,
		},
		MinTier: minTier,
		Stdin:   bytes.NewReader(stdin),
		Stdout:  &stdout,
		Stderr:  &stderr,
	}

	return r.execSandbox(ctx, label, spec, minTier, limits, &stdout, &stderr)
}

func (r *sandboxRunner) execSandbox(
	ctx context.Context,
	label string,
	spec sandbox.Spec,
	minTier sandbox.Isolation,
	limits pluginLimits,
	stdout, stderr *bytes.Buffer,
) (*runResult, error) {
	sb, err := r.create(spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrRunner, label, err)
	}

	runCtx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()

	if err := sb.Start(runCtx); err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: %s exceeded wall-clock timeout (%s): %w", ErrBoundExceeded, label, limits.Timeout, err)
		}
		return nil, fmt.Errorf("%w: starting %s: %w", ErrRunner, label, err)
	}
	defer func() { _ = sb.Destroy() }()

	es, waitErr := sb.Wait()
	if waitErr != nil && !(runCtx.Err() != nil && errors.Is(waitErr, runCtx.Err())) {
		return nil, fmt.Errorf("%w: waiting for %s: %w (stderr: %s)", ErrRunner, label, waitErr, excerptStderr(stderr.Bytes()))
	}

	st, stErr := sb.Stats()
	if stErr != nil {
		return nil, fmt.Errorf("%w: reading sandbox stats for %s: %w", ErrRunner, label, stErr)
	}
	tier := sb.Tier()
	if tier < minTier {
		return nil, fmt.Errorf("%w: sandbox achieved tier %s below required %s for %s", ErrRunner, tier, minTier, label)
	}

	if err := judgeSandboxOutcome(label, es, st, limits, runCtx.Err(), ctx.Err(), waitErr, stderr.Bytes()); err != nil {
		return nil, err
	}

	return &runResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		Runner:   string(runnerNative),
		Tier:     tier,
		ExitCode: es.Code,
	}, nil
}

func isSandboxKilled(es sandbox.ExitStatus) bool {
	return es.Code == sandbox.KillExitCode || es.Signaled
}

func judgeSandboxOutcome(
	label string,
	es sandbox.ExitStatus,
	st sandbox.Stats,
	limits pluginLimits,
	clockErr, parentErr, waitErr error,
	stderr []byte,
) error {
	killed := isSandboxKilled(es)
	if st.MemoryKills > 0 && (killed || (st.Accounting == sandbox.AccountingJobObject && es.Code != 0)) {
		return fmt.Errorf("%w: %s exceeded memory limit (%d bytes, %s)", ErrBoundExceeded, label, limits.MemoryBytes, st.Accounting)
	}
	if (st.ForksRefused > 0 && es.Code != 0) || (st.ProcessKills > 0 && killed) {
		return fmt.Errorf("%w: %s exceeded process/thread limit (%d, %s)", ErrBoundExceeded, label, limits.MaxProcs, st.Accounting)
	}
	if clockErr != nil && (killed || waitErr != nil) {
		if parentErr != nil {
			return fmt.Errorf("%w: %s cancelled: %w", ErrRunner, label, parentErr)
		}
		return fmt.Errorf("%w: %s exceeded wall-clock timeout (%s)", ErrBoundExceeded, label, limits.Timeout)
	}
	if st.CPUKills > 0 && killed {
		return fmt.Errorf("%w: %s exceeded CPU time limit (%ds, %s)", ErrBoundExceeded, label, limits.CPUSeconds, st.Accounting)
	}
	if killed {
		return fmt.Errorf("%w: %s terminated forcibly (exit %d, signal %v; stderr: %s)", ErrRunner, label, es.Code, es.Signal, excerptStderr(stderr))
	}
	if es.Code != 0 {
		return fmt.Errorf("%w: %s exited with code %d: %s", ErrRunner, label, es.Code, excerptStderr(stderr))
	}
	return nil
}

// verifyHostExecutableForOS checks that `p` exists, is a regular file (following symlinks),
// and is executable on Unix platforms, returning an absolute canonical path.
func verifyHostExecutableForOS(goos, p string) (string, error) {
	absPath, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(absPath)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return "", fmt.Errorf("%q is a directory, not an executable", p)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular executable file", p)
	}
	if goos != "windows" && fi.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%q is not executable", p)
	}
	if eval, eErr := config.EvalExistingPath(absPath); eErr == nil {
		return eval, nil
	}
	return filepath.Clean(absPath), nil
}

var windowsExecExts = []string{".exe", ".cmd", ".bat", ".com"}

func hasWindowsExecExt(p string) bool {
	return slices.Contains(windowsExecExts, strings.ToLower(filepath.Ext(p)))
}

func hostExecutableExts(goos, cmdName string) []string {
	if goos != "windows" {
		return []string{""}
	}
	if hasWindowsExecExt(cmdName) {
		return []string{""}
	}
	// Never match an extensionless (or dot-versioned) POSIX `#!/bin/sh` shim ahead of Windows executables.
	return windowsExecExts
}

// resolveHostExecutablePathForOS verifies `p` (probing Windows executable extensions
// first when `goos == "windows"` and `p` does not already end in one) and returns
// an absolute canonical path.
func resolveHostExecutablePathForOS(goos, p string) (string, error) {
	if goos == "windows" && !hasWindowsExecExt(p) {
		for _, ext := range windowsExecExts {
			if resolved, err := verifyHostExecutableForOS(goos, p+ext); err == nil {
				return resolved, nil
			}
		}
	}
	return verifyHostExecutableForOS(goos, p)
}

// lookupExecutableInPath searches strictly inside `pathEnv` (never falling back to
// ambient `os.Getenv("PATH")`) so caller-supplied `Getenv` overrides remain hermetic.
func lookupExecutableInPath(cmdName, pathEnv string) (string, error) {
	return lookupExecutableInPathForOS(runtime.GOOS, cmdName, pathEnv)
}

func lookupExecutableInPathForOS(goos, cmdName, pathEnv string) (string, error) {
	exts := hostExecutableExts(goos, cmdName)
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			cand := filepath.Join(dir, cmdName+ext)
			if resolved, err := verifyHostExecutableForOS(goos, cand); err == nil {
				return resolved, nil
			}
		}
	}
	return "", &exec.Error{Name: cmdName, Err: exec.ErrNotFound}
}

func resolveHostExecutable(cmdName, baseDir, pathEnv string) (string, error) {
	return resolveHostExecutableForOS(runtime.GOOS, cmdName, baseDir, pathEnv)
}

func resolveHostExecutableForOS(goos, cmdName, baseDir, pathEnv string) (string, error) {
	if strings.ContainsAny(cmdName, `/\`) {
		p := cmdName
		if !filepath.IsAbs(p) {
			if baseDir != "" {
				p = filepath.Join(baseDir, p)
			} else {
				abs, err := filepath.Abs(p)
				if err != nil {
					return "", err
				}
				p = abs
			}
		}
		return resolveHostExecutablePathForOS(goos, p)
	}
	return lookupExecutableInPathForOS(goos, cmdName, pathEnv)
}

// scrubbedLocalEnv returns a minimal non-nil environment slice for `local`
// plugins, stripping `$HOME`, `USERPROFILE`, SSH/cloud/registry credentials,
// and all ambient host variables (`REQ-codegen-sandbox-runner`).
func scrubbedLocalEnv(goos string, getenv func(string) string, scratchDir string) []string {
	var env []string
	addIfSafe := func(k, v string) {
		if v != "" && !strings.ContainsAny(v, "\n\r\x00") {
			env = append(env, k+"="+v)
		}
	}
	pathVal := getenv("PATH")
	if pathVal == "" && goos != "windows" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	addIfSafe("PATH", pathVal)
	addIfSafe("LANG", "C.UTF-8")
	addIfSafe("LC_ALL", "C.UTF-8")
	addIfSafe("TMPDIR", scratchDir)
	addIfSafe("TMP", scratchDir)
	addIfSafe("TEMP", scratchDir)
	if goos == "windows" {
		addIfSafe("SystemRoot", getenv("SystemRoot"))
		addIfSafe("WINDIR", getenv("WINDIR"))
		addIfSafe("ComSpec", getenv("ComSpec"))
		addIfSafe("PATHEXT", getenv("PATHEXT"))
	}
	return env
}

// --- Zero-SDK Container Subprocess Runner (`docker` / `podman`) (`REQ-codegen-container-and-local`) ---

// containerExecFunc executes one container CLI subprocess (`docker` or `podman`).
type containerExecFunc func(ctx context.Context, cli string, args []string, stdin io.Reader, stdout, stderr io.Writer) error

// containerRunner executes verified OCI plugin images via zero-SDK subprocess
// invocation of `docker` or `podman` (`REQ-codegen-container-and-local`).
type containerRunner struct {
	Engine   runnerMode // RunnerDocker or RunnerPodman
	CLI      string     // defaults to string(Engine)
	LookPath func(string) (string, error)
	Exec     containerExecFunc
}

type containerEngineInfo struct {
	cli  string
	arch string
	form ocifs.ArchiveForm
}

func (r *containerRunner) cliName() string {
	if r.CLI != "" {
		return r.CLI
	}
	if r.Engine == runnerPodman {
		return "podman"
	}
	return "docker"
}

func (r *containerRunner) lookPath(file string) (string, error) {
	if r.LookPath != nil {
		return r.LookPath(file)
	}
	return exec.LookPath(file)
}

func (r *containerRunner) runCLI(ctx context.Context, cli string, stdin io.Reader, args ...string) ([]byte, []byte, error) {
	var stdout, stderr bytes.Buffer
	execFn := r.Exec
	if execFn == nil {
		execFn = defaultContainerExec
	}
	err := execFn(ctx, cli, args, stdin, &stdout, &stderr)
	return stdout.Bytes(), stderr.Bytes(), err
}

func defaultContainerExec(ctx context.Context, cli string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, cli, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// Probe verifies that the container engine CLI is installed, reachable, runs
// Linux containers, and matches `wantArch` without silent CPU emulation.
func (r *containerRunner) Probe(ctx context.Context, wantArch string) (*containerEngineInfo, error) {
	cli, err := r.lookPath(r.cliName())
	if err != nil {
		return nil, fmt.Errorf("%s not found on PATH: %w", r.cliName(), err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var engOS, engArch string
	out, stderr, vErr := r.runCLI(probeCtx, cli, nil, "version", "--format", "{{.Server.Os}} {{.Server.Arch}}")
	if vErr == nil {
		_, _ = fmt.Sscan(string(out), &engOS, &engArch)
	}
	if (engOS == "" || engArch == "") && r.Engine == runnerPodman {
		// Daemonless rootless podman on Linux exposes host platform under `podman info`.
		infoOut, infoStderr, iErr := r.runCLI(probeCtx, cli, nil, "info", "--format", "{{.Host.Os}} {{.Host.Arch}}")
		if iErr != nil {
			return nil, fmt.Errorf("%s info failed: %w (%s)", r.cliName(), iErr, excerptStderr(infoStderr))
		}
		_, _ = fmt.Sscan(string(infoOut), &engOS, &engArch)
	} else if vErr != nil {
		return nil, fmt.Errorf("%s version failed: %w (%s)", r.cliName(), vErr, excerptStderr(stderr))
	}

	if engOS == "" || engArch == "" {
		return nil, fmt.Errorf("%s reported empty server platform (%q)", r.cliName(), strings.TrimSpace(string(out)))
	}
	if engOS != "linux" {
		return nil, fmt.Errorf("%s runs %s containers, want linux", r.cliName(), engOS)
	}
	if wantArch != "" && engArch != wantArch {
		return nil, fmt.Errorf("%s architecture %s does not match required %s (CPU emulation is forbidden)", r.cliName(), engArch, wantArch)
	}

	form := ocifs.DockerArchive
	if r.Engine != runnerPodman {
		if drvOut, _, dErr := r.runCLI(probeCtx, cli, nil, "info", "--format", "{{json .DriverStatus}}"); dErr == nil {
			var status [][]string
			if json.Unmarshal(drvOut, &status) == nil {
				for _, row := range status {
					if len(row) == 2 && row[0] == "driver-type" && strings.HasPrefix(row[1], "io.containerd.snapshotter.") {
						form = ocifs.OCILayout
						break
					}
				}
			}
		}
	}

	return &containerEngineInfo{
		cli:  cli,
		arch: engArch,
		form: form,
	}, nil
}

// RunOCI loads the verified `ocifs.Image` archive into `docker` or `podman`
// and runs the verified digest with `--network=none --read-only --cap-drop=ALL
// --security-opt=no-new-privileges` and resource bounds (`REQ-codegen-container-and-local`).
func (r *containerRunner) RunOCI(
	ctx context.Context,
	info *containerEngineInfo,
	img *fetch.AcquiredOCIImage,
	limits pluginLimits,
	stdin []byte,
) (*runResult, error) {
	if info == nil || img == nil || img.Image == nil {
		return nil, fmt.Errorf("%w: missing container engine info or verified image", ErrRunner)
	}
	limits = limits.withDefaults()

	var archBuf bytes.Buffer
	loadedHash, err := img.Image.Archive(ctx, &archBuf, info.form)
	if err != nil {
		return nil, fmt.Errorf("%w: archiving verified image %s: %v", ErrRunner, img.Ref, err)
	}
	imageID := loadedHash.String()

	if _, loadStderr, lErr := r.runCLI(ctx, info.cli, &archBuf, "load"); lErr != nil {
		return nil, fmt.Errorf("%w: %s load for %s: %v (%s)", ErrRunner, r.cliName(), img.Ref, lErr, excerptStderr(loadStderr))
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	containerName := "pb-plugin-" + hex.EncodeToString(rnd[:])

	cpus := max(1, int(limits.CPUSeconds/max(1, uint64(limits.Timeout.Seconds()))))
	args := []string{
		"run",
		"--rm",
		"-i",
		"--name", containerName,
		"--network=none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--memory=" + strconv.FormatUint(limits.MemoryBytes, 10),
		"--memory-swap=" + strconv.FormatUint(limits.MemoryBytes, 10),
		"--pids-limit=" + strconv.FormatUint(limits.MaxProcs, 10),
		"--cpus=" + strconv.Itoa(cpus),
		imageID,
	}

	runCtx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()
	defer func() {
		// Ensure no orphan container survives timeout or cancellation.
		cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cleanCancel()
		_, _, _ = r.runCLI(cleanCtx, info.cli, nil, "rm", "-f", "-v", containerName)
	}()

	stdout, stderr, runErr := r.runCLI(runCtx, info.cli, bytes.NewReader(stdin), args...)
	if runErr != nil {
		if runCtx.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("%w: %s exceeded wall-clock timeout (%s) on %s", ErrBoundExceeded, img.Ref, limits.Timeout, r.cliName())
		}
		return nil, fmt.Errorf("%w: %s run %s failed: %v (%s)", ErrRunner, r.cliName(), img.Ref, runErr, excerptStderr(stderr))
	}

	return &runResult{
		Stdout:   stdout,
		Stderr:   stderr,
		Runner:   string(r.Engine),
		Tier:     sandbox.Strong,
		ExitCode: 0,
	}, nil
}

// excerptStderr formats plugin or container stderr for error reporting, preserving
// up to 4096 bytes verbatim and otherwise keeping a UTF-8-safe head (~2048 bytes)
// and tail (~2048 bytes) separated by an omitted-byte count so both panic/error
// headers and final diagnostics survive truncation.
func excerptStderr(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "<empty stderr>"
	}
	const (
		maxLen  = 4096
		headMax = 2048
		tailMax = 2048
	)
	if len(s) <= maxLen {
		return s
	}
	headEnd := headMax
	for steps := 0; headEnd > 0 && !utf8.RuneStart(s[headEnd]) && steps < utf8.UTFMax-1; steps++ {
		headEnd--
	}
	if headEnd < len(s) && !utf8.RuneStart(s[headEnd]) {
		headEnd = headMax
	}
	tailStart := len(s) - tailMax
	for steps := 0; tailStart < len(s) && !utf8.RuneStart(s[tailStart]) && steps < utf8.UTFMax-1; steps++ {
		tailStart++
	}
	if tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart = len(s) - tailMax
	}
	if tailStart <= headEnd {
		return s
	}
	omitted := tailStart - headEnd
	unit := "bytes"
	if omitted == 1 {
		unit = "byte"
	}
	return fmt.Sprintf("%s\n... (%d %s omitted) ...\n%s", s[:headEnd], omitted, unit, s[tailStart:])
}
