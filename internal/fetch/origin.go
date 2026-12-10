package fetch

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/pb/internal/config"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/net/html"
)

// ErrNoModulePath indicates no module path was provided and none could be derived from Git `origin`.
var ErrNoModulePath = errors.New("cannot derive module path from Git origin")

const (
	maxMetaResponseBytes = 1 << 20 // 1 MiB cap for ?pb-get=1 HTML head discovery
	maxHTTPSRedirects    = 10
)

// Origin describes the resolved canonical HTTPS Git repository and repository-relative
// `<subpath>` for a module path (`REQ-mod-origin-discovery`, `REQ-mod-private-transport`).
type Origin struct {
	CanonicalRepoURL string      // `https://<host>/<repo-path>` without `.git` or trailing `/`
	HTTPSDialURL     string      // `https://<host>/<repo-path>[.git]` preserving explicit `.git` for HTTP transport
	Host             string      // lowercase repository hostname
	RepoPath         string      // clean `<repo-path>` without leading/trailing `/` or `.git`
	DialRepoPath     string      // `<repo-path>[.git]` preserving explicit `.git` for SSH transport
	Subpath          string      // clean repository-relative `<subpath>` (`""` at repository root)
	SSHEndpoint      SSHEndpoint // optional user/host/port override from matching `ssh` / `PBSSH` rule
}

// SSHDialURL formats `ssh://<user>@<host>[:<port>]/<repo-path>`, applying `o.SSHEndpoint`
// and any explicit `sshHostOverride` (`host` or `host:port`).
func (o Origin) SSHDialURL(sshHostOverride string) string {
	return o.SSHDialURLWithEndpoint(o.SSHEndpoint, sshHostOverride)
}

// SSHDialURLWithEndpoint formats `ssh://<user>@<host>[:<port>]/<repo-path>` using `ep`
// (defaulting user to `"git"` and host to `o.Host`) and optional `sshHostOverride`.
func (o Origin) SSHDialURLWithEndpoint(ep SSHEndpoint, sshHostOverride string) string {
	user := cmp.Or(ep.User, "git")
	targetHost := cmp.Or(ep.Host, o.Host)
	var hostPort string
	switch {
	case sshHostOverride != "":
		hostPort = sshHostOverride
	case ep.Port > 0:
		hostPort = net.JoinHostPort(targetHost, strconv.Itoa(ep.Port))
	case strings.Contains(targetHost, ":") && !strings.HasPrefix(targetHost, "["):
		hostPort = "[" + targetHost + "]"
	default:
		hostPort = targetHost
	}
	return "ssh://" + user + "@" + hostPort + "/" + o.DialRepoPath
}

// ParseCanonicalRepoURL validates an `https://` Git repository URL (rejecting cleartext HTTP,
// credentials, query strings, fragments, empty paths, or `.` / `..` segments) and returns
// `(canonicalRepoURL, dialHTTPSURL, host, repoPath, dialRepoPath, err)`.
func ParseCanonicalRepoURL(raw string) (canonicalURL, dialURL, host, repoPath, dialRepoPath string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", "", "", fmt.Errorf("invalid repository URL %q: %w", raw, err)
	}
	if u.Scheme != "https" {
		return "", "", "", "", "", fmt.Errorf("repository URL %q must use https scheme", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return "", "", "", "", "", fmt.Errorf("repository URL %q must not contain credentials, query, or fragment", raw)
	}
	lowerHost := strings.ToLower(u.Host)
	trimmedPath := strings.Trim(u.Path, "/")
	if trimmedPath == "" {
		return "", "", "", "", "", fmt.Errorf("repository URL %q must have a non-empty repository path", raw)
	}
	for seg := range strings.SplitSeq(trimmedPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", "", "", "", fmt.Errorf("repository URL %q contains invalid path segment %q", raw, seg)
		}
	}
	cleanRepoPath := strings.TrimSuffix(trimmedPath, ".git")
	if cleanRepoPath == "" || strings.HasSuffix(cleanRepoPath, "/") {
		return "", "", "", "", "", fmt.Errorf("repository URL %q has empty repository name before .git", raw)
	}
	canonicalURL = "https://" + lowerHost + "/" + cleanRepoPath
	dialURL = "https://" + lowerHost + "/" + trimmedPath
	return canonicalURL, dialURL, lowerHost, cleanRepoPath, trimmedPath, nil
}

// PathMatcherList matches module paths against comma-separated `noproxy`
// path-prefix globs (`REQ-mod-private-transport`, `REQ-mod-proxy-protocol`).
type PathMatcherList = config.PathMatcherList

// CompilePathMatchers compiles a comma-separated list of path-prefix globs.
func CompilePathMatchers(raw string) (PathMatcherList, error) {
	return config.CompilePathMatchers(raw)
}

// HTTPSNetrc holds parsed host-exact `.netrc` credentials restricted strictly to HTTPS (`REQ-mod-private-transport`).
type HTTPSNetrc struct {
	src *credential.NetrcSource
}

// LoadHTTPSNetrc loads `.netrc` from `explicitPath` (failing closed if missing/malformed)
// or from `~/.netrc` / `~/_netrc` in `homeDir` when `explicitPath == ""` (treating ENOENT as empty),
// ignoring `default` entries and never supplying credentials over cleartext HTTP (`REQ-mod-private-transport`).
func LoadHTTPSNetrc(explicitPath, homeDir string) (*HTTPSNetrc, error) {
	var data []byte
	if explicitPath != "" {
		b, err := os.ReadFile(explicitPath)
		if err != nil {
			return nil, fmt.Errorf("reading netrc %s: %w", explicitPath, err)
		}
		data = b
	} else if homeDir != "" {
		candidates := []string{
			filepath.Join(homeDir, ".netrc"),
			filepath.Join(homeDir, "_netrc"),
		}
		for _, cand := range candidates {
			b, err := os.ReadFile(cand)
			if err == nil {
				data = b
				break
			}
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("reading %s: %w", cand, err)
			}
		}
		if data == nil {
			return &HTTPSNetrc{}, nil
		}
	} else {
		return &HTTPSNetrc{}, nil
	}

	src, err := credential.NewNetrcSource(data, credential.NetrcOptions{
		Name:         "netrc",
		AllowDefault: false,
	})
	if err != nil {
		return nil, fmt.Errorf("parsing netrc: %w", err)
	}
	return &HTTPSNetrc{src: src}, nil
}

// LookupHTTPS returns `(login, password, true)` iff `u` uses `https` and has a host-exact
// non-`default` entry in `.netrc`. Cleartext `http` ALWAYS returns `("", "", false)`.
func (n *HTTPSNetrc) LookupHTTPS(u *url.URL) (login, password string, ok bool) {
	if n == nil || n.src == nil || u == nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", "", false
	}
	dest, err := credential.NewDestination("https", u.Host, u.Path)
	if err != nil {
		return "", "", false
	}
	cred, found, err := n.src.Get(context.Background(), credential.Request{Destination: dest})
	if err != nil || !found {
		return "", "", false
	}
	return cred.Username(), cred.Password(), true
}

// GitCredentialSource adapts `HTTPSNetrc` into a `git-go` `credential.Source`
// that refuses non-HTTPS requests (`REQ-mod-private-transport`).
func (n *HTTPSNetrc) GitCredentialSource() credential.Source {
	if n == nil || n.src == nil {
		return nil
	}
	return &httpsOnlyCredSource{inner: n.src}
}

type httpsOnlyCredSource struct {
	inner *credential.NetrcSource
}

func (s *httpsOnlyCredSource) Name() string { return "https-netrc" }

func (s *httpsOnlyCredSource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	if !strings.EqualFold(req.Destination.Scheme(), "https") {
		return credential.Credential{}, false, nil
	}
	return s.inner.Get(ctx, req)
}

func (s *httpsOnlyCredSource) ReportOutcome(ctx context.Context, outcome credential.Outcome) error {
	return s.inner.ReportOutcome(ctx, outcome)
}

// buildKnownHostsVerifier constructs a `git-go` `tssh.HostKeyVerifier` backed by OpenSSH `known_hosts`
// (`SSH_KNOWN_HOSTS` when non-empty, else user `~/.ssh/known_hosts` and system `/etc/ssh/ssh_known_hosts`
// or `%ProgramData%\ssh\ssh_known_hosts` on Windows; `REQ-mod-private-transport`).
func buildKnownHostsVerifier(sshKnownHostsEnv, homeDir, programData string) (tssh.HostKeyVerifier, error) {
	var files []string
	if strings.TrimSpace(sshKnownHostsEnv) != "" {
		for p := range strings.SplitSeq(sshKnownHostsEnv, string(os.PathListSeparator)) {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, err := os.Stat(p); err != nil {
				return nil, fmt.Errorf("SSH_KNOWN_HOSTS %q: %w", p, err)
			}
			files = append(files, p)
		}
	} else {
		for _, c := range defaultKnownHostsCandidates(runtime.GOOS, homeDir, programData) {
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				files = append(files, c)
			}
		}
	}
	if len(files) == 0 {
		return tssh.HostKeyVerifierFunc(func(_ context.Context, req tssh.HostKeyCheckRequest) error {
			return fmt.Errorf("SSH host key verification failed for %s: no known_hosts file found", req.Host)
		}), nil
	}
	cb, err := loadKnownHostsCallback(files)
	if err != nil {
		return nil, fmt.Errorf("parsing known_hosts: %w", err)
	}
	return tssh.HostKeyCallbackVerifier(cb), nil
}

// dummyEd25519KnownHostsKey is used solely to validate marker and host-pattern syntax via
// `knownhosts.New` before commenting out valid lines that carry post-quantum or otherwise
// unrecognized SSH public-key algorithms (`ssh-mldsa44-ed25519`, `ssh-slhdsa-*`, etc.).
// It is never inserted into the returned live `HostKeyCallback` database.
const dummyEd25519KnownHostsKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func loadKnownHostsCallback(files []string) (gossh.HostKeyCallback, error) {
	cb, err := knownhosts.New(files...)
	if err == nil || !strings.Contains(err.Error(), "ssh: unknown key algorithm:") {
		return cb, err
	}

	tmpDir, mkErr := os.MkdirTemp("", "pb-knownhosts-*")
	if mkErr != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	sanitizedFiles := make([]string, len(files))
	tempToOrig := make(map[string]string)

	for i, fn := range files {
		raw, rErr := os.ReadFile(fn)
		if rErr != nil {
			return nil, rErr
		}
		sanitized, syntaxProbe, changed := sanitizeUnknownAlgoKnownHosts(raw)
		if !changed {
			sanitizedFiles[i] = fn
			continue
		}
		// Validate every skipped line's marker and host pattern through `knownhosts.New`
		// using a dummy Ed25519 key so malformed markers, host patterns, or hashed salts
		// still fail closed with the exact filename and 1-based line number.
		probePath := filepath.Join(tmpDir, fmt.Sprintf("probe_%d", i))
		if wErr := os.WriteFile(probePath, syntaxProbe, 0o600); wErr != nil {
			return nil, wErr
		}
		if _, pErr := knownhosts.New(probePath); pErr != nil {
			return nil, errors.New(strings.ReplaceAll(pErr.Error(), probePath, fn))
		}

		cleanPath := filepath.Join(tmpDir, fmt.Sprintf("clean_%d", i))
		if wErr := os.WriteFile(cleanPath, sanitized, 0o600); wErr != nil {
			return nil, wErr
		}
		sanitizedFiles[i] = cleanPath
		tempToOrig[cleanPath] = fn
	}

	cb, err = knownhosts.New(sanitizedFiles...)
	if err != nil {
		msg := err.Error()
		for tmpPath, origPath := range tempToOrig {
			msg = strings.ReplaceAll(msg, tmpPath, origPath)
		}
		return nil, errors.New(msg)
	}
	return cb, nil
}

func sanitizeUnknownAlgoKnownHosts(raw []byte) (sanitized []byte, syntaxProbe []byte, changed bool) {
	lines := bytes.Split(raw, []byte{'\n'})
	var cleanBuf, probeBuf bytes.Buffer
	for idx, rawLine := range lines {
		line := bytes.TrimSuffix(rawLine, []byte{'\r'})
		trimmed := bytes.Trim(line, " \t")
		if len(trimmed) > 0 && trimmed[0] != '#' {
			if prefix, ok := parseUnknownAlgoKnownHostsPrefix(trimmed); ok {
				changed = true
				cleanBuf.WriteByte('#')
				probeBuf.WriteString(prefix)
				probeBuf.WriteByte(' ')
				probeBuf.WriteString(dummyEd25519KnownHostsKey)
				if idx+1 < len(lines) {
					cleanBuf.WriteByte('\n')
					probeBuf.WriteByte('\n')
				}
				continue
			}
		}
		cleanBuf.Write(line)
		probeBuf.WriteByte('#')
		if idx+1 < len(lines) {
			cleanBuf.WriteByte('\n')
			probeBuf.WriteByte('\n')
		}
	}
	return cleanBuf.Bytes(), probeBuf.Bytes(), changed
}

func nextKnownHostsWord(line []byte) (string, []byte) {
	i := bytes.IndexAny(line, " \t")
	if i == -1 {
		return string(line), nil
	}
	return string(line[:i]), bytes.Trim(line[i:], " \t")
}

func parseUnknownAlgoKnownHostsPrefix(trimmed []byte) (markerAndHost string, ok bool) {
	rest := trimmed
	var marker string
	if w, next := nextKnownHostsWord(rest); w == "@cert-authority" || w == "@revoked" {
		marker = w
		rest = next
	}
	host, rest := nextKnownHostsWord(rest)
	if host == "" || host[0] == '@' || len(rest) == 0 {
		return "", false
	}
	wantType, rest := nextKnownHostsWord(rest)
	if wantType == "" || len(rest) == 0 {
		return "", false
	}
	keyBlob, _ := nextKnownHostsWord(rest)
	if keyBlob == "" {
		return "", false
	}
	keyBytes, err := base64.StdEncoding.DecodeString(keyBlob)
	if err != nil || len(keyBytes) <= 4 {
		return "", false
	}
	algoLen := binary.BigEndian.Uint32(keyBytes[:4])
	if algoLen == 0 || uint64(len(keyBytes)-4) <= uint64(algoLen) {
		return "", false
	}
	if string(keyBytes[4:4+algoLen]) != wantType {
		return "", false
	}
	_, pErr := gossh.ParsePublicKey(keyBytes)
	if pErr == nil || pErr.Error() != "ssh: unknown key algorithm: "+wantType {
		return "", false
	}
	if marker != "" {
		return marker + " " + host, true
	}
	return host, true
}

func defaultKnownHostsCandidates(goos, homeDir, programData string) []string {
	var candidates []string
	if homeDir != "" {
		candidates = append(candidates,
			filepath.Join(homeDir, ".ssh", "known_hosts"),
			filepath.Join(homeDir, ".ssh", "known_hosts2"),
		)
	}
	if goos == "windows" {
		pd := strings.TrimSpace(programData)
		if pd == "" {
			pd = `C:\ProgramData`
		}
		candidates = append(candidates,
			filepath.Join(pd, "ssh", "ssh_known_hosts"),
			filepath.Join(pd, "ssh", "ssh_known_hosts2"),
		)
	} else {
		candidates = append(candidates, "/etc/ssh/ssh_known_hosts", "/etc/ssh/ssh_known_hosts2")
	}
	return candidates
}

// OriginPath derives the canonical `pb` module path for `dir` from the enclosing Git repository's
// `origin` remote URL and `dir`'s path relative to the repository worktree root via `git-go`.
func OriginPath(ctx context.Context, dir string, getenv func(string) string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	absRaw, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}
	absDir, err := config.EvalExistingPath(absRaw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}

	discOpts, err := ResolveGitDiscoveryOptions(ctx, getenv)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}

	layout, err := git.Discover(ctx, absDir, discOpts)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}
	if layout.WorktreeRoot == "" {
		return "", fmt.Errorf("%w: bare Git repository has no worktree", ErrNoModulePath)
	}

	wtAbs, err := filepath.Abs(layout.WorktreeRoot)
	if err != nil {
		wtAbs = filepath.Clean(layout.WorktreeRoot)
	}
	wtRoot, err := config.EvalExistingPath(wtAbs)
	if err != nil {
		wtRoot = wtAbs
	}
	rel, err := filepath.Rel(wtRoot, absDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s lies outside Git worktree %s", ErrNoModulePath, absDir, wtRoot)
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "." {
		relSlash = ""
	}

	store := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir: layout.CommonDir,
		GitDir:    layout.GitDir,
	})
	objFmt := layout.Format.ObjectFormat
	if !objFmt.Valid() {
		objFmt = object.SHA1
	}
	remotes, err := store.ListRemotes(ctx, objFmt)
	if err != nil {
		return "", fmt.Errorf("%w: reading Git remotes: %v", ErrNoModulePath, err)
	}
	var urls []string
	for _, r := range remotes {
		if r.Name == "origin" {
			urls = r.FetchURLs
			break
		}
	}
	if len(urls) == 0 {
		rawURLs, rErr := store.ReadRawRemoteURLs(ctx, "origin", false)
		if rErr != nil {
			return "", fmt.Errorf("%w: reading Git origin remote: %v", ErrNoModulePath, rErr)
		}
		urls = rawURLs
	}
	if len(urls) == 0 {
		return "", fmt.Errorf("%w: Git repository has no origin remote URL", ErrNoModulePath)
	}

	basePath, err := SpellOrigin(urls[0])
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}
	fullPath := basePath
	if relSlash != "" {
		fullPath = basePath + "/" + relSlash
	}
	if err := config.ValidateModulePath(fullPath); err != nil {
		return "", fmt.Errorf("%w: origin %s: %v", ErrNoModulePath, urls[0], err)
	}
	return fullPath, nil
}

// SpellOrigin converts a Git remote URL (`https://github.com/o/r.git`, `ssh://git@github.com/o/r`,
// or SCP-style `git@github.com:o/r.git`) into a canonical `pb` module path (`github.com/o/r`),
// rejecting ports, query strings, fragments, and invalid module path segments.
func SpellOrigin(raw string) (string, error) {
	if strings.Contains(raw, "#") || strings.Contains(raw, "?") {
		return "", fmt.Errorf("origin %s: module path cannot carry a query or fragment", raw)
	}
	var host, p string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("origin %s: %v", raw, err)
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "http", "ssh", "git":
		default:
			return "", fmt.Errorf("origin %s: unsupported URL scheme %q", raw, u.Scheme)
		}
		if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
			return "", fmt.Errorf("origin %s: module path cannot carry a port", raw)
		}
		if u.RawQuery != "" || u.ForceQuery {
			return "", fmt.Errorf("origin %s: module path cannot carry a query or fragment", raw)
		}
		host, p = u.Hostname(), u.EscapedPath()
	} else {
		addr, err := transport.ParseAddressWithSyntax(raw, transport.PathSyntaxPOSIX)
		if err != nil {
			return "", fmt.Errorf("origin %s: %v", raw, err)
		}
		if !addr.IsSCP() {
			return "", fmt.Errorf("origin %s: expected URL or user@host:path", raw)
		}
		if addr.HasPort() {
			return "", fmt.Errorf("origin %s: module path cannot carry a port", raw)
		}
		if addr.HasQuery() {
			return "", fmt.Errorf("origin %s: module path cannot carry a query or fragment", raw)
		}
		host, p = addr.Host(), addr.Path()
	}
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	mp := strings.ToLower(host) + "/" + p
	if err := config.ValidateModulePath(mp); err != nil {
		return "", fmt.Errorf("origin %s: %v", raw, err)
	}
	return mp, nil
}

// parseSSHAddressForMatcher extracts `(modulePath, user, host, repoPath, dialRepoPath, true)`
// solely from explicit `ssh://[<user>@]<host>/<repo-path>[.git]` URLs and SCP-style
// `[<user>@]<host>:<repo-path>[.git]` SSH addresses that carry no port, password, query, or
// fragment. Non-SSH schemes (`http://`, `git://`, `https://`, `file://`) return `ok == false`
// so `DialRemoteRepo` never rewrites disallowed cleartext schemes into `ssh://`.
func parseSSHAddressForMatcher(raw string) (modPath, user, host, repoPath, dialRepoPath string, ok bool) {
	if strings.Contains(raw, "#") || strings.Contains(raw, "?") {
		return "", "", "", "", "", false
	}
	var rawPath string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || !strings.EqualFold(u.Scheme, "ssh") {
			return "", "", "", "", "", false
		}
		if u.Port() != "" || strings.HasSuffix(u.Host, ":") || u.RawQuery != "" || u.ForceQuery {
			return "", "", "", "", "", false
		}
		if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				return "", "", "", "", "", false
			}
			user = u.User.Username()
		}
		host = strings.ToLower(u.Hostname())
		rawPath = strings.Trim(u.EscapedPath(), "/")
	} else {
		addr, err := transport.ParseAddressWithSyntax(raw, transport.PathSyntaxPOSIX)
		if err != nil || !addr.IsSCP() || addr.HasPort() || addr.HasQuery() {
			return "", "", "", "", "", false
		}
		user = addr.User()
		host = strings.ToLower(addr.Host())
		rawPath = strings.Trim(addr.Path(), "/")
	}
	if rawPath == "" {
		return "", "", "", "", "", false
	}
	repoPath = strings.TrimSuffix(rawPath, ".git")
	dialRepoPath = repoPath
	if strings.HasSuffix(rawPath, ".git") {
		dialRepoPath += ".git"
	}
	modPath = host + "/" + repoPath
	if err := config.ValidateModulePath(modPath); err != nil {
		return "", "", "", "", "", false
	}
	return modPath, user, host, repoPath, dialRepoPath, true
}

// originDiscoveryOptions configures `DiscoverOrigin`.
type originDiscoveryOptions struct {
	HTTPClient    *http.Client // optional TLS-configured HTTP client (must still use Jar == nil)
	TLSRootCAs    *tls.Config  // optional TLS config for custom roots in tests
	Netrc         *HTTPSNetrc
	SSHMatchers   SSHMatcherList
	ProbeGitRepo  func(ctx context.Context, origin Origin, useSSH bool) (bool, error)
	MetaURLMapper func(modulePath string) string // optional test hook mapping `modulePath` to `https://<test-host>/<path>?pb-get=1`
}

// discoverOrigin resolves `modulePath` to its canonical HTTPS Git repository URL and
// repository-relative `<subpath>` under strict `REQ-mod-origin-discovery` precedence:
//  1. Explicit `.git` path segment.
//  2. Unless `SSHMatchers` matches `modulePath`, `GET https://<module-path>?pb-get=1` `<meta name="pb-import" content="<prefix> git <https-repo-url>">` inside `<head>`.
//  3. Increasing-prefix `ls-remote` probing via `git-go` (never probing bare hostname).
func discoverOrigin(ctx context.Context, modulePath string, opts originDiscoveryOptions) (Origin, error) {
	if err := config.ValidateModulePath(modulePath); err != nil {
		return Origin{}, err
	}
	if err := ctx.Err(); err != nil {
		return Origin{}, err
	}
	sshEndpoint, useSSH := opts.SSHMatchers.Resolve(modulePath)
	host, rest, _ := strings.Cut(modulePath, "/")
	segs := strings.Split(rest, "/")

	// 1. Explicit `.git` segment splits `<repo-prefix>` from `<subpath>` without network I/O.
	for i, seg := range segs {
		if len(seg) > len(".git") && strings.HasSuffix(seg, ".git") {
			dialRepoPath := strings.Join(segs[:i+1], "/")
			cleanRepoPath := strings.TrimSuffix(dialRepoPath, ".git")
			subpath := strings.Join(segs[i+1:], "/")
			return Origin{
				CanonicalRepoURL: "https://" + host + "/" + cleanRepoPath,
				HTTPSDialURL:     "https://" + host + "/" + dialRepoPath,
				Host:             host,
				RepoPath:         cleanRepoPath,
				DialRepoPath:     dialRepoPath,
				Subpath:          subpath,
				SSHEndpoint:      sshEndpoint,
			}, nil
		}
	}

	// 2. HTTPS `GET https://<module-path>?pb-get=1` `<head>` meta-tag discovery (skipped when SSH routing matches `modulePath`).
	if !useSSH {
		metaOrigin, foundMeta, metaErr := discoverViaMetaTag(ctx, modulePath, opts)
		if metaErr != nil {
			return Origin{}, metaErr
		}
		if foundMeta {
			return metaOrigin, nil
		}
	}

	// 3. Prefix `ls-remote` probing in increasing segment length (never probing bare hostname).
	if opts.ProbeGitRepo == nil {
		return Origin{}, fmt.Errorf("%w: no Git repository found for %q", ErrOriginNotFound, modulePath)
	}
	var probeErrs []error
	for k := 1; k <= len(segs); k++ {
		if err := ctx.Err(); err != nil {
			return Origin{}, err
		}
		repoPath := strings.Join(segs[:k], "/")
		subpath := strings.Join(segs[k:], "/")
		cand := Origin{
			CanonicalRepoURL: "https://" + host + "/" + repoPath,
			HTTPSDialURL:     "https://" + host + "/" + repoPath,
			Host:             host,
			RepoPath:         repoPath,
			DialRepoPath:     repoPath,
			Subpath:          subpath,
			SSHEndpoint:      sshEndpoint,
		}
		ok, err := opts.ProbeGitRepo(ctx, cand, useSSH)
		if err != nil {
			if ctx.Err() != nil {
				return Origin{}, ctx.Err()
			}
			probeErrs = append(probeErrs, err)
			continue
		}
		if ok {
			return cand, nil
		}
	}
	if len(probeErrs) > 0 {
		return Origin{}, fmt.Errorf("%w: %s: %w", ErrOriginNotFound, modulePath, errors.Join(probeErrs...))
	}
	return Origin{}, fmt.Errorf("%w: no answering Git repository found for %s", ErrOriginNotFound, modulePath)
}

func discoverViaMetaTag(ctx context.Context, modulePath string, opts originDiscoveryOptions) (Origin, bool, error) {
	if err := ctx.Err(); err != nil {
		return Origin{}, false, err
	}
	targetURL := "https://" + modulePath + "?pb-get=1"
	if opts.MetaURLMapper != nil {
		targetURL = opts.MetaURLMapper(modulePath)
	}
	if targetURL == "" {
		return Origin{}, false, nil
	}

	body, status, err := doBoundedHTTPSGet(ctx, targetURL, maxMetaResponseBytes, opts.HTTPClient, opts.TLSRootCAs, opts.Netrc)
	if err != nil {
		if ctx.Err() != nil {
			return Origin{}, false, ctx.Err()
		}
		// When `?pb-get=1` is unreachable or returns HTTP 4xx/5xx on a non-vanity forge,
		// fall through to `ls-remote` unless an HTML `<head>` contained a malformed `pb-import` tag.
		return Origin{}, false, nil
	}
	if status < 200 || status >= 300 {
		return Origin{}, false, nil
	}
	return parsePBImportHead(modulePath, body)
}

func parsePBImportHead(modulePath string, htmlBytes []byte) (Origin, bool, error) {
	tok := html.NewTokenizer(bytes.NewReader(htmlBytes))
	type importTag struct {
		prefix       string
		canonicalURL string
		dialURL      string
		host         string
		repoPath     string
		dialRepoPath string
	}
	byPrefix := make(map[string]importTag)
	var best *importTag
	bestScore := -1

	for {
		tt := tok.Next()
		switch tt {
		case html.ErrorToken:
			if err := tok.Err(); err != nil && err != io.EOF {
				return Origin{}, false, fmt.Errorf("parsing ?pb-get=1 HTML head for %s: %w", modulePath, err)
			}
			goto done
		case html.EndTagToken:
			name, _ := tok.TagName()
			if strings.EqualFold(string(name), "head") {
				goto done
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			rawName, hasAttr := tok.TagName()
			tag := strings.ToLower(string(rawName))
			if tag == "body" || tag == "frameset" {
				goto done
			}
			if tag != "meta" || !hasAttr {
				continue
			}
			var metaName, metaContent string
			for {
				k, v, more := tok.TagAttr()
				ks := strings.ToLower(string(k))
				if ks == "name" {
					metaName = string(v)
				} else if ks == "content" {
					metaContent = string(v)
				}
				if !more {
					break
				}
			}
			if !strings.EqualFold(metaName, "pb-import") {
				continue
			}
			fields := strings.Fields(metaContent)
			if len(fields) != 3 {
				return Origin{}, false, fmt.Errorf("malformed pb-import meta content %q on %s (want '<prefix> git <https-repo-url>')", metaContent, modulePath)
			}
			prefix, vcs, rawRepo := fields[0], fields[1], fields[2]
			if vcs != "git" {
				return Origin{}, false, fmt.Errorf("unsupported pb-import VCS %q on %s (want git)", vcs, modulePath)
			}
			if err := config.ValidateModulePath(prefix); err != nil {
				return Origin{}, false, fmt.Errorf("invalid pb-import prefix %q: %w", prefix, err)
			}
			canURL, dialURL, rHost, rPath, dPath, err := ParseCanonicalRepoURL(rawRepo)
			if err != nil {
				return Origin{}, false, fmt.Errorf("invalid pb-import repository URL on %s: %w", modulePath, err)
			}
			entry := importTag{
				prefix:       prefix,
				canonicalURL: canURL,
				dialURL:      dialURL,
				host:         rHost,
				repoPath:     rPath,
				dialRepoPath: dPath,
			}
			if prev, exists := byPrefix[prefix]; exists && prev.canonicalURL != entry.canonicalURL {
				return Origin{}, false, fmt.Errorf("conflicting pb-import meta tags for prefix %q (%s vs %s)", prefix, prev.canonicalURL, entry.canonicalURL)
			}
			byPrefix[prefix] = entry
			if score, ok := matchSegmentPrefix(prefix, modulePath); ok && score > bestScore {
				cp := entry
				best = &cp
				bestScore = score
			}
		}
	}

done:
	if best == nil {
		return Origin{}, false, nil
	}
	subpath := strings.TrimPrefix(strings.TrimPrefix(modulePath, best.prefix), "/")
	return Origin{
		CanonicalRepoURL: best.canonicalURL,
		HTTPSDialURL:     best.dialURL,
		Host:             best.host,
		RepoPath:         best.repoPath,
		DialRepoPath:     best.dialRepoPath,
		Subpath:          subpath,
	}, true, nil
}

// doBoundedHTTPSGet executes an HTTPS-only GET with zero cookies, bounded redirects,
// host-exact HTTPS netrc Basic authentication, and a strict byte limit on the body.
func doBoundedHTTPSGet(
	ctx context.Context,
	rawURL string,
	maxBytes int64,
	baseClient *http.Client,
	tlsCfg *tls.Config,
	netrc *HTTPSNetrc,
) ([]byte, int, error) {
	parsedInit, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(parsedInit.Scheme, "https") {
		return nil, 0, fmt.Errorf("HTTPS required, refusing %q", rawURL)
	}

	var tr http.RoundTripper = http.DefaultTransport
	if baseClient != nil && baseClient.Transport != nil {
		tr = baseClient.Transport
	} else if tlsCfg != nil {
		if defTr, ok := http.DefaultTransport.(*http.Transport); ok {
			baseTr := defTr.Clone()
			baseTr.TLSClientConfig = tlsCfg.Clone()
			defer baseTr.CloseIdleConnections()
			tr = baseTr
		}
	}

	timeout := 30 * time.Second
	if baseClient != nil && baseClient.Timeout > 0 {
		timeout = baseClient.Timeout
	}

	cl := &http.Client{
		Transport: tr,
		Jar:       nil, // strictly zero cookies (`REQ-mod-origin-discovery`)
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPSRedirects {
				return fmt.Errorf("exceeded %d redirects", maxHTTPSRedirects)
			}
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing redirect to non-HTTPS URL %q", req.URL.Redacted())
			}
			req.Header.Del("Cookie")
			req.Header.Del("Authorization")
			if login, pass, ok := netrc.LookupHTTPS(req.URL); ok {
				req.SetBasicAuth(login, pass)
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Del("Cookie")
	if login, pass, ok := netrc.LookupHTTPS(req.URL); ok {
		req.SetBasicAuth(login, pass)
	}

	resp, err := cl.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(data)) > maxBytes {
		return nil, resp.StatusCode, fmt.Errorf("response from %s exceeds %d-byte limit", parsedInit.Redacted(), maxBytes)
	}
	return data, resp.StatusCode, nil
}
