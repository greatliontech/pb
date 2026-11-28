package main

import (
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
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			if _, _, err := loadConfigOverride(mc.workDir, configPath); err != nil {
				return err
			}
			wo := mc.worldOptions(includeDirs, locked)
			if configPath != "" && len(includeDirs) == 0 {
				wo.ForceManifestFree = true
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
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file for manifest-free runs")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func exportCmd(env *cliEnv) *cobra.Command {
	var all, locked bool
	var excludes, includeDirs []string
	var configPath string

	cmd := &cobra.Command{
		Use:   "export <dir> [targets...]",
		Short: "Materialize compiled .proto files into <dir>",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			if _, _, err := loadConfigOverride(mc.workDir, configPath); err != nil {
				return err
			}
			wo := mc.worldOptions(includeDirs, locked)
			if configPath != "" && len(includeDirs) == 0 {
				wo.ForceManifestFree = true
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
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file for manifest-free runs")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func convertCmd(env *cliEnv) *cobra.Command {
	var typeFQN, fromEnc, toEnc, inputPath, outputPath, descriptorSet, configPath string
	var allowUnknown, locked bool
	var includeDirs []string

	cmd := &cobra.Command{
		Use:   "convert [targets...]",
		Short: "Transcode Protobuf payloads between bin, json, and textproto",
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			if _, _, err := loadConfigOverride(mc.workDir, configPath); err != nil {
				return err
			}
			wo := mc.worldOptions(includeDirs, locked)
			if configPath != "" && len(includeDirs) == 0 {
				wo.ForceManifestFree = true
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
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file for manifest-free runs")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	_ = cmd.MarkFlagRequired("type")
	_ = cmd.MarkFlagRequired("from")
	_ = cmd.MarkFlagRequired("to")
	return cmd
}

func lsFilesCmd(env *cliEnv) *cobra.Command {
	var includeDirs []string
	var configPath string
	var locked bool

	cmd := &cobra.Command{
		Use:   "ls-files [targets...]",
		Short: "List owned .proto files in deterministic lexical order",
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			if _, _, err := loadConfigOverride(mc.workDir, configPath); err != nil {
				return err
			}
			wo := mc.worldOptions(includeDirs, locked)
			if configPath != "" && len(includeDirs) == 0 {
				wo.ForceManifestFree = true
			}
			_, err = schema.ListFiles(c.Context(), schema.ListFilesOptions{
				World:   wo,
				Targets: args,
			}, c.OutOrStdout())
			return err
		},
	}
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file for manifest-free runs")
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func fmtCmd(env *cliEnv) *cobra.Command {
	var write, diff, checkFlag, exitCode bool
	var stdinName string

	cmd := &cobra.Command{
		Use:   "fmt [paths...]",
		Short: "Format .proto, pb.yaml, pb.work, and *.rules.yaml files canonically",
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			return format.Run(format.Options{
				Paths:      args, // defaults to ["."] inside `mc.workDir` (`REQ-cli-default-targets`)
				Stdin:      c.InOrStdin(),
				StdinName:  stdinName,
				Write:      write,
				Diff:       diff,
				Check:      checkFlag || exitCode,
				WorkingDir: mc.workDir,
				CacheDir:   mc.cacheDir,
			}, c.OutOrStdout())
		},
	}
	cmd.Flags().BoolVarP(&write, "write", "w", false, "rewrite unformatted files atomically in place")
	cmd.Flags().BoolVarP(&diff, "diff", "d", false, "print unified diffs of formatting changes")
	cmd.Flags().BoolVar(&exitCode, "exit-code", false, "exit 1 if any target file is not canonically formatted")
	cmd.Flags().BoolVar(&checkFlag, "check", false, "alias for --exit-code")
	cmd.Flags().StringVar(&stdinName, "stdin-name", "", "logical filename when formatting '-' from stdin")
	return cmd
}
