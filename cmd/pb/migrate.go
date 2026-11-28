package main

import (
	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/migrate"
)

func migrateCmd() *cobra.Command {
	return migrateCmdWithEnv(defaultCLIEnv())
}

func migrateCmdWithEnv(env *cliEnv) *cobra.Command {
	var modulePath, configDir string
	var deps, plugins []string
	var noRewriteComments, removeBuf bool

	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Convert Buf v1, v1beta1, and v2 configuration into pb.yaml and pb.lock",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return err
			}
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			var repl migrate.Replacements
			for _, v := range deps {
				if err := repl.Replace("dep", v); err != nil {
					return err
				}
			}
			for _, v := range plugins {
				if err := repl.Replace("plugin", v); err != nil {
					return err
				}
			}
			return migrate.Run(c.Context(), migrate.Options{
				Dir:               wd,
				Config:            configDir,
				ModulePath:        modulePath,
				Replacements:      repl,
				NoRewriteComments: noRewriteComments,
				RemoveBuf:         removeBuf,
				Out:               c.OutOrStdout(),
				CacheDir:          mc.cacheDir,
				Cache:             mc.cache,
				ClientOptions:     mc.clientOpts,
				MachineSettings:   mc.ms,
				TrustedRoot:       mc.trustedRoot,
				OCITransport:      env.ociTransport,
				Getenv:            env.envFunc(),
			})
		},
	}
	cmd.Flags().StringVar(&configDir, "config", "", "directory containing Buf configuration, relative to the working directory")
	cmd.Flags().StringVar(&modulePath, "module", "", "pb module path of the migrated project (defaults to Git origin)")
	cmd.Flags().StringArrayVar(&deps, "dep", nil, "<bsr>=<path>[@<version>]: override BSR dependency mapping (repeatable)")
	cmd.Flags().StringArrayVar(&plugins, "plugin", nil, "<bsr>=<ref>: override BSR plugin mapping (repeatable)")
	cmd.Flags().BoolVar(&noRewriteComments, "no-rewrite-comments", false, "do not rewrite // buf:lint:ignore comments to // pb:ignore")
	cmd.Flags().BoolVar(&removeBuf, "remove-buf", false, "delete Buf configuration files when migration and tidy succeed with zero unmapped facts")
	return cmd
}
