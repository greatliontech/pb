package fetch

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/greatliontech/git-go/config/profile"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	gitenv "github.com/greatliontech/git-go/host/env"
	"github.com/greatliontech/git-go/host/program"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/pb/internal/config"
	gossh "golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
)

// DefaultWindowsOpenSSHAgentPipe is Windows OpenSSH's standard named pipe path
// when `SSH_AUTH_SOCK` is unset (`REQ-mod-private-transport`).
// Tracked for upstream swap onto `git-go` `v0.3.0` in docs/issues/git-go-v0.3.0-ssh-swap.md.
const DefaultWindowsOpenSSHAgentPipe = `\\.\pipe\openssh-ssh-agent`

const defaultSSHAgentIdleTimeout = 30 * time.Second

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

func isWindowsNamedPipeSyntax(p string) bool {
	if len(p) < len(`\\.\pipe\`) {
		return false
	}
	prefix := strings.ReplaceAll(p[:len(`\\.\pipe\`)], "/", `\`)
	return strings.EqualFold(prefix, `\\.\pipe\`)
}

// validateWindowsNamedPipePath enforces strict local Windows named-pipe syntax
// (`\\.\pipe\<segment>[/<segment>...]`), rejecting remote UNC shares, raw Win32
// device namespaces (`\\.\C:\...`), NUL bytes, empty segments, and `.` / `..`.
func validateWindowsNamedPipePath(raw string) (string, error) {
	if strings.IndexByte(raw, 0) >= 0 {
		return "", fmt.Errorf("%w: Windows named pipe path contains NUL byte", fs.ErrInvalid)
	}
	norm := strings.ReplaceAll(raw, "/", `\`)
	const wantPrefix = `\\.\pipe\`
	if len(norm) <= len(wantPrefix) || !strings.EqualFold(norm[:len(wantPrefix)], wantPrefix) {
		return "", fmt.Errorf("%w: %q is not a local Windows named pipe (want \\\\.\\pipe\\<name>)", fs.ErrInvalid, raw)
	}
	tail := norm[len(wantPrefix):]
	for seg := range strings.SplitSeq(tail, `\`) {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: Windows named pipe %q contains invalid segment %q", fs.ErrInvalid, raw, seg)
		}
	}
	return wantPrefix + tail, nil
}

// WindowsPipeAgentDialer returns a `tssh.AgentDialer` that validates and opens a
// local Windows named pipe (`\\.\pipe\...`), retrying transient `ERROR_PIPE_BUSY`
// contention up to `ctx` cancellation/deadline. Tracked for upstream swap onto
// `git-go` `v0.3.0` in docs/issues/git-go-v0.3.0-ssh-swap.md.
func WindowsPipeAgentDialer(pipePath string) tssh.AgentDialer {
	return tssh.AgentDialerFunc(func(ctx context.Context) (io.ReadWriteCloser, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cleanPipe, err := validateWindowsNamedPipePath(pipePath)
		if err != nil {
			return nil, &tssh.AgentError{Op: "open", Reason: err.Error(), Cause: err}
		}
		rwc, err := dialWindowsNamedPipe(ctx, cleanPipe, openPlatformWindowsNamedPipe, isWindowsPipeBusy)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &tssh.AgentError{Op: "open", Reason: err.Error(), Cause: err}
		}
		return rwc, nil
	})
}

const defaultWindowsPipeBusyMaxWait = 5 * time.Second

func dialWindowsNamedPipe(
	ctx context.Context,
	cleanPipe string,
	openFn func(string) (io.ReadWriteCloser, error),
	isBusy func(error) bool,
) (io.ReadWriteCloser, error) {
	waitCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, defaultWindowsPipeBusyMaxWait)
		defer cancel()
	}
	backoff := 5 * time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		rwc, err := openFn(cleanPipe)
		if err == nil {
			return rwc, nil
		}
		if !isBusy(err) {
			return nil, err
		}
		if timer == nil {
			timer = time.NewTimer(backoff)
		} else {
			timer.Reset(backoff)
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		case <-timer.C:
		}
		backoff = min(backoff*2, 100*time.Millisecond)
	}
}

func resolveHostSSHAgentDialer(goos, sshAuthSock string) (dialer tssh.AgentDialer, opportunistic bool) {
	sock := strings.TrimSpace(sshAuthSock)
	if sock != "" {
		if isWindowsNamedPipeSyntax(sock) || (goos == "windows" && strings.HasPrefix(sock, `\\`)) {
			return WindowsPipeAgentDialer(sock), false
		}
		return tssh.UnixAgentDialer(sock), false
	}
	if goos == "windows" {
		return WindowsPipeAgentDialer(DefaultWindowsOpenSSHAgentPipe), true
	}
	return nil, false
}

type pbAgentSigner struct {
	ctx         context.Context
	dialer      tssh.AgentDialer
	idleTimeout time.Duration
	pub         gossh.PublicKey
}

func (s *pbAgentSigner) PublicKey() gossh.PublicKey { return s.pub }

func (s *pbAgentSigner) Sign(randReader io.Reader, data []byte) (*gossh.Signature, error) {
	return s.SignWithAlgorithm(randReader, data, "")
}

func (s *pbAgentSigner) SignWithAlgorithm(_ io.Reader, data []byte, algorithm string) (*gossh.Signature, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	rpcCtx, cancel := context.WithTimeout(s.ctx, s.idleTimeout)
	defer cancel()

	rwc, err := s.dialer.OpenAgent(rpcCtx)
	if err != nil {
		if s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		return nil, err
	}
	stopCancel := context.AfterFunc(rpcCtx, func() {
		_ = rwc.Close()
	})
	defer func() {
		stopCancel()
		_ = rwc.Close()
	}()
	if dl, ok := rwc.(interface{ SetDeadline(time.Time) error }); ok {
		_ = dl.SetDeadline(time.Now().Add(s.idleTimeout))
	}

	ag := sshagent.NewClient(rwc)
	var flags sshagent.SignatureFlags
	switch algorithm {
	case gossh.KeyAlgoRSASHA256, gossh.CertAlgoRSASHA256v01:
		flags = sshagent.SignatureFlagRsaSha256
	case gossh.KeyAlgoRSASHA512, gossh.CertAlgoRSASHA512v01:
		flags = sshagent.SignatureFlagRsaSha512
	}
	if flags != 0 {
		sig, sErr := ag.SignWithFlags(s.pub, data, flags)
		if sErr != nil {
			if s.ctx.Err() != nil {
				return nil, s.ctx.Err()
			}
			return nil, &tssh.AgentError{Op: "sign", Reason: sErr.Error(), Cause: sErr}
		}
		return sig, nil
	}
	sig, sErr := ag.Sign(s.pub, data)
	if sErr != nil {
		if s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		return nil, &tssh.AgentError{Op: "sign", Reason: sErr.Error(), Cause: sErr}
	}
	return sig, nil
}

// newMergedSSHAuthProvider combines identities from `agentDialer` (when non-nil)
// and readable unencrypted `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` key files in
// `homeDir` into a single deduplicated `gossh.PublicKeys(...)` `AuthMethod` so
// `golang.org/x/crypto/ssh` tries every candidate key before marking `"publickey"`
// exhausted (`REQ-mod-private-transport`; see docs/issues/git-go-v0.3.0-ssh-swap.md).
func newMergedSSHAuthProvider(agentDialer tssh.AgentDialer, opportunisticAgent bool, homeDir string, idleTimeout time.Duration) tssh.AuthProvider {
	if idleTimeout <= 0 {
		idleTimeout = defaultSSHAgentIdleTimeout
	}
	defaultKeyNames := []string{"id_ed25519", "id_ecdsa", "id_rsa"}

	return tssh.AuthProviderFunc(func(ctx context.Context, _ tssh.AuthRequest) ([]gossh.AuthMethod, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var signers []gossh.Signer
		var seenWire [][]byte
		addSigner := func(s gossh.Signer) {
			if s == nil || s.PublicKey() == nil {
				return
			}
			wire := s.PublicKey().Marshal()
			for _, prev := range seenWire {
				if bytes.Equal(prev, wire) {
					return
				}
			}
			seenWire = append(seenWire, slices.Clone(wire))
			signers = append(signers, s)
		}

		var agentErr error
		if agentDialer != nil {
			listCtx, cancelList := context.WithTimeout(ctx, idleTimeout)
			pubs, err := tssh.ListAgentPublicKeys(listCtx, agentDialer)
			cancelList()
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if !(opportunisticAgent && errors.Is(err, fs.ErrNotExist)) {
					agentErr = err
				}
			} else {
				for _, pub := range pubs {
					addSigner(&pbAgentSigner{
						ctx:         ctx,
						dialer:      agentDialer,
						idleTimeout: idleTimeout,
						pub:         pub,
					})
				}
			}
		}

		var keyErrs []error
		if homeDir != "" {
			sshDir := filepath.Join(homeDir, ".ssh")
			for _, name := range defaultKeyNames {
				p := filepath.Join(sshDir, name)
				st, err := os.Stat(p)
				if err != nil {
					if !errors.Is(err, fs.ErrNotExist) {
						keyErrs = append(keyErrs, fmt.Errorf("stat %s: %w", p, err))
					}
					continue
				}
				if !st.Mode().IsRegular() {
					continue
				}
				raw, rErr := os.ReadFile(p)
				if rErr != nil {
					keyErrs = append(keyErrs, fmt.Errorf("reading %s: %w", p, rErr))
					continue
				}
				signer, pErr := gossh.ParsePrivateKey(raw)
				if pErr != nil {
					keyErrs = append(keyErrs, fmt.Errorf("parsing %s: %w", p, pErr))
					continue
				}
				addSigner(signer)
			}
		}

		if len(signers) > 0 {
			return []gossh.AuthMethod{gossh.PublicKeys(signers...)}, nil
		}
		if len(keyErrs) > 0 && agentErr != nil {
			return nil, fmt.Errorf("%w: %w", credential.ErrInvalidCredential, errors.Join(append([]error{agentErr}, keyErrs...)...))
		}
		if len(keyErrs) > 0 {
			return nil, fmt.Errorf("%w: %w", credential.ErrInvalidCredential, errors.Join(keyErrs...))
		}
		if agentErr != nil {
			return nil, agentErr
		}
		return nil, fmt.Errorf("%w: no SSH agent identities or readable unencrypted ~/.ssh/{id_ed25519,id_ecdsa,id_rsa} keys found", credential.ErrNoCredential)
	})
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

	var hostEnv gitenv.Environment
	var sysCfgPath string
	var helperEnv []string

	if getenv == nil {
		hostEnv = gitenv.SnapshotHostEnvironment()
		if runtime.GOOS != "windows" {
			sysCfgPath = "/etc/gitconfig"
		}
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
			"PATH",
			"GH_TOKEN",
			"GITHUB_TOKEN",
			"GLAB_TOKEN",
			"GITLAB_TOKEN",
			"TMPDIR",
			"TMP",
			"TEMP",
			"APPDATA",
			"LOCALAPPDATA",
			"SYSTEMROOT",
		} {
			if v := getenv(k); v != "" {
				envMap[k] = v
			}
		}
		if _, hasNoSys := envMap["GIT_CONFIG_NOSYSTEM"]; !hasNoSys && envMap["GIT_CONFIG_SYSTEM"] == "" {
			envMap["GIT_CONFIG_NOSYSTEM"] = "1"
		}
		hostEnv = gitenv.NewEnvironment(gitenv.EnvironmentOptions{
			Env:        envMap,
			HomeDir:    homeDir,
			HasHomeDir: homeDir != "",
			Clock:      time.Now,
		})
		helperEnv = make([]string, 0, len(envMap))
		for k, v := range envMap {
			helperEnv = append(helperEnv, k+"="+v)
		}
		slices.Sort(helperEnv)
	}

	prof := profile.LikeGitProfile(profile.LikeGitOptions{
		Environment:       hostEnv,
		SystemConfigPath:  sysCfgPath,
		ProgramAuthorizer: program.AllowProgramRoles(program.RoleCredentialHelper),
	})
	view, err := profile.LoadProtectedView(ctx, prof)
	if err != nil {
		return nil, err
	}

	helperOpts := cfgremote.DefaultHelperProcessOptions()
	helperOpts.Env = helperEnv
	helperOpts.Authorizer = program.AllowProgramRoles(program.RoleCredentialHelper)
	helperOpts.Streamer = newCrossPlatformHelperStreamer()
	if helperSrc, hErr := cfgremote.NewConfiguredHelperSource(view, helperOpts); hErr == nil && helperSrc != nil {
		sources = append(sources, &httpsReadOnlyGitSource{
			name:              "https-git-helper",
			inner:             helperSrc,
			declineSourceFail: true,
		})
	}

	if fileStore, fErr := cfgremote.OpenCredentialFileStore(view, hostEnv, ""); fErr == nil && fileStore != nil {
		sources = append(sources, &httpsReadOnlyGitSource{
			name:  "https-git-credentials",
			inner: fileStore,
		})
	}
	return sources, nil
}

func newCrossPlatformHelperStreamer() program.ProgramStreamer {
	base := program.ExecProgramStreamer()
	return program.ProgramStreamerFunc(func(ctx context.Context, req program.ProgramRequest) (program.RunningProgram, error) {
		if runtime.GOOS == "windows" && req.Program == "/bin/sh" {
			if _, err := os.Stat(req.Program); err != nil {
				if len(req.Args) == 2 && req.Args[0] == "-c" {
					if prog, args, ok := splitSimpleWindowsHelperCmd(req.Args[1]); ok {
						req.Program = prog
						req.Args = args
					}
				}
			}
		}
		rp, err := base.StartProgram(ctx, req)
		if err != nil {
			return nil, err
		}
		return helperRunningProgram{RunningProgram: rp}, nil
	})
}

type helperRunningProgram struct {
	program.RunningProgram
}

func (p helperRunningProgram) Stdin() io.WriteCloser {
	in := p.RunningProgram.Stdin()
	if in == nil {
		return nil
	}
	return epipeTolerantStdin{WriteCloser: in}
}

// epipeTolerantStdin ignores broken-pipe errors when writing credential-helper
// input so static one-liner helpers (e.g., `!printf 'username=...\npassword=...\n'`)
// that emit credentials and exit without reading stdin do not race with parent
// stdin writes under CPU contention (matching C Git's `run_credential_helper`
// and Go stdlib `os/exec` `skipStdinCopyError`). Non-zero helper exits are
// still enforced by `Wait()`.
type epipeTolerantStdin struct {
	io.WriteCloser
}

func (w epipeTolerantStdin) Write(p []byte) (int, error) {
	n, err := w.WriteCloser.Write(p)
	if err != nil && isHelperStdinBrokenPipe(err) {
		return len(p), nil
	}
	return n, err
}

func (w epipeTolerantStdin) Close() error {
	err := w.WriteCloser.Close()
	if err != nil && isHelperStdinBrokenPipe(err) {
		return nil
	}
	return err
}

func isHelperStdinBrokenPipe(err error) bool {
	if runtime.GOOS == "windows" {
		const (
			winErrBrokenPipe = syscall.Errno(0x6d) // ERROR_BROKEN_PIPE
			winErrNoData     = syscall.Errno(0xe8) // ERROR_NO_DATA ("The pipe is being closed.")
		)
		var errno syscall.Errno
		return errors.As(err, &errno) && (errno == winErrBrokenPipe || errno == winErrNoData)
	}
	return errors.Is(err, syscall.EPIPE)
}

func splitSimpleWindowsHelperCmd(cmdLine string) (string, []string, bool) {
	if strings.ContainsAny(cmdLine, "|&;<>()$`\r\n*?[#~%") {
		return "", nil, false
	}
	var tokens []string
	var cur strings.Builder
	inQuote := byte(0)
	for i := 0; i < len(cmdLine); i++ {
		c := cmdLine[i]
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"', '\'':
			inQuote = c
		case ' ', '\t':
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(c)
		}
	}
	if inQuote != 0 {
		return "", nil, false
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	if len(tokens) == 0 || strings.Contains(tokens[0], "=") {
		return "", nil, false
	}
	return tokens[0], tokens[1:], true
}
