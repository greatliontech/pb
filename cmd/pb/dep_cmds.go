package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/dep"
)

func depCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dep",
		Short: "Manage module, ruleset, and OCI plugin dependencies and pb.lock",
		Long: `Manage external .proto modules, CEL rulesets, and OCI code-generation plugins
across pb.yaml and pb.lock using pure Minimal Version Selection (MVS) and
offline cryptographic provenance verification.`,
		Example: `  pb dep get github.com/googleapis/googleapis@latest
  pb dep tidy
  pb dep verify`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE:              helpOnlyRunE,
	}
	cmd.AddCommand(
		depGetCmd(env),
		depUpdateCmd(env),
		depTidyCmd(env),
		depDownloadCmd(env),
		depVerifyCmd(env),
		depGraphCmd(env),
		depWhyCmd(env),
	)
	return cmd
}

func (mc *machineContext) depOptions(env *cliEnv) dep.Options {
	return dep.Options{
		WorkingDir:      mc.workDir,
		CacheDir:        mc.cacheDir,
		Cache:           mc.cache,
		ClientOptions:   mc.clientOpts,
		MachineSettings: mc.ms,
		TrustedRoot:     mc.trustedRoot,
		OCITransport:    env.ociTransport,
		Getenv:          env.rawGetenv(),
	}
}

func depTidyCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "tidy",
		Short: "Reconcile minimal pb.yaml deps and pin all reachable modules, rulesets, and plugins in pb.lock",
		Long: `Reconcile owned .proto imports against pb.yaml deps, prune unused requirements
and redundant transitive floors, resolve and verify all reachable modules,
rulesets, and OCI plugins, and write a pruned, canonical pb.lock.`,
		Example: `  # Reconcile pb.yaml and pb.lock
  pb dep tidy

  # Verify in CI that pb.yaml and pb.lock need no changes
  pb dep tidy --locked`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, err = dep.TidyProject(c.Context(), dep.TidyOptions{
				WorkingDir:      mc.workDir,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				ClientOptions:   mc.clientOpts,
				MachineSettings: mc.ms,
				TrustedRoot:     mc.trustedRoot,
				OCITransport:    env.ociTransport,
				Locked:          locked,
				Getenv:          env.rawGetenv(),
			})
			return err
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.yaml or pb.lock would change")
	return cmd
}

func depDownloadCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "download",
		Short: "Download and verify all declared modules, rulesets, and OCI plugins into the local cache",
		Long: `Populate PBCACHE with verified module archives, rulesets, and OCI plugin images
declared in pb.yaml and pb.lock without pruning unused dependencies from pb.yaml.`,
		Example: `  # Warm the local cache in CI before offline steps
  pb dep download --locked`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			_, err = dep.TidyProject(c.Context(), dep.TidyOptions{
				WorkingDir:      mc.workDir,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				ClientOptions:   mc.clientOpts,
				MachineSettings: mc.ms,
				TrustedRoot:     mc.trustedRoot,
				OCITransport:    env.ociTransport,
				DownloadOnly:    true,
				Locked:          locked,
				Getenv:          env.rawGetenv(),
			})
			return err
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func depVerifyCmd(env *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "verify",
		Short: "Verify cached digests and provenance offline against pb.lock and active trust policy",
		Long: `Recompute archive digests, Git Merkle tree bindings, and cryptographic
provenance offline across all cached modules, rulesets, and OCI plugins pinned
in pb.lock against the active trust policy and trusted root.`,
		Example:           "  pb dep verify",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			if err := dep.Verify(c.Context(), mc.depOptions(env)); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(c.OutOrStdout(), "all dependencies verified")
			return nil
		},
	}
}

func depGraphCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "graph",
		Short: "Print deterministic MVS module requirement edges",
		Long:  "Print all resolved MVS module requirement edges (<from> <to>@<version>) in deterministic lexical order.",
		Example: `  pb dep graph
  pb dep graph --locked`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			wo, _, _, err := mc.worldOptions(env, nil, "", nil, locked)
			if err != nil {
				return err
			}
			lines, err := dep.Graph(c.Context(), wo)
			if err != nil {
				return err
			}
			for _, line := range lines {
				if _, err := fmt.Fprintln(c.OutOrStdout(), line); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func depWhyCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:               "why <module-path>",
		Short:             "Print the shortest dependency chain requiring <module-path>",
		Long:              "Explain why <module-path> is present in the resolved MVS build list by printing the shortest requirement chain from an owned root module.",
		Example:           `  pb dep why github.com/googleapis/googleapis`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeDepWhy(env),
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			wo, _, _, err := mc.worldOptions(env, nil, "", nil, locked)
			if err != nil {
				return err
			}
			chain, err := dep.Why(c.Context(), wo, args[0])
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(c.OutOrStdout(), chain)
			return err
		},
	}
	cmd.Flags().BoolVar(&locked, "locked", false, "fail if pb.lock is missing or out of date")
	return cmd
}

func depGetCmd(env *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "get <module>[@<version|latest|branch|commit|none>]...",
		Short: "Add, upgrade, downgrade, or remove (@none) module dependencies",
		Long: `Add, upgrade, explicitly downgrade (lowering owned requirements that exceed the
target version), or remove (<module>@none) .proto module dependencies in pb.yaml
and update pb.lock.`,
		Example: `  # Add or upgrade to the latest tagged release (or HEAD pseudo-version)
  pb dep get github.com/bufbuild/protovalidate/proto/protovalidate@latest

  # Pin a specific commit or branch as a canonical pseudo-version
  pb dep get github.com/acme/common@main

  # Remove a dependency
  pb dep get github.com/acme/legacy@none`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeDepGet(env),
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			return dep.Get(c.Context(), mc.depOptions(env), args)
		},
	}
}

func depUpdateCmd(env *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "update [<module|ruleset|plugin-ref>[@<version>]...]",
		Short: "Advance direct modules/rulesets to latest releases or refresh OCI plugin pins",
		Long: `Advance named (or all, when invoked with no arguments) direct modules and
external rulesets to their highest available release tags, or explicitly
re-resolve a named OCI plugin tag (<registry>/<repo>:<tag>) in pb.lock.`,
		Example: `  # Update all direct modules and rulesets to their latest releases
  pb dep update

  # Refresh a mutable OCI plugin tag pin explicitly in pb.lock
  pb dep update ghcr.io/acme/protoc-gen-go:v1.36.0`,
		ValidArgsFunction: completeDepUpdate(env),
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			return dep.Update(c.Context(), mc.depOptions(env), args)
		},
	}
}
