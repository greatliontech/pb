package fetch

import (
	"cmp"
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"

	gitcfg "github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	githost "github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/pb/internal/config"
)

// SSHEndpoint holds an optional SSH user, host, and TCP port override parsed
// from a `<glob>[=[<user>@]<host>[:<port>]]` entry in `PBSSH` or `ssh:` (`REQ-mod-private-transport`).
type SSHEndpoint = config.SSHEndpoint

// SSHMatcherList matches module paths against comma-separated `ssh` / `PBSSH`
// rules (`<glob>[=[<user>@]<host>[:<port>]]`), resolving the most specific
// matching rule (`REQ-mod-private-transport`).
type SSHMatcherList = config.SSHMatcherList

// CompileSSHMatchers parses a comma-separated list of `<glob>[=[<user>@]<host>[:<port>]]`
// SSH routing rules (`REQ-mod-private-transport`).
func CompileSSHMatchers(raw string) (SSHMatcherList, error) {
	return config.CompileSSHMatchers(raw)
}

func resolveHomeDir(getenv func(string) string) string {
	if getenv == nil {
		if h := os.Getenv("HOME"); h != "" {
			return h
		}
		h, _ := os.UserHomeDir()
		return h
	}
	if h := getenv("HOME"); h != "" {
		return h
	}
	if h := getenv("USERPROFILE"); h != "" {
		return h
	}
	if d, p := getenv("HOMEDRIVE"), getenv("HOMEPATH"); d != "" && p != "" {
		return d + p
	}
	return ""
}

func resolveHostSystemConfigPath(goos string) string {
	if goos == "windows" {
		// Override SnapshotHostEnvironment's "/etc/gitconfig" default with os.DevNull
		// so Windows never probes a drive-relative "<CurrentDrive>:\etc\gitconfig"
		// unless GIT_CONFIG_SYSTEM explicitly selects a system config file.
		return os.DevNull
	}
	return "/etc/gitconfig"
}

type httpsReadOnlyGitSource struct {
	name              string
	inner             credential.Source
	declineSourceFail bool
}

func (s *httpsReadOnlyGitSource) Name() string {
	return cmp.Or(s.name, s.inner.Name())
}

func (s *httpsReadOnlyGitSource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	if !strings.EqualFold(req.Destination.Scheme(), "https") {
		return credential.Credential{}, false, nil
	}
	cred, found, err := s.inner.Get(ctx, req)
	if err != nil {
		if s.declineSourceFail && ctx.Err() == nil &&
			!errors.Is(err, credential.ErrInvalidCredential) &&
			!errors.Is(err, credential.ErrNoCredential) {
			var sf *credential.SourceFailedError
			if errors.As(err, &sf) {
				return credential.Credential{}, false, nil
			}
		}
		return credential.Credential{}, false, err
	}
	return cred, found, nil
}

func (s *httpsReadOnlyGitSource) ReportOutcome(ctx context.Context, outcome credential.Outcome) error {
	if err := outcome.Validate(); err != nil {
		return err
	}
	return ctx.Err()
}

// httpsReadOnlyCredentialFileSource opens and closes the underlying
// `cfgremote.OpenCredentialFileStore` handle per `Get` lookup so `OSTree`
// directory descriptors (`openat` FDs on Unix, `*os.Root` handles on Windows)
// are never held open beyond the lookup.
type httpsReadOnlyCredentialFileSource struct {
	view    *gitcfg.View
	hostEnv githost.Environment
}

func (s *httpsReadOnlyCredentialFileSource) Name() string {
	return "https-git-credentials"
}

func (s *httpsReadOnlyCredentialFileSource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	if !strings.EqualFold(req.Destination.Scheme(), "https") {
		return credential.Credential{}, false, nil
	}
	store, err := cfgremote.OpenCredentialFileStore(s.view, s.hostEnv, "")
	if err != nil || store == nil {
		return credential.Credential{}, false, err
	}
	defer func() { _ = store.Close() }()
	return store.Get(ctx, req)
}

func (s *httpsReadOnlyCredentialFileSource) ReportOutcome(ctx context.Context, outcome credential.Outcome) error {
	if err := outcome.Validate(); err != nil {
		return err
	}
	return ctx.Err()
}

// buildHTTPSGitCredentialSources assembles the HTTPS-only Git credential chain
// (`netrc` first, followed by protected user/system `credential.helper` and
// `.git-credentials`) without ever reading repository-local `.git/config` or
// sending credentials over cleartext HTTP (`REQ-mod-private-transport`).
//
// When `getenv` is nil, the real host OS environment (`os.Environ()`,
// `os.UserHomeDir()`, and system `/etc/gitconfig` on Unix) is used; when `getenv`
// is non-nil, lookups and helper subprocess environments are strictly isolated
// to `getenv`.
func buildHTTPSGitCredentialSources(ctx context.Context, netrc *HTTPSNetrc, getenv func(string) string) ([]credential.Source, error) {
	var sources []credential.Source
	if credSrc := netrc.GitCredentialSource(); credSrc != nil {
		sources = append(sources, credSrc)
	}

	var hostEnv githost.Environment
	var sysCfgPath string
	var helperEnv []string

	if getenv == nil {
		hostEnv = githost.SnapshotHostEnvironment()
		sysCfgPath = resolveHostSystemConfigPath(runtime.GOOS)
	} else {
		homeDir := resolveHomeDir(getenv)
		if homeDir == "" &&
			getenv("XDG_CONFIG_HOME") == "" &&
			getenv("GIT_CONFIG_GLOBAL") == "" &&
			getenv("GIT_CONFIG_SYSTEM") == "" {
			return sources, nil
		}
		envMap := make(map[string]string)
		for _, k := range []string{
			"HOME",
			"USERPROFILE",
			"HOMEDRIVE",
			"HOMEPATH",
			"XDG_CONFIG_HOME",
			"GIT_CONFIG_GLOBAL",
			"GIT_CONFIG_SYSTEM",
			"GIT_CONFIG_NOSYSTEM",
			"GH_TOKEN",
			"GITHUB_TOKEN",
			"GLAB_TOKEN",
			"GITLAB_TOKEN",
			"TMPDIR",
			"TMP",
			"TEMP",
			"APPDATA",
			"LOCALAPPDATA",
		} {
			if v := getenv(k); v != "" {
				envMap[k] = v
			}
		}
		if v := cmp.Or(getenv("PATH"), getenv("Path")); v != "" {
			envMap["PATH"] = v
		}
		if v := cmp.Or(getenv("PATHEXT"), getenv("PathExt")); v != "" {
			envMap["PATHEXT"] = v
		}
		if v := cmp.Or(getenv("SYSTEMROOT"), getenv("SystemRoot")); v != "" {
			envMap["SystemRoot"] = v
		}
		if _, hasNoSys := envMap["GIT_CONFIG_NOSYSTEM"]; !hasNoSys && envMap["GIT_CONFIG_SYSTEM"] == "" {
			envMap["GIT_CONFIG_NOSYSTEM"] = "1"
		}
		hostEnv = githost.NewEnvironment(githost.EnvironmentOptions{
			Env:     envMap,
			HomeDir: opt.FromCond(homeDir, homeDir != ""),
			Clock:   githost.DefaultClock(),
			GOOS:    runtime.GOOS,
		})
		helperEnv = make([]string, 0, len(envMap))
		for k, v := range envMap {
			helperEnv = append(helperEnv, k+"="+v)
		}
		slices.Sort(helperEnv)
	}

	prof := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{
		Environment:       hostEnv,
		SystemConfigPath:  sysCfgPath,
		ProgramAuthorizer: githost.AllowProgramRoles(githost.RoleCredentialHelper),
	})
	view, err := cfgfile.LoadProtectedView(ctx, prof)
	if err != nil {
		return nil, err
	}

	helperOpts := cfgremote.DefaultHelperProcessOptions()
	helperOpts.Env = helperEnv
	helperOpts.Authorizer = githost.AllowProgramRoles(githost.RoleCredentialHelper)
	helperOpts.Streamer = githost.ExecProgramStreamer()
	if helperSrc, hErr := cfgremote.NewConfiguredHelperSource(view, helperOpts); hErr == nil && helperSrc != nil {
		sources = append(sources, &httpsReadOnlyGitSource{
			name:              "https-git-helper",
			inner:             helperSrc,
			declineSourceFail: true,
		})
	}

	if probeStore, fErr := cfgremote.OpenCredentialFileStore(view, hostEnv, ""); fErr == nil && probeStore != nil {
		_ = probeStore.Close()
		sources = append(sources, &httpsReadOnlyCredentialFileSource{
			view:    view,
			hostEnv: hostEnv,
		})
	}
	return sources, nil
}
