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
		Getenv:          env.envFunc(),
	}
}

func depTidyCmd(env *cliEnv) *cobra.Command {
	var locked bool
	cmd := &cobra.Command{
		Use:   "tidy",
		Short: "Reconcile minimal pb.yaml deps and pin all reachable modules, rulesets, and plugins in pb.lock",
		Args:  cobra.NoArgs,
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
				Getenv:          env.envFunc(),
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
		Args:  cobra.NoArgs,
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
				Getenv:          env.envFunc(),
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
		Args:  cobra.NoArgs,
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
		Args:  cobra.NoArgs,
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
		Use:   "why <module-path>",
		Short: "Print the shortest dependency chain requiring <module-path>",
		Args:  cobra.ExactArgs(1),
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
		Args:  cobra.MinimumNArgs(1),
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
		RunE: func(c *cobra.Command, args []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			return dep.Update(c.Context(), mc.depOptions(env), args)
		},
	}
}
