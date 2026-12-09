package main

import (
	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/migrate"
)

func migrateCmdWithEnv(env *cliEnv) *cobra.Command {
	var modulePath, bufDir string
	var deps, plugins []string
	var noRewriteComments, removeBuf bool

	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Convert Buf v1, v1beta1, and v2 configuration into pb.yaml and pb.lock",
		Long: `Perform a deterministic one-shot conversion of Buf v1, v1beta1, and v2 files
(buf.yaml, buf.work.yaml, buf.lock, buf.gen.yaml, and buf.gen.*.yaml) into
pb.yaml and pb.lock (plus pb.work only when migrating multiple modules).

Single-module repositories (including subdirectory modules via root: <subdir>)
produce a single root pb.yaml without pb.work. Buf lint/breaking rules map onto
github.com/greatliontech/buf-rules, BSR dependencies and remote plugins map onto
Git origins and OCI plugin images (or explicit --dep / --plugin overrides), and
pb dep tidy runs automatically to pin pb.lock. Exits 0 when every fact maps, or
1 when any fact is reported as unmapped (!!).`,
		Example: `  # Migrate Buf files in the current repository and remove buf.* on clean exit
  pb migrate --remove-buf

  # Migrate Buf configuration located in a subdirectory with explicit overrides
  pb migrate --dir proto \
    --dep buf.build/acme/common=github.com/acme/common@v1.4.0 \
    --plugin buf.build/acme/custom=ghcr.io/acme/protoc-gen-custom:v1.0.0`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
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
				BufDir:            bufDir,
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
				Getenv:            env.rawGetenv(),
			})
		},
	}
	cmd.Flags().StringVar(&bufDir, "dir", "", "directory containing Buf configuration, relative to the working directory")
	cmd.Flags().StringVar(&modulePath, "module", "", "pb module path of the migrated project (defaults to Git origin)")
	cmd.Flags().StringArrayVar(&deps, "dep", nil, "<bsr>=<path>[@<version>]: override BSR dependency mapping (repeatable)")
	cmd.Flags().StringArrayVar(&plugins, "plugin", nil, "<bsr>=<ref>: override BSR plugin mapping (repeatable)")
	cmd.Flags().BoolVar(&noRewriteComments, "no-rewrite-comments", false, "do not rewrite // buf:lint:ignore comments to // pb:ignore")
	cmd.Flags().BoolVar(&removeBuf, "remove-buf", false, "delete Buf configuration files when migration and tidy succeed with zero unmapped facts")
	_ = cmd.MarkFlagDirname("dir")
	_ = cmd.RegisterFlagCompletionFunc("module", completeInitModule(env, false))
	_ = cmd.RegisterFlagCompletionFunc("dep", cobra.NoFileCompletions)
	_ = cmd.RegisterFlagCompletionFunc("plugin", cobra.NoFileCompletions)
	return cmd
}
