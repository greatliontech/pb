package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/gen"
)

type jsonFinding struct {
	Rule      string `json:"rule"`
	Severity  string `json:"severity"`
	Message   string `json:"message"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	Column    int    `json:"column,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	EndColumn int    `json:"end_column,omitempty"`
	Base      bool   `json:"base,omitempty"`
}

func validateOutputFormat(outFormat string) error {
	if outFormat != "text" && outFormat != "json" {
		return fmt.Errorf("invalid --format %q (expected text or json)", outFormat)
	}
	return nil
}

func emitCheckReport(rep *check.Report, outFormat string, stdout, stderr io.Writer) error {
	if rep == nil {
		return nil
	}
	switch outFormat {
	case "", "text":
		for _, f := range rep.Findings {
			_, _ = fmt.Fprintln(stderr, f.String())
		}
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		for _, f := range rep.Findings {
			if err := enc.Encode(jsonFinding{
				Rule:      f.Rule,
				Severity:  string(f.Severity),
				Message:   f.Message,
				Path:      f.Path,
				Line:      f.Line,
				Column:    f.Column,
				EndLine:   f.EndLine,
				EndColumn: f.EndColumn,
				Base:      f.Base,
			}); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("invalid --format %q (expected text or json)", outFormat)
	}
	if check.Failing(rep.Findings) {
		return errSilentExit
	}
	return nil
}

func lintCmd(env *cliEnv) *cobra.Command {
	var fix, locked bool
	var outFormat, configPath string
	var includeDirs []string

	cmd := &cobra.Command{
		Use:   "lint [targets...]",
		Short: "Run parameterized CEL lint rules over .proto schemas",
		Long: `Evaluate configured top-level rulesets (local directories or external modules)
over the target .proto schemas. Zero rules run when no rulesets are imported.
Text findings are written to stderr (or NDJSON to stdout with --format json),
exiting 1 when any error-severity finding is reported. Pass --fix to apply
deterministic rule quick-fixes atomically in place.`,
		Example: `  # Lint the enclosing module or workspace
  pb lint

  # Apply deterministic quick-fixes and emit JSON findings in CI
  pb lint --fix
  pb lint --locked --format json`,
		ValidArgsFunction: completeWorkspaceTargets(env, []string{"proto"}),
		RunE: func(c *cobra.Command, args []string) error {
			if err := validateOutputFormat(outFormat); err != nil {
				return err
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, cfgOverride, cfgDir, err := mc.worldOptions(env, includeDirs, configPath, args, locked)
			if err != nil {
				return err
			}
			rep, err := check.Lint(c.Context(), check.LintOptions{
				WorkingDir:     mc.workDir,
				IncludeDirs:    includeDirs,
				Targets:        args,
				ConfigOverride: cfgOverride,
				ConfigDir:      cfgDir,
				Fix:            fix,
				Cache:          mc.cache,
				ClientOptions:  mc.clientOpts,
				TrustedRoot:    mc.trustedRoot,
				Locked:         locked,
				UpdateLock:     !locked && cfgOverride == nil,
				Getenv:         env.rawGetenv(),
			})
			if err != nil {
				return err
			}
			return emitCheckReport(rep, outFormat, c.OutOrStdout(), c.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&fix, "fix", false, "apply deterministic rule quick-fixes atomically in place")
	cmd.Flags().StringVar(&outFormat, "format", "text", "diagnostic output format: text | json")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	registerFormatFlagCompletion(cmd)
	registerWorldFlagCompletions(cmd)
	return cmd
}

func breakingCmd(env *cliEnv) *cobra.Command {
	var against, outFormat, configPath string
	var includeDirs []string
	var locked bool

	cmd := &cobra.Command{
		Use:   "breaking [targets...]",
		Short: "Detect breaking Protobuf schema changes against a baseline",
		Long: `Compare current .proto descriptors against a baseline schema (--against or
breaking.against in pb.yaml) using CEL breaking-change rulesets. Supported
baselines are local Git revisions (main, HEAD~1, v1.2.0), remote Git refs
(<https-or-ssh-url>.git#<ref>), remote module versions (<module-path>@<version>),
local directories, pre-compiled .binpb descriptor sets, and 'pinned' (the exact
version recorded in pb.lock).`,
		Example: `  # Check against the local main branch
  pb breaking --against main

  # Check against a remote repository tag in shallow CI clones
  pb breaking --locked --against https://github.com/acme/orders.git#v1.2.0`,
		ValidArgsFunction: completeWorkspaceTargets(env, []string{"proto"}),
		RunE: func(c *cobra.Command, args []string) error {
			if err := validateOutputFormat(outFormat); err != nil {
				return err
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, cfgOverride, cfgDir, err := mc.worldOptions(env, includeDirs, configPath, args, locked)
			if err != nil {
				return err
			}
			rep, err := check.Breaking(c.Context(), check.BreakingOptions{
				WorkingDir:     mc.workDir,
				IncludeDirs:    includeDirs,
				Targets:        args,
				Against:        against,
				ConfigOverride: cfgOverride,
				ConfigDir:      cfgDir,
				Cache:          mc.cache,
				ClientOptions:  mc.clientOpts,
				TrustedRoot:    mc.trustedRoot,
				Locked:         locked,
				UpdateLock:     !locked && cfgOverride == nil,
				Getenv:         env.rawGetenv(),
			})
			if err != nil {
				return err
			}
			return emitCheckReport(rep, outFormat, c.OutOrStdout(), c.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&against, "against", "", "baseline reference (git rev, dir, .binpb, <repo>.git#<ref>, <module>@<version>, or pinned)")
	cmd.Flags().StringVar(&outFormat, "format", "text", "diagnostic output format: text | json")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	registerAgainstFlagCompletion(cmd, env)
	registerFormatFlagCompletion(cmd)
	registerWorldFlagCompletions(cmd)
	return cmd
}

func checkCmd(env *cliEnv) *cobra.Command {
	var against, outFormat, configPath string
	var includeDirs []string
	var locked bool

	cmd := &cobra.Command{
		Use:   "check [targets...]",
		Short: "Run lint rules and (when --against or breaking.against is set) breaking-change checks",
		Long: `Run lint rules and, whenever --against or breaking.against in pb.yaml is
configured, breaking-change checks in a single unified pass.`,
		Example: `  # Run lint and configured breaking checks
  pb check

  # Gate CI with lockfile verification and explicit baseline
  pb check --locked --against origin/main`,
		ValidArgsFunction: completeWorkspaceTargets(env, []string{"proto"}),
		RunE: func(c *cobra.Command, args []string) error {
			if err := validateOutputFormat(outFormat); err != nil {
				return err
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, cfgOverride, cfgDir, err := mc.worldOptions(env, includeDirs, configPath, args, locked)
			if err != nil {
				return err
			}
			rep, err := check.Check(c.Context(), check.CheckOptions{
				WorkingDir:     mc.workDir,
				IncludeDirs:    includeDirs,
				Targets:        args,
				Against:        against,
				ConfigOverride: cfgOverride,
				ConfigDir:      cfgDir,
				Cache:          mc.cache,
				ClientOptions:  mc.clientOpts,
				TrustedRoot:    mc.trustedRoot,
				Locked:         locked,
				UpdateLock:     !locked && cfgOverride == nil,
				Getenv:         env.rawGetenv(),
			})
			if err != nil {
				return err
			}
			return emitCheckReport(rep, outFormat, c.OutOrStdout(), c.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&against, "against", "", "baseline reference for breaking checks")
	cmd.Flags().StringVar(&outFormat, "format", "text", "diagnostic output format: text | json")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	registerAgainstFlagCompletion(cmd, env)
	registerFormatFlagCompletion(cmd)
	registerWorldFlagCompletions(cmd)
	return cmd
}

func testCmd(env *cliEnv) *cobra.Command {
	var ruleIDs, includeDirs []string
	var configPath string
	var locked bool

	cmd := &cobra.Command{
		Use:   "test [targets...]",
		Short: "Run declarative *_test.proto and *.test.yaml rule suites",
		Long: `Discover and execute declarative *_test.proto inline-expectation fixtures and
*.test.yaml lint, breaking, parameter, and quick-fix test suites paired with
local *.rules.yaml files.`,
		Example: `  # Run all rule test suites in the module or workspace
  pb test

  # Run tests for a single rule ID inside rules/
  pb test --rule ENUM_ZERO_UNSPECIFIED ./rules`,
		ValidArgsFunction: completeWorkspaceTargets(env, []string{"proto", "yaml"}),
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, cfgOverride, cfgDir, err := mc.worldOptions(env, includeDirs, configPath, args, locked)
			if err != nil {
				return err
			}
			summary, runErr := check.RunTests(c.Context(), check.TestOptions{
				WorkingDir:     mc.workDir,
				IncludeDirs:    includeDirs,
				ConfigOverride: cfgOverride,
				ConfigDir:      cfgDir,
				Targets:        args,
				RuleIDs:        ruleIDs,
				Cache:          mc.cache,
				ClientOptions:  mc.clientOpts,
				TrustedRoot:    mc.trustedRoot,
				Locked:         locked,
				Getenv:         env.rawGetenv(),
			})
			if runErr != nil {
				if summary != nil && errors.Is(runErr, check.ErrTestFailure) {
					_, _ = fmt.Fprintln(c.ErrOrStderr(), runErr.Error())
					return errSilentExit
				}
				return runErr
			}
			_, _ = fmt.Fprintf(c.OutOrStdout(), "ok\t%d passed\n", summary.Passed)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&ruleIDs, "rule", nil, "filter execution to specific rule ID (repeatable)")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	_ = cmd.RegisterFlagCompletionFunc("rule", completeTestRule(env))
	registerWorldFlagCompletions(cmd)
	return cmd
}

func generateCmd(env *cliEnv) *cobra.Command {
	var outFormat, runnerFlag, pullFlag, configPath string
	var jobs, overrides, includeDirs []string
	var allJobs, checkFlag, diffFlag, locked bool

	cmd := &cobra.Command{
		Use:   "generate [targets...]",
		Short: "Run sandboxed OCI or local code-generation plugins",
		Long: `Compile configured generation inputs, apply declarative and CEL file-option
overrides, verify OCI plugin digests and provenance against pb.lock and trust
policy, execute plugins inside an isolated networkless OS sandbox (or container
fallback), splice insertion points, and commit generated files atomically.
Pass --job <name> (repeatable) to run specific generate.jobs.<name> recipes in
flag order, or --all-jobs (mutually exclusive with --job) to run the default
generate recipe (when plugins is non-empty) followed by all generate.jobs.* in
lexical order. Pass --check or -d/--diff to compare staged outputs against disk
without writing output files or modifying pb.lock (optionally with --format json
for machine-readable NDJSON drift records).`,
		Example: `  # Run the default generate recipe in pb.yaml
  pb generate

  # Verify committed generated files match disk and print unified diffs in CI
  pb generate --check -d --locked

  # Emit machine-readable NDJSON drift records with unified diffs in CI
  pb generate --check -d --format json --locked

  # Run one or more named jobs under strict CI lockfile and offline cache enforcement
  pb generate --job go --job ts --locked --plugin-pull never

  # Run default generate (if plugins is non-empty) and every named job in lexical order
  pb generate --all-jobs --locked

  # Test a local plugin build without modifying pb.lock
  pb generate --plugin-override ghcr.io/acme/protoc-gen-go:v1.0.0=./bin/protoc-gen-go`,
		ValidArgsFunction: completeWorkspaceTargets(env, []string{"proto"}),
		RunE: func(c *cobra.Command, args []string) error {
			if err := validateOutputFormat(outFormat); err != nil {
				return err
			}
			if outFormat == "json" && !checkFlag && !diffFlag {
				return fmt.Errorf("--format json requires --check or --diff")
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, cfgOverride, cfgDir, err := mc.worldOptions(env, includeDirs, configPath, args, locked)
			if err != nil {
				return err
			}

			overrideMap := make(map[string]string, len(overrides))
			for _, raw := range overrides {
				ref, target, ok := strings.Cut(raw, "=")
				ref = strings.TrimSpace(ref)
				target = strings.TrimSpace(target)
				if !ok || ref == "" || target == "" {
					return fmt.Errorf("invalid --plugin-override %q (expected <ref>=<executable-or-oci-layout>)", raw)
				}
				if _, dup := overrideMap[ref]; dup {
					return fmt.Errorf("duplicate --plugin-override for %q", ref)
				}
				resolvedTarget := target
				if strings.ContainsAny(target, `/\`) && !filepath.IsAbs(target) {
					resolvedTarget = filepath.Join(mc.workDir, target)
				}
				overrideMap[ref] = resolvedTarget
			}

			rep, err := gen.Generate(c.Context(), gen.GenerateOptions{
				WorkingDir:      mc.workDir,
				IncludeDirs:     includeDirs,
				Targets:         args,
				Jobs:            jobs,
				AllJobs:         allJobs,
				ConfigOverride:  cfgOverride,
				ConfigDir:       cfgDir,
				PluginOverrides: overrideMap,
				RunnerFlag:      runnerFlag,
				RunnerFlagSet:   c.Flags().Changed("runner"),
				PluginPullFlag:  pullFlag,
				PluginPullSet:   c.Flags().Changed("plugin-pull"),
				MachineSettings: mc.ms,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				ClientOptions:   mc.clientOpts,
				TrustedRoot:     mc.trustedRoot,
				OCITransport:    env.ociTransport,
				Getenv:          env.rawGetenv(),
				Locked:          locked,
				UpdateLock:      !locked && cfgOverride == nil && !checkFlag && !diffFlag,
				Check:           checkFlag,
				Diff:            diffFlag,
			})
			if err != nil && !errors.Is(err, gen.ErrDrift) {
				return err
			}
			if rep != nil && len(rep.Drifts) > 0 {
				if outFormat == "json" {
					if wErr := gen.FormatDriftJSON(c.OutOrStdout(), rep.Drifts, diffFlag); wErr != nil {
						return wErr
					}
				} else if diffFlag {
					if wErr := gen.FormatDriftDiff(c.OutOrStdout(), rep.Drifts); wErr != nil {
						return wErr
					}
				} else if checkFlag {
					if wErr := gen.FormatDriftSummary(c.OutOrStdout(), rep.Drifts); wErr != nil {
						return wErr
					}
				}
			}
			return err
		},
	}
	cmd.Flags().StringArrayVar(&jobs, "job", nil, "named job from generate.jobs.<name> (repeatable; mutually exclusive with --all-jobs)")
	cmd.Flags().BoolVar(&allJobs, "all-jobs", false, "run default generate (when plugins non-empty) and all generate.jobs.* in lexical order (mutually exclusive with --job)")
	cmd.Flags().BoolVar(&checkFlag, "check", false, "verify generated files match disk without writing (exit 1 on drift)")
	cmd.Flags().BoolVarP(&diffFlag, "diff", "d", false, "print unified diffs of generated output changes without writing")
	cmd.Flags().StringVar(&outFormat, "format", "text", "drift output format (with --check or -d/--diff): text | json")
	cmd.Flags().StringArrayVar(&overrides, "plugin-override", nil, "<ref>=<executable-or-oci-layout> development override (repeatable)")
	cmd.Flags().StringVar(&runnerFlag, "runner", "", "execution runner: auto | native | docker | podman")
	cmd.Flags().StringVar(&pullFlag, "plugin-pull", "", "OCI plugin pull policy: if-not-present | always | never")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	_ = cmd.RegisterFlagCompletionFunc("job", completeGenerateJob(env))
	_ = cmd.RegisterFlagCompletionFunc("plugin-override", completeGeneratePluginOverride(env))
	_ = cmd.RegisterFlagCompletionFunc("runner", staticCompletionFunc(runnerCompletions))
	_ = cmd.RegisterFlagCompletionFunc("plugin-pull", staticCompletionFunc(pluginPullCompletions))
	_ = cmd.RegisterFlagCompletionFunc("format", staticCompletionFunc(generateFormatCompletions))
	registerWorldFlagCompletions(cmd)
	return cmd
}

func pluginCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plugin",
		Short: "Build and publish reproducible multi-platform OCI plugin images",
		Long: `Build bit-for-bit reproducible multi-platform OCI plugin image indexes without a
container daemon and publish them to OCI registries with immutable tag protection.`,
		Example: `  pb plugin build --out ./dist/oci --entrypoint /protoc-gen-acme \
    --platform linux/amd64=./dist/linux_amd64 --platform darwin/arm64=./dist/darwin_arm64
  pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from ./dist/oci`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE:              helpOnlyRunE,
	}
	cmd.AddCommand(pluginBuildCmd(env), pluginPushCmd(env))
	return cmd
}

func parsePlatformMapFlags(wd string, rawPlats, rawBases []string, resolvePaths bool) (map[string]string, map[string]string, string, error) {
	plats := make(map[string]string, len(rawPlats))
	for _, raw := range rawPlats {
		plat, val, err := gen.ParsePlatformFlag(raw)
		if err != nil {
			return nil, nil, "", err
		}
		if _, dup := plats[plat]; dup {
			return nil, nil, "", fmt.Errorf("duplicate --platform %q", plat)
		}
		if resolvePaths && !filepath.IsAbs(val) {
			val = filepath.Join(wd, val)
		}
		plats[plat] = val
	}
	bases := make(map[string]string, len(rawBases))
	var defaultBase string
	for _, raw := range rawBases {
		plat, val, err := gen.ParseBaseFlag(raw)
		if err != nil {
			return nil, nil, "", err
		}
		if plat == "" {
			if defaultBase != "" {
				return nil, nil, "", fmt.Errorf("duplicate default --base")
			}
			defaultBase = val
			continue
		}
		if _, dup := bases[plat]; dup {
			return nil, nil, "", fmt.Errorf("duplicate --base %q", plat)
		}
		bases[plat] = val
	}
	return plats, bases, defaultBase, nil
}

func pluginBuildCmd(env *cliEnv) *cobra.Command {
	var outDir string
	var entrypoint, executables, rawPlatforms, rawBases []string

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build a reproducible multi-platform OCI Image Layout directory",
		Long: `Assemble per-platform rootfs directories (and optional digest-pinned --base
images or multi-platform indexes) into a bit-for-bit reproducible multi-platform
OCI Image Layout at --out <dir> without a container daemon, printing the sha256
index digest.

The first --entrypoint argument must exist as a regular file inside every
--platform directory and is marked 0755 executable automatically (use --executable
only for additional helper binaries). Each --base preserves all base layers intact
beneath the appended plugin layer. Pass --base <repo>@sha256:<hex> once to apply
a multi-platform index to every platform, or --base <os>/<arch>=<repo>@sha256:<hex>
to set or override a specific platform.`,
		Example: `  pb plugin build --out ./dist/oci \
    --entrypoint /protoc-gen-acme \
    --platform linux/amd64=./dist/linux_amd64 \
    --platform darwin/arm64=./dist/darwin_arm64

  # Layer all platforms atop one multi-platform base index digest
  pb plugin build --out ./dist/oci \
    --entrypoint /protoc-gen-acme \
    --platform linux/amd64=./dist/linux_amd64 \
    --platform linux/arm64=./dist/linux_arm64 \
    --base gcr.io/distroless/cc-debian13@sha256:<hex>`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return err
			}
			out := outDir
			if out != "" && !filepath.IsAbs(out) {
				out = filepath.Join(wd, out)
			}
			plats, bases, defaultBase, err := parsePlatformMapFlags(wd, rawPlatforms, rawBases, true)
			if err != nil {
				return err
			}
			built, err := gen.BuildPlugin(c.Context(), gen.BuildPluginOptions{
				OutDir:      out,
				Entrypoint:  entrypoint,
				Executables: executables,
				Platforms:   plats,
				Bases:       bases,
				DefaultBase: defaultBase,
				Transport:   env.ociTransport,
				Getenv:      env.rawGetenv(),
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(c.OutOrStdout(), built.Digest.String())
			return err
		},
	}
	cmd.Flags().StringVar(&outDir, "out", "", "destination directory for OCI Image Layout (required)")
	cmd.Flags().StringArrayVar(&entrypoint, "entrypoint", nil, "plugin container entrypoint argument (repeatable, with entrypoint[0] marked 0755 automatically)")
	cmd.Flags().StringArrayVar(&executables, "executable", nil, "additional rootfs path marked 0755 executable, e.g. /bin/helper or bin/helper (repeatable)")
	cmd.Flags().StringArrayVar(&rawPlatforms, "platform", nil, "<os>/<arch>=<rootfs-dir> platform entry (repeatable)")
	cmd.Flags().StringArrayVar(&rawBases, "base", nil, "[<os>/<arch>=]<repo>@sha256:<hex> optional digest-pinned base image or multi-platform index (repeatable)")
	_ = cmd.MarkFlagRequired("out")
	_ = cmd.MarkFlagDirname("out")
	registerPlatformFlagCompletions(cmd, env)
	return cmd
}

func pluginPushCmd(env *cliEnv) *cobra.Command {
	var fromDir string
	var entrypoint, executables, rawPlatforms, rawBases []string
	var force bool

	cmd := &cobra.Command{
		Use:   "push <ref>",
		Short: "Build and push (or push --from layout) a multi-platform OCI plugin image",
		Long: `Build and push a multi-platform OCI plugin image index (or push an existing OCI
Image Layout directory built by 'pb plugin build' via --from) to <registry>/<repo>:<tag>,
authenticating via Docker/Podman/OCI credential helpers and refusing to overwrite
an existing tag pointing to a different digest unless --force is given.

When building inline, entrypoint[0] must exist inside every --platform tree and is
marked 0755 executable automatically. --base accepts either an unprefixed default
<repo>@sha256:<hex> or per-platform <os>/<arch>=<repo>@sha256:<hex> overrides.`,
		Example: `  # Push a pre-built OCI Image Layout directory
  pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from ./dist/oci

  # Build and push in one step
  pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 \
    --entrypoint /protoc-gen-acme \
    --platform linux/amd64=./dist/linux_amd64`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completePluginPushRef(env),
		RunE: func(c *cobra.Command, args []string) error {
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return err
			}
			from := fromDir
			if from != "" && !filepath.IsAbs(from) {
				from = filepath.Join(wd, from)
			}
			var plats, bases map[string]string
			var defaultBase string
			if len(rawPlatforms) > 0 || len(rawBases) > 0 {
				plats, bases, defaultBase, err = parsePlatformMapFlags(wd, rawPlatforms, rawBases, true)
				if err != nil {
					return err
				}
			}
			published, err := gen.PushPlugin(c.Context(), gen.PushPluginOptions{
				Reference:   args[0],
				FromDir:     from,
				Entrypoint:  entrypoint,
				Executables: executables,
				Platforms:   plats,
				Bases:       bases,
				DefaultBase: defaultBase,
				Force:       force,
				Transport:   env.ociTransport,
				Getenv:      env.rawGetenv(),
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(c.OutOrStdout(), "%s@%s\n", published.Reference, published.Digest.String())
			return err
		},
	}
	cmd.Flags().StringVar(&fromDir, "from", "", "existing OCI Image Layout directory built by `pb plugin build`")
	cmd.Flags().StringArrayVar(&entrypoint, "entrypoint", nil, "plugin container entrypoint argument (repeatable, with entrypoint[0] marked 0755 automatically)")
	cmd.Flags().StringArrayVar(&executables, "executable", nil, "additional rootfs path marked 0755 executable, e.g. /bin/helper or bin/helper (repeatable)")
	cmd.Flags().StringArrayVar(&rawPlatforms, "platform", nil, "<os>/<arch>=<rootfs-dir> platform entry (repeatable)")
	cmd.Flags().StringArrayVar(&rawBases, "base", nil, "[<os>/<arch>=]<repo>@sha256:<hex> optional digest-pinned base image or multi-platform index (repeatable)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing remote tag even when pointing to a different digest")
	_ = cmd.MarkFlagDirname("from")
	registerPlatformFlagCompletions(cmd, env)
	return cmd
}
