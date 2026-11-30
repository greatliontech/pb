// Command pb is the pure-Go Protocol Buffers module manager, CEL rule engine,
// sandboxed OCI code generator, formatter, Buf migrator, and LSP 3.18 server
// (docs/specs/cli.md).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/greatliontech/provenance"
	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/dep"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/lsp"
	"github.com/greatliontech/pb/internal/migrate"
	"github.com/greatliontech/pb/internal/schema"
)

// version is stamped at release build time via `-ldflags "-X main.version=..."`.
var version = "dev"

var errSilentExit = errors.New("exit 1")

type cliEnv struct {
	workDir      string
	getenv       func(string) string
	stdin        io.Reader
	stdout       io.Writer
	stderr       io.Writer
	clientOpts   *fetch.ClientOptions
	ociTransport http.RoundTripper
}

func defaultCLIEnv() *cliEnv {
	return &cliEnv{
		getenv: os.Getenv,
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
	}
}

func (e *cliEnv) effectiveWorkDir() (string, error) {
	if e != nil && e.workDir != "" {
		return filepath.Abs(e.workDir)
	}
	return os.Getwd()
}

func (e *cliEnv) envFunc() func(string) string {
	if e != nil && e.getenv != nil {
		return e.getenv
	}
	return os.Getenv
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runCLI(ctx, defaultCLIEnv(), os.Args[1:])
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func runCLI(ctx context.Context, env *cliEnv, args []string) int {
	if env == nil {
		env = defaultCLIEnv()
	}
	root := rootCmdWithEnv(env)
	root.SetIn(env.stdin)
	root.SetOut(env.stdout)
	root.SetErr(env.stderr)
	root.SetArgs(args)
	if err := root.ExecuteContext(ctx); err != nil {
		if msg := failure(err); msg != "" {
			_, _ = fmt.Fprintln(env.stderr, msg)
		}
		return 1
	}
	return 0
}

func failure(err error) string {
	if errors.Is(err, errSilentExit) ||
		errors.Is(err, format.ErrUnformatted) ||
		errors.Is(err, migrate.ErrUnmapped) {
		return ""
	}
	return "pb: " + err.Error()
}

func resolvedVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

func rootCmdWithEnv(env *cliEnv) *cobra.Command {
	if env == nil {
		env = defaultCLIEnv()
	}
	root := &cobra.Command{
		Use:           "pb",
		Short:         "Pure-Go Protocol Buffers module manager and toolchain",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.AddCommand(
		initCmd(env),
		migrateCmdWithEnv(env),
		buildCmd(env),
		generateCmd(env),
		lintCmd(env),
		breakingCmd(env),
		checkCmd(env),
		fmtCmd(env),
		testCmd(env),
		exportCmd(env),
		convertCmd(env),
		lsFilesCmd(env),
		depCmd(env),
		pluginCmd(env),
		lspCmd(env),
		cleanCmd(env),
		versionCmd(),
		completionCmd(),
	)
	return root
}

type machineContext struct {
	workDir     string
	ms          *config.MachineSettings
	cacheDir    string
	cache       *fetch.Cache
	trustedRoot *provenance.TrustedRoot
	clientOpts  *fetch.ClientOptions
}

func (e *cliEnv) loadMachineContext() (*machineContext, error) {
	wd, err := e.effectiveWorkDir()
	if err != nil {
		return nil, err
	}
	getenv := e.envFunc()
	boot, err := fetch.BootstrapEnv(fetch.BootstrapOptions{
		Getenv: getenv,
	})
	if err != nil {
		return nil, err
	}
	co, err := fetch.ClientOptionsFromMachineSettings(boot.MachineSettings, boot.Cache, boot.TrustedRoot, e.clientOpts, getenv)
	if err != nil {
		return nil, err
	}
	return &machineContext{
		workDir:     wd,
		ms:          boot.MachineSettings,
		cacheDir:    boot.CacheDir,
		cache:       boot.Cache,
		trustedRoot: boot.TrustedRoot,
		clientOpts:  co,
	}, nil
}

func (mc *machineContext) worldOptions(
	env *cliEnv,
	includeDirs []string,
	configPath string,
	targets []string,
	locked bool,
) (schema.WorldOptions, *config.Manifest, string, error) {
	cfgOverride, cfgDir, err := loadConfigOverride(mc.workDir, configPath)
	if err != nil {
		return schema.WorldOptions{}, nil, "", err
	}
	return schema.WorldOptions{
		WorkingDir:     mc.workDir,
		IncludeDirs:    includeDirs,
		ConfigOverride: cfgOverride,
		ConfigDir:      cfgDir,
		Targets:        targets,
		Cache:          mc.cache,
		ClientOptions:  mc.clientOpts,
		TrustedRoot:    mc.trustedRoot,
		Locked:         locked,
		Getenv:         env.envFunc(),
	}, cfgOverride, cfgDir, nil
}

func loadConfigOverride(workDir, rawConfigPath string) (*config.Manifest, string, error) {
	if strings.TrimSpace(rawConfigPath) == "" {
		return nil, "", nil
	}
	p := rawConfigPath
	if !filepath.IsAbs(p) {
		p = filepath.Join(workDir, p)
	}
	absCfg, err := filepath.Abs(p)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(absCfg)
	if err != nil {
		return nil, "", fmt.Errorf("--config %s: %w", rawConfigPath, err)
	}
	m, err := config.ParseManifest(raw)
	if err != nil {
		return nil, "", fmt.Errorf("--config %s: %w", rawConfigPath, err)
	}
	return m, filepath.Dir(absCfg), nil
}

func initCmd(env *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "init [<module-path>]",
		Short: "Initialize a canonical pb.yaml in the current directory",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return err
			}
			var explicitMod string
			if len(args) == 1 {
				explicitMod = args[0]
			}
			modPath, err := dep.InitManifest(c.Context(), wd, explicitMod, env.envFunc())
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(c.OutOrStdout(), "initialized %s (%s)\n", config.ManifestFileName, modPath)
			return nil
		},
	}
}

func cleanCmd(env *cliEnv) *cobra.Command {
	var modCacheOnly, pluginCacheOnly bool
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Remove cached modules and/or OCI plugins while respecting active locks",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			return mc.cache.Clean(c.Context(), fetch.CleanOptions{
				ModCache:    modCacheOnly,
				PluginCache: pluginCacheOnly,
			})
		},
	}
	cmd.Flags().BoolVar(&modCacheOnly, "modcache", false, "clean only the module and WKT cache")
	cmd.Flags().BoolVar(&pluginCacheOnly, "plugincache", false, "clean only the OCI plugin and evidence cache")
	return cmd
}

func lspCmd(env *cliEnv) *cobra.Command {
	var includeDirs []string
	var configPath string
	cmd := &cobra.Command{
		Use:   "lsp",
		Short: "Start the LSP 3.18 language server over stdio",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mc, err := env.loadMachineContext()
			if err != nil {
				return err
			}
			cfgPath := configPath
			if cfgPath != "" && !filepath.IsAbs(cfgPath) {
				cfgPath = filepath.Join(mc.workDir, cfgPath)
			}
			var resolvedIncludes []string
			for _, inc := range includeDirs {
				if filepath.IsAbs(inc) {
					resolvedIncludes = append(resolvedIncludes, inc)
				} else {
					resolvedIncludes = append(resolvedIncludes, filepath.Join(mc.workDir, inc))
				}
			}
			srv, err := lsp.New(lsp.Options{
				IncludeDirs:     resolvedIncludes,
				ConfigPath:      cfgPath,
				CacheDir:        mc.cacheDir,
				Cache:           mc.cache,
				MachineSettings: mc.ms,
				TrustedRoot:     mc.trustedRoot,
				Getenv:          env.envFunc(),
			})
			if err != nil {
				return err
			}
			if code := srv.Serve(c.Context(), c.InOrStdin(), c.OutOrStdout()); code != 0 {
				return errSilentExit
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVarP(&includeDirs, "include", "I", nil, "manifest-free include root directory (repeatable)")
	cmd.Flags().StringVar(&configPath, "config", "", "explicit pb.yaml configuration file path")
	return cmd
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the pb version",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(c.OutOrStdout(), "pb %s\n", resolvedVersion())
			return err
		},
	}
}

func completionCmd() *cobra.Command {
	return &cobra.Command{
		Use:       "completion [bash|zsh|fish|powershell]",
		Short:     "Generate shell completion script",
		ValidArgs: []string{"bash", "zsh", "fish", "powershell"},
		Args:      cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			root := c.Root()
			out := c.OutOrStdout()
			switch args[0] {
			case "bash":
				return root.GenBashCompletionV2(out, true)
			case "zsh":
				return root.GenZshCompletion(out)
			case "fish":
				return root.GenFishCompletion(out, true)
			case "powershell":
				return root.GenPowerShellCompletionWithDesc(out)
			default:
				return fmt.Errorf("unsupported shell %q (expected bash, zsh, fish, or powershell)", args[0])
			}
		},
	}
}
