package main

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/schema"
)

func buildCmd(env *cliEnv) *cobra.Command {
	var output string
	var excludeImports, excludeSourceInfo, retainOptions, locked bool
	var includeDirs []string
	var configPath string

	cmd := &cobra.Command{
		Use:   "build [targets...]",
		Short: "Compile .proto closure into a deterministic FileDescriptorSet",
		Long: `Compile target .proto schemas (proto2, proto3, and Editions 2023..2026) and their
transitive import closure in pure Go into a topologically ordered, deterministic
binary FileDescriptorSet written to -o / --output ('-' for stdout).`,
		Example: `  # Write compiled FileDescriptorSet to descriptors.binpb
  pb build -o descriptors.binpb

  # Compile manifest-free .proto files retaining source-retention options
  pb build -I proto --retain-options -o api.binpb`,
		ValidArgsFunction: completeWorkspaceTargets(env, []string{"proto"}),
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			wo, _, _, err := mc.worldOptions(env, includeDirs, configPath, args, locked)
			if err != nil {
				return err
			}
			_, err = schema.Build(c.Context(), schema.BuildOptions{
				World:             wo,
				Targets:           args,
				Output:            output,
				Stdout:            c.OutOrStdout(),
				ExcludeImports:    excludeImports,
				ExcludeSourceInfo: excludeSourceInfo,
				RetainOptions:     retainOptions,
			})
			return err
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "-", "output FileDescriptorSet path ('-' for stdout)")
	cmd.Flags().BoolVar(&excludeImports, "exclude-imports", false, "omit transitive import descriptors outside target entries")
	cmd.Flags().BoolVar(&excludeSourceInfo, "exclude-source-info", false, "omit SourceCodeInfo from output descriptors")
	cmd.Flags().BoolVar(&retainOptions, "retain-options", false, "retain RETENTION_SOURCE options in output descriptors")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	_ = cmd.MarkFlagFilename("output", "binpb")
	registerWorldFlagCompletions(cmd)
	return cmd
}

func exportCmd(env *cliEnv) *cobra.Command {
	var all, locked bool
	var excludes, includeDirs []string
	var configPath string

	cmd := &cobra.Command{
		Use:   "export <dir> [targets...]",
		Short: "Materialize compiled .proto files into <dir>",
		Long: `Verify compilation of the active .proto closure and materialize canonical import
paths into <dir> (the non-WKT .proto import closure by default, or all non-WKT
owned and build-list dependency .proto files when --all is set).`,
		Example: `  # Export the target's non-WKT .proto import closure into ../exported-proto
  pb export ../exported-proto

  # Export all non-WKT files across owned and dependency modules excluding googleapis
  pb export ../exported-proto --all --exclude github.com/googleapis/googleapis`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeExportArgs(env),
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			wo, _, _, err := mc.worldOptions(env, includeDirs, configPath, args[1:], locked)
			if err != nil {
				return err
			}
			_, err = schema.Export(c.Context(), schema.ExportOptions{
				World:     wo,
				OutputDir: args[0],
				Targets:   args[1:],
				All:       all,
				Exclude:   excludes,
			})
			return err
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "materialize all non-WKT .proto files across owned and dependency modules")
	cmd.Flags().StringArrayVar(&excludes, "exclude", nil, "exclude non-replaced external dependency module path (repeatable)")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	_ = cmd.RegisterFlagCompletionFunc("exclude", completeExportExclude(env))
	registerWorldFlagCompletions(cmd)
	return cmd
}

func convertCmd(env *cliEnv) *cobra.Command {
	var typeFQN, fromEnc, toEnc, inputPath, outputPath, descriptorSet, configPath string
	var allowUnknown, locked bool
	var includeDirs []string

	cmd := &cobra.Command{
		Use:   "convert [targets...]",
		Short: "Transcode Protobuf payloads between bin, json, and textproto",
		Long: `Transcode a Protobuf message payload (--type <fqn>) between binary wire format
(bin), canonical ProtoJSON (json), and textproto using an isolated dynamic
descriptor registry compiled from the active project or --descriptor-set.`,
		Example: `  # Convert JSON on stdin to binary wire format
  pb convert --type acme.orders.v1.Order --from json --to bin < order.json > order.bin

  # Convert binary payload to JSON using a pre-compiled FileDescriptorSet
  pb convert --descriptor-set api.binpb --type acme.orders.v1.Order --from bin --to json --input order.bin`,
		ValidArgsFunction: completeConvertArgs(env),
		RunE: func(c *cobra.Command, args []string) error {
			var wo schema.WorldOptions
			if descriptorSet != "" {
				if len(args) > 0 || len(includeDirs) > 0 || strings.TrimSpace(configPath) != "" || locked {
					return errors.New("convert: --descriptor-set cannot be combined with -I, --config, --locked, or .proto target arguments")
				}
				wd, err := env.effectiveWorkDir()
				if err != nil {
					return err
				}
				wo = schema.WorldOptions{
					WorkingDir: wd,
					Getenv:     env.rawGetenv(),
				}
			} else {
				mc, err := env.loadMachineContext()
				if err != nil {
					return err
				}
				var err2 error
				wo, _, _, err2 = mc.worldOptions(env, includeDirs, configPath, args, locked)
				if err2 != nil {
					return err2
				}
			}
			return schema.Convert(c.Context(), schema.ConvertOptions{
				World:         wo,
				Targets:       args,
				DescriptorSet: descriptorSet,
				Type:          typeFQN,
				From:          schema.PayloadEncoding(fromEnc),
				To:            schema.PayloadEncoding(toEnc),
				Input:         inputPath,
				Output:        outputPath,
				Stdin:         c.InOrStdin(),
				Stdout:        c.OutOrStdout(),
				AllowUnknown:  allowUnknown,
			})
		},
	}
	cmd.Flags().StringVar(&typeFQN, "type", "", "fully qualified Protobuf message name (required)")
	cmd.Flags().StringVar(&fromEnc, "from", "", "input payload encoding: bin | json | textproto (required)")
	cmd.Flags().StringVar(&toEnc, "to", "", "output payload encoding: bin | json | textproto (required)")
	cmd.Flags().StringVar(&inputPath, "input", "-", "input file path ('-' for stdin)")
	cmd.Flags().StringVarP(&outputPath, "output", "o", "-", "output file path ('-' for stdout)")
	cmd.Flags().StringVar(&descriptorSet, "descriptor-set", "", "pre-compiled FileDescriptorSet (.binpb) instead of .proto sources")
	cmd.Flags().BoolVar(&allowUnknown, "allow-unknown", false, "discard unknown fields during decoding")
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	_ = cmd.MarkFlagRequired("type")
	_ = cmd.MarkFlagRequired("from")
	_ = cmd.MarkFlagRequired("to")
	_ = cmd.RegisterFlagCompletionFunc("type", completeConvertType(env))
	_ = cmd.RegisterFlagCompletionFunc("from", staticCompletionFunc(payloadEncodingCompletions))
	_ = cmd.RegisterFlagCompletionFunc("to", staticCompletionFunc(payloadEncodingCompletions))
	_ = cmd.MarkFlagFilename("descriptor-set", "binpb")
	registerWorldFlagCompletions(cmd)
	return cmd
}

func lsFilesCmd(env *cliEnv) *cobra.Command {
	var includeDirs []string
	var configPath string
	var locked bool

	cmd := &cobra.Command{
		Use:   "ls-files [targets...]",
		Short: "List owned .proto files in deterministic lexical order",
		Long:  "List all owned .proto files in the target module, workspace, or include root in deterministic lexical order.",
		Example: `  pb ls-files
  pb ls-files proto/acme/v1`,
		ValidArgsFunction: completeWorkspaceTargets(env, []string{"proto"}),
		RunE: func(c *cobra.Command, args []string) error {
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return err
			}
			cfgOverride, cfgDir, err := loadConfigOverride(wd, configPath)
			if err != nil {
				return err
			}
			wo := schema.WorldOptions{
				WorkingDir:     wd,
				IncludeDirs:    includeDirs,
				ConfigOverride: cfgOverride,
				ConfigDir:      cfgDir,
				Targets:        args,
				Locked:         locked,
				Getenv:         env.rawGetenv(),
			}
			_, err = schema.ListFiles(c.Context(), schema.ListFilesOptions{
				World:   wo,
				Targets: args,
			}, c.OutOrStdout())
			return err
		},
	}
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file")
	cmd.Flags().BoolVar(&locked, "locked", false, "accepted for CLI consistency (ls-files only reads local owned .proto files)")
	registerWorldFlagCompletions(cmd)
	return cmd
}

func fmtCmd(env *cliEnv) *cobra.Command {
	var write, diff, checkFlag, exitCode bool
	var stdinName string

	cmd := &cobra.Command{
		Use:   "fmt [paths...]",
		Short: "Format .proto, pb.yaml, pb.work, *.rules.yaml, and *.test.yaml files canonically",
		Long: `Format Protobuf source files (proto2, proto3, and Editions) and pb YAML contract
files (pb.yaml, pb.work, *.rules.yaml, *.test.yaml, and explicit pb/config.yaml)
into one zero-configuration canonical form while preserving all comments.`,
		Example: `  # Rewrite all files under the current directory atomically in place
  pb fmt -w

  # Check formatting and print unified diffs in CI (exits 1 if unformatted)
  pb fmt --check -d

  # Format stdin as pb.yaml to stdout
  pb fmt --stdin-name pb.yaml - < pb.yaml`,
		ValidArgsFunction: completeFmtArgs,
		RunE: func(c *cobra.Command, args []string) error {
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return err
			}
			return format.Run(format.Options{
				Paths:      args, // defaults to ["."] inside `wd` (`REQ-cli-default-targets`)
				Stdin:      c.InOrStdin(),
				StdinName:  stdinName,
				Write:      write,
				Diff:       diff,
				Check:      checkFlag || exitCode,
				WorkingDir: wd,
				Getenv:     env.rawGetenv(),
			}, c.OutOrStdout())
		},
	}
	cmd.Flags().BoolVarP(&write, "write", "w", false, "rewrite unformatted files atomically in place")
	cmd.Flags().BoolVarP(&diff, "diff", "d", false, "print unified diffs of formatting changes")
	cmd.Flags().BoolVar(&exitCode, "exit-code", false, "exit 1 if any target file is not canonically formatted")
	cmd.Flags().BoolVar(&checkFlag, "check", false, "alias for --exit-code")
	cmd.Flags().StringVar(&stdinName, "stdin-name", "", "logical filename when formatting '-' from stdin")
	_ = cmd.RegisterFlagCompletionFunc("stdin-name", staticCompletionFunc(stdinNameCompletions))
	return cmd
}
