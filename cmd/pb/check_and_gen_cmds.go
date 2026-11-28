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
	"github.com/greatliontech/pb/internal/schema"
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

func emitCheckReport(rep *check.Report, errFormat string, stdout, stderr io.Writer) error {
	if rep == nil {
		return nil
	}
	switch errFormat {
	case "", "text":
		for _, f := range rep.Findings {
			_, _ = fmt.Fprintln(stderr, f.String())
		}
	case "json":
		enc := json.NewEncoder(stdout)
		for _, f := range rep.Findings {
			_ = enc.Encode(jsonFinding{
				Rule:      f.Rule,
				Severity:  string(f.Severity),
				Message:   f.Message,
				Path:      f.Path,
				Line:      f.Line,
				Column:    f.Column,
				EndLine:   f.EndLine,
				EndColumn: f.EndColumn,
				Base:      f.Base,
			})
		}
	default:
		return fmt.Errorf("invalid --error-format %q (expected text or json)", errFormat)
	}
	if check.Failing(rep.Findings) {
		return errSilentExit
	}
	return nil
}

func lintCmd(env *cliEnv) *cobra.Command {
	var fix, locked bool
	var errFormat, configPath string
	var includeDirs []string

	cmd := &cobra.Command{
		Use:   "lint [targets...]",
		Short: "Run parameterized CEL lint rules over .proto schemas",
		RunE: func(c *cobra.Command, args []string) error {
			if errFormat != "" && errFormat != "text" && errFormat != "json" {
				return fmt.Errorf("invalid --error-format %q (expected text or json)", errFormat)
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			cfgOverride, cfgDir, err := loadConfigOverride(mc.workDir, configPath)
			if err != nil {
				return err
			}
			var world *schema.World
			if cfgOverride != nil && len(includeDirs) == 0 {
				wo := mc.worldOptions(nil, locked)
				wo.ForceManifestFree = true
				wo.Targets = args
				world, err = schema.LoadWorld(c.Context(), wo)
				if err != nil {
					return err
				}
			}
			rep, err := check.Lint(c.Context(), check.LintOptions{
				World:          world,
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
			})
			if err != nil {
				return err
			}
			return emitCheckReport(rep, errFormat, c.OutOrStdout(), c.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&fix, "fix", false, "apply deterministic rule quick-fixes atomically in place")
	cmd.Flags().StringVar(&errFormat, "error-format", "text", "diagnostic output format: text | json")
	cmd.Flags().StringArrayVarP(&includeDirs, "proto_path", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func breakingCmd(env *cliEnv) *cobra.Command {
	var against, errFormat, configPath string
	var includeDirs []string
	var locked bool

	cmd := &cobra.Command{
		Use:   "breaking [targets...]",
		Short: "Detect breaking Protobuf schema changes against a baseline",
		RunE: func(c *cobra.Command, args []string) error {
			if errFormat != "" && errFormat != "text" && errFormat != "json" {
				return fmt.Errorf("invalid --error-format %q (expected text or json)", errFormat)
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			cfgOverride, cfgDir, err := loadConfigOverride(mc.workDir, configPath)
			if err != nil {
				return err
			}
			var world *schema.World
			if cfgOverride != nil && len(includeDirs) == 0 {
				wo := mc.worldOptions(nil, locked)
				wo.ForceManifestFree = true
				wo.Targets = args
				world, err = schema.LoadWorld(c.Context(), wo)
				if err != nil {
					return err
				}
			}
			rep, err := check.Breaking(c.Context(), check.BreakingOptions{
				World:          world,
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
				Getenv:         env.envFunc(),
			})
			if err != nil {
				return err
			}
			return emitCheckReport(rep, errFormat, c.OutOrStdout(), c.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&against, "against", "", "baseline reference (git rev, dir, .binpb, <repo>.git#<ref>, or pinned)")
	cmd.Flags().StringVar(&errFormat, "error-format", "text", "diagnostic output format: text | json")
	cmd.Flags().StringArrayVarP(&includeDirs, "proto_path", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func checkCmd(env *cliEnv) *cobra.Command {
	var against, errFormat, configPath string
	var includeDirs []string
	var locked bool

	cmd := &cobra.Command{
		Use:   "check [targets...]",
		Short: "Run lint rules and (when --against or breaking.against is set) breaking-change checks",
		RunE: func(c *cobra.Command, args []string) error {
			if errFormat != "" && errFormat != "text" && errFormat != "json" {
				return fmt.Errorf("invalid --error-format %q (expected text or json)", errFormat)
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			cfgOverride, cfgDir, err := loadConfigOverride(mc.workDir, configPath)
			if err != nil {
				return err
			}
			var world *schema.World
			if cfgOverride != nil && len(includeDirs) == 0 {
				wo := mc.worldOptions(nil, locked)
				wo.ForceManifestFree = true
				wo.Targets = args
				world, err = schema.LoadWorld(c.Context(), wo)
				if err != nil {
					return err
				}
			}
			rep, err := check.Check(c.Context(), check.CheckOptions{
				World:          world,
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
				Getenv:         env.envFunc(),
			})
			if err != nil {
				return err
			}
			return emitCheckReport(rep, errFormat, c.OutOrStdout(), c.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&against, "against", "", "baseline reference for breaking checks")
	cmd.Flags().StringVar(&errFormat, "error-format", "text", "diagnostic output format: text | json")
	cmd.Flags().StringArrayVarP(&includeDirs, "proto_path", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func testCmd(env *cliEnv) *cobra.Command {
	var ruleIDs, includeDirs []string
	var configPath string
	var locked bool

	cmd := &cobra.Command{
		Use:   "test [targets...]",
		Short: "Run declarative *_test.proto and *.test.yaml rule suites",
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			cfgOverride, cfgDir, err := loadConfigOverride(mc.workDir, configPath)
			if err != nil {
				return err
			}
			summary, runErr := check.RunTests(c.Context(), check.TestOptions{
				WorkingDir:        mc.workDir,
				IncludeDirs:       includeDirs,
				ForceManifestFree: configPath != "" && len(includeDirs) == 0,
				ConfigOverride:    cfgOverride,
				ConfigDir:         cfgDir,
				Targets:           args,
				RuleIDs:           ruleIDs,
				Cache:             mc.cache,
				ClientOptions:     mc.clientOpts,
				TrustedRoot:       mc.trustedRoot,
				Locked:            locked,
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
	cmd.Flags().StringArrayVarP(&includeDirs, "proto_path", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func generateCmd(env *cliEnv) *cobra.Command {
	var job, runnerFlag, pullFlag, configPath string
	var overrides, includeDirs []string
	var locked bool

	cmd := &cobra.Command{
		Use:   "generate [targets...]",
		Short: "Run sandboxed OCI or local code-generation plugins",
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			cfgOverride, cfgDir, err := loadConfigOverride(mc.workDir, configPath)
			if err != nil {
				return err
			}

			overrideMap := make(map[string]string, len(overrides))
			for _, raw := range overrides {
				ref, target, ok := strings.Cut(raw, "=")
				if !ok || strings.TrimSpace(ref) == "" || strings.TrimSpace(target) == "" {
					return fmt.Errorf("invalid --plugin-override %q (expected <ref>=<executable-or-oci-layout>)", raw)
				}
				absTarget := target
				if !filepath.IsAbs(absTarget) {
					absTarget = filepath.Join(mc.workDir, absTarget)
				}
				overrideMap[strings.TrimSpace(ref)] = absTarget
			}

			var world *schema.World
			if cfgOverride != nil && len(includeDirs) == 0 {
				wo := mc.worldOptions(nil, locked)
				wo.ForceManifestFree = true
				wo.Targets = args
				world, err = schema.LoadWorld(c.Context(), wo)
				if err != nil {
					return err
				}
			}

			_, err = gen.Generate(c.Context(), gen.GenerateOptions{
				World:           world,
				WorkingDir:      mc.workDir,
				IncludeDirs:     includeDirs,
				Targets:         args,
				Job:             job,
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
				Getenv:          env.envFunc(),
				Locked:          locked,
				UpdateLock:      !locked && cfgOverride == nil,
			})
			return err
		},
	}
	cmd.Flags().StringVar(&job, "job", "", "named job from generate.jobs.<name>")
	cmd.Flags().StringArrayVar(&overrides, "plugin-override", nil, "<ref>=<executable-or-oci-layout> development override (repeatable)")
	cmd.Flags().StringVar(&runnerFlag, "runner", "", "execution runner: auto | native | docker | podman")
	cmd.Flags().StringVar(&pullFlag, "plugin-pull", "", "OCI plugin pull policy: if-not-present | always | never")
	cmd.Flags().StringArrayVarP(&includeDirs, "proto_path", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func pluginCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plugin",
		Short: "Build and publish reproducible multi-platform OCI plugin images",
	}
	cmd.AddCommand(pluginBuildCmd(env), pluginPushCmd(env))
	return cmd
}

func parsePlatformMapFlags(wd string, rawPlats, rawBases []string, resolvePaths bool) (map[string]string, map[string]string, error) {
	plats := make(map[string]string, len(rawPlats))
	for _, raw := range rawPlats {
		plat, val, err := gen.ParsePlatformFlag(raw)
		if err != nil {
			return nil, nil, err
		}
		if _, dup := plats[plat]; dup {
			return nil, nil, fmt.Errorf("duplicate --platform %q", plat)
		}
		if resolvePaths && !filepath.IsAbs(val) {
			val = filepath.Join(wd, val)
		}
		plats[plat] = val
	}
	bases := make(map[string]string, len(rawBases))
	for _, raw := range rawBases {
		plat, val, err := gen.ParsePlatformFlag(raw)
		if err != nil {
			return nil, nil, err
		}
		if _, dup := bases[plat]; dup {
			return nil, nil, fmt.Errorf("duplicate --base %q", plat)
		}
		bases[plat] = val
	}
	return plats, bases, nil
}

func pluginBuildCmd(env *cliEnv) *cobra.Command {
	var outDir string
	var entrypoint, executables, rawPlatforms, rawBases []string

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build a reproducible multi-platform OCI Image Layout directory",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return err
			}
			out := outDir
			if out != "" && !filepath.IsAbs(out) {
				out = filepath.Join(wd, out)
			}
			plats, bases, err := parsePlatformMapFlags(wd, rawPlatforms, rawBases, true)
			if err != nil {
				return err
			}
			built, err := gen.BuildPlugin(c.Context(), gen.BuildPluginOptions{
				OutDir:      out,
				Entrypoint:  entrypoint,
				Executables: executables,
				Platforms:   plats,
				Bases:       bases,
				Transport:   env.ociTransport,
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(c.OutOrStdout(), built.Digest.String())
			return err
		},
	}
	cmd.Flags().StringVar(&outDir, "out", "", "destination directory for OCI Image Layout (required)")
	cmd.Flags().StringArrayVar(&entrypoint, "entrypoint", nil, "plugin container entrypoint argument (repeatable)")
	cmd.Flags().StringArrayVar(&executables, "executable", nil, "rootfs-relative path marked 0755 executable (repeatable)")
	cmd.Flags().StringArrayVar(&rawPlatforms, "platform", nil, "<os>/<arch>=<rootfs-dir> platform entry (repeatable)")
	cmd.Flags().StringArrayVar(&rawBases, "base", nil, "<os>/<arch>=<repo>@sha256:<hex> optional base image (repeatable)")
	return cmd
}

func pluginPushCmd(env *cliEnv) *cobra.Command {
	var fromDir string
	var entrypoint, executables, rawPlatforms, rawBases []string
	var force bool

	cmd := &cobra.Command{
		Use:   "push <ref>",
		Short: "Build and push (or push --from layout) a multi-platform OCI plugin image",
		Args:  cobra.ExactArgs(1),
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
			if len(rawPlatforms) > 0 || len(rawBases) > 0 {
				plats, bases, err = parsePlatformMapFlags(wd, rawPlatforms, rawBases, true)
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
				Force:       force,
				Transport:   env.ociTransport,
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(c.OutOrStdout(), "%s@%s\n", published.Reference, published.Digest.String())
			return err
		},
	}
	cmd.Flags().StringVar(&fromDir, "from", "", "existing OCI Image Layout directory built by `pb plugin build`")
	cmd.Flags().StringArrayVar(&entrypoint, "entrypoint", nil, "plugin container entrypoint argument (repeatable)")
	cmd.Flags().StringArrayVar(&executables, "executable", nil, "rootfs-relative path marked 0755 executable (repeatable)")
	cmd.Flags().StringArrayVar(&rawPlatforms, "platform", nil, "<os>/<arch>=<rootfs-dir> platform entry (repeatable)")
	cmd.Flags().StringArrayVar(&rawBases, "base", nil, "<os>/<arch>=<repo>@sha256:<hex> optional base image (repeatable)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing remote tag even when pointing to a different digest")
	return cmd
}
