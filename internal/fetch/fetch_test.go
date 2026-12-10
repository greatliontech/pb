package fetch

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	githost "github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/ocifs"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
	"github.com/greatliontech/pb/internal/pbtest/testmain"
	"github.com/greatliontech/provenance"
	"github.com/greatliontech/provenance/provtest"
	gossh "golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
	"pgregory.net/rapid"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMain(m *testing.M) {
	testmain.InitMain(m)
}

type repoFile struct {
	path string
	mode object.Mode
	data []byte
	link object.ID
}

type testGitRepo struct {
	t     testing.TB
	inner *gittest.Repo
	store *objmem.Store
}

func newTestGitRepo(t testing.TB, format object.Format) *testGitRepo {
	t.Helper()
	inner := gittest.NewRepo(t, format)
	return &testGitRepo{
		t:     t,
		inner: inner,
		store: inner.Store(),
	}
}

func (r *testGitRepo) putBlob(data []byte) object.Blob {
	r.t.Helper()
	return r.inner.PutBlob(r.t, data)
}

func (r *testGitRepo) buildTree(files []repoFile) object.Tree {
	r.t.Helper()
	gf := make([]gittest.File, len(files))
	for i, f := range files {
		gf[i] = gittest.File{Path: f.path, Mode: f.mode, Data: f.data, Link: f.link}
	}
	return r.inner.BuildTree(r.t, gf)
}

func formatUnsignedCommitPayload(treeID object.ID, parents []object.ID, when time.Time, msg string) []byte {
	return gittest.MustUnsignedCommitBytes(treeID, parents, when, msg)
}

func formatUnsignedTagPayload(targetCommitID object.ID, tagName string, when time.Time, msg string) []byte {
	return gittest.MustUnsignedTagBytes(targetCommitID, tagName, when, msg)
}

func (r *testGitRepo) persistRawCommit(raw []byte) object.Commit {
	r.t.Helper()
	return r.inner.PersistRawCommit(r.t, raw)
}

func (r *testGitRepo) persistRawTag(raw []byte) object.Tag {
	r.t.Helper()
	return r.inner.PersistRawTag(r.t, raw)
}

func (r *testGitRepo) setRef(name string, id object.ID, peeled *object.ID) {
	r.inner.SetRef(name, id, peeled)
}

func (r *testGitRepo) deleteRef(name string) {
	r.inner.DeleteRef(name)
}

func (r *testGitRepo) resetApprovals() {
	r.inner.ResetApprovals()
}

func (r *testGitRepo) snapshotApprovals() []transport.UploadApprovalRequest {
	return r.inner.Approvals()
}

func (r *testGitRepo) serviceHandler() transport.ServiceHandler {
	return r.inner.ServiceHandler()
}

func (r *testGitRepo) httpHandler(basePath string) http.Handler {
	return r.inner.HTTPHandler(basePath)
}

func serverRootPool(t testing.TB, srv *httptest.Server) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return pool
}

func TestOriginDiscovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Precedence 1: Explicit `.git` path segment resolves without ANY HTTP `?pb-get=1` or `ls-remote` network calls.
	metaCalled := false
	probeCalled := false
	got, err := discoverOrigin(ctx, "git.corp.internal/platform/protos.git/payments/v1", originDiscoveryOptions{
		MetaURLMapper: func(string) string {
			metaCalled = true
			return "https://127.0.0.1:1/unreachable"
		},
		ProbeGitRepo: func(context.Context, Origin, bool) (bool, error) {
			probeCalled = true
			return false, nil
		},
	})
	if err != nil {
		t.Fatalf("DiscoverOrigin(.git segment) unexpected error: %v", err)
	}
	if metaCalled || probeCalled {
		t.Fatalf(".git segment must not perform HTTP meta or ls-remote probes (meta=%v, probe=%v)", metaCalled, probeCalled)
	}
	if got.CanonicalRepoURL != "https://git.corp.internal/platform/protos" ||
		got.HTTPSDialURL != "https://git.corp.internal/platform/protos.git" ||
		got.DialRepoPath != "platform/protos.git" ||
		got.Subpath != "payments/v1" {
		t.Fatalf("unexpected .git Origin: %+v", got)
	}

	// Root `.git` segment without subpath.
	gotRootGit, err := discoverOrigin(ctx, "git.corp.internal/platform/protos.git", originDiscoveryOptions{})
	if err != nil || gotRootGit.Subpath != "" || gotRootGit.CanonicalRepoURL != "https://git.corp.internal/platform/protos" {
		t.Fatalf("unexpected root .git Origin: %+v, err=%v", gotRootGit, err)
	}

	// 2. Precedence 2: `?pb-get=1` `<head>` HTML discovery (longest segment-exact prefix, `<body>` ignored,
	// bounded HTTPS redirects with zero cookies, conflicting/malformed tags rejected).
	var sawCookieHeader bool
	var mux http.ServeMux
	var tlsSrv *httptest.Server
	mux.HandleFunc("/vanity-longest", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pb-get") != "1" {
			http.Error(w, "missing pb-get=1", http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `<!doctype html><html><head>
			<meta name="pb-import" content="acme.dev/apis git https://github.com/acme/umbrella.git">
			<meta name="pb-import" content="acme.dev/apis/billing git https://github.com/acme/billing-protos.git">
			<meta name="pb-import" content="acme.dev/apis/billing-extra git https://github.com/acme/other">
		</head><body>
			<meta name="pb-import" content="acme.dev/apis/billing/v1 git https://github.com/evil/body-injection">
		</body></html>`)
	})
	mux.HandleFunc("/redirect-start", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "secret-cookie"})
		http.Redirect(w, r, tlsSrv.URL+"/redirect-hop", http.StatusFound)
	})
	mux.HandleFunc("/redirect-hop", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			sawCookieHeader = true
		}
		_, _ = fmt.Fprint(w, `<html><head><meta name="pb-import" content="vanity.example/pkg git https://gitlab.com/org/sub/pkg.git"/></head></html>`)
	})
	mux.HandleFunc("/redirect-cleartext", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://cleartext.example/evil", http.StatusFound)
	})
	mux.HandleFunc("/redirect-loop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tlsSrv.URL+"/redirect-loop", http.StatusFound)
	})
	mux.HandleFunc("/conflict", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `<html><head>
			<meta name="pb-import" content="acme.dev/conflict git https://github.com/acme/one">
			<meta name="pb-import" content="acme.dev/conflict git https://github.com/acme/two">
		</head></html>`)
	})
	mux.HandleFunc("/bad-vcs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `<html><head><meta name="pb-import" content="acme.dev/svn git-svn https://github.com/acme/svn"></head></html>`)
	})
	mux.HandleFunc("/bad-http-repo", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `<html><head><meta name="pb-import" content="acme.dev/http git http://github.com/acme/insecure"></head></html>`)
	})
	tlsSrv = httptest.NewTLSServer(&mux)
	t.Cleanup(tlsSrv.Close)
	tlsCfg := &tls.Config{RootCAs: serverRootPool(t, tlsSrv)}

	gotMeta, err := discoverOrigin(ctx, "acme.dev/apis/billing/v1", originDiscoveryOptions{
		TLSRootCAs: tlsCfg,
		MetaURLMapper: func(string) string {
			return tlsSrv.URL + "/vanity-longest?pb-get=1"
		},
		ProbeGitRepo: func(context.Context, Origin, bool) (bool, error) {
			t.Fatal("ls-remote must not be called when ?pb-get=1 succeeds")
			return false, nil
		},
	})
	if err != nil {
		t.Fatalf("DiscoverOrigin(?pb-get=1) error: %v", err)
	}
	if gotMeta.CanonicalRepoURL != "https://github.com/acme/billing-protos" || gotMeta.Subpath != "v1" {
		t.Fatalf("expected longest head prefix https://github.com/acme/billing-protos + subpath v1, got %+v", gotMeta)
	}

	// Segment-exact boundary: `acme.dev/apis2/foo` must NOT match `acme.dev/apis`!
	var probed []string
	_, err = discoverOrigin(ctx, "acme.dev/apis2/foo", originDiscoveryOptions{
		TLSRootCAs: tlsCfg,
		MetaURLMapper: func(string) string {
			return tlsSrv.URL + "/vanity-longest?pb-get=1"
		},
		ProbeGitRepo: func(_ context.Context, cand Origin, _ bool) (bool, error) {
			probed = append(probed, cand.CanonicalRepoURL)
			return cand.RepoPath == "apis2/foo", nil
		},
	})
	if err != nil || !slices.Equal(probed, []string{"https://acme.dev/apis2", "https://acme.dev/apis2/foo"}) {
		t.Fatalf("segment-boundary mismatch fell through unexpectedly: err=%v, probed=%v", err, probed)
	}

	// Redirect over HTTPS with zero cookies.
	gotRedir, err := discoverOrigin(ctx, "vanity.example/pkg/sub", originDiscoveryOptions{
		TLSRootCAs: tlsCfg,
		MetaURLMapper: func(string) string {
			return tlsSrv.URL + "/redirect-start?pb-get=1"
		},
	})
	if err != nil || sawCookieHeader || gotRedir.CanonicalRepoURL != "https://gitlab.com/org/sub/pkg" || gotRedir.Subpath != "sub" {
		t.Fatalf("redirect meta discovery failed: got=%+v, cookie=%v, err=%v", gotRedir, sawCookieHeader, err)
	}

	// Cleartext HTTP redirect and redirect loops in `doBoundedHTTPSGet` fail closed (falling through to ProbeGitRepo, which finds nothing).
	for _, endpoint := range []string{"/redirect-cleartext", "/redirect-loop"} {
		if _, err := discoverOrigin(ctx, "vanity.example/pkg", originDiscoveryOptions{
			TLSRootCAs:    tlsCfg,
			MetaURLMapper: func(string) string { return tlsSrv.URL + endpoint },
		}); !errors.Is(err, ErrOriginNotFound) {
			t.Fatalf("expected ErrOriginNotFound on %s, got %v", endpoint, err)
		}
	}

	// Conflicting and malformed `<meta name="pb-import">` tags MUST fail closed immediately without falling through to ls-remote.
	for _, tc := range []struct {
		modPath  string
		endpoint string
	}{
		{"acme.dev/conflict/v1", "/conflict"},
		{"acme.dev/svn", "/bad-vcs"},
		{"acme.dev/http", "/bad-http-repo"},
	} {
		if _, err := discoverOrigin(ctx, tc.modPath, originDiscoveryOptions{
			TLSRootCAs:    tlsCfg,
			MetaURLMapper: func(string) string { return tlsSrv.URL + tc.endpoint },
			ProbeGitRepo: func(context.Context, Origin, bool) (bool, error) {
				t.Fatalf("must not fall through to ls-remote on malformed pb-import (%s)", tc.endpoint)
				return true, nil
			},
		}); err == nil {
			t.Fatalf("expected error on %s, got nil", tc.endpoint)
		}
	}

	// 3. Precedence 3: Increasing-prefix `ls-remote` probing never probes bare hostname and stops at first answering prefix.
	var lsProbes []string
	gotPrefix, err := discoverOrigin(ctx, "forge.example/team/monorepo/apis/orders/v2", originDiscoveryOptions{
		MetaURLMapper: func(string) string { return "" },
		ProbeGitRepo: func(_ context.Context, cand Origin, _ bool) (bool, error) {
			if cand.RepoPath == "" {
				t.Fatal("DiscoverOrigin MUST NEVER probe bare hostname")
			}
			lsProbes = append(lsProbes, cand.RepoPath)
			return cand.RepoPath == "team/monorepo", nil
		},
	})
	if err != nil {
		t.Fatalf("DiscoverOrigin(ls-remote prefix) error: %v", err)
	}
	if !slices.Equal(lsProbes, []string{"team", "team/monorepo"}) {
		t.Fatalf("expected increasing prefix probes [team, team/monorepo], got %v", lsProbes)
	}
	if gotPrefix.CanonicalRepoURL != "https://forge.example/team/monorepo" || gotPrefix.Subpath != "apis/orders/v2" {
		t.Fatalf("unexpected prefix origin: %+v", gotPrefix)
	}
}

func TestPrivateTransportNetrcAndSSH(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Part A: `.netrc` host-exact Basic auth over HTTPS (`default` ignored, cleartext HTTP refused).
	repo := newTestGitRepo(t, object.SHA1)
	when := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	modYAML := []byte("module: priv.example/sec/api\n")
	tree := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: modYAML},
		{path: "sec/v1/sec.proto", mode: object.ModeRegular, data: []byte("syntax = \"proto3\";\npackage sec.v1;\n")},
	})
	c := repo.persistRawCommit(formatUnsignedCommitPayload(tree.ID(), nil, when, "initial\n"))
	repo.setRef("HEAD", c.ID(), nil)
	repo.setRef("refs/tags/v1.0.0", c.ID(), nil)

	gitHandler := repo.httpHandler("/sec/api")
	authSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "deploy-bot" || pass != "s3cr3t-token" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gitHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(authSrv.Close)

	srvURL, err := url.Parse(authSrv.URL)
	if err != nil {
		t.Fatal(err)
	}

	homeDir := t.TempDir()
	// Write a `.netrc` containing a `default` stanza first and a host-exact stanza for `srvURL.Host` + `priv.example`.
	netrcText := fmt.Sprintf(
		"default login wrong-default password should-be-ignored\nmachine %s login deploy-bot password s3cr3t-token\nmachine other.example login alice password wonderland\n",
		srvURL.Host,
	)
	if err := os.WriteFile(filepath.Join(homeDir, ".netrc"), []byte(netrcText), 0o600); err != nil {
		t.Fatal(err)
	}
	netrc, err := LoadHTTPSNetrc("", homeDir)
	if err != nil {
		t.Fatalf("LoadHTTPSNetrc error: %v", err)
	}

	// Verify `default` is ignored for unlisted HTTPS hosts, and cleartext HTTP NEVER receives credentials!
	unlistedHTTPS, _ := url.Parse("https://unlisted.example/repo")
	if _, _, ok := netrc.LookupHTTPS(unlistedHTTPS); ok {
		t.Fatal("HTTPSNetrc MUST ignore default entries")
	}
	cleartextURL, _ := url.Parse("http://" + srvURL.Host + "/sec/api")
	if _, _, ok := netrc.LookupHTTPS(cleartextURL); ok {
		t.Fatal("HTTPSNetrc MUST refuse cleartext HTTP URLs")
	}
	httpDest, err := credential.NewDestination("http", srvURL.Host, "sec/api")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := netrc.GitCredentialSource().Get(ctx, credential.Request{Destination: httpDest}); err != nil || ok {
		t.Fatalf("GitCredentialSource MUST refuse cleartext HTTP destination (ok=%v, err=%v)", ok, err)
	}

	// Fetch from `authSrv` over HTTPS using `DirectGitSource` + `netrc`: succeeds with Basic auth, fails without `netrc`!
	unauthDirect := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, authSrv),
		HTTPSDialURLMapper: func(Origin) string { return authSrv.URL + "/sec/api" },
	})
	orig := Origin{
		CanonicalRepoURL: "https://priv.example/sec/api",
		HTTPSDialURL:     "https://priv.example/sec/api",
		Host:             "priv.example",
		RepoPath:         "sec/api",
		DialRepoPath:     "sec/api",
	}
	if _, err := unauthDirect.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "priv.example/sec/api",
		Version:    mustVer(t, "v1.0.0"),
		Origin:     orig,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); err == nil {
		t.Fatal("expected unauthorized fetch without netrc to fail")
	}

	authedDirect := NewDirectGitSource(DirectGitOptions{
		Netrc:              netrc,
		RootCAs:            serverRootPool(t, authSrv),
		HTTPSDialURLMapper: func(Origin) string { return authSrv.URL + "/sec/api" },
	})
	art, err := authedDirect.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "priv.example/sec/api",
		Version:    mustVer(t, "v1.0.0"),
		Origin:     orig,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	})
	if err != nil || !art.HasModfile {
		t.Fatalf("authenticated HTTPS netrc fetch failed: art=%+v, err=%v", art, err)
	}

	// Part B: In-process `git-go` SSH transport with real Unix-socket SSH agent (`SSH_AUTH_SOCK`)
	// and OpenSSH `known_hosts` verification, retaining canonical `https://` repo URL in `pb.lock`!
	sshSigningKey := provtest.NewSSHKey(t)
	sshRepo := newTestGitRepo(t, object.SHA1)
	sshModYAML := []byte("module: github.com/private-org/protos\n")
	sshTree := sshRepo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: sshModYAML},
		{path: "private/v1/msg.proto", mode: object.ModeRegular, data: []byte("syntax = \"proto3\";\npackage private.v1;\n")},
	})
	sshCommit := sshRepo.persistRawCommit(formatUnsignedCommitPayload(sshTree.ID(), nil, when, "ssh release\n"))
	signedTagRaw := sshSigningKey.SignedTag(t, formatUnsignedTagPayload(sshCommit.ID(), "v1.1.0", when, "release v1.1.0\n"), provtest.SSHOptions{})
	sshTag := sshRepo.persistRawTag(signedTagRaw)
	peeled := sshCommit.ID()
	sshRepo.setRef("HEAD", sshCommit.ID(), nil)
	sshRepo.setRef("refs/tags/v1.1.0", sshTag.ID(), &peeled)

	// Start in-process SSH agent on a short `/tmp` Unix domain socket (macOS/Linux sun_path <= 104 bytes).
	sockDir, err := os.MkdirTemp("", "pbagent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "a.sock")

	_, clientAuthPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientAuthSigner, err := gossh.NewSignerFromKey(clientAuthPriv)
	if err != nil {
		t.Fatal(err)
	}
	keyring := sshagent.NewKeyring()
	if err := keyring.Add(sshagent.AddedKey{PrivateKey: clientAuthPriv}); err != nil {
		t.Fatal(err)
	}
	agentLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agentLn.Close() })
	go func() {
		for {
			conn, aErr := agentLn.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = sshagent.ServeAgent(keyring, c)
			}(conn)
		}
	}()

	// Start in-process `git-go` SSH server on `127.0.0.1:0`.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	sshCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(meta gossh.ConnMetadata, pub gossh.PublicKey) (*gossh.Permissions, error) {
			if meta.User() == "git" && bytes.Equal(pub.Marshal(), clientAuthSigner.PublicKey().Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized ssh public key")
		},
	}
	sshCfg.AddHostKey(hostSigner)

	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sshLn.Close() })
	srvCtx, cancelSrv := context.WithCancel(ctx)
	t.Cleanup(cancelSrv)
	go func() {
		for {
			tcpConn, lErr := sshLn.Accept()
			if lErr != nil {
				return
			}
			go func(c net.Conn) {
				sopts := tssh.DefaultServerConnOptions()
				sopts.ServerConfig = sshCfg
				sopts.Handler = tssh.GitExecHandler(transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
					if strings.Trim(req.RepositoryPath, "/") != "private-org/protos" {
						return errors.New("repository not found")
					}
					return sshRepo.serviceHandler().ServeGitService(sCtx, req, streams)
				}))
				_ = tssh.ServeConn(srvCtx, c, sopts)
			}(tcpConn)
		}
	}()

	sshAddr := sshLn.Addr().String()
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	khLine := knownhosts.Line([]string{knownhosts.Normalize(sshAddr)}, hostSigner.PublicKey()) + "\n"
	if err := os.WriteFile(knownHostsPath, []byte(khLine), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1) Wrong `known_hosts` key MUST fail closed before opening any Git channel!
	_, wrongHostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongHostSigner, err := gossh.NewSignerFromKey(wrongHostPriv)
	if err != nil {
		t.Fatal(err)
	}
	wrongKHPath := filepath.Join(t.TempDir(), "wrong_known_hosts")
	if err := os.WriteFile(wrongKHPath, []byte(knownhosts.Line([]string{knownhosts.Normalize(sshAddr)}, wrongHostSigner.PublicKey())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badSSHCarrier, err := DefaultSSHCarrier(sockPath, wrongKHPath, "")
	if err != nil {
		t.Fatal(err)
	}
	sshMatchers, err := CompileSSHMatchers("github.com/private-org/*")
	if err != nil {
		t.Fatal(err)
	}
	badSSHDirect := NewDirectGitSource(DirectGitOptions{
		SSHCarrier:          badSSHCarrier,
		SSHMatchers:         sshMatchers,
		SSHDialHostOverride: sshAddr,
	})
	sshOrigin := Origin{
		CanonicalRepoURL: "https://github.com/private-org/protos",
		HTTPSDialURL:     "https://github.com/private-org/protos",
		Host:             "github.com",
		RepoPath:         "private-org/protos",
		DialRepoPath:     "private-org/protos",
	}
	if _, err := badSSHDirect.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/private-org/protos",
		Version:    mustVer(t, "v1.1.0"),
		Origin:     sshOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); err == nil {
		t.Fatal("expected SSH host key mismatch to fail closed")
	}
	if len(sshRepo.snapshotApprovals()) != 0 {
		t.Fatal("SSH host key mismatch MUST fail before any upload-pack request reaches server")
	}

	// 2) Matching `known_hosts` + `SSH_AUTH_SOCK` agent succeeds over SSH while recording canonical HTTPS `repo` in `pb.lock`!
	goodSSHCarrier, err := DefaultSSHCarrier(sockPath, knownHostsPath, "")
	if err != nil {
		t.Fatal(err)
	}
	goodSSHDirect := NewDirectGitSource(DirectGitOptions{
		SSHCarrier:          goodSSHCarrier,
		SSHMatchers:         sshMatchers,
		SSHDialHostOverride: sshAddr,
	})
	tc := &config.TrustConfig{
		Posture: config.PostureRequireProvenance,
		Modules: []config.TrustRule{{
			Prefix:  "github.com/private-org",
			Posture: config.PostureRequireProvenance,
			Keys:    []string{sshSigningKey.Public()},
		}},
	}
	cache, err := NewCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cl, err := NewClient(ClientOptions{
		Cache:         cache,
		SSHMatchers:   sshMatchers,
		TrustConfig:   tc,
		Direct:        goodSSHDirect,
		MetaURLMapper: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	sshArt, _, sshPin, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: "github.com/private-org/protos",
		Version:    mustVer(t, "v1.1.0"),
	})
	if err != nil {
		t.Fatalf("SSH Client.Fetch error: %v", err)
	}
	if sshPin.Provenance.Repo != "https://github.com/private-org/protos" {
		t.Fatalf("SSH transport MUST retain canonical HTTPS repo URL in pb.lock, got %q", sshPin.Provenance.Repo)
	}
	if sshPin.Provenance.Type != config.ProvGitPinnedKey || sshPin.Provenance.Key == nil || sshPin.Provenance.Key.Fingerprint != sshSigningKey.Fingerprint() {
		t.Fatalf("unexpected SSH provenance record: %+v (art=%+v)", sshPin.Provenance, sshArt.Provenance)
	}

	// Verify `~/_netrc` fallback works across all platforms when `.netrc` is absent,
	// `ProbeRepo` preserves underlying SSH host-key errors in `DiscoverOrigin`,
	// `DiscoverOrigin` honors context cancellation promptly, and `ClientOptions.SSHCarrier` wires through `NewClient`.
	altHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(altHome, "_netrc"), []byte(fmt.Sprintf("machine %s login deploy-bot password s3cr3t-token\n", srvURL.Host)), 0o600); err != nil {
		t.Fatal(err)
	}
	altNetrc, err := LoadHTTPSNetrc("", altHome)
	if err != nil {
		t.Fatalf("LoadHTTPSNetrc(_netrc fallback) error: %v", err)
	}
	if u, p, ok := altNetrc.LookupHTTPS(srvURL); !ok || u != "deploy-bot" || p != "s3cr3t-token" {
		t.Fatalf("_netrc fallback LookupHTTPS = (%q, %q, %v)", u, p, ok)
	}

	var hostKeyErr *tssh.HostKeyRejectedError
	if _, err := discoverOrigin(ctx, "github.com/private-org/protos", originDiscoveryOptions{
		SSHMatchers:   sshMatchers,
		ProbeGitRepo:  badSSHDirect.ProbeRepo,
		MetaURLMapper: func(string) string { return "" },
	}); !errors.Is(err, ErrOriginNotFound) || !errors.As(err, &hostKeyErr) {
		t.Fatalf("expected DiscoverOrigin to wrap SSH HostKeyRejectedError under ErrOriginNotFound, got %v", err)
	}

	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := discoverOrigin(canceledCtx, "github.com/private-org/protos", originDiscoveryOptions{
		ProbeGitRepo: goodSSHDirect.ProbeRepo,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled DiscoverOrigin to return context.Canceled, got %v", err)
	}

	clViaOpts, err := NewClient(ClientOptions{
		Cache:       mustCache(t),
		SSHMatchers: sshMatchers,
		SSHCarrier:  badSSHCarrier,
	})
	if err != nil || clViaOpts.direct.opts.SSHCarrier != badSSHCarrier {
		t.Fatalf("NewClient must forward ClientOptions.SSHCarrier into DirectGitSource, err=%v", err)
	}
}

func TestGitLayoutsPseudoVersionsAndSelectiveFetch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	when1 := time.Date(2026, 6, 1, 9, 30, 0, 0, time.UTC)
	when2 := time.Date(2026, 6, 2, 14, 15, 20, 0, time.UTC)
	sshKey := provtest.NewSSHKey(t)

	// --- Layout 1: Root `pb.yaml` with `root: proto`, executable file, symlink, gitlink, and unrelated sibling blobs ---
	repo1 := newTestGitRepo(t, object.SHA1)
	siblingBlob := repo1.putBlob(bytes.Repeat([]byte("UNRELATED_MONOREPO_ASSET\n"), 200))
	pbBlobBytes := []byte("module: github.com/acme/rootmod\nroot: proto\n")
	protoBytes := []byte("syntax = \"proto3\";\npackage acme.v1;\n")
	execHelperBytes := []byte("#!/bin/sh\necho hi\n")
	symlinkBytes := []byte("v1/api.proto")
	gitlinkTarget, err := object.ParseID(object.SHA1, strings.Repeat("ab", 20))
	if err != nil {
		t.Fatal(err)
	}
	t1 := repo1.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: pbBlobBytes},
		{path: "proto/acme/v1/api.proto", mode: object.ModeRegular, data: protoBytes},
		{path: "proto/acme/v1/gen.sh", mode: object.ModeExecutable, data: execHelperBytes},
		{path: "proto/acme/latest.proto", mode: object.ModeSymlink, data: symlinkBytes},
		{path: "proto/third_party/submod", mode: object.ModeGitlink, link: gitlinkTarget},
		{path: "cmd/server/main.go", mode: object.ModeRegular, data: bytes.Repeat([]byte("UNRELATED_MONOREPO_ASSET\n"), 200)},
		{path: "docs/huge.bin", mode: object.ModeRegular, data: []byte("NEVER_FETCH_ME")},
	})
	hugeDocBlob := repo1.putBlob([]byte("NEVER_FETCH_ME"))
	c1Unsigned := repo1.persistRawCommit(formatUnsignedCommitPayload(t1.ID(), nil, when1, "v1.0.0 unsigned\n"))
	c1SignedRaw := sshKey.SignedCommit(t, formatUnsignedCommitPayload(t1.ID(), []object.ID{c1Unsigned.ID()}, when2, "v1.2.0 signed\n"), provenance.SHA1, provtest.SSHOptions{})
	c1Signed := repo1.persistRawCommit(c1SignedRaw)
	repo1.setRef("HEAD", c1Signed.ID(), nil)
	repo1.setRef("refs/tags/v1.0.0", c1Unsigned.ID(), nil)
	repo1.setRef("refs/tags/v1.2.0", c1Signed.ID(), nil)

	srv1 := httptest.NewTLSServer(repo1.httpHandler("/acme/rootmod"))
	t.Cleanup(srv1.Close)
	direct1 := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srv1),
		HTTPSDialURLMapper: func(Origin) string { return srv1.URL + "/acme/rootmod" },
	})
	orig1 := Origin{
		CanonicalRepoURL: "https://github.com/acme/rootmod",
		HTTPSDialURL:     "https://github.com/acme/rootmod",
		Host:             "github.com",
		RepoPath:         "acme/rootmod",
		DialRepoPath:     "acme/rootmod",
	}

	// Verify Round 1 preflight rejection downloads ZERO subtree blobs (`pb.yaml` only, never `proto/**` or `cmd/**`)!
	repo1.resetApprovals()
	pinnedKey, err := provenance.ParsePinnedKey(provenance.SSH, sshKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	_, err = direct1.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/rootmod",
		Version:    mustVer(t, "v1.0.0"),
		Origin:     orig1,
		TrustRule: EffectiveTrustRule{
			Posture: config.PostureRequireProvenance,
			Keys:    []provenance.PinnedKey{pinnedKey},
		},
	})
	if !errors.Is(err, ErrProvenanceRejected) {
		t.Fatalf("expected ErrProvenanceRejected on unsigned v1.0.0, got %v", err)
	}
	appsPreflight := repo1.snapshotApprovals()
	for _, a := range appsPreflight {
		if a.Command == "fetch" && a.FilterSpec == "" {
			// Only the single `pb.yaml` blob was fetched before preflight rejected!
			if len(a.Wants) != 1 {
				t.Fatalf("preflight rejection must not fetch subtree blobs, got wants=%v", a.Wants)
			}
		}
	}

	// Now fetch signed `v1.2.0` and verify Round 1 (`blob:none`) + Round 2 (module blobs ONLY, never `siblingBlob` or `hugeDocBlob`)!
	repo1.resetApprovals()
	art1, err := direct1.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/rootmod",
		Version:    mustVer(t, "v1.2.0"),
		Origin:     orig1,
		TrustRule: EffectiveTrustRule{
			Posture: config.PostureRequireProvenance,
			Keys:    []provenance.PinnedKey{pinnedKey},
		},
	})
	if err != nil {
		t.Fatalf("Layout 1 FetchModule(v1.2.0) error: %v", err)
	}
	if art1.Root != "proto" || art1.Provenance.Root != "proto" || art1.Provenance.Type != config.ProvGitPinnedKey {
		t.Fatalf("unexpected Layout 1 artifact: root=%q, prov=%+v", art1.Root, art1.Provenance)
	}
	apps1 := repo1.snapshotApprovals()
	sawBlobNone := false
	for _, a := range apps1 {
		if a.FilterSpec == "blob:none" {
			sawBlobNone = true
		}
		for _, wid := range a.Wants {
			if wid == siblingBlob.ID() || wid == hugeDocBlob.ID() {
				t.Fatalf("selective fetch MUST NEVER request sibling blob %s outside <root>", wid)
			}
		}
	}
	if !sawBlobNone {
		t.Fatal("expected Round 1 skeleton fetch to use FilterSpec=blob:none")
	}

	// --- Layout 2 (`<subpath>/pb.yaml` with `<subpath>/vX.Y.Z`) & Layout 3 (synthesized `<subpath>` with `vX.Y.Z`) ---
	repo2 := newTestGitRepo(t, object.SHA256)
	subModYAML := []byte("module: github.com/acme/mono/services/billing\nroot: api\ndeps:\n  github.com/acme/common: v1.0.0\n")
	t2Good := repo2.buildTree([]repoFile{
		{path: "services/billing/pb.yaml", mode: object.ModeRegular, data: subModYAML},
		{path: "services/billing/api/billing/v1/bill.proto", mode: object.ModeRegular, data: protoBytes},
		{path: "thirdparty/googleapis/google/type/money.proto", mode: object.ModeRegular, data: protoBytes},
	})
	t2NoSubManifest := repo2.buildTree([]repoFile{
		{path: "thirdparty/googleapis/google/type/money.proto", mode: object.ModeRegular, data: protoBytes},
	})
	c2Base := repo2.persistRawCommit(formatUnsignedCommitPayload(t2Good.ID(), nil, when1, "monorepo v1.0.0\n"))
	c2Next := repo2.persistRawCommit(formatUnsignedCommitPayload(t2Good.ID(), []object.ID{c2Base.ID()}, when2, "monorepo post-v1.0.0\n"))
	c2NoManifest := repo2.persistRawCommit(formatUnsignedCommitPayload(t2NoSubManifest.ID(), nil, when1, "no billing manifest\n"))

	repo2.setRef("HEAD", c2Next.ID(), nil)
	repo2.setRef("refs/tags/services/billing/v1.0.0", c2Base.ID(), nil)
	// Root `v1.4.0` points to `c2NoManifest` (valid for synthesized `thirdparty/googleapis`, while `c2Base` at `v2.0.0` tests `<subpath>/pb.yaml` tagged at root!).
	repo2.setRef("refs/tags/v1.4.0", c2NoManifest.ID(), nil)
	repo2.setRef("refs/tags/v2.0.0", c2Base.ID(), nil)
	// Broken subpath tag: `services/billing/v0.5.0` points to `c2NoManifest` where `services/billing/pb.yaml` is absent!
	repo2.setRef("refs/tags/services/billing/v0.5.0", c2NoManifest.ID(), nil)
	// Sibling branch tag `services/billing/v9.0.0` NOT in `c2Next`'s ancestor graph!
	c2Sibling := repo2.persistRawCommit(formatUnsignedCommitPayload(t2Good.ID(), nil, when2, "unrelated branch\n"))
	repo2.setRef("refs/tags/services/billing/v9.0.0", c2Sibling.ID(), nil)

	srv2 := httptest.NewTLSServer(repo2.httpHandler("/acme/mono"))
	t.Cleanup(srv2.Close)
	direct2 := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srv2),
		HTTPSDialURLMapper: func(Origin) string { return srv2.URL + "/acme/mono" },
	})
	billingOrigin := Origin{
		CanonicalRepoURL: "https://github.com/acme/mono",
		HTTPSDialURL:     "https://github.com/acme/mono",
		Host:             "github.com",
		RepoPath:         "acme/mono",
		DialRepoPath:     "acme/mono",
		Subpath:          "services/billing",
	}

	// Layout 2 valid fetch at `v1.0.0` (`refs/tags/services/billing/v1.0.0`) over SHA-256!
	art2, err := direct2.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/mono/services/billing",
		Version:    mustVer(t, "v1.0.0"),
		Origin:     billingOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	})
	if err != nil {
		t.Fatalf("Layout 2 SHA-256 FetchModule error: %v", err)
	}
	if !art2.HasModfile || art2.Root != "api" || art2.Deps["github.com/acme/common"] != "v1.0.0" {
		t.Fatalf("unexpected Layout 2 artifact: %+v", art2)
	}

	// Layout 2 non-applicable tag rejections (`ErrVersionNotFound`):
	// - `v2.0.0`: `<subpath>/pb.yaml` exists, so root tag `v2.0.0` alone is invalid!
	// - `v0.5.0`: `services/billing/v0.5.0` exists, but `services/billing/pb.yaml` is absent!
	for _, badVer := range []string{"v2.0.0", "v0.5.0"} {
		if _, err := direct2.FetchModule(ctx, DirectFetchRequest{
			ModulePath: "github.com/acme/mono/services/billing",
			Version:    mustVer(t, badVer),
			Origin:     billingOrigin,
			TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
		}); !errors.Is(err, ErrVersionNotFound) {
			t.Fatalf("expected ErrVersionNotFound for %s, got %v", badVer, err)
		}
	}

	// Layout 3 valid synthesized fetch (`thirdparty/googleapis` has NO `pb.yaml` at `v1.4.0`):
	synthOrigin := billingOrigin
	synthOrigin.Subpath = "thirdparty/googleapis"
	art3, err := direct2.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/mono/thirdparty/googleapis",
		Version:    mustVer(t, "v1.4.0"),
		Origin:     synthOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	})
	if err != nil {
		t.Fatalf("Layout 3 synthesized FetchModule error: %v", err)
	}
	if art3.HasModfile || art3.ModfileHash != "" || string(art3.ModBytes) != "module: github.com/acme/mono/thirdparty/googleapis\n" || len(art3.Deps) != 0 {
		t.Fatalf("unexpected Layout 3 synthesized artifact: %+v", art3)
	}

	// Layout 3 missing subpath at `v1.4.0` MUST fail!
	missingOrigin := billingOrigin
	missingOrigin.Subpath = "does/not/exist"
	if _, err := direct2.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/mono/does/not/exist",
		Version:    mustVer(t, "v1.4.0"),
		Origin:     missingOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("expected ErrVersionNotFound for missing subpath, got %v", err)
	}

	// Verify `ListVersions` and `Latest` on `services/billing` filter out non-applicable tags (`v0.5.0`, `v1.4.0`, `v2.0.0`),
	// returning `[v1.0.0, v9.0.0]` and `Latest` returning `v9.0.0`.
	billingVers, err := direct2.ListVersions(ctx, "github.com/acme/mono/services/billing", billingOrigin)
	if err != nil {
		t.Fatalf("Layout 2 ListVersions error: %v", err)
	}
	if len(billingVers) != 2 || billingVers[0].String() != "v1.0.0" || billingVers[1].String() != "v9.0.0" {
		t.Fatalf("Layout 2 ListVersions must return [v1.0.0, v9.0.0], got %v", billingVers)
	}
	billingLatest, err := direct2.Latest(ctx, "github.com/acme/mono/services/billing", billingOrigin)
	if err != nil || billingLatest.Version.String() != "v9.0.0" {
		t.Fatalf("Layout 2 Latest must return v9.0.0, got %+v, err=%v", billingLatest, err)
	}

	// Layout 3 `ListVersions` on `thirdparty/googleapis` returns `[v1.4.0, v2.0.0]`.
	synthVers, err := direct2.ListVersions(ctx, "github.com/acme/mono/thirdparty/googleapis", synthOrigin)
	if err != nil || len(synthVers) != 2 || synthVers[0].String() != "v1.4.0" {
		t.Fatalf("Layout 3 ListVersions got %v, err=%v", synthVers, err)
	}

	// Pseudo-version resolution on SHA-256: `c2Next` has valid ancestor `services/billing/v1.0.0`
	// (`services/billing/v9.0.0` is on sibling `c2Sibling`).
	v1Base := mustVer(t, "v1.0.0")
	goodPseudo, err := mod.PseudoVersion(&v1Base, when2, c2Next.ID().String())
	if err != nil {
		t.Fatal(err)
	}
	artPseudo, err := direct2.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/mono/services/billing",
		Version:    goodPseudo,
		Origin:     billingOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	})
	if err != nil || artPseudo.Version != goodPseudo {
		t.Fatalf("SHA-256 pseudo-version fetch failed: art=%+v, err=%v", artPseudo, err)
	}

	// Wrong pseudo-version base (`v0.0.0-...` when `v1.0.0` IS an ancestor, or `v9.0.1-0...` from non-ancestor sibling branch) MUST fail!
	v9Base := mustVer(t, "v9.0.0")
	wrongNoBase, _ := mod.PseudoVersion(nil, when2, c2Next.ID().String())
	wrongSiblingBase, _ := mod.PseudoVersion(&v9Base, when2, c2Next.ID().String())
	wrongTimestamp, _ := mod.PseudoVersion(&v1Base, when2.Add(time.Second), c2Next.ID().String())
	unknownCommit, _ := mod.PseudoVersion(&v1Base, when2, "deadbeefcafe")
	for _, badPV := range []mod.Version{wrongNoBase, wrongSiblingBase, wrongTimestamp, unknownCommit} {
		if _, err := direct2.FetchModule(ctx, DirectFetchRequest{
			ModulePath: "github.com/acme/mono/services/billing",
			Version:    badPV,
			Origin:     billingOrigin,
			TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
		}); err == nil {
			t.Fatalf("expected invalid pseudo-version %s to fail resolution", badPV)
		}
	}

	// Ambiguous layout conflict: BOTH `services/billing/v3.0.0` and `v3.0.0` contain `services/billing/pb.yaml`.
	// MUST fail loudly with `ErrAmbiguousLayout` (never `ErrVersionNotFound`) across FetchModule, ListVersions, Latest,
	// ResolveRevision, and pseudo-version ancestor checks, while synthesized `thirdparty/googleapis` remains valid!
	repo2.setRef("refs/tags/services/billing/v3.0.0", c2Base.ID(), nil)
	repo2.setRef("refs/tags/v3.0.0", c2Base.ID(), nil)
	if _, err := direct2.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/mono/services/billing",
		Version:    mustVer(t, "v3.0.0"),
		Origin:     billingOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); !errors.Is(err, ErrAmbiguousLayout) || errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("FetchModule(ambiguous v3.0.0) = %v, want ErrAmbiguousLayout (not ErrVersionNotFound)", err)
	}
	if _, err := direct2.ListVersions(ctx, "github.com/acme/mono/services/billing", billingOrigin); !errors.Is(err, ErrAmbiguousLayout) {
		t.Fatalf("ListVersions(ambiguous v3.0.0) = %v, want ErrAmbiguousLayout", err)
	}
	if _, err := direct2.Latest(ctx, "github.com/acme/mono/services/billing", billingOrigin); !errors.Is(err, ErrAmbiguousLayout) {
		t.Fatalf("Latest(ambiguous v3.0.0) = %v, want ErrAmbiguousLayout", err)
	}
	if _, err := direct2.ResolveRevision(ctx, "github.com/acme/mono/services/billing", billingOrigin, "HEAD"); !errors.Is(err, ErrAmbiguousLayout) {
		t.Fatalf("ResolveRevision(ambiguous v3.0.0) = %v, want ErrAmbiguousLayout", err)
	}
	if _, err := direct2.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/mono/services/billing",
		Version:    goodPseudo,
		Origin:     billingOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); !errors.Is(err, ErrAmbiguousLayout) {
		t.Fatalf("FetchModule(pseudo under ambiguous v3.0.0) = %v, want ErrAmbiguousLayout", err)
	}
	synthVersWithV3, err := direct2.ListVersions(ctx, "github.com/acme/mono/thirdparty/googleapis", synthOrigin)
	if err != nil || len(synthVersWithV3) != 3 || synthVersWithV3[2].String() != "v3.0.0" {
		t.Fatalf("Layout 3 ListVersions with root v3.0.0 got %v, err=%v", synthVersWithV3, err)
	}

	// Monorepo with root `v1.0.0` (for root module) AND unreleased `<subpath>/pb.yaml` on `HEAD`:
	// `ListVersions` for `<subpath>` MUST return `[]` (NOT root `v1.0.0`!) and `Latest` MUST return `HEAD`'s pseudo-version,
	// while `Latest` for a missing subpath at `HEAD` MUST fail with `ErrVersionNotFound`!
	repoUnreleasedSub := newTestGitRepo(t, object.SHA1)
	tUnrel := repoUnreleasedSub.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/acme/umbrella\n")},
		{path: "root.proto", mode: object.ModeRegular, data: protoBytes},
		{path: "sub/newsvc/pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/acme/umbrella/sub/newsvc\n")},
		{path: "sub/newsvc/new.proto", mode: object.ModeRegular, data: protoBytes},
	})
	cUnrel := repoUnreleasedSub.persistRawCommit(formatUnsignedCommitPayload(tUnrel.ID(), nil, when2, "root v1.0.0, sub unreleased\n"))
	repoUnreleasedSub.setRef("HEAD", cUnrel.ID(), nil)
	repoUnreleasedSub.setRef("refs/tags/v1.0.0", cUnrel.ID(), nil)
	srvUnrel := httptest.NewTLSServer(repoUnreleasedSub.httpHandler("/acme/umbrella"))
	t.Cleanup(srvUnrel.Close)
	directUnrel := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srvUnrel),
		HTTPSDialURLMapper: func(Origin) string { return srvUnrel.URL + "/acme/umbrella" },
	})
	unrelOrigin := Origin{
		CanonicalRepoURL: "https://github.com/acme/umbrella",
		HTTPSDialURL:     "https://github.com/acme/umbrella",
		Host:             "github.com",
		RepoPath:         "acme/umbrella",
		DialRepoPath:     "acme/umbrella",
		Subpath:          "sub/newsvc",
	}
	unrelVers, err := directUnrel.ListVersions(ctx, "github.com/acme/umbrella/sub/newsvc", unrelOrigin)
	if err != nil || len(unrelVers) != 0 {
		t.Fatalf("unreleased subpath module MUST list [] versions despite root v1.0.0, got %v, err=%v", unrelVers, err)
	}

	// Non-commit Git tags (`blob` and annotated `tree` targets) MUST be ignored by `ListVersions` and `Latest`
	// and MUST NOT poison a valid `<subpath>/vX.Y.Z` release!
	nonCommitBlob := repoUnreleasedSub.putBlob([]byte("blob-tag-target"))
	repoUnreleasedSub.setRef("refs/tags/v99.0.0", nonCommitBlob.ID(), nil)
	rawTreeTag := fmt.Sprintf("object %s\ntype tree\ntag v98.0.0\ntagger T <t@example.com> %d +0000\n\ntree tag\n", tUnrel.ID(), when2.Unix())
	treeTagObj := repoUnreleasedSub.persistRawTag([]byte(rawTreeTag))
	peeledTree := tUnrel.ID()
	repoUnreleasedSub.setRef("refs/tags/v98.0.0", treeTagObj.ID(), &peeledTree)
	repoUnreleasedSub.setRef("refs/tags/sub/newsvc/v99.0.0", cUnrel.ID(), nil) // valid Layout 2 tag alongside blob `refs/tags/v99.0.0`!

	rootUmbrellaOrigin := unrelOrigin
	rootUmbrellaOrigin.Subpath = ""
	rootVers, err := directUnrel.ListVersions(ctx, "github.com/acme/umbrella", rootUmbrellaOrigin)
	if err != nil || len(rootVers) != 1 || rootVers[0].String() != "v1.0.0" {
		t.Fatalf("root ListVersions must skip blob/tree tags [v98.0.0, v99.0.0] and return [v1.0.0], got %v, err=%v", rootVers, err)
	}
	rootLatest, err := directUnrel.Latest(ctx, "github.com/acme/umbrella", rootUmbrellaOrigin)
	if err != nil || rootLatest.Version.String() != "v1.0.0" {
		t.Fatalf("root Latest must skip blob/tree tags and return v1.0.0, got %+v, err=%v", rootLatest, err)
	}
	if _, err := directUnrel.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/umbrella/sub/newsvc",
		Version:    mustVer(t, "v99.0.0"),
		Origin:     unrelOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); err != nil {
		t.Fatalf("valid subpath v99.0.0 must succeed even when root v99.0.0 targets a blob: %v", err)
	}
	// Reset `sub/newsvc/v99.0.0` for the untagged subpath `Latest` check below.
	repoUnreleasedSub.deleteRef("refs/tags/sub/newsvc/v99.0.0")
	unrelLatest, err := directUnrel.Latest(ctx, "github.com/acme/umbrella/sub/newsvc", unrelOrigin)
	if err != nil || !unrelLatest.Version.IsPseudo() {
		t.Fatalf("unreleased subpath Latest MUST return HEAD pseudo-version, got %+v, err=%v", unrelLatest, err)
	}
	absentHeadOrigin := unrelOrigin
	absentHeadOrigin.Subpath = "sub/nonexistent"
	if _, err := directUnrel.Latest(ctx, "github.com/acme/umbrella/sub/nonexistent", absentHeadOrigin); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("missing subpath at HEAD must return ErrVersionNotFound, got %v", err)
	}

	// Cross-namespace pseudo-version isolation: if ancestor `cUnrel` had `refs/tags/sub/newsvc/v1.0.0` (with `pb.yaml`),
	// an unrelated commit `cOtherBranch` had `refs/tags/v1.0.0` (without `pb.yaml`), and child `cSynthChild` removed `sub/newsvc/pb.yaml`
	// (`tagNamespace == ""`), `resolvePseudoCommit` MUST NOT count `sub/newsvc/v1.0.0` as an ancestor in `tagNamespace == ""`!
	repoCrossNS := newTestGitRepo(t, object.SHA1)
	tWithMod := repoCrossNS.buildTree([]repoFile{
		{path: "sub/newsvc/pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/acme/umbrella/sub/newsvc\n")},
		{path: "sub/newsvc/new.proto", mode: object.ModeRegular, data: protoBytes},
	})
	tWithoutMod := repoCrossNS.buildTree([]repoFile{
		{path: "sub/newsvc/new.proto", mode: object.ModeRegular, data: protoBytes},
	})
	cAncWithMod := repoCrossNS.persistRawCommit(formatUnsignedCommitPayload(tWithMod.ID(), nil, when1, "anc with mod\n"))
	cOtherBranch := repoCrossNS.persistRawCommit(formatUnsignedCommitPayload(tWithoutMod.ID(), nil, when1, "unrelated root v1.0.0\n"))
	cSynthChild := repoCrossNS.persistRawCommit(formatUnsignedCommitPayload(tWithoutMod.ID(), []object.ID{cAncWithMod.ID()}, when2, "removed pb.yaml\n"))
	repoCrossNS.setRef("HEAD", cSynthChild.ID(), nil)
	repoCrossNS.setRef("refs/tags/sub/newsvc/v1.0.0", cAncWithMod.ID(), nil)
	repoCrossNS.setRef("refs/tags/v1.0.0", cOtherBranch.ID(), nil)
	srvCross := httptest.NewTLSServer(repoCrossNS.httpHandler("/acme/umbrella"))
	t.Cleanup(srvCross.Close)
	directCross := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srvCross),
		HTTPSDialURLMapper: func(Origin) string { return srvCross.URL + "/acme/umbrella" },
	})
	crossZeroPV, _ := mod.PseudoVersion(nil, when2, cSynthChild.ID().String())
	if _, err := directCross.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/umbrella/sub/newsvc",
		Version:    crossZeroPV,
		Origin:     unrelOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); err != nil {
		t.Fatalf("expected v0.0.0 pseudo-version when only cross-namespace tag is ancestor: %v", err)
	}

	// Prerelease ancestor pseudo-version + untagged `@latest` fallback.
	repoPre := newTestGitRepo(t, object.SHA1)
	tPre := repoPre.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/acme/premod\n")},
		{path: "pre.proto", mode: object.ModeRegular, data: protoBytes},
	})
	cUntagged := repoPre.persistRawCommit(formatUnsignedCommitPayload(tPre.ID(), nil, when1, "untagged head\n"))
	repoPre.setRef("HEAD", cUntagged.ID(), nil)

	srvPre := httptest.NewTLSServer(repoPre.httpHandler("/acme/premod"))
	t.Cleanup(srvPre.Close)
	directPre := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srvPre),
		HTTPSDialURLMapper: func(Origin) string { return srvPre.URL + "/acme/premod" },
	})
	preOrigin := Origin{
		CanonicalRepoURL: "https://github.com/acme/premod",
		HTTPSDialURL:     "https://github.com/acme/premod",
		Host:             "github.com",
		RepoPath:         "acme/premod",
		DialRepoPath:     "acme/premod",
	}
	latestUntagged, err := directPre.Latest(ctx, "github.com/acme/premod", preOrigin)
	if err != nil || !latestUntagged.Version.IsPseudo() {
		t.Fatalf("expected untagged @latest to return v0.0.0 pseudo-version, got %+v, err=%v", latestUntagged, err)
	}

	// Add prerelease tag `v2.0.0-rc.1` on `cUntagged` and child commit `cAfterPre`.
	repoPre.setRef("refs/tags/v2.0.0-rc.1", cUntagged.ID(), nil)
	cAfterPre := repoPre.persistRawCommit(formatUnsignedCommitPayload(tPre.ID(), []object.ID{cUntagged.ID()}, when2, "post rc1\n"))
	repoPre.setRef("HEAD", cAfterPre.ID(), nil)
	rcBase := mustVer(t, "v2.0.0-rc.1")
	rcPV, err := mod.PseudoVersion(&rcBase, when2, cAfterPre.ID().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := directPre.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/premod",
		Version:    rcPV,
		Origin:     preOrigin,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	}); err != nil {
		t.Fatalf("prerelease-based pseudo-version fetch failed: %v", err)
	}
}

func TestProxyProtocolCacheAndLockedMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. ParseProxyList validation.
	if srcs, err := ParseProxyList(""); err != nil || len(srcs) != 1 || srcs[0].Kind != ProxyDirect {
		t.Fatalf("empty proxy must default to [direct], got %+v, err=%v", srcs, err)
	}
	for _, invalid := range []string{
		"http://insecure-proxy.example",
		"https://user:pass@proxy.example",
		"https://proxy.example?foo=bar",
		"https://proxy.example#frag",
		"   ,   ",
	} {
		if _, err := ParseProxyList(invalid); err == nil {
			t.Fatalf("expected ParseProxyList(%q) to fail", invalid)
		}
	}

	// Build a real mixed-case signed module artifact (`github.com/AcmeCorp/PayProto@v1.0.0-RC.1`) and a synthesized module (`github.com/SynthOrg/RawProto@v1.0.0`).
	sig := provtest.New(t)
	leaf, leafKey := sig.Leaf(t, "https://github.com/AcmeCorp/PayProto/.github/workflows/release.yml@refs/tags/v1.0.0-RC.1", gitHubActionsOIDCIssuer)
	when := time.Date(2026, 7, 4, 10, 0, 0, 0, time.UTC)

	modPath := "github.com/AcmeCorp/PayProto"
	verStr := "v1.0.0-RC.1"
	modYAML := []byte("module: github.com/AcmeCorp/PayProto\n")
	protoData := []byte("syntax = \"proto3\";\npackage acme.pay.v1;\n")

	gitRepo := newTestGitRepo(t, object.SHA1)
	gitTree := gitRepo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: modYAML},
		{path: "pay.proto", mode: object.ModeRegular, data: protoData},
	})
	gitCommit := gitRepo.persistRawCommit(formatUnsignedCommitPayload(gitTree.ID(), nil, when, "release\n"))
	signedTag := sig.SignedTag(t, leaf, leafKey, formatUnsignedTagPayload(gitCommit.ID(), verStr, when, "tag\n"), provtest.TagOptions{})
	rawCommitBytes, err := object.ReadAll(ctx, gitCommit)
	if err != nil {
		t.Fatal(err)
	}

	var zipBuf bytes.Buffer
	h1Digest, err := mod.WriteZip(&zipBuf, []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: modYAML},
		{Path: "pay.proto", Kind: mod.KindFile, Data: protoData},
	}, ".")
	if err != nil {
		t.Fatal(err)
	}
	zipBytes := zipBuf.Bytes()
	provBytes, err := formatProvenanceEnvelope([]gitEvidence{{
		Type:         EvidenceGitSignedTag,
		ObjectFormat: mod.ObjectSHA1,
		Tag:          signedTag,
		Commit:       rawCommitBytes,
		TreePath:     nil,
	}})
	if err != nil {
		t.Fatal(err)
	}
	infoBytes, err := FormatVersionInfoJSON(mustVer(t, verStr), when)
	if err != nil {
		t.Fatal(err)
	}

	// Synthesized module archive (no `pb.yaml`).
	synthPath := "github.com/SynthOrg/RawProto"
	var synthZipBuf bytes.Buffer
	if _, err := mod.WriteZip(&synthZipBuf, []mod.ArchiveFile{
		{Path: "raw.proto", Kind: mod.KindFile, Data: protoData},
	}, "."); err != nil {
		t.Fatal(err)
	}
	synthZipBytes := synthZipBuf.Bytes()
	synthInfoBytes, _ := FormatVersionInfoJSON(mustVer(t, "v1.0.0"), when)

	// Proxy 1 returns 404/410 for `AcmeCorp/PayProto` and `SynthOrg/RawProto`, and 500 for `github.com/BoomOrg/FailClosed`.
	proxy1 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "!boom!org") {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".info") {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(proxy1.Close)

	// Proxy 2 serves `AcmeCorp/PayProto` (with `.prov`), `SynthOrg/RawProto` (404 on `.prov`, canonical `module: <path>\n` on `.mod`),
	// and `BadMod` (mismatched `.mod`).
	const escAcme = "/github.com/!acme!corp/!pay!proto"
	const escVer = "!r!c.1"
	_ = escVer
	proxy2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case escAcme + "/@v/list":
			_, _ = fmt.Fprint(w, "v0.9.0\nv1.0.0-RC.1\n")
		case escAcme + "/@latest":
			_, _ = w.Write(infoBytes)
		case escAcme + "/@v/v1.0.0-!r!c.1.info":
			_, _ = w.Write(infoBytes)
		case escAcme + "/@v/v1.0.0-!r!c.1.mod":
			_, _ = w.Write(modYAML)
		case escAcme + "/@v/v1.0.0-!r!c.1.zip":
			_, _ = w.Write(zipBytes)
		case escAcme + "/@v/v1.0.0-!r!c.1.prov":
			w.Header().Set("Content-Type", ProvenanceMediaType)
			_, _ = w.Write(provBytes)

		case "/github.com/!synth!org/!raw!proto/@v/v1.0.0.info":
			_, _ = w.Write(synthInfoBytes)
		case "/github.com/!synth!org/!raw!proto/@v/v1.0.0.mod":
			_, _ = fmt.Fprintf(w, "module: %s\n", synthPath)
		case "/github.com/!synth!org/!raw!proto/@v/v1.0.0.zip":
			_, _ = w.Write(synthZipBytes)
		case "/github.com/!synth!org/!raw!proto/@v/v1.0.0.prov":
			http.NotFound(w, r)

		case "/github.com/!bad!mod/!mismatch/@v/v1.0.0.info":
			_, _ = w.Write(synthInfoBytes)
		case "/github.com/!bad!mod/!mismatch/@v/v1.0.0.mod":
			_, _ = fmt.Fprint(w, "module: github.com/BadMod/Mismatch\ndeps:\n  github.com/evil/dep: v1.0.0\n")
		case "/github.com/!bad!mod/!mismatch/@v/v1.0.0.zip":
			_, _ = w.Write(synthZipBytes)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(proxy2.Close)

	// Direct Git source for `noproxy` module `github.com/DirectOnly/Mod`.
	directRepo := newTestGitRepo(t, object.SHA1)
	directTree := directRepo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/DirectOnly/Mod\n")},
		{path: "d.proto", mode: object.ModeRegular, data: protoData},
	})
	directCommit := directRepo.persistRawCommit(formatUnsignedCommitPayload(directTree.ID(), nil, when, "direct\n"))
	directRepo.setRef("HEAD", directCommit.ID(), nil)
	directRepo.setRef("refs/tags/v1.0.0", directCommit.ID(), nil)
	directSrv := httptest.NewTLSServer(directRepo.httpHandler("/DirectOnly/Mod"))
	t.Cleanup(directSrv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(proxy1.Certificate())
	pool.AddCert(proxy2.Certificate())
	pool.AddCert(directSrv.Certificate())

	sources, err := ParseProxyList(proxy1.URL + "," + proxy2.URL + ",direct")
	if err != nil {
		t.Fatal(err)
	}
	noProxy, err := CompilePathMatchers("github.com/DirectOnly/*")
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	cache, err := NewCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	tc := &config.TrustConfig{
		Posture: config.PostureAllowUnsigned,
		Modules: []config.TrustRule{{
			Prefix:  "github.com/AcmeCorp",
			Posture: config.PostureRequireProvenance,
		}},
	}
	directSrc := NewDirectGitSource(DirectGitOptions{
		RootCAs:            pool,
		HTTPSDialURLMapper: func(o Origin) string { return directSrv.URL + "/" + o.DialRepoPath },
	})
	cl, err := NewClient(ClientOptions{
		Cache:         cache,
		ProxySources:  sources,
		NoProxy:       noProxy,
		TrustedRoot:   sig.TrustedRoot(),
		TrustConfig:   tc,
		Direct:        directSrc,
		TLSConfig:     &tls.Config{RootCAs: pool},
		RootCAs:       pool,
		MetaURLMapper: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. `@v/list`, `@latest`, and `Fetch` fall through 404/410 on `proxy1` to `proxy2` with `!<lower>` escaping and keyless GitHub provenance!
	vers, err := cl.ListVersions(ctx, modPath)
	if err != nil || len(vers) != 2 || vers[1].String() != verStr {
		t.Fatalf("ListVersions got %v, err=%v", vers, err)
	}
	latest, err := cl.Latest(ctx, modPath)
	if err != nil || latest.Version.String() != verStr {
		t.Fatalf("Latest got %+v, err=%v", latest, err)
	}
	acmeArt, acmeDir, acmePin, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: modPath,
		Version:    mustVer(t, verStr),
	})
	if err != nil {
		t.Fatalf("Fetch(AcmeCorp/PayProto) error: %v", err)
	}
	if acmeArt.Digest != h1Digest || acmePin.Modfile == "" || acmePin.Provenance.Type != config.ProvGitSignedTag {
		t.Fatalf("unexpected proxy artifact/pin: art=%+v, pin=%+v", acmeArt, acmePin)
	}

	// Check exact content-addressed cache paths (`!<lower>` + `<safe-digest>`) and read-only `.dir` permissions!
	safeDig, err := mod.SafeCacheDigest(h1Digest)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := filepath.Join(cacheDir, "github.com", "!acme!corp", "!pay!proto", "@v", "v1.0.0-!r!c.1."+safeDig)
	for _, kind := range []string{"zip", "mod", "info", "prov", "dir"} {
		if _, err := os.Stat(wantPrefix + "." + kind); err != nil {
			t.Fatalf("expected cache artifact %s.%s: %v", wantPrefix, kind, err)
		}
	}
	protoSt, err := os.Stat(filepath.Join(acmeDir, "pay.proto"))
	if err != nil || protoSt.Mode().Perm()&0o222 != 0 {
		t.Fatalf("materialized cache file must be read-only, got stat=%v, err=%v", protoSt, err)
	}

	// 3. Synthesized module on `proxy2` (`200 OK` `.mod` == `"module: <path>\n"`, `404` on `.prov`, `Modfile == ""` in `pb.lock`).
	_, _, synthPin, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: synthPath,
		Version:    mustVer(t, "v1.0.0"),
	})
	if err != nil {
		t.Fatalf("Fetch(synthesized proxy module) error: %v", err)
	}
	if synthPin.Modfile != "" || synthPin.Provenance.Type != config.ProvNone {
		t.Fatalf("synthesized module pin must omit modfile and have ProvNone, got %+v", synthPin)
	}

	// 4. Non-404/410 HTTP 500 on `proxy1` MUST fail closed immediately WITHOUT falling through to `proxy2` or `direct`!
	if _, _, _, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: "github.com/BoomOrg/FailClosed",
		Version:    mustVer(t, "v1.0.0"),
	}); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected HTTP 500 to fail closed without fallthrough, got %v", err)
	}
	if _, err := cl.ListVersions(ctx, "github.com/BoomOrg/FailClosed"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected ListVersions HTTP 500 to fail closed, got %v", err)
	}

	// 5. `.mod` mismatch against archive fails closed!
	if _, _, _, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: "github.com/BadMod/Mismatch",
		Version:    mustVer(t, "v1.0.0"),
	}); err == nil {
		t.Fatal("expected .mod mismatch to fail closed")
	}

	// 6. `noproxy` routes `github.com/DirectOnly/Mod` straight to `direct`!
	_, _, directPin, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: "github.com/DirectOnly/Mod",
		Version:    mustVer(t, "v1.0.0"),
	})
	if err != nil {
		t.Fatalf("noproxy direct Fetch error: %v", err)
	}

	// 7. `proxy=off` serves already-cached `ExistingPin` completely offline and fails with `ErrProxyOff` on cache miss!
	offSources, _ := ParseProxyList("off")
	offClient, err := NewClient(ClientOptions{
		Cache:        cache,
		ProxySources: offSources,
		TrustedRoot:  sig.TrustedRoot(),
		TrustConfig:  tc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := offClient.Fetch(ctx, FetchRequest{
		ModulePath:  modPath,
		Version:     mustVer(t, verStr),
		ExistingPin: &acmePin,
	}); err != nil {
		t.Fatalf("proxy=off offline cache hit failed: %v", err)
	}
	if _, _, _, err := offClient.Fetch(ctx, FetchRequest{
		ModulePath: "github.com/Uncached/Module",
		Version:    mustVer(t, "v1.0.0"),
	}); !errors.Is(err, ErrProxyOff) {
		t.Fatalf("expected ErrProxyOff on uncached module, got %v", err)
	}

	// 8. Offline `Client.VerifyLock` (`pb dep verify`) and `--locked` (`CheckLockedFile`).
	lf := &config.LockFile{
		Version: 1,
		Modules: []config.ModulePin{acmePin, directPin, synthPin},
	}
	if err := offClient.VerifyLock(ctx, lf); err != nil {
		t.Fatalf("VerifyLock error: %v", err)
	}

	lockPath := filepath.Join(t.TempDir(), "pb.lock")
	if err := CheckLockedFile(lockPath, lf); !errors.Is(err, ErrLockedDrift) {
		t.Fatalf("missing pb.lock under --locked must return ErrLockedDrift, got %v", err)
	}
	lockBytes, err := config.FormatLock(lf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, lockBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckLockedFile(lockPath, lf); err != nil {
		t.Fatalf("matching pb.lock under --locked failed: %v", err)
	}
	drifted := &config.LockFile{Version: 1, Modules: []config.ModulePin{acmePin}}
	if err := CheckLockedFile(lockPath, drifted); !errors.Is(err, ErrLockedDrift) {
		t.Fatalf("stale pb.lock under --locked must return ErrLockedDrift, got %v", err)
	}

	// Corrupting cached `.mod` is caught by `VerifyLock`!
	cachedModPath, _ := cache.ArtifactPath(modPath, verStr, acmePin.Digest, "mod")
	_ = os.Chmod(cachedModPath, 0o644)
	if err := os.WriteFile(cachedModPath, []byte("module: github.com/AcmeCorp/PayProto\nroot: tampered\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := offClient.VerifyLock(ctx, lf); !errors.Is(err, mod.ErrDigestMismatch) {
		t.Fatalf("expected VerifyLock to detect tampered cached .mod, got %v", err)
	}

	// Overwriting read-only (`0444`) cached `.mod` via `cache.Store` repairs it atomically!
	if _, err := cache.Store(acmeArt); err != nil {
		t.Fatalf("cache.Store repairing existing 0444 file failed: %v", err)
	}
	if err := offClient.VerifyLock(ctx, lf); err != nil {
		t.Fatalf("VerifyLock after cache.Store repair failed: %v", err)
	}

	// Corrupting cached `.info` or modifying/adding a file inside `.dir` MUST also fail `VerifyLock`!
	cachedInfoPath, _ := cache.ArtifactPath(modPath, verStr, acmePin.Digest, "info")
	_ = os.Chmod(cachedInfoPath, 0o644)
	if err := os.WriteFile(cachedInfoPath, []byte(`{"Version":"v9.9.9"}`), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := offClient.VerifyLock(ctx, lf); !errors.Is(err, mod.ErrDigestMismatch) {
		t.Fatalf("expected VerifyLock to detect corrupted .info, got %v", err)
	}
	if _, err := cache.Store(acmeArt); err != nil {
		t.Fatal(err)
	}

	tamperedProtoInDir := filepath.Join(acmeDir, "pay.proto")
	_ = os.Chmod(tamperedProtoInDir, 0o644)
	if err := os.WriteFile(tamperedProtoInDir, []byte("syntax = \"proto3\";\n// tampered in .dir!\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := offClient.VerifyLock(ctx, lf); !errors.Is(err, mod.ErrDigestMismatch) {
		t.Fatalf("expected VerifyLock to detect tampered file in .dir, got %v", err)
	}
	if _, err := cache.Store(acmeArt); err != nil {
		t.Fatal(err)
	}

	// Deleting cached `.prov` preserves `os.ErrNotExist` so `cl.Fetch` re-fetches cleanly from `proxy2`!
	cachedProvPath, _ := cache.ArtifactPath(modPath, verStr, acmePin.Digest, "prov")
	_ = os.Chmod(cachedProvPath, 0o644)
	if err := os.Remove(cachedProvPath); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := cl.Fetch(ctx, FetchRequest{
		ModulePath:  modPath,
		Version:     mustVer(t, verStr),
		ExistingPin: &acmePin,
	}); err != nil {
		t.Fatalf("cl.Fetch must re-fetch when cached .prov is missing: %v", err)
	}

	// Mismatched `ExistingPin` coordinate in `Client.Fetch` MUST fail immediately!
	if _, _, _, err := cl.Fetch(ctx, FetchRequest{
		ModulePath:  modPath,
		Version:     mustVer(t, "v2.0.0"),
		ExistingPin: &acmePin,
	}); err == nil {
		t.Fatal("mismatched ExistingPin version MUST be rejected")
	}

	// `proxy="off,direct"` with `noproxy="*"` MUST still fail closed with `ErrProxyOff`!
	offFirstSources, err := ParseProxyList("off,direct")
	if err != nil {
		t.Fatal(err)
	}
	starMatcher, _ := CompilePathMatchers("*")
	offFirstClient, err := NewClient(ClientOptions{
		Cache:        cache,
		ProxySources: offFirstSources,
		NoProxy:      starMatcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := offFirstClient.Fetch(ctx, FetchRequest{
		ModulePath: "github.com/DirectOnly/Mod",
		Version:    mustVer(t, "v1.0.0"),
	}); !errors.Is(err, ErrProxyOff) {
		t.Fatalf("proxy='off,direct' + noproxy='*' MUST fail with ErrProxyOff, got %v", err)
	}

	// Replaced fork module (`replace github.com/orig/api => github.com/fork/api@v1.0.0` whose `pb.yaml` declares `github.com/orig/api`)
	// MUST pass `Client.VerifyLock` when `ClientOptions.Replacements` is supplied!
	forkModYAML := []byte("module: github.com/orig/api\n")
	var forkZipBuf bytes.Buffer
	forkH1, err := mod.WriteZip(&forkZipBuf, []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: forkModYAML},
		{Path: "orig.proto", Kind: mod.KindFile, Data: protoData},
	}, ".")
	if err != nil {
		t.Fatal(err)
	}
	forkModSum := sha256.Sum256(forkModYAML)
	forkArt := &FetchedArtifact{
		ModulePath:  "github.com/fork/api",
		Version:     mustVer(t, "v1.0.0"),
		CommitTime:  when,
		ZipBytes:    forkZipBuf.Bytes(),
		Digest:      forkH1,
		ModBytes:    forkModYAML,
		ModfileHash: "sha256:" + hex.EncodeToString(forkModSum[:]),
		HasModfile:  true,
		Root:        ".",
		Provenance:  config.ProvenanceRecord{Type: config.ProvNone},
	}
	if _, err := cache.Store(forkArt); err != nil {
		t.Fatal(err)
	}
	forkPin := config.ModulePin{
		Path:       "github.com/fork/api",
		Version:    "v1.0.0",
		Digest:     forkH1,
		Modfile:    forkArt.ModfileHash,
		Provenance: config.ProvenanceRecord{Type: config.ProvNone},
	}
	forkLock := &config.LockFile{Version: 1, Modules: []config.ModulePin{forkPin}}
	if err := offClient.VerifyLock(ctx, forkLock); !errors.Is(err, config.ErrInvalidSchema) {
		t.Fatalf("VerifyLock without Replacements must reject mismatched pb.yaml module name, got %v", err)
	}
	repClient, err := NewClient(ClientOptions{
		Cache:        cache,
		ProxySources: offSources,
		TrustConfig:  &config.TrustConfig{Posture: config.PostureAllowUnsigned},
		Replacements: map[string]mod.ResolvedReplace{
			"github.com/orig/api": {Module: "github.com/fork/api", Version: mustVer(t, "v1.0.0")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repClient.VerifyLock(ctx, forkLock); err != nil {
		t.Fatalf("VerifyLock with Replacements failed on fork pin: %v", err)
	}

	// Vanity module `vanity.example/mono/services/billing@v1.0.0` backed by monorepo `https://github.com/acme/mono` subpath `services/billing`
	// fetched over `ProxyHTTPS`: resolves `?pb-get=1`, verifies default GitHub Actions OIDC `.prov`, supports air-gapped `ExistingPin` `KnownOrigin`,
	// and fails closed on conflicting `pb-import`!
	const vanityModPath = "vanity.example/mono/services/billing"
	vanityLeaf, vanityLeafKey := sig.Leaf(t, "https://github.com/acme/mono/.github/workflows/ci.yml@refs/tags/services/billing/v1.0.0", gitHubActionsOIDCIssuer)
	vanityModYAML := []byte("module: " + vanityModPath + "\n")
	vanityGit := newTestGitRepo(t, object.SHA1)
	vanityRootTree := vanityGit.buildTree([]repoFile{
		{path: "services/billing/pb.yaml", mode: object.ModeRegular, data: vanityModYAML},
		{path: "services/billing/bill.proto", mode: object.ModeRegular, data: protoData},
	})
	rawRootTree, _ := object.ReadAll(ctx, vanityRootTree)
	svcEnt, _ := vanityRootTree.Entry(ctx, "services")
	svcObj, _ := vanityGit.store.Object(ctx, svcEnt.TargetID())
	rawServicesTree, _ := object.ReadAll(ctx, svcObj)
	vanityCommit := vanityGit.persistRawCommit(formatUnsignedCommitPayload(vanityRootTree.ID(), nil, when, "vanity\n"))
	rawVanityCommit, _ := object.ReadAll(ctx, vanityCommit)
	vanitySignedTag := sig.SignedTag(t, vanityLeaf, vanityLeafKey, formatUnsignedTagPayload(vanityCommit.ID(), "services/billing/v1.0.0", when, "tag\n"), provtest.TagOptions{})
	var vanityZipBuf bytes.Buffer
	vanityH1, err := mod.WriteZip(&vanityZipBuf, []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: vanityModYAML},
		{Path: "bill.proto", Kind: mod.KindFile, Data: protoData},
	}, ".")
	if err != nil {
		t.Fatal(err)
	}
	vanityProvBytes, err := formatProvenanceEnvelope([]gitEvidence{{
		Type:         EvidenceGitSignedTag,
		ObjectFormat: mod.ObjectSHA1,
		Tag:          vanitySignedTag,
		Commit:       rawVanityCommit,
		TreePath:     [][]byte{rawRootTree, rawServicesTree},
	}})
	if err != nil {
		t.Fatal(err)
	}
	vanityInfoBytes, _ := FormatVersionInfoJSON(mustVer(t, "v1.0.0"), when)
	vanityProxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/meta-good":
			_, _ = fmt.Fprint(w, `<html><head><meta name="pb-import" content="vanity.example/mono git https://github.com/acme/mono"></head></html>`)
		case "/meta-conflict":
			_, _ = fmt.Fprint(w, `<html><head><meta name="pb-import" content="vanity.example/mono git https://github.com/acme/one"><meta name="pb-import" content="vanity.example/mono git https://github.com/acme/two"></head></html>`)
		case "/vanity.example/mono/services/billing/@v/v1.0.0.info":
			_, _ = w.Write(vanityInfoBytes)
		case "/vanity.example/mono/services/billing/@v/v1.0.0.mod":
			_, _ = w.Write(vanityModYAML)
		case "/vanity.example/mono/services/billing/@v/v1.0.0.zip":
			_, _ = w.Write(vanityZipBuf.Bytes())
		case "/vanity.example/mono/services/billing/@v/v1.0.0.prov":
			_, _ = w.Write(vanityProvBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(vanityProxy.Close)
	vanityPool := serverRootPool(t, vanityProxy)
	vanitySources, _ := ParseProxyList(vanityProxy.URL)
	vanityClient, err := NewClient(ClientOptions{
		Cache:        mustCache(t),
		ProxySources: vanitySources,
		TrustedRoot:  sig.TrustedRoot(),
		TrustConfig:  &config.TrustConfig{Posture: config.PostureRequireProvenance},
		TLSConfig:    &tls.Config{RootCAs: vanityPool},
		MetaURLMapper: func(string) string {
			return vanityProxy.URL + "/meta-good?pb-get=1"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, freshVanityPin, err := vanityClient.Fetch(ctx, FetchRequest{
		ModulePath: vanityModPath,
		Version:    mustVer(t, "v1.0.0"),
	})
	if err != nil || freshVanityPin.Provenance.Repo != "https://github.com/acme/mono" || freshVanityPin.Provenance.Subtree != "services/billing" {
		t.Fatalf("fresh vanity ProxyHTTPS fetch failed: pin=%+v, err=%v", freshVanityPin, err)
	}

	airgapSources, _ := ParseProxyList(vanityProxy.URL + ",off")
	airgapClient, err := NewClient(ClientOptions{
		Cache:        mustCache(t),
		ProxySources: airgapSources,
		TrustedRoot:  sig.TrustedRoot(),
		TrustConfig:  &config.TrustConfig{Posture: config.PostureRequireProvenance},
		TLSConfig:    &tls.Config{RootCAs: vanityPool},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = vanityH1
	if _, _, gotVPin, err := airgapClient.Fetch(ctx, FetchRequest{
		ModulePath:  vanityModPath,
		Version:     mustVer(t, "v1.0.0"),
		ExistingPin: &freshVanityPin,
	}); err != nil || gotVPin.Provenance.Repo != "https://github.com/acme/mono" {
		t.Fatalf("air-gapped proxy fetch with ExistingPin KnownOrigin failed: pin=%+v, err=%v", gotVPin, err)
	}

	// Proxy-only mode (`proxy: https://proxy.corp.internal` WITHOUT `,direct` and WITHOUT `,off`):
	// MUST NOT make outbound `?pb-get=1` connections to the module origin, and MUST consult validated `ExistingPin`!
	proxyOnlyHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.RawQuery, "pb-get=1") {
				t.Errorf("unauthorized outbound meta discovery in proxy-only mode: %s", r.URL.String())
				return nil, errors.New("outbound origin blocked by corporate firewall")
			}
			return vanityProxy.Client().Transport.RoundTrip(r)
		}),
	}
	proxyOnlyClient, err := NewClient(ClientOptions{
		Cache:        mustCache(t),
		ProxySources: vanitySources, // single ProxyHTTPS entry, no `direct`, no `off`, no `MetaURLMapper`
		HTTPClient:   proxyOnlyHTTP,
		TrustedRoot:  sig.TrustedRoot(),
		TrustConfig:  &config.TrustConfig{Posture: config.PostureRequireProvenance},
		TLSConfig:    &tls.Config{RootCAs: vanityPool},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, gotProxyOnlyPin, err := proxyOnlyClient.Fetch(ctx, FetchRequest{
		ModulePath:  vanityModPath,
		Version:     mustVer(t, "v1.0.0"),
		ExistingPin: &freshVanityPin,
	}); err != nil || gotProxyOnlyPin.Provenance.Repo != "https://github.com/acme/mono" {
		t.Fatalf("proxy-only fetch without direct/off failed: pin=%+v, err=%v", gotProxyOnlyPin, err)
	}
	offBeforeDirectSources, _ := ParseProxyList(vanityProxy.URL + ",off,direct")
	offBeforeDirectClient, err := NewClient(ClientOptions{
		Cache:        mustCache(t),
		ProxySources: offBeforeDirectSources,
		HTTPClient:   proxyOnlyHTTP,
		TrustedRoot:  sig.TrustedRoot(),
		TrustConfig:  &config.TrustConfig{Posture: config.PostureRequireProvenance},
		TLSConfig:    &tls.Config{RootCAs: vanityPool},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, gotOffBeforeDirectPin, err := offBeforeDirectClient.Fetch(ctx, FetchRequest{
		ModulePath:  vanityModPath,
		Version:     mustVer(t, "v1.0.0"),
		ExistingPin: &freshVanityPin,
	}); err != nil || gotOffBeforeDirectPin.Provenance.Repo != "https://github.com/acme/mono" {
		t.Fatalf("proxy,<off>,direct fetch failed: pin=%+v, err=%v", gotOffBeforeDirectPin, err)
	}

	// Spoofed `ExistingPin.Provenance.Repo` on a `ProxyHTTPS` fetch (non-air-gapped) MUST NOT override deterministic or `?pb-get=1` origin!
	spoofedVanityPin := freshVanityPin
	spoofedVanityPin.Provenance.Repo = "https://github.com/attacker-org/evil-repo"
	spoofedVanityPin.Provenance.Identity = &config.OIDCIdentity{
		Issuer: gitHubActionsOIDCIssuer,
		SAN:    "https://github.com/attacker-org/evil-repo/.github/workflows/ci.yml@refs/tags/services/billing/v1.0.0",
	}
	freshCacheVanityClient, err := NewClient(ClientOptions{
		Cache:         mustCache(t),
		ProxySources:  vanitySources,
		TrustedRoot:   sig.TrustedRoot(),
		TrustConfig:   &config.TrustConfig{Posture: config.PostureRequireProvenance},
		TLSConfig:     &tls.Config{RootCAs: vanityPool},
		MetaURLMapper: func(string) string { return vanityProxy.URL + "/meta-good?pb-get=1" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := freshCacheVanityClient.Fetch(ctx, FetchRequest{
		ModulePath:  vanityModPath,
		Version:     mustVer(t, "v1.0.0"),
		ExistingPin: &spoofedVanityPin,
	}); err == nil {
		t.Fatal("spoofed ExistingPin.Provenance.Repo on ProxyHTTPS fetch MUST be rejected")
	}

	badMetaClient, err := NewClient(ClientOptions{
		Cache:        mustCache(t),
		ProxySources: vanitySources,
		TrustedRoot:  sig.TrustedRoot(),
		TLSConfig:    &tls.Config{RootCAs: vanityPool},
		MetaURLMapper: func(string) string {
			return vanityProxy.URL + "/meta-conflict?pb-get=1"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := badMetaClient.Fetch(ctx, FetchRequest{
		ModulePath: vanityModPath,
		Version:    mustVer(t, "v1.0.0"),
	}); err == nil || !strings.Contains(err.Error(), "conflicting pb-import") {
		t.Fatalf("conflicting pb-import during ProxyHTTPS fetch MUST fail closed, got %v", err)
	}

	// Also verify `config.DefaultCacheDir` across Linux, macOS, and Windows (including exact Windows separator and relative-path rejections).
	if p, err := config.DefaultCacheDir("linux", func(k string) string {
		if k == "XDG_CACHE_HOME" {
			return "/var/cache/user"
		}
		return ""
	}); err != nil || p != "/var/cache/user/pb" {
		t.Fatalf("linux XDG_CACHE_HOME DefaultCacheDir = %q, %v", p, err)
	}
	for _, badGOOS := range []struct {
		goos string
		key  string
		val  string
	}{
		{"linux", "XDG_CACHE_HOME", "relative/cache"},
		{"linux", "HOME", "relative/home"},
		{"darwin", "HOME", "relative/home"},
		{"windows", "LocalAppData", `relative\local`},
	} {
		if _, err := config.DefaultCacheDir(badGOOS.goos, func(k string) string {
			if k == badGOOS.key {
				return badGOOS.val
			}
			return ""
		}); err == nil {
			t.Fatalf("relative %s on %s must fail", badGOOS.key, badGOOS.goos)
		}
	}
	if p, err := config.DefaultCacheDir("darwin", func(k string) string {
		if k == "HOME" {
			return "/Users/dev"
		}
		return ""
	}); err != nil || p != "/Users/dev/Library/Caches/pb" {
		t.Fatalf("darwin DefaultCacheDir = %q, %v", p, err)
	}
	if p, err := config.DefaultCacheDir("windows", func(k string) string {
		if k == "LocalAppData" {
			return `C:\Users\dev\AppData\Local`
		}
		return ""
	}); err != nil || p != `C:\Users\dev\AppData\Local\pb` {
		t.Fatalf("windows DefaultCacheDir = %q, %v", p, err)
	}
}

// Note: Intentionally NOT calling `t.Parallel()` here because `provtest.RefuseNetwork(t)`
// replaces process-global `http.DefaultTransport` to prove zero network I/O (`REQ-trust-offline-root`).
func TestOfflineTrustedRootInvariant(t *testing.T) {
	provtest.RefuseNetwork(t)
	ctx := context.Background()

	embRoot, err := EmbeddedTrustedRoot()
	if err != nil || embRoot == nil {
		t.Fatalf("EmbeddedTrustedRoot() failed: %v", err)
	}
	// Ensure embedded `trusted_root.json` carries current Sigstore Public Good Instance Rekor v1/v2, Fulcio, CTFE, and TSA material.
	for _, wantURI := range []string{
		"https://rekor.sigstore.dev",
		"https://log2025-1.rekor.sigstore.dev",
		"https://fulcio.sigstore.dev",
		"https://ctfe.sigstore.dev/2022",
		"https://timestamp.sigstore.dev/api/v1/timestamp",
	} {
		if !bytes.Contains(embeddedTrustedRootBytes, []byte(wantURI)) {
			t.Fatalf("embedded trusted_root.json is missing expected Sigstore Public Good URI %q", wantURI)
		}
	}
	defRoot, err := loadTrustedRoot("")
	if err != nil || defRoot != embRoot {
		t.Fatalf("LoadTrustedRoot(\"\") must return EmbeddedTrustedRoot, got %v", err)
	}

	// Missing or malformed `trusted_root` (`PBTRUSTEDROOT`) MUST fail closed (`ErrTrustPolicy`).
	tmpDir := t.TempDir()
	if _, err := loadTrustedRoot(filepath.Join(tmpDir, "missing.json")); !errors.Is(err, ErrTrustPolicy) {
		t.Fatalf("missing trusted_root must fail with ErrTrustPolicy, got %v", err)
	}
	corruptPath := filepath.Join(tmpDir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{"not":"a trusted root"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTrustedRoot(corruptPath); !errors.Is(err, ErrTrustPolicy) {
		t.Fatalf("corrupt trusted_root must fail with ErrTrustPolicy, got %v", err)
	}

	sig := provtest.New(t)
	otherSig := provtest.New(t)
	overridePath := filepath.Join(tmpDir, "custom_trusted_root.json")
	if err := os.WriteFile(overridePath, sig.RootJSON(), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedOverride, err := loadTrustedRoot(overridePath)
	if err != nil {
		t.Fatalf("LoadTrustedRoot(override) failed: %v", err)
	}

	const san = "https://github.com/acme/offline/.github/workflows/release.yml@refs/tags/v1.0.0"
	leaf, leafKey := sig.Leaf(t, san, gitHubActionsOIDCIssuer)
	otherLeaf, otherKey := otherSig.Leaf(t, san, gitHubActionsOIDCIssuer)

	rapid.Check(t, func(rt *rapid.T) {
		useSHA256 := rapid.Bool().Draw(rt, "sha256")
		useSignedTag := rapid.Bool().Draw(rt, "signedTag")
		useWrongRoot := rapid.Bool().Draw(rt, "wrongRoot")
		bodyByte := rapid.Byte().Draw(rt, "bodyByte")

		gitFmt := object.SHA1
		modFmt := mod.ObjectSHA1
		provFmt := provenance.SHA1
		if useSHA256 {
			gitFmt = object.SHA256
			modFmt = mod.ObjectSHA256
			provFmt = provenance.SHA256
		}

		repo := newTestGitRepo(t, gitFmt)
		modYAML := []byte("module: github.com/acme/offline\n")
		protoContent := []byte(fmt.Sprintf("syntax = \"proto3\";\n// %02x\n", bodyByte))
		tr := repo.buildTree([]repoFile{
			{path: "pb.yaml", mode: object.ModeRegular, data: modYAML},
			{path: "a.proto", mode: object.ModeRegular, data: protoContent},
		})
		when := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		unsignedCommit := formatUnsignedCommitPayload(tr.ID(), nil, when, "offline\n")

		var zipBuf bytes.Buffer
		if _, err := mod.WriteZip(&zipBuf, []mod.ArchiveFile{
			{Path: "pb.yaml", Kind: mod.KindFile, Data: modYAML},
			{Path: "a.proto", Kind: mod.KindFile, Data: protoContent},
		}, "."); err != nil {
			rt.Fatal(err)
		}
		zipBytes := zipBuf.Bytes()

		chosenLeaf, chosenKey, chosenSig := leaf, leafKey, sig
		if useWrongRoot {
			chosenLeaf, chosenKey, chosenSig = otherLeaf, otherKey, otherSig
		}

		var ev gitEvidence
		if useSignedTag {
			c := repo.persistRawCommit(unsignedCommit)
			cBytes, _ := object.ReadAll(ctx, c)
			tagRaw := chosenSig.SignedTag(t, chosenLeaf, chosenKey, formatUnsignedTagPayload(c.ID(), "v1.0.0", when, "tag\n"), provtest.TagOptions{})
			ev = gitEvidence{Type: EvidenceGitSignedTag, ObjectFormat: modFmt, Tag: tagRaw, Commit: cBytes}
		} else {
			cRaw := chosenSig.SignedCommit(t, chosenLeaf, chosenKey, unsignedCommit, provFmt, provtest.TagOptions{})
			ev = gitEvidence{Type: EvidenceGitSignedCommit, ObjectFormat: modFmt, Commit: cRaw}
		}

		rule, err := EvaluateModuleTrustRule(&config.TrustConfig{Posture: config.PostureRequireProvenance}, "github.com/acme/offline", "https://github.com/acme/offline")
		if err != nil {
			rt.Fatal(err)
		}
		rec, vErr := verifyGitProvenance(ctx, gitVerifySubject{
			ModulePath:       "github.com/acme/offline",
			Version:          mustVer(t, "v1.0.0"),
			CanonicalRepoURL: "https://github.com/acme/offline",
			Root:             ".",
			ExpectedTag:      "v1.0.0",
		}, []gitEvidence{ev}, rule, loadedOverride, bytes.NewReader(zipBytes), int64(len(zipBytes)))

		if useWrongRoot {
			if vErr == nil {
				rt.Fatal("signature under untrusted Sigstore root MUST fail against override TrustedRoot")
			}
		} else {
			if vErr != nil || rec.Identity == nil || rec.Identity.SAN != san {
				rt.Fatalf("offline verification against override TrustedRoot failed: rec=%+v, err=%v", rec, vErr)
			}
		}
	})
}

func TestGitEvidenceEnvelopeAndMerkleSkeletonInvariant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Wire envelope validation (`REQ-trust-git-evidence`):
	//    - `formatVersion != 1` -> `ErrFormatVersion`
	//    - missing fields, unknown fields, trailing JSON, non-canonical Base64 -> `ErrProvenanceEnvelope`
	//    - unknown `evidence[].type` entries -> ignored cleanly!
	if _, err := parseProvenanceEnvelope([]byte(`{"formatVersion":2,"evidence":[]}`)); !errors.Is(err, ErrFormatVersion) {
		t.Fatalf("expected ErrFormatVersion, got %v", err)
	}
	for _, malformed := range []string{
		`{"evidence":[]}`,
		`{"formatVersion":1}`,
		`{"formatVersion":1,"evidence":[],"extra":1}`,
		`{"formatVersion":1,"evidence":[]}{"trailing":1}`,
		`{"formatVersion":1,"evidence":[{"type":""}]}`,
		`{"formatVersion":1,"evidence":["not-an-object"]}`,
		`{"formatVersion":1,"evidence":[{"type":"git-signed-commit","objectFormat":"md5","commit":"YWJj","treePath":[]}]}`,
		// Non-canonical Base64 (`YWJjZA=` missing `==` or non-zero pad bits `YWI=` vs `YWF=`).
		`{"formatVersion":1,"evidence":[{"type":"git-signed-commit","objectFormat":"sha1","commit":"YWF=","treePath":[]}]}`,
		`{"formatVersion":1,"evidence":[{"type":"git-signed-tag","objectFormat":"sha1","tag":"YWJj","commit":"YWJj","treePath":[],"unknownField":true}]}`,
	} {
		if _, err := parseProvenanceEnvelope([]byte(malformed)); !errors.Is(err, ErrProvenanceEnvelope) {
			t.Fatalf("expected ErrProvenanceEnvelope on %s, got %v", malformed, err)
		}
	}

	unknownEnv := `{"formatVersion":1,"evidence":[{"type":"future-slsa-v9","arbitrary":{"nested":[1,2,3]}},{"type":"git-signed-commit","objectFormat":"sha256","commit":"` +
		base64.StdEncoding.EncodeToString([]byte("commit-bytes")) + `","treePath":["` + base64.StdEncoding.EncodeToString([]byte("tree-0")) + `"]}]}`
	parsedUnknown, err := parseProvenanceEnvelope([]byte(unknownEnv))
	if err != nil || len(parsedUnknown) != 1 || parsedUnknown[0].Type != EvidenceGitSignedCommit || parsedUnknown[0].ObjectFormat != mod.ObjectSHA256 {
		t.Fatalf("unknown evidence[].type must be ignored cleanly, got %+v, err=%v", parsedUnknown, err)
	}

	// 2. Property witness (`REQ-trust-git-evidence`, `REQ-trust-merkle-skeleton`):
	//    Verify end-to-end Merkle skeleton & signature binding across SHA-1/SHA-256, signed tags/commits,
	//    Sigstore keyless (`RequireTransparency: true`) / SSH / OpenPGP, repo root vs nested subpath,
	//    `root: "."` vs `root: "idl/proto"`, with/without `pb.yaml`, and adversarial tampering!
	sig := provtest.New(t)
	const san = "https://github.com/acme/merkle/.github/workflows/ci.yml@refs/heads/main"
	leaf, leafKey := sig.Leaf(t, san, gitHubActionsOIDCIssuer)
	sshKey := provtest.NewSSHKey(t)
	sshPinned, err := provenance.ParsePinnedKey(provenance.SSH, sshKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	pgpKey := provtest.NewOpenPGPKey(t)
	pgpPinned, err := provenance.ParsePinnedKey(provenance.OpenPGP, pgpKey.Public(t))
	if err != nil {
		t.Fatal(err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		useSHA256 := rapid.Bool().Draw(rt, "sha256")
		useTag := rapid.Bool().Draw(rt, "useTag")
		sigKind := rapid.IntRange(0, 2).Draw(rt, "sigKind") // 0=Sigstore, 1=SSH, 2=OpenPGP
		subpath := rapid.SampledFrom([]string{"", "apis", "services/payments"}).Draw(rt, "subpath")
		hasMod := rapid.Bool().Draw(rt, "hasMod")
		normRoot := "."
		if hasMod && rapid.Bool().Draw(rt, "customRoot") {
			normRoot = rapid.SampledFrom([]string{"proto", "idl/proto"}).Draw(rt, "rootDir")
		}
		tamperKind := rapid.IntRange(0, 6).Draw(rt, "tamperKind")
		// 0 = valid
		// 1 = Sigstore NoEntry (missing embedded Rekor transparency proof -> rejected by RequireTransparency: true)
		// 2 = mutate archive proto file bytes
		// 3 = mutate archive pb.yaml bytes (or inject extra file into archive)
		// 4 = corrupt treePath entry (or inject unexpected treePath when empty)
		// 5 = mismatch tag name / pseudo-version commit timestamp
		// 6 = corrupt signature bytes

		gitFmt := object.SHA1
		modFmt := mod.ObjectSHA1
		provFmt := provenance.SHA1
		if useSHA256 {
			gitFmt = object.SHA256
			modFmt = mod.ObjectSHA256
			provFmt = provenance.SHA256
		}

		modPath := "github.com/acme/merkle"
		if subpath != "" {
			modPath += "/" + subpath
		}
		var modYAML []byte
		if hasMod {
			if normRoot == "." {
				modYAML = []byte("module: " + modPath + "\n")
			} else {
				modYAML = []byte("module: " + modPath + "\nroot: " + normRoot + "\n")
			}
		}

		protoPayload := []byte(fmt.Sprintf("syntax = \"proto3\";\npackage p%d;\n", rapid.IntRange(1, 99).Draw(rt, "pkgNum")))
		var repoFiles []repoFile
		var archFiles []mod.ArchiveFile
		modPrefix := ""
		if subpath != "" {
			modPrefix = subpath + "/"
		}
		if hasMod {
			repoFiles = append(repoFiles, repoFile{path: modPrefix + "pb.yaml", mode: object.ModeRegular, data: modYAML})
			archFiles = append(archFiles, mod.ArchiveFile{Path: "pb.yaml", Kind: mod.KindFile, Data: modYAML})
		}
		relProto := "svc/v1/svc.proto"
		repoProtoPath := modPrefix + relProto
		archProtoPath := relProto
		if normRoot != "." {
			repoProtoPath = modPrefix + normRoot + "/" + relProto
			archProtoPath = normRoot + "/" + relProto
		}
		repoFiles = append(repoFiles,
			repoFile{path: repoProtoPath, mode: object.ModeRegular, data: protoPayload},
		)
		if subpath != "" || normRoot != "." {
			repoFiles = append(repoFiles, repoFile{path: "unrelated_dir/readme.md", mode: object.ModeRegular, data: []byte("outside module")})
		}
		archFiles = append(archFiles, mod.ArchiveFile{Path: archProtoPath, Kind: mod.KindFile, Data: protoPayload})

		repo := newTestGitRepo(t, gitFmt)
		rootTree := repo.buildTree(repoFiles)

		// Collect authentic `treePath` from `rootTree` down to parent of `<subpath>/<normRoot>`.
		segs, err := mod.AncestorSegments(subpath, normRoot)
		if err != nil {
			rt.Fatal(err)
		}
		treePath := make([][]byte, 0, len(segs))
		curTree := rootTree
		for _, seg := range segs {
			rawT, _ := object.ReadAll(ctx, curTree)
			treePath = append(treePath, rawT)
			ent, _ := curTree.Entry(ctx, seg)
			nextObj, _ := repo.store.Object(ctx, ent.TargetID())
			curTree = nextObj.(object.Tree)
		}

		when := time.Date(2026, 8, 15, 16, 45, 0, 0, time.UTC)
		expectedTag := "v1.0.0"
		if subpath != "" && hasMod {
			expectedTag = subpath + "/v1.0.0"
		}
		tagHeaderName := expectedTag
		if tamperKind == 5 && useTag {
			tagHeaderName = "v9.9.9"
		}

		unsignedCommit := formatUnsignedCommitPayload(rootTree.ID(), nil, when, "release\n")
		noRekor := tamperKind == 1 && sigKind == 0

		var rule EffectiveTrustRule
		rule.Posture = config.PostureRequireProvenance
		switch sigKind {
		case 0:
			rule.IssuerGlob = gitHubActionsOIDCIssuer
			rule.SANGlob = "https://github.com/acme/merkle/.github/workflows/*@refs/**"
		case 1:
			rule.Keys = []provenance.PinnedKey{sshPinned}
		case 2:
			rule.Keys = []provenance.PinnedKey{pgpPinned}
		}

		var ev gitEvidence
		var ver mod.Version
		if useTag {
			ver = mustVer(t, "v1.0.0")
			cObj := repo.persistRawCommit(unsignedCommit)
			cBytes, _ := object.ReadAll(ctx, cObj)
			uTag := formatUnsignedTagPayload(cObj.ID(), tagHeaderName, when, "annotated\n")
			var signedTag []byte
			switch sigKind {
			case 0:
				signedTag = sig.SignedTag(t, leaf, leafKey, uTag, provtest.TagOptions{NoEntry: noRekor})
			case 1:
				signedTag = sshKey.SignedTag(t, uTag, provtest.SSHOptions{})
			case 2:
				signedTag = pgpKey.SignedTag(t, uTag, provtest.OpenPGPOptions{})
			}
			if tamperKind == 6 {
				signedTag = bytes.Replace(signedTag, []byte("release"), []byte("tamperd"), 1)
				// Also mutate tagger message so signed payload mismatches signature!
				signedTag = bytes.Replace(signedTag, []byte("annotated\n"), []byte("tampered!\n"), 1)
			}
			ev = gitEvidence{Type: EvidenceGitSignedTag, ObjectFormat: modFmt, Tag: signedTag, Commit: cBytes, TreePath: treePath}
		} else {
			var signedCommit []byte
			switch sigKind {
			case 0:
				signedCommit = sig.SignedCommit(t, leaf, leafKey, unsignedCommit, provFmt, provtest.TagOptions{NoEntry: noRekor})
			case 1:
				signedCommit = sshKey.SignedCommit(t, unsignedCommit, provFmt, provtest.SSHOptions{})
			case 2:
				signedCommit = pgpKey.SignedCommit(t, unsignedCommit, provFmt, provtest.OpenPGPOptions{})
			}
			if tamperKind == 6 {
				signedCommit = bytes.Replace(signedCommit, []byte("\n\nrelease\n"), []byte("\n\ntampered\n"), 1)
			}
			gf, _ := modFmt.GitFormat()
			cID, hErr := object.ComputeID(ctx, gf, object.KindCommit, object.NewBytesContent(signedCommit))
			if hErr != nil {
				rt.Fatal(hErr)
			}
			pvTime := when
			if tamperKind == 5 {
				pvTime = when.Add(10 * time.Second)
			}
			var pvErr error
			ver, pvErr = mod.PseudoVersion(nil, pvTime, cID.String())
			if pvErr != nil {
				rt.Fatal(pvErr)
			}
			expectedTag = ""
			ev = gitEvidence{Type: EvidenceGitSignedCommit, ObjectFormat: modFmt, Commit: signedCommit, TreePath: treePath}
		}

		// Apply archive / treePath mutations for tamperKinds 2, 3, 4.
		switch tamperKind {
		case 2:
			archFiles[len(archFiles)-1].Data = append([]byte(nil), protoPayload...)
			archFiles[len(archFiles)-1].Data[0] ^= 0xff
		case 3:
			if hasMod {
				tamperedMod := append([]byte(nil), modYAML...)
				tamperedMod = append(tamperedMod, []byte("deps:\n  github.com/evil/injected: v1.0.0\n")...)
				archFiles[0].Data = tamperedMod
			} else {
				extraPath := "injected.proto"
				if normRoot != "." {
					extraPath = normRoot + "/injected.proto"
				}
				archFiles = append(archFiles, mod.ArchiveFile{Path: extraPath, Kind: mod.KindFile, Data: []byte("syntax = \"proto3\";\n")})
			}
		case 4:
			if len(ev.TreePath) > 0 {
				corrupt := append([]byte(nil), ev.TreePath[len(ev.TreePath)-1]...)
				corrupt[len(corrupt)-1] ^= 0xff
				ev.TreePath = slices.Clone(ev.TreePath)
				ev.TreePath[len(ev.TreePath)-1] = corrupt
			} else {
				ev.TreePath = [][]byte{[]byte("unexpected-non-empty-tree-path")}
			}
		}

		// Round-trip `ev` through `FormatProvenanceEnvelope` -> `ParseProvenanceEnvelope`!
		envWire, err := formatProvenanceEnvelope([]gitEvidence{ev})
		if err != nil {
			rt.Fatal(err)
		}
		decodedEvs, err := parseProvenanceEnvelope(envWire)
		if err != nil || len(decodedEvs) != 1 {
			rt.Fatalf("ProvenanceEnvelope round-trip failed: %v", err)
		}

		var zipBuf bytes.Buffer
		if _, err := mod.WriteZip(&zipBuf, archFiles, normRoot); err != nil {
			rt.Fatal(err)
		}
		zipBytes := zipBuf.Bytes()

		rec, vErr := verifyGitProvenance(ctx, gitVerifySubject{
			ModulePath:       modPath,
			Version:          ver,
			CanonicalRepoURL: "https://github.com/acme/merkle",
			ModuleSubpath:    subpath,
			Root:             normRoot,
			ExpectedTag:      expectedTag,
		}, decodedEvs, rule, sig.TrustedRoot(), bytes.NewReader(zipBytes), int64(len(zipBytes)))

		expectValid := tamperKind == 0 || (tamperKind == 1 && sigKind != 0)
		if expectValid {
			if vErr != nil {
				rt.Fatalf("valid Merkle skeleton + signature rejected: %v", vErr)
			}
			if rec.ObjectFormat != string(modFmt) || rec.Subtree != subpath {
				rt.Fatalf("unexpected ProvenanceRecord metadata: %+v", rec)
			}
		} else {
			if vErr == nil {
				rt.Fatalf("tampered case (tamperKind=%d, sigKind=%d, useTag=%v) MUST be rejected, got %+v", tamperKind, sigKind, useTag, rec)
			}
		}
	})
}

func TestExistentialMultiSignatureInvariant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sig := provtest.New(t)
	goodSAN := "https://github.com/acme/multi/.github/workflows/release.yml@refs/tags/v1.0.0"
	wrongSAN := "https://github.com/evil/fork/.github/workflows/release.yml@refs/tags/v1.0.0"
	goodLeaf, goodLeafKey := sig.Leaf(t, goodSAN, gitHubActionsOIDCIssuer)
	wrongLeaf, wrongLeafKey := sig.Leaf(t, wrongSAN, gitHubActionsOIDCIssuer)

	goodSSH := provtest.NewSSHKey(t)
	unpinnedSSH := provtest.NewSSHKey(t)
	goodSSHPinned, _ := provenance.ParsePinnedKey(provenance.SSH, goodSSH.Public())

	expiredPGP := provtest.NewOpenPGPKeyWith(t, provtest.OpenPGPKeyOptions{
		Created:  time.Now().Add(-48 * time.Hour),
		Lifetime: time.Hour,
	})

	when := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	repo := newTestGitRepo(t, object.SHA1)
	modYAML := []byte("module: github.com/acme/multi\n")
	protoData := []byte("syntax = \"proto3\";\npackage multi.v1;\n")
	goodTree := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: modYAML},
		{path: "m.proto", mode: object.ModeRegular, data: protoData},
	})
	staleTree := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: modYAML},
		{path: "m.proto", mode: object.ModeRegular, data: []byte("syntax = \"proto3\";\n// stale\n")},
	})

	var zipBuf bytes.Buffer
	if _, err := mod.WriteZip(&zipBuf, []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: modYAML},
		{Path: "m.proto", Kind: mod.KindFile, Data: protoData},
	}, "."); err != nil {
		t.Fatal(err)
	}
	zipBytes := zipBuf.Bytes()

	uCommit := formatUnsignedCommitPayload(goodTree.ID(), nil, when, "multi\n")
	uStaleCommit := formatUnsignedCommitPayload(staleTree.ID(), nil, when, "stale\n")

	rapid.Check(t, func(rt *rapid.T) {
		policyUsesSSH := rapid.Bool().Draw(rt, "policyUsesSSH")
		includeValidInCommit := rapid.Bool().Draw(rt, "includeValidInCommit")
		includeValidInTag := rapid.Bool().Draw(rt, "includeValidInTag")
		includeNoiseBefore := rapid.Bool().Draw(rt, "noiseBefore")
		includeNoiseAfter := rapid.Bool().Draw(rt, "noiseAfter")
		includeStaleTreeFirst := rapid.Bool().Draw(rt, "staleTreeFirst")

		var rule EffectiveTrustRule
		rule.Posture = config.PostureRequireProvenance
		if policyUsesSSH {
			rule.Keys = []provenance.PinnedKey{goodSSHPinned}
		} else {
			rule.IssuerGlob = gitHubActionsOIDCIssuer
			rule.SANGlob = "https://github.com/acme/multi/.github/workflows/*@refs/**"
		}

		// Build multi-header signed commit (`provtest.JoinCommit`).
		var commitHeaders []provtest.CommitHeader
		if includeNoiseBefore {
			commitHeaders = append(commitHeaders,
				provtest.CommitHeader{Format: provenance.SHA1, Signature: sig.SigstoreSignatureOver(t, wrongLeaf, wrongLeafKey, uCommit, provtest.TagOptions{})},
				provtest.CommitHeader{Format: provenance.SHA1, Signature: unpinnedSSH.SignatureOver(t, uCommit, provtest.SSHOptions{})},
				provtest.CommitHeader{Format: provenance.SHA1, Signature: expiredPGP.SignatureOver(t, uCommit, provtest.OpenPGPOptions{Forced: true})},
			)
		}
		if includeValidInCommit {
			if policyUsesSSH {
				commitHeaders = append(commitHeaders, provtest.CommitHeader{Format: provenance.SHA1, Signature: goodSSH.SignatureOver(t, uCommit, provtest.SSHOptions{})})
			} else {
				commitHeaders = append(commitHeaders, provtest.CommitHeader{Format: provenance.SHA1, Signature: sig.SigstoreSignatureOver(t, goodLeaf, goodLeafKey, uCommit, provtest.TagOptions{})})
			}
		}
		if includeNoiseAfter {
			commitHeaders = append(commitHeaders,
				provtest.CommitHeader{Format: provenance.SHA1, Signature: sig.SigstoreSignatureOver(t, goodLeaf, goodLeafKey, uCommit, provtest.TagOptions{NoEntry: true})},
			)
		}
		if len(commitHeaders) == 0 {
			commitHeaders = append(commitHeaders, provtest.CommitHeader{Format: provenance.SHA1, Signature: unpinnedSSH.SignatureOver(t, uCommit, provtest.SSHOptions{})})
		}
		rawCommit := provtest.JoinCommit(uCommit, commitHeaders...)
		cID, err := object.ComputeID(ctx, object.SHA1, object.KindCommit, object.NewBytesContent(rawCommit))
		if err != nil {
			rt.Fatal(err)
		}

		// Build multi-block signed tag (`provtest.JoinTag`) pointing to `cID`.
		uTag := formatUnsignedTagPayload(cID, "v1.0.0", when, "tag multi\n")
		var tagSigs [][]byte
		if includeNoiseBefore {
			tagSigs = append(tagSigs, unpinnedSSH.SignatureOver(t, uTag, provtest.SSHOptions{}))
		}
		if includeValidInTag {
			if policyUsesSSH {
				tagSigs = append(tagSigs, goodSSH.SignatureOver(t, uTag, provtest.SSHOptions{}))
			} else {
				tagSigs = append(tagSigs, sig.SigstoreSignatureOver(t, goodLeaf, goodLeafKey, uTag, provtest.TagOptions{}))
			}
		}
		if includeNoiseAfter || len(tagSigs) == 0 {
			tagSigs = append(tagSigs, sig.SigstoreSignatureOver(t, wrongLeaf, wrongLeafKey, uTag, provtest.TagOptions{}))
		}
		rawTag := provtest.JoinTag(uTag, tagSigs...)

		var evs []gitEvidence
		if includeStaleTreeFirst {
			// Stale signed commit whose signature is valid under `rule`, while its tree does NOT match `zipBytes`:
			// existential evaluation MUST NOT abort before checking later valid evidence!
			var staleRaw []byte
			if policyUsesSSH {
				staleRaw = goodSSH.SignedCommit(t, uStaleCommit, provenance.SHA1, provtest.SSHOptions{})
			} else {
				staleRaw = sig.SignedCommit(t, goodLeaf, goodLeafKey, uStaleCommit, provenance.SHA1, provtest.TagOptions{})
			}
			evs = append(evs, gitEvidence{Type: EvidenceGitSignedCommit, ObjectFormat: mod.ObjectSHA1, Commit: staleRaw})
		}
		evs = append(evs,
			gitEvidence{Type: EvidenceGitSignedTag, ObjectFormat: mod.ObjectSHA1, Tag: rawTag, Commit: rawCommit},
			gitEvidence{Type: EvidenceGitSignedCommit, ObjectFormat: mod.ObjectSHA1, Commit: rawCommit},
		)

		_, vErr := verifyGitProvenance(ctx, gitVerifySubject{
			ModulePath:       "github.com/acme/multi",
			Version:          mustVer(t, "v1.0.0"),
			CanonicalRepoURL: "https://github.com/acme/multi",
			Root:             ".",
			ExpectedTag:      "v1.0.0",
		}, evs, rule, sig.TrustedRoot(), bytes.NewReader(zipBytes), int64(len(zipBytes)))

		wantSuccess := includeValidInCommit || includeValidInTag
		if wantSuccess && vErr != nil {
			rt.Fatalf("existential verification MUST succeed when >= 1 valid signature matches (commit=%v, tag=%v, ssh=%v): %v",
				includeValidInCommit, includeValidInTag, policyUsesSSH, vErr)
		}
		if !wantSuccess && vErr == nil {
			rt.Fatal("existential verification MUST fail when 0 valid tree-bound signatures match policy")
		}
	})
}

func TestTrustPolicyEvaluationAndNoDowngradeInvariant(t *testing.T) {
	t.Parallel()

	// 1. Default OIDC identity derivation (`REQ-trust-policy-eval`):
	//    - GitHub `<owner>/<repo>` -> `https://token.actions.githubusercontent.com` + `https://github.com/<owner>/<repo>/.github/workflows/*@refs/**`
	//    - GitLab `<ns>/<subns>/<proj>` -> `https://gitlab.com` + `https://gitlab.com/<ns>/<subns>/<proj>//.gitlab-ci.yml@refs/**`
	//    - Official `ghcr.io/greatliontech/pb-plugins/*` OCI plugins -> `https://token.actions.githubusercontent.com` + `https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main`
	//    - Custom Git forges & third-party OCI plugins -> NO implicit default OIDC identity (`ErrTrustPolicy` under `require-provenance`)!
	issGH, sanGH, okGH := deriveDefaultOIDCIdentity("https://github.com/greatliontech/buf-rules")
	if !okGH || issGH != "https://token.actions.githubusercontent.com" || sanGH != "https://github.com/greatliontech/buf-rules/.github/workflows/*@refs/**" {
		t.Fatalf("unexpected GitHub default OIDC: ok=%v iss=%q san=%q", okGH, issGH, sanGH)
	}
	issGL, sanGL, okGL := deriveDefaultOIDCIdentity("https://gitlab.com/acme/platform/protos")
	if !okGL || issGL != "https://gitlab.com" || sanGL != "https://gitlab.com/acme/platform/protos//.gitlab-ci.yml@refs/**" {
		t.Fatalf("unexpected GitLab default OIDC: ok=%v iss=%q san=%q", okGL, issGL, sanGL)
	}
	if _, _, ok := deriveDefaultOIDCIdentity("https://git.corp.internal/acme/protos"); ok {
		t.Fatal("custom Git hosts MUST NOT derive an implicit default OIDC identity")
	}

	for _, ref := range []string{
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
		"ghcr.io/greatliontech/pb-plugins/go:v1.36.0",
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go@sha256:" + strings.Repeat("ab", 32),
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12@sha256:" + strings.Repeat("ab", 32),
	} {
		issP, sanP, okP := deriveDefaultPluginOIDCIdentity(ref)
		if !okP || issP != gitHubActionsOIDCIssuer || sanP != pbPluginsDefaultOIDCSAN {
			t.Fatalf("deriveDefaultPluginOIDCIdentity(%q) = (%q, %q, %v), want canonical pb-plugins OIDC", ref, issP, sanP, okP)
		}
	}
	for _, nonDefaultRef := range []string{
		"ghcr.io/acme/protoc-gen-go:v1.36.0",
		"ghcr.io/greatliontech/pb-plugins-evil/go:v1.36.0",
		"ghcr.io/greatliontech/other-plugin:v1.0.0",
		"ghcr.io/greatliontech/pb-plugins:v1.0.0",
		"ghcr.io/greatliontech/pb-plugins/../evil:v1.0.0",
		"ghcr.io/greatliontech/pb-plugins//go:v1.0.0",
		"ghcr.io/greatliontech/pb-plugins/./go:v1.0.0",
		"ghcr.io/greatliontech/pb-plugins/go/:v1.0.0",
	} {
		if _, _, ok := deriveDefaultPluginOIDCIdentity(nonDefaultRef); ok {
			t.Fatalf("third-party/lookalike OCI plugin %q MUST NOT derive pb-plugins default OIDC", nonDefaultRef)
		}
	}

	reqPolicy := &config.TrustConfig{Posture: config.PostureRequireProvenance}
	if _, err := EvaluateModuleTrustRule(reqPolicy, "git.corp.internal/acme/protos", "https://git.corp.internal/acme/protos"); !errors.Is(err, ErrTrustPolicy) {
		t.Fatalf("custom host under require-provenance without explicit identity/keys must fail with ErrTrustPolicy, got %v", err)
	}
	for _, nonDefaultRef := range []string{
		"ghcr.io/acme/protoc-gen-go:v1.36.0",
		"ghcr.io/greatliontech/pb-plugins-evil/go:v1.36.0",
		"ghcr.io/greatliontech/pb-plugins:v1.0.0",
	} {
		if _, err := EvaluatePluginTrustRule(reqPolicy, nonDefaultRef); !errors.Is(err, ErrTrustPolicy) {
			t.Fatalf("third-party OCI plugin %q under require-provenance without explicit identity/keys must fail with ErrTrustPolicy, got %v", nonDefaultRef, err)
		}
	}
	rPBReq, err := EvaluatePluginTrustRule(reqPolicy, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12")
	if err != nil || rPBReq.Posture != config.PostureRequireProvenance || rPBReq.IssuerGlob != gitHubActionsOIDCIssuer || rPBReq.SANGlob != pbPluginsDefaultOIDCSAN || rPBReq.ExplicitAllowUnsigned {
		t.Fatalf("pb-plugins under require-provenance mismatch: %+v, err=%v", rPBReq, err)
	}
	rPBDefault, err := EvaluatePluginTrustRule(nil, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12")
	if err != nil || rPBDefault.Posture != config.PostureAllowUnsigned || rPBDefault.IssuerGlob != gitHubActionsOIDCIssuer || rPBDefault.SANGlob != pbPluginsDefaultOIDCSAN || rPBDefault.ExplicitAllowUnsigned {
		t.Fatalf("pb-plugins under default allow-unsigned mismatch: %+v, err=%v", rPBDefault, err)
	}
	rPBExplicitAllow, err := EvaluatePluginTrustRule(&config.TrustConfig{
		Posture: config.PostureRequireProvenance,
		Plugins: []config.TrustRule{{Prefix: "ghcr.io/greatliontech/pb-plugins/", Posture: config.PostureAllowUnsigned}},
	}, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12")
	if err != nil || rPBExplicitAllow.Posture != config.PostureAllowUnsigned || !rPBExplicitAllow.ExplicitAllowUnsigned || rPBExplicitAllow.SANGlob != pbPluginsDefaultOIDCSAN {
		t.Fatalf("pb-plugins under explicit allow-unsigned prefix rule mismatch: %+v, err=%v", rPBExplicitAllow, err)
	}
	// VerifyLockedPluginPin accepts a canonical `pb-plugins` image-signature pin under default `allow-unsigned` AND `require-provenance`,
	// while rejecting forged SAN/issuer even under default `allow-unsigned`.
	pbPin := config.PluginPin{
		Ref:    "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
		Scheme: "oci",
		Digest: "sha256:" + strings.Repeat("11", 32),
		Provenance: config.ProvenanceRecord{
			Type:     config.ProvImageSignature,
			Identity: &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: pbPluginsDefaultOIDCSAN},
		},
	}
	if err := VerifyLockedPluginPin(nil, pbPin); err != nil {
		t.Fatalf("VerifyLockedPluginPin(nil, pb-plugins) failed: %v", err)
	}
	if err := VerifyLockedPluginPin(reqPolicy, pbPin); err != nil {
		t.Fatalf("VerifyLockedPluginPin(require-provenance, pb-plugins) failed: %v", err)
	}
	forgedPBPin := pbPin
	forgedPBPin.Provenance.Identity = &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: "https://github.com/evil/pb-plugins/.github/workflows/publish.yaml@refs/heads/main"}
	if err := VerifyLockedPluginPin(nil, forgedPBPin); !errors.Is(err, ErrTrustPolicy) {
		t.Fatalf("VerifyLockedPluginPin(nil, forged pb-plugins) = %v, want ErrTrustPolicy", err)
	}

	// 2. Longest-prefix segment matching across `trust.modules` and `trust.plugins` (never matching partial segment `acmecorp` for `acme`).
	sshKey1 := provtest.NewSSHKey(t)
	sshKey2 := provtest.NewSSHKey(t)
	pkixCert, pkixPriv := provtest.New(t).Leaf(t, "https://example.com/plugin", "https://issuer.example")
	_ = pkixCert
	spkiDER, err := x509.MarshalPKIXPublicKey(&pkixPriv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	spkiPEM := "-----BEGIN PUBLIC KEY-----\n" + base64.StdEncoding.EncodeToString(spkiDER) + "\n-----END PUBLIC KEY-----"
	pkixSum := sha256.Sum256(spkiDER)
	pkixFP := "sha256:" + hex.EncodeToString(pkixSum[:])

	layeredTC := &config.TrustConfig{
		Posture: config.PostureAllowUnsigned,
		Modules: []config.TrustRule{
			{Prefix: "github.com/acme", Posture: config.PostureRequireProvenance, Keys: []string{sshKey1.Public()}},
			{Prefix: "github.com/acme/payments", Posture: config.PostureRequireProvenance, Keys: []string{sshKey2.Public()}},
			{Prefix: "github.com/acme/payments/sandbox", Posture: config.PostureAllowUnsigned},
		},
		Plugins: []config.TrustRule{
			{Prefix: "ghcr.io/acme", Posture: config.PostureRequireProvenance, Issuer: "https://token.actions.githubusercontent.com", SAN: "https://github.com/acme/plugins/.github/workflows/*@refs/**"},
			{Prefix: "ghcr.io/acme/custom-plugin", Posture: config.PostureRequireProvenance, Keys: []string{spkiPEM}},
		},
	}

	rPay, err := EvaluateModuleTrustRule(layeredTC, "github.com/acme/payments/v1", "https://github.com/acme/payments")
	if err != nil || rPay.Posture != config.PostureRequireProvenance || len(rPay.Keys) != 1 || rPay.Keys[0].Fingerprint() != sshKey2.Fingerprint() {
		t.Fatalf("longest-prefix payments rule mismatch: %+v, err=%v", rPay, err)
	}
	rSandbox, err := EvaluateModuleTrustRule(layeredTC, "github.com/acme/payments/sandbox/exp", "https://github.com/acme/payments")
	if err != nil || rSandbox.Posture != config.PostureAllowUnsigned {
		t.Fatalf("longest-prefix sandbox override mismatch: %+v, err=%v", rSandbox, err)
	}
	rOtherOrg, err := EvaluateModuleTrustRule(layeredTC, "github.com/acmecorp/api", "https://github.com/acmecorp/api")
	if err != nil || rOtherOrg.Posture != config.PostureAllowUnsigned || len(rOtherOrg.Keys) != 0 {
		t.Fatalf("partial segment acmecorp MUST NOT match github.com/acme: %+v, err=%v", rOtherOrg, err)
	}
	rPluginTag, err := EvaluatePluginTrustRule(layeredTC, "ghcr.io/acme/custom-plugin:v1.2.3")
	if err != nil || len(rPluginTag.Keys) != 1 || rPluginTag.Keys[0].Fingerprint() != pkixFP {
		t.Fatalf("plugin :tag longest-prefix rule mismatch: %+v, err=%v", rPluginTag, err)
	}
	// Digest-pinned (`@sha256:...` and `:tag@sha256:...`) plugin references MUST match `ghcr.io/acme/custom-plugin`!
	for _, digestRef := range []string{
		"ghcr.io/acme/custom-plugin@sha256:" + strings.Repeat("ab", 32),
		"ghcr.io/acme/custom-plugin:v1.2.3@sha256:" + strings.Repeat("ab", 32),
	} {
		rDigest, err := EvaluatePluginTrustRule(layeredTC, digestRef)
		if err != nil || len(rDigest.Keys) != 1 || rDigest.Keys[0].Fingerprint() != pkixFP {
			t.Fatalf("plugin digest ref %q failed to match custom-plugin rule: %+v, err=%v", digestRef, rDigest, err)
		}
	}
	// Omitted `TrustRule.Posture` (`""`) MUST default to `PostureRequireProvenance` (matching `internal/config`),
	// and half-specified `{Issuer}`/`{SAN}` or invalid globs MUST fail with `ErrTrustPolicy`!
	omittedPostureTC := &config.TrustConfig{
		Posture: config.PostureAllowUnsigned,
		Modules: []config.TrustRule{{Prefix: "github.com/strict-org"}}, // Posture == "" -> require-provenance
	}
	rStrict, err := EvaluateModuleTrustRule(omittedPostureTC, "github.com/strict-org/api", "https://github.com/strict-org/api")
	if err != nil || rStrict.Posture != config.PostureRequireProvenance {
		t.Fatalf("omitted TrustRule.Posture must default to require-provenance, got %+v, err=%v", rStrict, err)
	}
	for _, badTC := range []*config.TrustConfig{
		{Modules: []config.TrustRule{{Prefix: "github.com/acme", Issuer: "https://issuer.example"}}},
		{Modules: []config.TrustRule{{Prefix: "github.com/acme", Issuer: "https://issuer.example", SAN: "[unclosed"}}},
	} {
		if _, err := EvaluateModuleTrustRule(badTC, "github.com/acme/api", "https://github.com/acme/api"); !errors.Is(err, ErrTrustPolicy) {
			t.Fatalf("expected ErrTrustPolicy on malformed TrustRule, got %v", err)
		}
	}

	// Verify `parseVerifiedRawCommitTimestamp` accepts commits with empty author names or NUL bytes in the commit message body,
	// while rejecting duplicate committer headers, signed/leading-zero epoch seconds, and out-of-range timezones.
	validTree := strings.Repeat("a", 40)
	for _, okCommit := range []string{
		"tree " + validTree + "\nauthor <bot@example.com> 1700000000 +0000\ncommitter Release Bot <bot@example.com> 1700000000 +0000\n\nmsg\x00body\n",
		"tree " + validTree + "\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\nepoch zero\n",
	} {
		cid, err := object.ComputeID(context.Background(), object.SHA1, object.KindCommit, object.NewBytesContent([]byte(okCommit)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseVerifiedRawCommitTimestamp(context.Background(), cid, []byte(okCommit)); err != nil {
			t.Fatalf("expected parseVerifiedRawCommitTimestamp(%q) to succeed, got %v", okCommit, err)
		}
	}
	for _, badCommit := range []string{
		"tree " + validTree + "\nauthor A <a@b> 1700000000 +0000\ncommitter A <a@b> 1700000000 +0000\ncommitter B <b@c> 1700000001 +0000\n\nmsg\n",
		"tree " + validTree + "\nauthor A <a@b> 1700000000 +0000\ncommitter A <a@b> +1700000000 +0000\n\nmsg\n",
		"tree " + validTree + "\nauthor A <a@b> 1700000000 +0000\ncommitter A <a@b> -1700000000 +0000\n\nmsg\n",
		"tree " + validTree + "\nauthor A <a@b> 1700000000 +0000\ncommitter A <a@b> 01700000000 +0000\n\nmsg\n",
		"tree " + validTree + "\nauthor A <a@b> 1700000000 +0000\ncommitter A <a@b> 1700000000 +0099\n\nmsg\n",
	} {
		cid, err := object.ComputeID(context.Background(), object.SHA1, object.KindCommit, object.NewBytesContent([]byte(badCommit)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseVerifiedRawCommitTimestamp(context.Background(), cid, []byte(badCommit)); err == nil {
			t.Fatalf("expected parseVerifiedRawCommitTimestamp(%q) to fail", badCommit)
		}
	}

	// 3. Property witness (`REQ-trust-no-downgrade`):
	//    Verify `VerifyLockedModulePin`, `VerifyLockedPluginPin`, and `config.VerifyNoDowngrade`
	//    across randomized provenance record classes, active policies, and drift axes!
	rapid.Check(t, func(rt *rapid.T) {
		isPlugin := rapid.Bool().Draw(rt, "isPlugin")
		mutation := rapid.IntRange(0, 7).Draw(rt, "mutation")
		// 0 = exact match under matching policy -> valid
		// 1 = unsigned pin under newly tightened `require-provenance` -> ErrTrustPolicy
		// 2 = verified pin under policy whose keys/identity rotated to another key/SAN -> ErrTrustPolicy
		// 3 = verified pin on custom host/plugin when policy drops keys/identity under allow-unsigned -> ErrNoDowngrade!
		// 4 = silent downgrade of verified pin to `none` on re-fetch -> ErrNoDowngrade
		// 5 = drift in signed Git object OID or objectFormat -> ErrNoDowngrade
		// 6 = drift in repo / subtree / root -> ErrNoDowngrade
		// 7 = drift in signer identity or key fingerprint -> ErrNoDowngrade

		if isPlugin {
			useKey := rapid.Bool().Draw(rt, "pluginKey")
			pin := config.PluginPin{
				Ref:    "ghcr.io/acme/protoc-gen-go:v1.0.0",
				Digest: "sha256:" + strings.Repeat("a1", 32),
			}
			var pol *config.TrustConfig
			if useKey {
				pin.Provenance = config.ProvenanceRecord{
					Type: config.ProvImagePinnedKey,
					Key:  &config.KeyRecord{Kind: "pkix", Fingerprint: pkixFP},
				}
				pol = &config.TrustConfig{
					Posture: config.PostureRequireProvenance,
					Plugins: []config.TrustRule{{Prefix: "ghcr.io/acme", Posture: config.PostureRequireProvenance, Keys: []string{spkiPEM}}},
				}
			} else {
				pin.Provenance = config.ProvenanceRecord{
					Type:     config.ProvImageSignature,
					Identity: &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: "https://github.com/acme/plugins/.github/workflows/release.yml@refs/tags/v1.0.0"},
				}
				pol = &config.TrustConfig{
					Posture: config.PostureRequireProvenance,
					Plugins: []config.TrustRule{{
						Prefix:  "ghcr.io/acme",
						Posture: config.PostureRequireProvenance,
						Issuer:  gitHubActionsOIDCIssuer,
						SAN:     "https://github.com/acme/plugins/.github/workflows/*@refs/**",
					}},
				}
			}

			switch mutation {
			case 0:
				if err := VerifyLockedPluginPin(pol, pin); err != nil {
					rt.Fatalf("valid plugin pin rejected: %v", err)
				}
			case 1:
				pin.Provenance = config.ProvenanceRecord{Type: config.ProvNone}
				if err := VerifyLockedPluginPin(pol, pin); !errors.Is(err, ErrTrustPolicy) {
					rt.Fatalf("unsigned plugin pin under require-provenance must return ErrTrustPolicy, got %v", err)
				}
			case 2:
				wrongPol := &config.TrustConfig{
					Posture: config.PostureRequireProvenance,
					Plugins: []config.TrustRule{{
						Prefix:  "ghcr.io/acme",
						Posture: config.PostureRequireProvenance,
						Issuer:  "https://gitlab.com",
						SAN:     "https://gitlab.com/other/repo//.gitlab-ci.yml@refs/**",
					}},
				}
				if err := VerifyLockedPluginPin(wrongPol, pin); !errors.Is(err, ErrTrustPolicy) {
					rt.Fatalf("plugin pin mismatching active policy must return ErrTrustPolicy, got %v", err)
				}
			case 3:
				emptyAllowPol := &config.TrustConfig{Posture: config.PostureAllowUnsigned}
				if err := VerifyLockedPluginPin(emptyAllowPol, pin); !errors.Is(err, ErrNoDowngrade) {
					rt.Fatalf("verified plugin pin under verifier-less allow-unsigned must return ErrNoDowngrade, got %v", err)
				}
			default:
				cand := pin.Provenance
				if mutation == 4 {
					cand = config.ProvenanceRecord{Type: config.ProvNone}
				} else {
					cand.Identity = &config.OIDCIdentity{Issuer: "https://evil.example", SAN: "https://evil.example/ci"}
					cand.Key = nil
					cand.Type = config.ProvImageSignature
				}
				if err := config.VerifyNoDowngrade(pin.Provenance, cand, pin.Ref); err == nil {
					rt.Fatalf("plugin VerifyNoDowngrade MUST reject mutation %d", mutation)
				}
			}
			return
		}

		// Module / ruleset pin cases.
		useKey := rapid.Bool().Draw(rt, "modKey")
		pin := config.ModulePin{
			Path:    "git.corp.internal/acme/orders",
			Version: "v1.2.3",
			Digest:  "h1:" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32)),
		}
		var pol *config.TrustConfig
		if useKey {
			pin.Provenance = config.ProvenanceRecord{
				Type:         config.ProvGitPinnedKey,
				ObjectFormat: "sha1",
				Object:       strings.Repeat("ab", 20),
				Repo:         "https://git.corp.internal/acme/orders",
				Subtree:      "sub",
				Root:         "proto",
				Key:          &config.KeyRecord{Kind: "ssh", Fingerprint: sshKey1.Fingerprint()},
			}
			pol = &config.TrustConfig{
				Posture: config.PostureRequireProvenance,
				Modules: []config.TrustRule{{Prefix: "git.corp.internal/acme", Posture: config.PostureRequireProvenance, Keys: []string{sshKey1.Public()}}},
			}
		} else {
			pin.Provenance = config.ProvenanceRecord{
				Type:         config.ProvGitSignedTag,
				ObjectFormat: "sha256",
				Object:       strings.Repeat("cd", 32),
				Repo:         "https://git.corp.internal/acme/orders",
				Subtree:      "sub",
				Root:         "proto",
				Identity:     &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: "https://github.com/acme/orders/.github/workflows/ci.yml@refs/tags/v1.2.3"},
			}
			pol = &config.TrustConfig{
				Posture: config.PostureRequireProvenance,
				Modules: []config.TrustRule{{
					Prefix:  "git.corp.internal/acme",
					Posture: config.PostureRequireProvenance,
					Issuer:  gitHubActionsOIDCIssuer,
					SAN:     "https://github.com/acme/orders/.github/workflows/*@refs/**",
				}},
			}
		}

		switch mutation {
		case 0:
			if err := VerifyLockedModulePin(pol, pin); err != nil {
				rt.Fatalf("valid module pin rejected: %v", err)
			}
			if err := config.VerifyNoDowngrade(pin.Provenance, pin.Provenance, pin.Path); err != nil {
				rt.Fatalf("identical provenance rejected: %v", err)
			}
		case 1:
			pin.Provenance = config.ProvenanceRecord{Type: config.ProvNone}
			if err := VerifyLockedModulePin(pol, pin); !errors.Is(err, ErrTrustPolicy) {
				rt.Fatalf("unsigned module pin under require-provenance must return ErrTrustPolicy, got %v", err)
			}
		case 2:
			rotatedPol := &config.TrustConfig{
				Posture: config.PostureRequireProvenance,
				Modules: []config.TrustRule{{Prefix: "git.corp.internal/acme", Posture: config.PostureRequireProvenance, Keys: []string{sshKey2.Public()}}},
			}
			if err := VerifyLockedModulePin(rotatedPol, pin); !errors.Is(err, ErrTrustPolicy) {
				rt.Fatalf("module pin mismatching rotated policy keys must return ErrTrustPolicy, got %v", err)
			}
		case 3:
			emptyAllowPol := &config.TrustConfig{Posture: config.PostureAllowUnsigned}
			if err := VerifyLockedModulePin(emptyAllowPol, pin); !errors.Is(err, ErrNoDowngrade) {
				rt.Fatalf("verified module pin on custom host under verifier-less allow-unsigned must return ErrNoDowngrade, got %v", err)
			}
		case 4:
			if err := config.VerifyNoDowngrade(pin.Provenance, config.ProvenanceRecord{Type: config.ProvNone}, pin.Path); err == nil {
				rt.Fatal("silent downgrade to ProvNone MUST be rejected")
			}
		case 5:
			cand := pin.Provenance
			if rapid.Bool().Draw(rt, "flipFmt") {
				cand.ObjectFormat = "sha1"
				if pin.Provenance.ObjectFormat == "sha1" {
					cand.ObjectFormat = "sha256"
				}
			} else {
				cand.Object = strings.Repeat("ef", len(cand.Object)/2)
			}
			if err := config.VerifyNoDowngrade(pin.Provenance, cand, pin.Path); err == nil {
				rt.Fatal("object/objectFormat drift MUST be rejected")
			}
		case 6:
			cand := pin.Provenance
			axis := rapid.IntRange(0, 2).Draw(rt, "coordAxis")
			switch axis {
			case 0:
				cand.Repo = "https://git.corp.internal/evil/fork"
			case 1:
				cand.Subtree = "other"
			case 2:
				cand.Root = "other_root"
			}
			if err := config.VerifyNoDowngrade(pin.Provenance, cand, pin.Path); err == nil {
				rt.Fatal("repo/subtree/root drift MUST be rejected")
			}
		case 7:
			cand := pin.Provenance
			if useKey {
				cand.Key = &config.KeyRecord{Kind: "ssh", Fingerprint: sshKey2.Fingerprint()}
			} else {
				cand.Identity = &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: "https://github.com/acme/orders/.github/workflows/other.yml@refs/tags/v1.2.3"}
			}
			if err := config.VerifyNoDowngrade(pin.Provenance, cand, pin.Path); err == nil {
				rt.Fatal("signer key/identity drift MUST be rejected")
			}
		}
	})

	// Spoofed `pb.lock` `provenance.repo` MUST fail closed in `VerifyLockedModulePin` (for `.git`, `github.com`, `gitlab.com`,
	// and non-canonical URLs) AND MUST NOT steer `ProxyHTTPS` origin resolution!
	for _, spoofPin := range []config.ModulePin{
		{
			Path: "github.com/victim-org/victim-proto", Version: "v1.0.0", Digest: "h1:" + strings.Repeat("A", 43) + "=",
			Provenance: config.ProvenanceRecord{
				Type: config.ProvGitSignedTag, ObjectFormat: "sha1", Object: strings.Repeat("aa", 20),
				Repo:     "https://github.com/attacker-org/evil-repo",
				Identity: &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: "https://github.com/attacker-org/evil-repo/.github/workflows/ci.yml@refs/tags/v1.0.0"},
			},
		},
		{
			Path: "git.corp.io/victim/repo.git/sub", Version: "v1.0.0", Digest: "h1:" + strings.Repeat("A", 43) + "=",
			Provenance: config.ProvenanceRecord{
				Type: config.ProvGitPinnedKey, ObjectFormat: "sha1", Object: strings.Repeat("aa", 20),
				Repo: "https://git.corp.io/attacker/other", Subtree: "sub",
				Key: &config.KeyRecord{Kind: "ssh", Fingerprint: sshKey1.Fingerprint()},
			},
		},
		{
			Path: "gitlab.com/victim-org/victim-proto", Version: "v1.0.0", Digest: "h1:" + strings.Repeat("A", 43) + "=",
			Provenance: config.ProvenanceRecord{
				Type: config.ProvGitSignedTag, ObjectFormat: "sha1", Object: strings.Repeat("aa", 20),
				Repo:     "https://gitlab.com/attacker-org/evil-repo",
				Identity: &config.OIDCIdentity{Issuer: gitLabCIOIDCIssuer, SAN: "https://gitlab.com/attacker-org/evil-repo//.gitlab-ci.yml@refs/tags/v1.0.0"},
			},
		},
		{
			Path: "vanity.example/pkg", Version: "v1.0.0", Digest: "h1:" + strings.Repeat("A", 43) + "=",
			Provenance: config.ProvenanceRecord{
				Type: config.ProvGitPinnedKey, ObjectFormat: "sha1", Object: strings.Repeat("aa", 20),
				Repo: "https://github.com/acme/pkg.git", // non-canonical `.git` suffix!
				Key:  &config.KeyRecord{Kind: "ssh", Fingerprint: sshKey1.Fingerprint()},
			},
		},
	} {
		if err := VerifyLockedModulePin(&config.TrustConfig{Posture: config.PostureRequireProvenance}, spoofPin); !errors.Is(err, ErrTrustPolicy) {
			t.Fatalf("expected spoofed/non-canonical provenance.repo on %s to fail with ErrTrustPolicy, got %v", spoofPin.Path, err)
		}
	}

	// Unknown or empty `TrustPosture`, or `allow-unsigned` combined with `Keys` / `{Issuer, SAN}`, MUST fail closed with `ErrTrustPolicy`!
	for _, invalidTC := range []*config.TrustConfig{
		{Posture: "require_provenance"},
		{Modules: []config.TrustRule{{Prefix: "github.com/acme", Posture: "strict"}}},
		{Modules: []config.TrustRule{{Prefix: "github.com/acme", Posture: config.PostureAllowUnsigned, Keys: []string{sshKey1.Public()}}}},
		{Plugins: []config.TrustRule{{Prefix: "ghcr.io/acme", Posture: config.PostureAllowUnsigned, Keys: []string{spkiPEM}}}},
	} {
		if len(invalidTC.Plugins) > 0 {
			if _, err := EvaluatePluginTrustRule(invalidTC, "ghcr.io/acme/p:v1"); !errors.Is(err, ErrTrustPolicy) {
				t.Fatalf("expected ErrTrustPolicy on invalid plugin TrustConfig, got %v", err)
			}
		} else {
			if _, err := EvaluateModuleTrustRule(invalidTC, "github.com/acme/api", "https://github.com/acme/api"); !errors.Is(err, ErrTrustPolicy) {
				t.Fatalf("expected ErrTrustPolicy on invalid module TrustConfig, got %v", err)
			}
		}
	}
	if _, err := verifyGitProvenance(context.Background(), gitVerifySubject{Root: "."}, nil, EffectiveTrustRule{}, nil, nil, 0); !errors.Is(err, ErrTrustPolicy) {
		t.Fatalf("zero-value EffectiveTrustRule (empty Posture) must return ErrTrustPolicy, got %v", err)
	}

	// Cross-version / cross-tag provenance ratchet exhaustive Cartesian matrix + property (`REQ-trust-no-downgrade`).
	t.Run("ProvenanceRatchetExhaustiveAndProperty", func(t *testing.T) {
		t.Parallel()
		const (
			plugRepo      = "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go"
			otherPlugRepo = "ghcr.io/greatliontech/pb-plugins/bufbuild/es"
			nextPlugRef   = plugRepo + ":v1.36.13"
			modPath       = "github.com/acme/orders"
			otherModPath  = "github.com/acme/billing"
			nextModVer    = "v1.2.0"
		)
		verifiedPlugRec := config.ProvenanceRecord{
			Type:     config.ProvImageSignature,
			Identity: &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: pbPluginsDefaultOIDCSAN},
		}
		verifiedModRec := config.ProvenanceRecord{
			Type:         config.ProvGitSignedTag,
			ObjectFormat: "sha1",
			Object:       strings.Repeat("ab", 20),
			Repo:         "https://github.com/acme/orders",
			Identity:     &config.OIDCIdentity{Issuer: gitHubActionsOIDCIssuer, SAN: "https://github.com/acme/orders/.github/workflows/release.yml@refs/tags/v1.1.0"},
		}
		mkModPin := func(p, v string, pr config.ProvenanceRecord) config.ModulePin {
			return config.ModulePin{Path: p, Version: v, Digest: "h1:" + strings.Repeat("A", 43) + "=", Provenance: pr}
		}

		checkCell := func(t interface {
			Helper()
			Fatalf(string, ...any)
		}, isPlugin bool, prevState int, prevInRulesets, forRuleset, reverseOrder, nextVerified, allowDowngrade, emptyNone bool, trustMode int, noiseMods, noiseRules []config.ModulePin, noisePlugs []config.PluginPin, shuffle func(n int) []int) {
			t.Helper()
			noneRec := config.ProvenanceRecord{Type: config.ProvNone}
			if emptyNone {
				noneRec = config.ProvenanceRecord{}
			}
			permuteMods := func(s []config.ModulePin) []config.ModulePin {
				if shuffle == nil || len(s) <= 1 {
					return s
				}
				perm := shuffle(len(s))
				out := make([]config.ModulePin, len(s))
				for i, idx := range perm {
					out[i] = s[idx]
				}
				return out
			}
			permutePlugs := func(s []config.PluginPin) []config.PluginPin {
				if shuffle == nil || len(s) <= 1 {
					return s
				}
				perm := shuffle(len(s))
				out := make([]config.PluginPin, len(s))
				for i, idx := range perm {
					out[i] = s[idx]
				}
				return out
			}
			permuteRules := func(s []config.TrustRule) []config.TrustRule {
				if shuffle == nil || len(s) <= 1 {
					return s
				}
				perm := shuffle(len(s))
				out := make([]config.TrustRule, len(s))
				for i, idx := range perm {
					out[i] = s[idx]
				}
				return out
			}

			if isPlugin {
				// Plugin prevState 0..8:
				// 0: nil, 1: empty, 2: prev none, 3: prev verified (other), 4: prev verified (same),
				// 5: prev verified (other repo), 6: mixed none + verified (both other),
				// 7: prev verified (other) + same tag pinned none (authorized coexistence),
				// 8: prev verified (same) + same tag pinned none (corrupted duplicate)
				wantBlocked := !allowDowngrade && !nextVerified &&
					(prevState == 4 || prevState == 8 || ((prevState == 3 || prevState == 6) && trustMode != 3))
				var lock *config.LockFile
				switch prevState {
				case 0:
					lock = nil
				case 1:
					lock = &config.LockFile{Version: 1}
				case 2:
					lock = &config.LockFile{Version: 1, Plugins: []config.PluginPin{{Ref: plugRepo + ":v1.36.12", Scheme: "oci", Digest: "sha256:" + strings.Repeat("aa", 32), Provenance: noneRec}}}
				case 3:
					lock = &config.LockFile{Version: 1, Plugins: []config.PluginPin{{Ref: plugRepo + ":v1.36.12", Scheme: "oci", Digest: "sha256:" + strings.Repeat("aa", 32), Provenance: verifiedPlugRec}}}
				case 4:
					lock = &config.LockFile{Version: 1, Plugins: []config.PluginPin{{Ref: nextPlugRef, Scheme: "oci", Digest: "sha256:" + strings.Repeat("aa", 32), Provenance: verifiedPlugRec}}}
				case 5:
					lock = &config.LockFile{Version: 1, Plugins: []config.PluginPin{{Ref: otherPlugRepo + ":v2.0.0", Scheme: "oci", Digest: "sha256:" + strings.Repeat("aa", 32), Provenance: verifiedPlugRec}}}
				case 6:
					lock = &config.LockFile{Version: 1, Plugins: []config.PluginPin{
						{Ref: plugRepo + ":v1.36.11", Scheme: "oci", Digest: "sha256:" + strings.Repeat("aa", 32), Provenance: noneRec},
						{Ref: plugRepo + ":v1.36.12", Scheme: "oci", Digest: "sha256:" + strings.Repeat("bb", 32), Provenance: verifiedPlugRec},
					}}
				case 7:
					lock = &config.LockFile{Version: 1, Plugins: []config.PluginPin{
						{Ref: plugRepo + ":v1.36.12", Scheme: "oci", Digest: "sha256:" + strings.Repeat("aa", 32), Provenance: verifiedPlugRec},
						{Ref: nextPlugRef, Scheme: "oci", Digest: "sha256:" + strings.Repeat("bb", 32), Provenance: noneRec},
					}}
				case 8:
					lock = &config.LockFile{Version: 1, Plugins: []config.PluginPin{
						{Ref: nextPlugRef, Scheme: "oci", Digest: "sha256:" + strings.Repeat("aa", 32), Provenance: noneRec},
						{Ref: nextPlugRef, Scheme: "oci", Digest: "sha256:" + strings.Repeat("bb", 32), Provenance: verifiedPlugRec},
					}}
				}
				if lock != nil {
					if len(noisePlugs) > 0 {
						lock.Plugins = append(lock.Plugins, noisePlugs...)
					}
					if reverseOrder && len(lock.Plugins) > 1 {
						slices.Reverse(lock.Plugins)
					}
					lock.Plugins = permutePlugs(lock.Plugins)
				}
				var tc *config.TrustConfig
				switch trustMode {
				case 1:
					tc = &config.TrustConfig{Posture: config.PostureAllowUnsigned}
				case 2:
					tc = &config.TrustConfig{Posture: config.PostureRequireProvenance}
				case 3:
					tc = &config.TrustConfig{Posture: config.PostureAllowUnsigned, Plugins: []config.TrustRule{{Prefix: plugRepo, Posture: config.PostureAllowUnsigned}}}
				case 4:
					tc = &config.TrustConfig{Posture: config.PostureAllowUnsigned, Plugins: permuteRules([]config.TrustRule{
						{Prefix: "ghcr.io/greatliontech/pb-plugins/", Posture: config.PostureAllowUnsigned},
						{Prefix: plugRepo, Posture: config.PostureRequireProvenance},
					})}
				}
				nextPin := config.PluginPin{Ref: nextPlugRef, Scheme: "oci", Digest: "sha256:" + strings.Repeat("cc", 32), Provenance: noneRec}
				if nextVerified {
					nextPin.Provenance = verifiedPlugRec
				}
				err := VerifyPluginPinRatchet(tc, lock, nextPin, allowDowngrade)
				if wantBlocked {
					if !errors.Is(err, ErrNoDowngrade) {
						t.Fatalf("plugin ratchet: want ErrNoDowngrade (prevState=%d rev=%v nextVerified=%v allowDowngrade=%v trustMode=%d), got %v",
							prevState, reverseOrder, nextVerified, allowDowngrade, trustMode, err)
					}
				} else if err != nil {
					t.Fatalf("plugin ratchet: unexpected error (prevState=%d rev=%v nextVerified=%v allowDowngrade=%v trustMode=%d): %v",
						prevState, reverseOrder, nextVerified, allowDowngrade, trustMode, err)
				}
				return
			}

			// Module / ruleset prevState 0..10:
			// 0..6: nil, empty, prev none, prev verified (other), prev verified (same), prev verified (other mod), mixed none+verified (other)
			// 7: authorized active same-section unsigned coexistence:
			//    - forRuleset=true:  Modules has v1.1.0 (verified), Rulesets has v1.2.0 (none) -> allowed!
			//    - forRuleset=false: Modules has v1.1.0 (verified) + v1.2.0 (none, SemVer max!) -> allowed!
			// 8: corrupted same-coordinate duplicate across sections (v1.2.0 verified + v1.2.0 none) -> ALWAYS blocked!
			// 9: superseded lower MVS edge in Modules (v0.9.0 none < v1.1.0 verified, next=v0.9.0) -> blocked!
			// 10: cross-section sameUnsigned leakage (unsigned v0.9.0 in OTHER section, verified v1.1.0 in target section, next=v0.9.0) -> blocked!
			curNextVer := nextModVer
			if prevState == 9 || prevState == 10 {
				curNextVer = "v0.9.0"
			}
			var lock *config.LockFile
			addPin := func(lf *config.LockFile, pin config.ModulePin) {
				if prevInRulesets {
					lf.Rulesets = append(lf.Rulesets, pin)
				} else {
					lf.Modules = append(lf.Modules, pin)
				}
			}
			addOtherSectionPin := func(lf *config.LockFile, pin config.ModulePin) {
				if prevInRulesets {
					lf.Modules = append(lf.Modules, pin)
				} else {
					lf.Rulesets = append(lf.Rulesets, pin)
				}
			}
			switch prevState {
			case 0:
				lock = nil
			case 1:
				lock = &config.LockFile{Version: 1}
			case 2:
				lock = &config.LockFile{Version: 1}
				addPin(lock, mkModPin(modPath, "v1.1.0", noneRec))
			case 3:
				lock = &config.LockFile{Version: 1}
				addPin(lock, mkModPin(modPath, "v1.1.0", verifiedModRec))
			case 4:
				lock = &config.LockFile{Version: 1}
				addPin(lock, mkModPin(modPath, curNextVer, verifiedModRec))
			case 5:
				lock = &config.LockFile{Version: 1}
				otherRec := verifiedModRec
				otherRec.Repo = "https://github.com/acme/billing"
				addPin(lock, mkModPin(otherModPath, "v1.1.0", otherRec))
			case 6:
				lock = &config.LockFile{Version: 1}
				addPin(lock, mkModPin(modPath, "v1.0.0", noneRec))
				addPin(lock, mkModPin(modPath, "v1.1.0", verifiedModRec))
			case 7:
				lock = &config.LockFile{Version: 1}
				if forRuleset {
					lock.Modules = append(lock.Modules, mkModPin(modPath, "v1.1.0", verifiedModRec))
					lock.Rulesets = append(lock.Rulesets, mkModPin(modPath, curNextVer, noneRec))
				} else {
					lock.Modules = append(lock.Modules, mkModPin(modPath, "v1.1.0", verifiedModRec))
					lock.Modules = append(lock.Modules, mkModPin(modPath, curNextVer, noneRec))
				}
			case 8:
				lock = &config.LockFile{Version: 1}
				addPin(lock, mkModPin(modPath, curNextVer, noneRec))
				addOtherSectionPin(lock, mkModPin(modPath, curNextVer, verifiedModRec))
			case 9:
				lock = &config.LockFile{Version: 1}
				lock.Modules = append(lock.Modules, mkModPin(modPath, "v0.9.0", noneRec))
				lock.Modules = append(lock.Modules, mkModPin(modPath, "v1.1.0", verifiedModRec))
			case 10:
				lock = &config.LockFile{Version: 1}
				if forRuleset {
					lock.Modules = append(lock.Modules, mkModPin(modPath, "v0.9.0", noneRec))
					lock.Rulesets = append(lock.Rulesets, mkModPin(modPath, "v1.1.0", verifiedModRec))
				} else {
					lock.Rulesets = append(lock.Rulesets, mkModPin(modPath, "v0.9.0", noneRec))
					lock.Modules = append(lock.Modules, mkModPin(modPath, "v1.1.0", verifiedModRec))
				}
			}
			if lock != nil {
				if len(noiseMods) > 0 {
					lock.Modules = append(lock.Modules, noiseMods...)
				}
				if len(noiseRules) > 0 {
					lock.Rulesets = append(lock.Rulesets, noiseRules...)
				}
				if reverseOrder {
					slices.Reverse(lock.Modules)
					slices.Reverse(lock.Rulesets)
				}
				lock.Modules = permuteMods(lock.Modules)
				lock.Rulesets = permuteMods(lock.Rulesets)
			}
			var tc *config.TrustConfig
			switch trustMode {
			case 1:
				tc = &config.TrustConfig{Posture: config.PostureAllowUnsigned}
			case 2:
				tc = &config.TrustConfig{Posture: config.PostureRequireProvenance}
			case 3:
				tc = &config.TrustConfig{Posture: config.PostureAllowUnsigned, Modules: []config.TrustRule{{Prefix: modPath, Posture: config.PostureAllowUnsigned}}}
			case 4:
				tc = &config.TrustConfig{Posture: config.PostureAllowUnsigned, Modules: permuteRules([]config.TrustRule{
					{Prefix: "github.com/acme/", Posture: config.PostureAllowUnsigned},
					{Prefix: modPath, Posture: config.PostureRequireProvenance},
				})}
			}
			nextPin := mkModPin(modPath, curNextVer, noneRec)
			if nextVerified {
				nextPin.Provenance = verifiedModRec
			}
			err := VerifyModulePinRatchet(tc, lock, nextPin, forRuleset, allowDowngrade)
			wantBlocked := !allowDowngrade && !nextVerified &&
				(prevState == 4 || prevState == 8 || ((prevState == 3 || prevState == 6 || prevState == 9 || prevState == 10) && trustMode != 3))
			if wantBlocked {
				if !errors.Is(err, ErrNoDowngrade) {
					t.Fatalf("module ratchet: want ErrNoDowngrade (prevState=%d prevInRulesets=%v forRuleset=%v rev=%v nextVerified=%v allowDowngrade=%v trustMode=%d), got %v",
						prevState, prevInRulesets, forRuleset, reverseOrder, nextVerified, allowDowngrade, trustMode, err)
				}
			} else if err != nil {
				t.Fatalf("module ratchet: unexpected error (prevState=%d prevInRulesets=%v forRuleset=%v rev=%v nextVerified=%v allowDowngrade=%v trustMode=%d): %v",
					prevState, prevInRulesets, forRuleset, reverseOrder, nextVerified, allowDowngrade, trustMode, err)
			}
		}

		// 1. Exhaustive Cartesian sweep over every single interaction cell (zero sampling blind spots!).
		for _, isPlugin := range []bool{false, true} {
			maxState := 10
			if isPlugin {
				maxState = 8
			}
			for prevState := 0; prevState <= maxState; prevState++ {
				inRulesetVals := []bool{false}
				forRulesetVals := []bool{false}
				if !isPlugin {
					inRulesetVals = []bool{false, true}
					forRulesetVals = []bool{false, true}
				}
				for _, prevInRulesets := range inRulesetVals {
					for _, forRuleset := range forRulesetVals {
						for _, reverseOrder := range []bool{false, true} {
							for _, nextVerified := range []bool{false, true} {
								for _, allowDowngrade := range []bool{false, true} {
									for _, emptyNone := range []bool{false, true} {
										for trustMode := 0; trustMode <= 4; trustMode++ {
											checkCell(t, isPlugin, prevState, prevInRulesets, forRuleset, reverseOrder, nextVerified, allowDowngrade, emptyNone, trustMode, nil, nil, nil, nil)
										}
									}
								}
							}
						}
					}
				}
			}
		}

		// 2. Rapid randomized fuzz over unrelated noise pins, multi-element slice permutations, and TrustRule permutations.
		rapid.Check(t, func(rt *rapid.T) {
			isPlugin := rapid.Bool().Draw(rt, "isPlugin")
			maxState := 10
			if isPlugin {
				maxState = 8
			}
			nNoise := rapid.IntRange(0, 5).Draw(rt, "nNoise")
			var noiseMods, noiseRules []config.ModulePin
			var noisePlugs []config.PluginPin
			for i := range nNoise {
				isVer := rapid.Bool().Draw(rt, fmt.Sprintf("noiseVer_%d", i))
				prMod := config.ProvenanceRecord{Type: config.ProvNone}
				prPlug := config.ProvenanceRecord{Type: config.ProvNone}
				if isVer {
					prMod = verifiedModRec
					prMod.Repo = fmt.Sprintf("https://github.com/noise/repo%d", i)
					prPlug = verifiedPlugRec
				}
				noiseMods = append(noiseMods, mkModPin(fmt.Sprintf("github.com/noise/repo%d", i), fmt.Sprintf("v0.%d.0", i+1), prMod))
				noiseRules = append(noiseRules, mkModPin(fmt.Sprintf("github.com/noise/rule%d", i), fmt.Sprintf("v0.%d.0", i+1), prMod))
				noisePlugs = append(noisePlugs, config.PluginPin{
					Ref:        fmt.Sprintf("ghcr.io/noise/plug%d:v1.%d.0", i, i),
					Scheme:     "oci",
					Digest:     "sha256:" + strings.Repeat("ef", 32),
					Provenance: prPlug,
				})
			}
			shuffle := func(n int) []int {
				idxs := make([]int, n)
				for i := range idxs {
					idxs[i] = i
				}
				return rapid.Permutation(idxs).Draw(rt, fmt.Sprintf("perm_%d", n))
			}
			checkCell(
				rt,
				isPlugin,
				rapid.IntRange(0, maxState).Draw(rt, "prevState"),
				rapid.Bool().Draw(rt, "prevInRulesets"),
				rapid.Bool().Draw(rt, "forRuleset"),
				false,
				rapid.Bool().Draw(rt, "nextVerified"),
				rapid.Bool().Draw(rt, "allowDowngrade"),
				rapid.Bool().Draw(rt, "emptyNone"),
				rapid.IntRange(0, 4).Draw(rt, "trustMode"),
				noiseMods,
				noiseRules,
				noisePlugs,
				shuffle,
			)
		})
	})

	// Also verify end-to-end `Client.Fetch` with `ExistingPin`: refuses downgrade when `AllowPinUpdate == false`,
	// and succeeds when `AllowPinUpdate == true` (`pb dep update <target>`)!
	ctx := context.Background()
	repo := newTestGitRepo(t, object.SHA1)
	when := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	modYAML := []byte("module: git.corp.internal/acme/updateme\n")
	tr := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: modYAML},
		{path: "u.proto", mode: object.ModeRegular, data: []byte("syntax = \"proto3\";\n")},
	})
	c := repo.persistRawCommit(formatUnsignedCommitPayload(tr.ID(), nil, when, "unsigned retag\n"))
	repo.setRef("HEAD", c.ID(), nil)
	repo.setRef("refs/tags/v1.0.0", c.ID(), nil)
	srv := httptest.NewTLSServer(repo.httpHandler("/acme/updateme"))
	t.Cleanup(srv.Close)

	direct := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srv),
		HTTPSDialURLMapper: func(o Origin) string { return srv.URL + "/" + o.DialRepoPath },
	})
	cl, err := NewClient(ClientOptions{
		Cache:         mustCache(t),
		TrustConfig:   &config.TrustConfig{Posture: config.PostureAllowUnsigned},
		Direct:        direct,
		RootCAs:       serverRootPool(t, srv),
		MetaURLMapper: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	// First fetch establishes baseline digest/modfile, then simulate an existing pin that previously had `git-pinned-key` provenance!
	art, _, basePin, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: "git.corp.internal/acme/updateme",
		Version:    mustVer(t, "v1.0.0"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Fresh empty cache so `Client.Fetch` re-fetches from origin against `signedPin`:
	clFresh, err := NewClient(ClientOptions{
		Cache:         mustCache(t),
		TrustConfig:   &config.TrustConfig{Posture: config.PostureAllowUnsigned},
		Direct:        direct,
		RootCAs:       serverRootPool(t, srv),
		MetaURLMapper: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	signedPin := basePin
	signedPin.Provenance = config.ProvenanceRecord{
		Type:         config.ProvGitPinnedKey,
		ObjectFormat: "sha1",
		Object:       strings.Repeat("11", 20),
		Repo:         "https://git.corp.internal/acme/updateme",
		Key:          &config.KeyRecord{Kind: "ssh", Fingerprint: sshKey1.Fingerprint()},
	}
	if _, _, _, err := clFresh.Fetch(ctx, FetchRequest{
		ModulePath:     "git.corp.internal/acme/updateme",
		Version:        mustVer(t, "v1.0.0"),
		ExistingPin:    &signedPin,
		AllowPinUpdate: false,
	}); !errors.Is(err, ErrNoDowngrade) {
		t.Fatalf("expected Client.Fetch(AllowPinUpdate=false) to refuse downgrade to ProvNone, got %v (art=%v)", err, art.Digest)
	}
	if _, _, updatedPin, err := clFresh.Fetch(ctx, FetchRequest{
		ModulePath:     "git.corp.internal/acme/updateme",
		Version:        mustVer(t, "v1.0.0"),
		ExistingPin:    &signedPin,
		AllowPinUpdate: true,
	}); err != nil || updatedPin.Provenance.Type != config.ProvNone {
		t.Fatalf("expected Client.Fetch(AllowPinUpdate=true) to allow explicit pin update, got pin=%+v, err=%v", updatedPin, err)
	}
}

func mustVer(t testing.TB, raw string) mod.Version {
	t.Helper()
	v, err := mod.ParseVersion(raw)
	if err != nil {
		t.Fatalf("ParseVersion(%q): %v", raw, err)
	}
	return v
}

func mustCache(t testing.TB) *Cache {
	t.Helper()
	c, err := NewCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGitDiscoveryOptionsAndCandidateSignatureFiltering(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	realSub := filepath.Join(dir, "real")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	litSub := filepath.Join(dir, "lit")
	sep := string(os.PathListSeparator)
	ceilRaw := strings.Join([]string{"relative/ignored", realSub, "", litSub}, sep)

	// Ambient `GIT_DIR` / `GIT_WORK_TREE` (e.g. inside Git hooks) MUST NOT populate `DiscoverOptions`,
	// which would bypass upward discovery and `GIT_CEILING_DIRECTORIES`.
	discOpts, err := ResolveGitDiscoveryOptions(ctx, func(k string) string {
		switch k {
		case "GIT_DIR":
			return ".git"
		case "GIT_WORK_TREE":
			return filepath.Join(dir, "other")
		case "GIT_CEILING_DIRECTORIES":
			return ceilRaw
		case "GIT_DISCOVERY_ACROSS_FILESYSTEM":
			return "yes"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("ResolveGitDiscoveryOptions: %v", err)
	}
	if discOpts.GitDir.IsSet() || discOpts.WorktreeDir.IsSet() || discOpts.NoImplicitWorktree {
		t.Fatalf("ambient GIT_DIR/GIT_WORK_TREE must not leak into DiscoverOptions: %+v", discOpts)
	}
	if !discOpts.AcrossFilesystem || len(discOpts.CeilingDirs) != 1 || len(discOpts.LiteralCeilingDirs) != 1 || discOpts.LiteralCeilingDirs[0] != filepath.Clean(litSub) {
		t.Fatalf("unexpected DiscoverOptions: %+v", discOpts)
	}

	// Verify candidate Git signature filtering end-to-end through `DirectGitSource.FetchModule`:
	// 1. Unsigned prose-marker tags and header-only `gpgsig` tags (no body signature) are NOT classified as signed.
	// 2. Mixed-format co-signed commits (SSH + OpenPGP) and signed tags preceded by unclosed prose markers SUCCEED
	//    under `PostureRequireProvenance` (`REQ-trust-existential`).
	unpinnedSSH := provtest.NewSSHKey(t)
	pinnedSSH := provtest.NewSSHKey(t)
	pinnedSSHKey, err := provenance.ParsePinnedKey(provenance.SSH, pinnedSSH.Public())
	if err != nil {
		t.Fatal(err)
	}
	pinnedPGP := provtest.NewOpenPGPKey(t)
	pinnedPGPKey, err := provenance.ParsePinnedKey(provenance.OpenPGP, pinnedPGP.Public(t))
	if err != nil {
		t.Fatal(err)
	}

	repo := newTestGitRepo(t, object.SHA1)
	tr := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/acme/cosigned\n")},
		{path: "v1/msg.proto", mode: object.ModeRegular, data: []byte("syntax = \"proto3\";\npackage cosigned.v1;\n")},
	})
	when := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	unsignedCommit := formatUnsignedCommitPayload(tr.ID(), nil, when, "release\n")

	// Build a commit carrying BOTH an unpinned SSH `gpgsig` header AND a pinned OpenPGP `gpgsig` header.
	sshCommitRaw := unpinnedSSH.SignedCommit(t, unsignedCommit, provenance.SHA1, provtest.SSHOptions{})
	pgpCommitRaw := pinnedPGP.SignedCommit(t, unsignedCommit, provenance.SHA1, provtest.OpenPGPOptions{})
	pgpHdrs, _, _, err := object.InspectHeaders(pgpCommitRaw)
	if err != nil {
		t.Fatal(err)
	}
	var pgpSigVal string
	for _, h := range pgpHdrs {
		if h.Name == "gpgsig" {
			pgpSigVal = h.Value
			break
		}
	}
	hdrPart, bodyPart, ok := bytes.Cut(sshCommitRaw, []byte("\n\n"))
	if !ok || pgpSigVal == "" {
		t.Fatal("failed to construct mixed-format co-signed commit")
	}
	mixedCommitRaw := append(append([]byte{}, hdrPart...), []byte("\n"+signature.FoldHeader("gpgsig", pgpSigVal)+"\n")...)
	mixedCommitRaw = append(mixedCommitRaw, bodyPart...)
	coSignedCommit := repo.persistRawCommit(mixedCommitRaw)
	unsignedCommitObj := repo.persistRawCommit(unsignedCommit)

	// Build an annotated tag whose release notes contain an unclosed `-----BEGIN PGP SIGNATURE-----` prose example
	// followed by a valid trailing SSH signature.
	proseSignedTagRaw := pinnedSSH.SignedTag(t, formatUnsignedTagPayload(
		unsignedCommitObj.ID(),
		"v1.1.0",
		when,
		"Release notes:\nExample opening marker:\n-----BEGIN PGP SIGNATURE-----\n(not closed in prose)\n",
	), provtest.SSHOptions{})
	proseSignedTag := repo.persistRawTag(proseSignedTagRaw)

	// Build an unsigned prose-marker tag and a header-only `gpgsig` tag (no body signature); neither may count as signed.
	unsignedProseTagRaw := formatUnsignedTagPayload(
		unsignedCommitObj.ID(),
		"v1.2.0",
		when,
		"Release notes:\n-----BEGIN PGP SIGNATURE-----\nnot-closed-and-no-real-sig\n",
	)
	if hasCandidateTagSignature(unsignedProseTagRaw) {
		t.Fatal("unsigned prose-marker tag must not be classified as signed")
	}
	tagHdrPart, tagBodyPart, _ := bytes.Cut(formatUnsignedTagPayload(unsignedCommitObj.ID(), "v1.3.0", when, "header-only\n"), []byte("\n\n"))
	headerOnlyTagRaw := append(append([]byte{}, tagHdrPart...), []byte("\n"+signature.FoldHeader("gpgsig", pgpSigVal)+"\n")...)
	headerOnlyTagRaw = append(headerOnlyTagRaw, tagBodyPart...)
	if hasCandidateTagSignature(headerOnlyTagRaw) {
		t.Fatal("header-only gpgsig tag without body signature must not be classified as signed")
	}
	headerOnlyTag := repo.persistRawTag(headerOnlyTagRaw)

	coSignedCommitID := coSignedCommit.ID()
	unsignedCommitID := unsignedCommitObj.ID()
	repo.setRef("HEAD", coSignedCommitID, nil)
	repo.setRef("refs/tags/v1.0.0", coSignedCommitID, nil)
	repo.setRef("refs/tags/v1.1.0", proseSignedTag.ID(), &unsignedCommitID)
	repo.setRef("refs/tags/v1.3.0", headerOnlyTag.ID(), &unsignedCommitID)

	srv := httptest.NewTLSServer(repo.httpHandler("/acme/cosigned"))
	t.Cleanup(srv.Close)
	direct := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srv),
		HTTPSDialURLMapper: func(Origin) string { return srv.URL + "/acme/cosigned" },
	})
	orig := Origin{
		CanonicalRepoURL: "https://github.com/acme/cosigned",
		HTTPSDialURL:     "https://github.com/acme/cosigned",
		Host:             "github.com",
		RepoPath:         "acme/cosigned",
		DialRepoPath:     "acme/cosigned",
	}

	// Mixed-format co-signed commit at lightweight tag v1.0.0 MUST verify via pinnedPGPKey!
	artCommit, err := direct.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/cosigned",
		Version:    mustVer(t, "v1.0.0"),
		Origin:     orig,
		TrustRule: EffectiveTrustRule{
			Posture: config.PostureRequireProvenance,
			Keys:    []provenance.PinnedKey{pinnedPGPKey},
		},
	})
	if err != nil || artCommit.Provenance.Type != config.ProvGitPinnedKey {
		t.Fatalf("mixed-format co-signed commit FetchModule failed: art=%+v, err=%v", artCommit, err)
	}

	// Signed tag v1.1.0 with earlier unclosed prose marker MUST verify via pinnedSSHKey!
	artTag, err := direct.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/cosigned",
		Version:    mustVer(t, "v1.1.0"),
		Origin:     orig,
		TrustRule: EffectiveTrustRule{
			Posture: config.PostureRequireProvenance,
			Keys:    []provenance.PinnedKey{pinnedSSHKey},
		},
	})
	if err != nil || artTag.Provenance.Type != config.ProvGitPinnedKey {
		t.Fatalf("prose-preceded signed tag FetchModule failed: art=%+v, err=%v", artTag, err)
	}

	// Header-only `gpgsig` tag v1.3.0 over unsigned commit MUST have empty `ProvBytes` under `allow-unsigned`
	// and fail with `ErrProvenanceRejected` under `require-provenance`.
	artHdrOnly, err := direct.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/cosigned",
		Version:    mustVer(t, "v1.3.0"),
		Origin:     orig,
		TrustRule:  EffectiveTrustRule{Posture: config.PostureAllowUnsigned},
	})
	if err != nil || len(artHdrOnly.ProvBytes) != 0 {
		t.Fatalf("expected header-only gpgsig tag to emit empty ProvBytes, got len=%d, err=%v", len(artHdrOnly.ProvBytes), err)
	}
	if _, err := direct.FetchModule(ctx, DirectFetchRequest{
		ModulePath: "github.com/acme/cosigned",
		Version:    mustVer(t, "v1.3.0"),
		Origin:     orig,
		TrustRule: EffectiveTrustRule{
			Posture: config.PostureRequireProvenance,
			Keys:    []provenance.PinnedKey{pinnedPGPKey},
		},
	}); !errors.Is(err, ErrProvenanceRejected) {
		t.Fatalf("expected ErrProvenanceRejected on header-only gpgsig tag, got %v", err)
	}
}

func TestOriginPathSHA256BracketedSCPAndDialRemoteRepoFailClosed(t *testing.T) {
	ctx := context.Background()

	// 1. SpellOrigin rejects bracketed SCP URLs with explicit ports (`[git@host:2222]:org/repo.git`),
	// file:// URLs, queries, and fragments, while accepting canonical SCP/HTTPS/SSH remotes.
	for _, badRaw := range []string{
		"[git@github.com:2222]:acme/repo.git",
		"ssh://git@github.com:2222/acme/repo.git",
		"https://github.com:8443/acme/repo.git",
		"https://github.com/acme/repo.git?ref=main",
		"https://github.com/acme/repo.git#main",
		"file:///tmp/local/repo.git",
		"file://github.com/acme/repo.git",
		"ftp://github.com/acme/repo.git",
	} {
		if got, err := SpellOrigin(badRaw); err == nil {
			t.Fatalf("SpellOrigin(%q) = %q, want error", badRaw, got)
		}
	}
	for _, okCase := range []struct {
		raw  string
		want string
	}{
		{"git@github.com:acme/repo.git", "github.com/acme/repo"},
		{"https://github.com/acme/repo.git", "github.com/acme/repo"},
		{"ssh://git@gitlab.com/org/sub/repo.git", "gitlab.com/org/sub/repo"},
	} {
		got, err := SpellOrigin(okCase.raw)
		if err != nil || got != okCase.want {
			t.Fatalf("SpellOrigin(%q) = (%q, %v), want (%q, nil)", okCase.raw, got, err, okCase.want)
		}
	}

	// 2. OriginPath succeeds on both SHA-1 and SHA-256 Git repositories and appends worktree subpaths.
	for _, fmtAlg := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := filepath.Join(t.TempDir(), fmtAlg.String())
		gittest.InitRepoWithOrigin(t, repoDir, "https://github.com/acme/mono.git", fmtAlg)
		subDir := filepath.Join(repoDir, "services", "ledger")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := OriginPath(ctx, subDir, func(string) string { return "" })
		if err != nil || got != "github.com/acme/mono/services/ledger" {
			t.Fatalf("OriginPath(%s) = (%q, %v), want github.com/acme/mono/services/ledger", fmtAlg, got, err)
		}
	}

	// 3. DialRemoteRepo fails closed on malformed PBNETRC, SSH_KNOWN_HOSTS, and XDG_CONFIG_HOME/pb/config.yaml,
	// and honors HOME from getenv when discovering ~/.netrc!
	repo := newTestGitRepo(t, object.SHA1)
	tr := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: []byte("module: priv.example/home/api\n")},
	})
	cm := repo.persistRawCommit(formatUnsignedCommitPayload(tr.ID(), nil, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), "init\n"))
	repo.setRef("HEAD", cm.ID(), nil)
	gitHandler := repo.httpHandler("/home/api.git")
	authSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "home-user" || p != "home-token" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gitHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(authSrv.Close)
	srvURL, err := url.Parse(authSrv.URL)
	if err != nil {
		t.Fatal(err)
	}

	fakeHome := t.TempDir()
	netrcLine := fmt.Sprintf("machine %s login home-user password home-token\n", srvURL.Hostname())
	if err := os.WriteFile(filepath.Join(fakeHome, ".netrc"), []byte(netrcLine), 0o600); err != nil {
		t.Fatal(err)
	}
	baseOpts := &ClientOptions{RootCAs: serverRootPool(t, authSrv)}
	peer, err := DialRemoteRepo(ctx, authSrv.URL+"/home/api.git", baseOpts, func(k string) string {
		if k == "HOME" {
			return fakeHome
		}
		return ""
	})
	if err != nil {
		t.Fatalf("DialRemoteRepo(HOME/.netrc): %v", err)
	}
	listRes, err := peer.ListRefs(ctx, transport.DefaultListRefsOptions())
	_ = peer.Close()
	if err != nil || len(listRes.Refs) == 0 {
		t.Fatalf("ListRefs via HOME/.netrc failed: res=%+v, err=%v", listRes, err)
	}

	// Malformed PBNETRC (pointing to a directory) MUST fail closed!
	badNetrcDir := t.TempDir()
	if _, err := DialRemoteRepo(ctx, authSrv.URL+"/home/api.git", baseOpts, func(k string) string {
		switch k {
		case "HOME":
			return fakeHome
		case "PBNETRC":
			return badNetrcDir
		default:
			return ""
		}
	}); err == nil {
		t.Fatal("DialRemoteRepo must fail closed on unreadable PBNETRC")
	}

	// Malformed <UserConfigDir>/pb/config.yaml MUST fail closed!
	badCfgRoot := t.TempDir()
	badCfgGetenv := func(k string) string {
		switch k {
		case "HOME", "USERPROFILE":
			return fakeHome
		case "XDG_CONFIG_HOME", "AppData":
			return badCfgRoot
		default:
			return ""
		}
	}
	if runtime.GOOS == "darwin" {
		badCfgGetenv = func(k string) string {
			if k == "HOME" {
				return badCfgRoot
			}
			return ""
		}
		// Copy valid .netrc into badCfgRoot when HOME is overridden on darwin so failure comes strictly from config.yaml.
		if err := os.WriteFile(filepath.Join(badCfgRoot, ".netrc"), []byte(netrcLine), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	badCfgPath, hasBadCfg, cErr := config.DefaultMachineConfigPath(runtime.GOOS, badCfgGetenv)
	if cErr != nil || !hasBadCfg {
		t.Fatalf("DefaultMachineConfigPath: path=%q has=%v err=%v", badCfgPath, hasBadCfg, cErr)
	}
	if err := os.MkdirAll(filepath.Dir(badCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCfgPath, []byte("unknown_key: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DialRemoteRepo(ctx, authSrv.URL+"/home/api.git", baseOpts, badCfgGetenv); err == nil {
		t.Fatal("DialRemoteRepo must fail closed on malformed config.yaml")
	}

	// Malformed SSH_KNOWN_HOSTS on an SSH remote MUST fail closed!
	badKnownHosts := filepath.Join(t.TempDir(), "bad_known_hosts")
	if err := os.WriteFile(badKnownHosts, []byte("malformed-known-hosts-line-without-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DialRemoteRepo(ctx, "ssh://git@github.com/acme/repo.git", baseOpts, func(k string) string {
		switch k {
		case "HOME":
			return fakeHome
		case "SSH_KNOWN_HOSTS":
			return badKnownHosts
		default:
			return ""
		}
	}); err == nil {
		t.Fatal("DialRemoteRepo must fail closed on malformed SSH_KNOWN_HOSTS")
	}
}

func TestPrivateGitSSHEndpointOverridesMergedAuthAndHTTPSMetaSkip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Specificity and validation matrix for `CompileSSHMatchers` & `SSHMatcherList.Resolve`.
	sm, err := CompileSSHMatchers(strings.Join([]string{
		"*=fallback@10.0.0.1:2200",
		"github.com/*=ssh.github.com:443",
		"github.com/acme/*=deploy@git.acme.internal:2222",
		"github.com/acme/exact=exact@127.0.0.1:2223",
		"ipv6.example.com/*=git@[::1]:2224",
		"plain.example.com/*",
	}, ","))
	if err != nil {
		t.Fatalf("CompileSSHMatchers(valid): %v", err)
	}
	for _, tc := range []struct {
		mod    string
		wantOK bool
		wantEP SSHEndpoint
	}{
		{"github.com/other/repo", true, SSHEndpoint{Host: "ssh.github.com", Port: 443}},
		{"github.com/acme/orders/sub", true, SSHEndpoint{User: "deploy", Host: "git.acme.internal", Port: 2222}},
		{"github.com/acme/exact/v2", true, SSHEndpoint{User: "exact", Host: "127.0.0.1", Port: 2223}},
		{"ipv6.example.com/team/api", true, SSHEndpoint{User: "git", Host: "::1", Port: 2224}},
		{"plain.example.com/team/api", true, SSHEndpoint{}},
		{"gitlab.com/org/repo", true, SSHEndpoint{User: "fallback", Host: "10.0.0.1", Port: 2200}},
	} {
		ep, ok := sm.Resolve(tc.mod)
		if ok != tc.wantOK || ep != tc.wantEP {
			t.Fatalf("Resolve(%q) = (%+v, %v), want (%+v, %v)", tc.mod, ep, ok, tc.wantEP, tc.wantOK)
		}
	}
	origIPv6 := Origin{Host: "ipv6.example.com", RepoPath: "team/api", DialRepoPath: "team/api"}
	epIPv6, _ := sm.Resolve("ipv6.example.com/team/api")
	if got := origIPv6.SSHDialURLWithEndpoint(epIPv6, ""); got != "ssh://git@[::1]:2224/team/api" {
		t.Fatalf("SSHDialURLWithEndpoint(IPv6) = %q, want ssh://git@[::1]:2224/team/api", got)
	}

	for _, badSSH := range []string{
		",",
		"=ssh.github.com:443",
		"github.com/*=",
		"github.com/*=:2222",
		"github.com/*=ssh.github.com:0",
		"github.com/*=ssh.github.com:70000",
		"github.com/*=ssh.github.com:+22",
		"github.com/*=-badhost:22",
		"github.com/*=-baduser@ssh.github.com:22",
		"github.com/*=::1:2222",
		"github.com/*=[not-ipv6]:2222",
	} {
		if _, err := CompileSSHMatchers(badSSH); err == nil {
			t.Fatalf("CompileSSHMatchers(%q) succeeded, want error", badSSH)
		}
	}

	// 2. Upstream `git-go` Windows named-pipe & host SSH agent dialer seam (`cfgremote.WindowsPipeAgentDialer`
	// and `cfgremote.NewHostSSHAgentDialer`).
	for _, invalidPipe := range []string{
		"",
		`/tmp/agent.sock`,
		`\\remote-server\pipe\openssh-ssh-agent`,
		`\\.\C:\Windows\System32\cmd.exe`,
		`\\.\pipe\`,
		`\\.\pipe\..\escape`,
		"\\\\.\\pipe\\bad\x00nul",
	} {
		if rwc, pErr := cfgremote.WindowsPipeAgentDialer(invalidPipe).OpenAgent(ctx); pErr == nil {
			_ = rwc.Close()
			t.Fatalf("WindowsPipeAgentDialer(%q) succeeded, want error", invalidPipe)
		}
	}
	var dialedPipes []string
	winEnvOpportunistic := githost.NewEnvironment(githost.EnvironmentOptions{
		GOOS: "windows",
		OpenWindowsNamedPipe: func(_ context.Context, pipePath string) (io.ReadWriteCloser, error) {
			dialedPipes = append(dialedPipes, pipePath)
			return struct {
				io.Reader
				io.Writer
				io.Closer
			}{Reader: bytes.NewReader(nil), Writer: io.Discard, Closer: io.NopCloser(nil)}, nil
		},
	})
	oppDialer := cfgremote.NewHostSSHAgentDialer(winEnvOpportunistic)
	if oppDialer == nil {
		t.Fatal("expected opportunistic Windows SSH agent dialer when SSH_AUTH_SOCK is unset")
	}
	oppConn, err := oppDialer.OpenAgent(ctx)
	if err != nil {
		t.Fatalf("opportunistic Windows SSH agent OpenAgent: %v", err)
	}
	_ = oppConn.Close()
	if !slices.Equal(dialedPipes, []string{cfgremote.DefaultWindowsOpenSSHAgentPipe}) {
		t.Fatalf("dialedPipes = %v, want [%s]", dialedPipes, cfgremote.DefaultWindowsOpenSSHAgentPipe)
	}
	winEnvDisabled := githost.NewEnvironment(githost.EnvironmentOptions{
		GOOS: "windows",
		Env:  map[string]string{"SSH_AUTH_SOCK": ""},
	})
	if d := cfgremote.NewHostSSHAgentDialer(winEnvDisabled); d != nil {
		t.Fatalf("expected nil dialer when SSH_AUTH_SOCK is explicitly empty on Windows, got %v", d)
	}
	if resolveHostSystemConfigPath("windows") != os.DevNull || resolveHostSystemConfigPath("linux") != "/etc/gitconfig" {
		t.Fatalf("resolveHostSystemConfigPath mismatch: win=%q linux=%q", resolveHostSystemConfigPath("windows"), resolveHostSystemConfigPath("linux"))
	}
	winDefaultHostEnv := githost.NewEnvironment(githost.EnvironmentOptions{
		SystemConfigPath: "/etc/gitconfig",
		HomeDir:          opt.Unset[string](),
	})
	if ambientSrcs, aErr := cfgfile.LoadAmbientSources(ctx, winDefaultHostEnv, resolveHostSystemConfigPath("windows")); aErr != nil || len(ambientSrcs) != 0 {
		t.Fatalf("LoadAmbientSources(windows fallback os.DevNull) = (%v, %v), want empty", ambientSrcs, aErr)
	}

	// 3. Merged SSH auth (agent with unauthorized Key A + encrypted ~/.ssh/id_rsa + authorized ~/.ssh/id_ed25519 Key B),
	// real `PBSSH="github.com/acme/*=deploy@127.0.0.1:<port>"` endpoint override (no SSHDialHostOverride!),
	// AND zero `?pb-get=1` HTTPS hits when `PBSSH` matches!
	sshSigningKey := provtest.NewSSHKey(t)
	sshRepo := newTestGitRepo(t, object.SHA1)
	subTree := sshRepo.buildTree([]repoFile{
		{path: "apis/pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/acme/subrepo/apis\n")},
		{path: "apis/acme/v1/item.proto", mode: object.ModeRegular, data: []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage Item { string id = 1; }\n")},
	})
	commitTime := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	cm := sshRepo.persistRawCommit(formatUnsignedCommitPayload(subTree.ID(), nil, commitTime, "release apis v1.0.0\n"))
	peeledID := cm.ID()
	sshRepo.setRef("HEAD", cm.ID(), nil)
	sshRepo.setRef("refs/heads/main", cm.ID(), nil)
	signedTagPayload := sshSigningKey.SignedTag(t, formatUnsignedTagPayload(cm.ID(), "apis/v1.0.0", commitTime, "tag apis/v1.0.0\n"), provtest.SSHOptions{})
	tagObj := sshRepo.persistRawTag(signedTagPayload)
	sshRepo.setRef("refs/tags/apis/v1.0.0", tagObj.ID(), &peeledID)

	_, unauthAgentPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, encryptedPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, authDiskPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authDiskSigner, err := gossh.NewSignerFromKey(authDiskPriv)
	if err != nil {
		t.Fatal(err)
	}

	// Start Unix SSH agent holding ONLY `unauthAgentPriv`.
	sockDir, err := os.MkdirTemp("", "pb-ssh-m-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "a.sock")
	keyring := sshagent.NewKeyring()
	if err := keyring.Add(sshagent.AddedKey{PrivateKey: unauthAgentPriv}); err != nil {
		t.Fatal(err)
	}
	agentLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agentLn.Close() })
	go func() {
		for {
			conn, aErr := agentLn.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = sshagent.ServeAgent(keyring, c)
			}(conn)
		}
	}()

	// Populate fake `$HOME/.ssh` with passphrase-encrypted `id_rsa` and unencrypted authorized `id_ed25519`.
	fakeHome := t.TempDir()
	sshDir := filepath.Join(fakeHome, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	encBlock, err := gossh.MarshalPrivateKeyWithPassphrase(encryptedPriv, "enc", []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	authBlock, err := gossh.MarshalPrivateKey(authDiskPriv, "auth")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(authBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start loopback TCP SSH server requiring user == "deploy" AND `authDiskSigner`.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	var sawAgentAttempt atomic.Int32
	sshCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(meta gossh.ConnMetadata, pub gossh.PublicKey) (*gossh.Permissions, error) {
			if meta.User() != "deploy" {
				return nil, fmt.Errorf("unexpected ssh user %q (want deploy)", meta.User())
			}
			if bytes.Equal(pub.Marshal(), authDiskSigner.PublicKey().Marshal()) {
				return &gossh.Permissions{}, nil
			}
			sawAgentAttempt.Add(1)
			return nil, errors.New("key not authorized")
		},
	}
	sshCfg.AddHostKey(hostSigner)

	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sshLn.Close() })
	srvCtx, cancelSrv := context.WithCancel(ctx)
	t.Cleanup(cancelSrv)
	go func() {
		for {
			tcpConn, lErr := sshLn.Accept()
			if lErr != nil {
				return
			}
			go func(c net.Conn) {
				sopts := tssh.DefaultServerConnOptions()
				sopts.ServerConfig = sshCfg
				sopts.Handler = tssh.GitExecHandler(transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
					p := strings.TrimSuffix(strings.Trim(req.RepositoryPath, "/"), ".git")
					if p != "acme/subrepo" {
						return fmt.Errorf("unexpected repository path %q", req.RepositoryPath)
					}
					return sshRepo.serviceHandler().ServeGitService(sCtx, req, streams)
				}))
				_ = tssh.ServeConn(srvCtx, c, sopts)
			}(tcpConn)
		}
	}()

	sshAddr := sshLn.Addr().String()
	knownHostsPath := filepath.Join(sshDir, "known_hosts")
	khLine := knownhosts.Line([]string{knownhosts.Normalize(sshAddr)}, hostSigner.PublicKey()) + "\n"
	if err := os.WriteFile(knownHostsPath, []byte(khLine), 0o600); err != nil {
		t.Fatal(err)
	}

	pbsshRule := "github.com/acme/*=deploy@" + sshAddr
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return fakeHome
		case "SSH_AUTH_SOCK":
			return sockPath
		case "SSH_KNOWN_HOSTS":
			return knownHostsPath
		case "PBSSH":
			return pbsshRule
		default:
			return ""
		}
	}

	var metaHits atomic.Int32
	metaSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metaHits.Add(1)
		http.Error(w, "should never be called when PBSSH matches", http.StatusInternalServerError)
	}))
	t.Cleanup(metaSrv.Close)

	boot, err := BootstrapEnv(BootstrapOptions{
		CacheDir: t.TempDir(),
		Getenv:   getenv,
	})
	if err != nil {
		t.Fatalf("BootstrapEnv: %v", err)
	}
	copts, err := ClientOptionsFromMachineSettings(boot.MachineSettings, boot.Cache, boot.TrustedRoot, &ClientOptions{
		RootCAs: serverRootPool(t, metaSrv),
		TrustConfig: &config.TrustConfig{
			Posture: config.PostureRequireProvenance,
			Modules: []config.TrustRule{{
				Prefix:  "github.com/acme",
				Posture: config.PostureRequireProvenance,
				Keys:    []string{sshSigningKey.Public()},
			}},
		},
		MetaURLMapper: func(string) string {
			return metaSrv.URL + "/acme/subrepo/apis?pb-get=1"
		},
	}, getenv)
	if err != nil {
		t.Fatalf("ClientOptionsFromMachineSettings: %v", err)
	}
	cl, err := NewClient(*copts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	vers, err := cl.ListVersions(ctx, "github.com/acme/subrepo/apis")
	if err != nil || len(vers) != 1 || vers[0].String() != "v1.0.0" {
		t.Fatalf("ListVersions over SSH endpoint override = (%v, %v), want [v1.0.0]", vers, err)
	}
	if gotHits := metaHits.Load(); gotHits != 0 {
		t.Fatalf("PBSSH match MUST skip HTTPS ?pb-get=1 discovery, got %d HTTP hits", gotHits)
	}
	if sawAgentAttempt.Load() == 0 {
		t.Fatal("expected SSH handshake to offer agent key first and continue to ~/.ssh/id_ed25519 within single publickey method")
	}

	latestVer, err := cl.Latest(ctx, "github.com/acme/subrepo/apis")
	if err != nil || latestVer.Version.String() != "v1.0.0" {
		t.Fatalf("Latest over SSH endpoint override = (%v, %v), want v1.0.0", latestVer, err)
	}
	revVer, err := cl.ResolveQuery(ctx, "github.com/acme/subrepo/apis", "main")
	if err != nil || revVer.Version.String() != "v1.0.0" {
		t.Fatalf("ResolveQuery(main) over SSH endpoint override = (%v, %v), want v1.0.0", revVer, err)
	}
	_, _, pin, err := cl.Fetch(ctx, FetchRequest{
		ModulePath: "github.com/acme/subrepo/apis",
		Version:    mustVer(t, "v1.0.0"),
	})
	if err != nil {
		t.Fatalf("Fetch over SSH endpoint override failed: %v", err)
	}
	if pin.Provenance.Repo != "https://github.com/acme/subrepo" {
		t.Fatalf("pin.Provenance.Repo = %q, want https://github.com/acme/subrepo", pin.Provenance.Repo)
	}

	// Verify `DialRemoteRepo` ALSO rewrites `ssh://git@github.com/acme/subrepo.git` to `deploy@127.0.0.1:<port>`!
	peer, err := DialRemoteRepo(ctx, "ssh://git@github.com/acme/subrepo.git", copts, getenv)
	if err != nil {
		t.Fatalf("DialRemoteRepo with PBSSH endpoint override failed: %v", err)
	}
	refsRes, err := peer.ListRefs(ctx, transport.DefaultListRefsOptions())
	_ = peer.Close()
	if err != nil || len(refsRes.Refs) == 0 {
		t.Fatalf("DialRemoteRepo ListRefs failed: res=%+v, err=%v", refsRes, err)
	}

	// Verify `DialRemoteRepo` preserves an explicit SSH username (`deploy`) when `PBSSH`
	// overrides only `<host>:<port>` (`ep.User == ""`), and STILL fails closed on disallowed
	// cleartext `http://` and `git://` remotes even when `PBSSH` matches `*`!
	hostOnlyMatchers, err := config.CompileSSHMatchers("*=" + sshAddr)
	if err != nil {
		t.Fatal(err)
	}
	hostOnlyOpts := *copts
	hostOnlyOpts.SSHMatchers = hostOnlyMatchers
	hostOnlyGetenv := func(k string) string {
		if k == "PBSSH" {
			return "*=" + sshAddr
		}
		return getenv(k)
	}
	for _, disallowedURL := range []string{
		"http://github.com/acme/subrepo.git",
		"git://github.com/acme/subrepo.git",
	} {
		if badPeer, dErr := DialRemoteRepo(ctx, disallowedURL, &hostOnlyOpts, hostOnlyGetenv); dErr == nil {
			_ = badPeer.Close()
			t.Fatalf("DialRemoteRepo(%q) with PBSSH=* MUST fail closed on disallowed scheme", disallowedURL)
		}
	}
	for _, explicitUserSSH := range []string{
		"ssh://deploy@github.com/acme/subrepo.git",
		"deploy@github.com:acme/subrepo.git",
	} {
		uPeer, dErr := DialRemoteRepo(ctx, explicitUserSSH, &hostOnlyOpts, hostOnlyGetenv)
		if dErr != nil {
			t.Fatalf("DialRemoteRepo(%q) failed to preserve explicit SSH username: %v", explicitUserSSH, dErr)
		}
		uRefs, rErr := uPeer.ListRefs(ctx, transport.DefaultListRefsOptions())
		_ = uPeer.Close()
		if rErr != nil || len(uRefs.Refs) == 0 {
			t.Fatalf("DialRemoteRepo(%q) ListRefs failed: %v", explicitUserSSH, rErr)
		}
	}

	// Verify `defaultKnownHostsCandidates` and `lookupProgramData` cover `%ProgramData%\ssh\ssh_known_hosts`
	// (with `PROGRAMDATA` and `C:\ProgramData` fallbacks) on Windows and `/etc/ssh/ssh_known_hosts` on Unix.
	winCandidates := defaultKnownHostsCandidates("windows", `C:\Users\alice`, `D:\ProgramData`)
	wantWin := []string{
		filepath.Join(`C:\Users\alice`, ".ssh", "known_hosts"),
		filepath.Join(`C:\Users\alice`, ".ssh", "known_hosts2"),
		filepath.Join(`D:\ProgramData`, "ssh", "ssh_known_hosts"),
		filepath.Join(`D:\ProgramData`, "ssh", "ssh_known_hosts2"),
	}
	if !slices.Equal(winCandidates, wantWin) {
		t.Fatalf("windows known_hosts candidates = %v, want %v", winCandidates, wantWin)
	}
	winFallback := defaultKnownHostsCandidates("windows", "", "   ")
	wantWinFallback := []string{
		filepath.Join(`C:\ProgramData`, "ssh", "ssh_known_hosts"),
		filepath.Join(`C:\ProgramData`, "ssh", "ssh_known_hosts2"),
	}
	if !slices.Equal(winFallback, wantWinFallback) {
		t.Fatalf("windows fallback known_hosts candidates = %v, want %v", winFallback, wantWinFallback)
	}
	unixCandidates := defaultKnownHostsCandidates("linux", "/home/alice", "")
	wantUnix := []string{
		filepath.Join("/home/alice", ".ssh", "known_hosts"),
		filepath.Join("/home/alice", ".ssh", "known_hosts2"),
		"/etc/ssh/ssh_known_hosts",
		"/etc/ssh/ssh_known_hosts2",
	}
	if !slices.Equal(unixCandidates, wantUnix) {
		t.Fatalf("linux known_hosts candidates = %v, want %v", unixCandidates, wantUnix)
	}
	if got := lookupProgramData(func(k string) string {
		if k == "PROGRAMDATA" {
			return ` E:\PD `
		}
		return ""
	}); got != `E:\PD` {
		t.Fatalf("lookupProgramData(PROGRAMDATA) = %q, want %q", got, `E:\PD`)
	}
}

func TestPrivateGitHTTPSCredentialHelperAndGitCredentialsFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repo := newTestGitRepo(t, object.SHA1)
	tr := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: []byte("module: priv.example/team/proto\n")},
	})
	cm := repo.persistRawCommit(formatUnsignedCommitPayload(tr.ID(), nil, time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC), "init\n"))
	repo.setRef("HEAD", cm.ID(), nil)
	gitHandler := repo.httpHandler("/team/proto.git")

	var lastAuthUser string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/public/open.git/info/refs" {
			gitHandler.ServeHTTP(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || (u == "netrc-u" && p != "netrc-p") || (u == "helper-u" && p != "helper-p") || (u == "cred-u" && p != "cred-p") ||
			(u != "netrc-u" && u != "helper-u" && u != "cred-u") {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		lastAuthUser = u
		gitHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(tlsSrv.Close)

	srvURL, err := url.Parse(tlsSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	baseOpts := &ClientOptions{RootCAs: serverRootPool(t, tlsSrv)}

	// 1. `.git-credentials` authenticates HTTPS, is never mutated on disk, and refuses cleartext `http://`.
	home1 := t.TempDir()
	credFile := filepath.Join(home1, ".git-credentials")
	origCredBytes := []byte(fmt.Sprintf("https://cred-u:cred-p@%s\nhttp://cred-u:cred-p@127.0.0.1\n", srvURL.Host))
	if err := os.WriteFile(credFile, origCredBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home1, ".gitconfig"), []byte("[credential]\n\thelper = store\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv1 := func(k string) string {
		if k == "HOME" {
			return home1
		}
		return ""
	}
	peer, err := DialRemoteRepo(ctx, tlsSrv.URL+"/team/proto.git", baseOpts, getenv1)
	if err != nil {
		t.Fatalf("DialRemoteRepo(.git-credentials): %v", err)
	}
	if _, err := peer.ListRefs(ctx, transport.DefaultListRefsOptions()); err != nil {
		_ = peer.Close()
		t.Fatalf("ListRefs(.git-credentials): %v", err)
	}
	_ = peer.Close()
	if lastAuthUser != "cred-u" {
		t.Fatalf("expected .git-credentials user cred-u, got %q", lastAuthUser)
	}
	afterCredBytes, err := os.ReadFile(credFile)
	if err != nil || !bytes.Equal(afterCredBytes, origCredBytes) {
		t.Fatalf(".git-credentials was mutated on disk: got %q, want %q", afterCredBytes, origCredBytes)
	}

	// Verify `httpsReadOnlyGitSource` refuses cleartext `http://` and ignores `ReportOutcome`.
	srcs, err := buildHTTPSGitCredentialSources(ctx, nil, getenv1)
	if err != nil || len(srcs) == 0 {
		t.Fatalf("expected non-empty HTTPS Git credential sources for home1, len=%d err=%v", len(srcs), err)
	}
	httpDest, err := credential.NewDestination("http", "127.0.0.1", "/team/proto.git")
	if err != nil {
		t.Fatal(err)
	}
	httpsDest, err := credential.NewDestination("https", srvURL.Host, "/team/proto.git")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range srcs {
		if _, found, gErr := s.Get(ctx, credential.Request{Destination: httpDest}); gErr != nil || found {
			t.Fatalf("HTTPS Git credential source MUST refuse cleartext http://, got found=%v err=%v", found, gErr)
		}
		if rErr := s.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeApproved, Destination: httpsDest}); rErr != nil {
			t.Fatalf("read-only ReportOutcome returned error: %v", rErr)
		}
	}
	afterReportBytes, _ := os.ReadFile(credFile)
	if !bytes.Equal(afterReportBytes, origCredBytes) {
		t.Fatal("ReportOutcome mutated .git-credentials despite read-only wrapper")
	}
	// Removing `home1` immediately proves `.git-credentials` OSTree directory handles were closed on `Get` return!
	if err := os.RemoveAll(home1); err != nil {
		t.Fatalf("os.RemoveAll(home1) failed (leaked open OSTree directory handle): %v", err)
	}

	// 2. Precedence (`.netrc` > `credential.helper` > `.git-credentials`), early-close broken-pipe
	// tolerance (`exec <&-`), and `get`-only helper execution across Unix and Windows (`sh` on PATH).
	if _, shErr := exec.LookPath("sh"); shErr == nil {
		home2 := t.TempDir()
		helperLog := filepath.Join(home2, "helper-actions.log")
		if err := os.WriteFile(filepath.Join(home2, ".git-credentials"), origCredBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		gitCfg := fmt.Sprintf("[credential]\n\thelper = \"!sh -c 'exec <&-; echo \\\"$1\\\" >> %s; if [ \\\"$1\\\" = get ]; then printf \\\"username=helper-u\\\\npassword=helper-p\\\\n\\\"; fi' --\"\n",
			filepath.ToSlash(helperLog))
		if err := os.WriteFile(filepath.Join(home2, ".gitconfig"), []byte(gitCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		helperEnvForHome := func(home string) func(string) string {
			return func(k string) string {
				switch k {
				case "HOME":
					return home
				case "PATH", "Path":
					return os.Getenv("PATH")
				case "PATHEXT", "PathExt":
					return os.Getenv("PATHEXT")
				case "SYSTEMROOT", "SystemRoot":
					return os.Getenv("SystemRoot")
				default:
					return ""
				}
			}
		}

		// Without `.netrc`, `credential.helper` wins over `.git-credentials`!
		lastAuthUser = ""
		peer2, err := DialRemoteRepo(ctx, tlsSrv.URL+"/team/proto.git", baseOpts, helperEnvForHome(home2))
		if err != nil {
			t.Fatalf("DialRemoteRepo(credential.helper): %v", err)
		}
		if _, err := peer2.ListRefs(ctx, transport.DefaultListRefsOptions()); err != nil {
			_ = peer2.Close()
			t.Fatalf("ListRefs(credential.helper): %v", err)
		}
		_ = peer2.Close()
		if lastAuthUser != "helper-u" {
			t.Fatalf("expected credential.helper user helper-u to beat .git-credentials, got %q", lastAuthUser)
		}
		actionsRaw, _ := os.ReadFile(helperLog)
		for _, line := range strings.Split(strings.TrimSpace(string(actionsRaw)), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line != "" && line != "get" {
				t.Fatalf("credential.helper MUST only be invoked with 'get', got %q", line)
			}
		}

		// With `.netrc` present, `.netrc` wins over `credential.helper`!
		if err := os.WriteFile(filepath.Join(home2, ".netrc"), fmt.Appendf(nil, "machine %s login netrc-u password netrc-p\n", srvURL.Hostname()), 0o600); err != nil {
			t.Fatal(err)
		}
		lastAuthUser = ""
		peer3, err := DialRemoteRepo(ctx, tlsSrv.URL+"/team/proto.git", baseOpts, helperEnvForHome(home2))
		if err != nil {
			t.Fatalf("DialRemoteRepo(.netrc > helper): %v", err)
		}
		if _, err := peer3.ListRefs(ctx, transport.DefaultListRefsOptions()); err != nil {
			_ = peer3.Close()
			t.Fatalf("ListRefs(.netrc > helper): %v", err)
		}
		_ = peer3.Close()
		if lastAuthUser != "netrc-u" {
			t.Fatalf("expected .netrc user netrc-u to beat credential.helper, got %q", lastAuthUser)
		}

		// 3. Global helper exiting `1` (like `gh auth git-credential` for unknown hosts) declines cleanly
		//    and falls through to `.git-credentials`!
		home3 := t.TempDir()
		if err := os.WriteFile(filepath.Join(home3, ".git-credentials"), origCredBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		failingHelperCfg := "[credential]\n\thelper = \"!sh -c 'exit 1' --\"\n\thelper = store\n"
		if err := os.WriteFile(filepath.Join(home3, ".gitconfig"), []byte(failingHelperCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		lastAuthUser = ""
		peer4, err := DialRemoteRepo(ctx, tlsSrv.URL+"/team/proto.git", baseOpts, helperEnvForHome(home3))
		if err != nil {
			t.Fatalf("DialRemoteRepo(failing helper -> .git-credentials): %v", err)
		}
		if _, err := peer4.ListRefs(ctx, transport.DefaultListRefsOptions()); err != nil {
			_ = peer4.Close()
			t.Fatalf("ListRefs(failing helper -> .git-credentials): %v", err)
		}
		_ = peer4.Close()
		if lastAuthUser != "cred-u" {
			t.Fatalf("expected failing helper to fall through to .git-credentials (cred-u), got %q", lastAuthUser)
		}
	}
}

func TestKnownHostsPostQuantumUnknownAlgorithmsAndSyntaxValidation(t *testing.T) {
	t.Parallel()

	makeUnknownAlgoBlob := func(algo string, payload []byte) string {
		wire := make([]byte, 4+len(algo)+len(payload))
		wire[0] = byte(len(algo) >> 24)
		wire[1] = byte(len(algo) >> 16)
		wire[2] = byte(len(algo) >> 8)
		wire[3] = byte(len(algo))
		copy(wire[4:], algo)
		copy(wire[4+len(algo):], payload)
		return base64.StdEncoding.EncodeToString(wire)
	}

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, wrongPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongSigner, err := gossh.NewSignerFromKey(wrongPriv)
	if err != nil {
		t.Fatal(err)
	}

	pqBlob := makeUnknownAlgoBlob("ssh-mldsa44-ed25519", bytes.Repeat([]byte{0x42}, 64))
	slhBlob := makeUnknownAlgoBlob("ssh-slhdsa-sha2-128s", bytes.Repeat([]byte{0x24}, 48))
	hashedHost := knownhosts.HashHostname("pq-hashed.example.internal")

	khFile := filepath.Join(t.TempDir(), "known_hosts")
	validLine := knownhosts.Line([]string{"github.com"}, hostSigner.PublicKey())
	khContent := strings.Join([]string{
		"# OpenSSH 10+ mixed post-quantum known_hosts",
		"pq-only.example.internal ssh-mldsa44-ed25519 " + pqBlob,
		"@cert-authority *.corp.internal ssh-slhdsa-sha2-128s " + slhBlob,
		"@revoked revoked.example.internal ssh-mldsa44-ed25519 " + pqBlob,
		hashedHost + " ssh-mldsa44-ed25519 " + pqBlob,
		validLine,
		"",
	}, "\n")
	if err := os.WriteFile(khFile, []byte(khContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cb, err := loadKnownHostsCallback([]string{khFile})
	if err != nil {
		t.Fatalf("loadKnownHostsCallback failed on OpenSSH post-quantum lines: %v", err)
	}
	if _, vErr := buildKnownHostsVerifier(khFile, "", ""); vErr != nil {
		t.Fatalf("buildKnownHostsVerifier failed on OpenSSH post-quantum lines: %v", vErr)
	}

	// 1. Valid `ssh-ed25519` host key on `github.com:22` succeeds.
	if err := cb("github.com:22", &net.TCPAddr{IP: net.IPv4(140, 82, 121, 4), Port: 22}, hostSigner.PublicKey()); err != nil {
		t.Fatalf("expected valid github.com ssh-ed25519 key to pass verification: %v", err)
	}

	// 2. Mismatched key on `github.com:22` fails closed.
	if err := cb("github.com:22", &net.TCPAddr{IP: net.IPv4(140, 82, 121, 4), Port: 22}, wrongSigner.PublicKey()); err == nil {
		t.Fatal("expected mismatched host key on github.com:22 to fail closed")
	}

	// 3. Host that ONLY had an `ssh-mldsa44-ed25519` line MUST fail closed as unknown
	//    (proving the dummy syntax-probe key never enters the live HostKeyCallback!).
	if err := cb("pq-only.example.internal:22", &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 22}, hostSigner.PublicKey()); err == nil {
		t.Fatal("expected host with only unsupported PQ key to fail closed as unknown")
	}

	// 4. Malformed syntax, bad markers, bad hashed host patterns, or key-type mismatches
	//    MUST still fail closed naming the original file path and exact 1-based line number!
	badCases := []struct {
		name string
		line string
	}{
		{"unknown_marker", "@unknown-marker github.com ssh-mldsa44-ed25519 " + pqBlob},
		{"bare_negation", "! ssh-mldsa44-ed25519 " + pqBlob},
		{"unclosed_bracket_host", "[github.com:2222 ssh-mldsa44-ed25519 " + pqBlob},
		{"bad_hash_type", "|2|AAAA|BBBB ssh-mldsa44-ed25519 " + pqBlob},
		{"key_type_mismatch", "github.com ssh-ed25519 " + pqBlob},
		{"empty_algo_body", "github.com ssh-mldsa44-ed25519 " + makeUnknownAlgoBlob("ssh-mldsa44-ed25519", nil)},
		{"corrupt_base64", "github.com ssh-mldsa44-ed25519 !!!not-base64!!!"},
	}
	for _, tc := range badCases {
		badPath := filepath.Join(t.TempDir(), "bad_"+tc.name)
		content := "# line 1\n" + validLine + "\n" + tc.line + "\n"
		if err := os.WriteFile(badPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, bErr := buildKnownHostsVerifier(badPath, "", "")
		if bErr == nil {
			t.Fatalf("case %s: expected buildKnownHostsVerifier to fail closed on %q", tc.name, tc.line)
		}
		if !strings.Contains(bErr.Error(), badPath+":3:") {
			t.Fatalf("case %s: expected error to preserve %s:3:, got %v", tc.name, badPath, bErr)
		}
	}
}

func TestLookupSSHAuthSockRealHostVsHermetic(t *testing.T) {
	// Not parallel: uses t.Setenv to verify real-host `os.LookupEnv` unset vs explicit empty `SSH_AUTH_SOCK=""`.
	t.Setenv("SSH_AUTH_SOCK", "")
	emptySet := lookupSSHAuthSock(nil)
	if val, ok := emptySet.Get(); !ok || val != "" {
		t.Fatalf("lookupSSHAuthSock(nil) with SSH_AUTH_SOCK=\"\" = (%q, %v), want (\"\", true)", val, ok)
	}

	t.Setenv("SSH_AUTH_SOCK", "  /tmp/custom-agent.sock  ")
	trimmed := lookupSSHAuthSock(nil)
	if val, ok := trimmed.Get(); !ok || val != "/tmp/custom-agent.sock" {
		t.Fatalf("lookupSSHAuthSock(nil) with socket = (%q, %v), want (/tmp/custom-agent.sock, true)", val, ok)
	}

	hermeticUnset := lookupSSHAuthSock(func(string) string { return "" })
	if hermeticUnset.IsSet() {
		t.Fatalf("lookupSSHAuthSock(hermetic empty) = %v, want unset", hermeticUnset)
	}
}

func TestPrePandoPluginCacheIsolationAndClean(t *testing.T) {
	t.Parallel()

	populateLegacy := func(t *testing.T, cacheDir string) (legacyDir, modDir, evFile string) {
		t.Helper()
		legacyDir = filepath.Join(cacheDir, "plugins", "oci")
		bkDir := filepath.Join(legacyDir, "bookkeeping")
		if err := os.MkdirAll(bkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bkDir, "db"), []byte("gmdb-legacy-header\x00\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bkDir, "db.wal"), []byte("wal"), 0o600); err != nil {
			t.Fatal(err)
		}
		evFile = filepath.Join(cacheDir, "plugins", "evidence", "sample.json")
		if err := os.MkdirAll(filepath.Dir(evFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(evFile, []byte(`{"ok":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		modDir = filepath.Join(cacheDir, "example.com", "acme")
		if err := os.MkdirAll(modDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "v1.0.0.zip"), []byte("zip"), 0o644); err != nil {
			t.Fatal(err)
		}
		return legacyDir, modDir, evFile
	}

	// 1. Paired negative control: opening the legacy pre-pando directory directly with ocifs v0.15+ MUST fail closed.
	cacheDir := t.TempDir()
	legacyDir, modDir, evFile := populateLegacy(t, cacheDir)
	if _, err := ocifs.New(ocifs.WithWorkDir(legacyDir)); err == nil || !strings.Contains(err.Error(), "pre-pando") {
		t.Fatalf("negative control: expected ocifs.New on legacy pre-pando dir to fail with pre-pando error, got %v", err)
	}

	// 2. NewAcquirer MUST isolate its pando store at PluginOCIDir(cacheDir), succeed cleanly, and preserve plugins/evidence.
	acq, err := NewAcquirer(AcquirerOptions{
		CacheDir:   cacheDir,
		PullPolicy: ocifs.PullIfNotPresent,
		Getenv:     func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("NewAcquirer on cache with pre-pando plugins/oci: %v", err)
	}
	if _, stErr := os.Stat(PluginOCIDir(cacheDir)); stErr != nil {
		_ = acq.Close()
		t.Fatalf("expected PluginOCIDir initialized at %s: %v", PluginOCIDir(cacheDir), stErr)
	}
	if _, stErr := os.Stat(evFile); stErr != nil {
		_ = acq.Close()
		t.Fatalf("expected plugins/evidence preserved: %v", stErr)
	}
	if err := acq.Close(); err != nil {
		t.Fatalf("acq.Close: %v", err)
	}

	// 3. Clean(PluginCache: true) MUST succeed, reclaim both legacy plugins/oci and oci-v2, and preserve module caches.
	cache, err := NewCache(cacheDir)
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	if err := cache.Clean(context.Background(), CleanOptions{PluginCache: true}); err != nil {
		t.Fatalf("Cache.Clean(PluginCache): %v", err)
	}
	if _, stErr := os.Stat(filepath.Join(cacheDir, "plugins")); !os.IsNotExist(stErr) {
		t.Fatalf("expected plugins/ (including legacy pre-pando oci) removed, stat err=%v", stErr)
	}
	if _, stErr := os.Stat(modDir); stErr != nil {
		t.Fatalf("expected module cache preserved by PluginCache-only clean: %v", stErr)
	}

	// 4. Bare Clean (defaulting to both caches) when ONLY legacy pre-pando plugins/oci exists MUST remove both plugins and modules.
	cacheDir2 := t.TempDir()
	_, modDir2, _ := populateLegacy(t, cacheDir2)
	cache2, err := NewCache(cacheDir2)
	if err != nil {
		t.Fatalf("NewCache(cacheDir2): %v", err)
	}
	if err := cache2.Clean(context.Background(), CleanOptions{}); err != nil {
		t.Fatalf("Cache.Clean(all) with legacy-only pre-pando plugins/oci: %v", err)
	}
	if _, stErr := os.Stat(filepath.Join(cacheDir2, "plugins")); !os.IsNotExist(stErr) {
		t.Fatalf("expected plugins/ removed by bare Clean, stat err=%v", stErr)
	}
	if _, stErr := os.Stat(modDir2); !os.IsNotExist(stErr) {
		t.Fatalf("expected module cache removed by bare Clean, stat err=%v", stErr)
	}
}

func TestResolveRevisionRefScopesAmbiguityRelativeOriginProxyInfoAndEvidenceHeal(t *testing.T) {
	ctx := context.Background()
	protoBytes := []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage M {}\n")
	when1 := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	when2 := time.Date(2026, 2, 2, 10, 0, 0, 0, time.UTC)
	when3 := time.Date(2026, 2, 3, 10, 0, 0, 0, time.UTC)

	// 1. ResolveRevision ignores refs/pull/*, fails closed with ErrAmbiguousRevision when
	//    refs/heads/<rev> and refs/tags/<rev> diverge, accepts explicit full refs, and succeeds
	//    when branch and tag point to the same commit.
	repo := newTestGitRepo(t, object.SHA1)
	tr := repo.buildTree([]repoFile{
		{path: "pb.yaml", mode: object.ModeRegular, data: []byte("module: github.com/acme/revtest\n")},
		{path: "acme/v1/m.proto", mode: object.ModeRegular, data: protoBytes},
	})
	cBranch := repo.persistRawCommit(formatUnsignedCommitPayload(tr.ID(), nil, when1, "branch commit\n"))
	cTag := repo.persistRawCommit(formatUnsignedCommitPayload(tr.ID(), []object.ID{cBranch.ID()}, when2, "tag commit\n"))
	cPR := repo.persistRawCommit(formatUnsignedCommitPayload(tr.ID(), nil, when3, "pull request commit\n"))

	repo.setRef("HEAD", cBranch.ID(), nil)
	repo.setRef("refs/heads/rel", cBranch.ID(), nil)
	repo.setRef("refs/tags/rel", cTag.ID(), nil)
	repo.setRef("refs/heads/same", cBranch.ID(), nil)
	repo.setRef("refs/tags/same", cBranch.ID(), nil)
	repo.setRef("refs/heads/refs/heads/missing", cBranch.ID(), nil)
	repo.setRef("refs/pull/42/head", cPR.ID(), nil)

	srv := httptest.NewTLSServer(repo.httpHandler("/acme/revtest"))
	t.Cleanup(srv.Close)
	direct := NewDirectGitSource(DirectGitOptions{
		RootCAs:            serverRootPool(t, srv),
		HTTPSDialURLMapper: func(Origin) string { return srv.URL + "/acme/revtest" },
	})
	origin := Origin{
		CanonicalRepoURL: "https://github.com/acme/revtest",
		HTTPSDialURL:     "https://github.com/acme/revtest",
		Host:             "github.com",
		RepoPath:         "acme/revtest",
		DialRepoPath:     "acme/revtest",
	}

	// PR-only commit must NOT be fetched or resolvable via prefix.
	if _, err := direct.ResolveRevision(ctx, "github.com/acme/revtest", origin, cPR.ID().String()[:12]); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("ResolveRevision(PR-only commit) = %v, want ErrVersionNotFound", err)
	}
	for _, a := range repo.snapshotApprovals() {
		for _, w := range a.Wants {
			if w == cPR.ID() {
				t.Fatalf("ResolveRevision must never fetch refs/pull/* commit %s", cPR.ID())
			}
		}
	}

	// Divergent branch/tag shorthand fails closed with ErrAmbiguousRevision.
	if _, err := direct.ResolveRevision(ctx, "github.com/acme/revtest", origin, "rel"); !errors.Is(err, ErrAmbiguousRevision) {
		t.Fatalf("ResolveRevision(ambiguous rel) = %v, want ErrAmbiguousRevision", err)
	}
	// Explicit full refs disambiguate cleanly.
	viHead, err := direct.ResolveRevision(ctx, "github.com/acme/revtest", origin, "refs/heads/rel")
	if err != nil || !strings.HasSuffix(viHead.Version.String(), "-"+cBranch.ID().String()[:12]) {
		t.Fatalf("ResolveRevision(refs/heads/rel) = (%+v, %v)", viHead, err)
	}
	viTag, err := direct.ResolveRevision(ctx, "github.com/acme/revtest", origin, "refs/tags/rel")
	if err != nil || !strings.HasSuffix(viTag.Version.String(), "-"+cTag.ID().String()[:12]) {
		t.Fatalf("ResolveRevision(refs/tags/rel) = (%+v, %v)", viTag, err)
	}
	// Identical branch and tag commit succeeds unambiguously.
	viSame, err := direct.ResolveRevision(ctx, "github.com/acme/revtest", origin, "same")
	if err != nil || !strings.HasSuffix(viSame.Version.String(), "-"+cBranch.ID().String()[:12]) {
		t.Fatalf("ResolveRevision(same) = (%+v, %v)", viSame, err)
	}
	// Explicit full ref `refs/heads/missing` must NOT fall back to shorthand `refs/heads/refs/heads/missing`.
	if _, err := direct.ResolveRevision(ctx, "github.com/acme/revtest", origin, "refs/heads/missing"); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("ResolveRevision(refs/heads/missing) = %v, want ErrVersionNotFound", err)
	}

	// 2. OriginPath accepts relative directory inputs (`.`, `services/ledger`).
	repoDir := t.TempDir()
	if _, err := git.Init(ctx, repoDir, git.InitOptions{}); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(repoDir, "services", "ledger")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = https://github.com/acme/relpath.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	gotRoot, err := OriginPath(ctx, ".", func(string) string { return "" })
	if err != nil || gotRoot != "github.com/acme/relpath" {
		t.Fatalf("OriginPath('.') = (%q, %v), want github.com/acme/relpath", gotRoot, err)
	}
	gotSub, err := OriginPath(ctx, filepath.Join("services", "ledger"), func(string) string { return "" })
	if err != nil || gotSub != "github.com/acme/relpath/services/ledger" {
		t.Fatalf("OriginPath('services/ledger') = (%q, %v), want github.com/acme/relpath/services/ledger", gotSub, err)
	}
	if strings.Contains(ErrNoModulePath.Error(), "--module") {
		t.Fatalf("ErrNoModulePath must be command-neutral, got %q", ErrNoModulePath.Error())
	}

	// 3. ResolveQuery fails closed on HTTP 200 malformed `.info` JSON rather than falling through to proxy2.
	proxy2Hit := false
	badProxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{corrupt-json"))
	}))
	t.Cleanup(badProxy.Close)
	backupProxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy2Hit = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Version":"v1.0.0","Time":"2026-02-01T00:00:00Z"}`))
	}))
	t.Cleanup(backupProxy.Close)
	pool := x509.NewCertPool()
	pool.AddCert(badProxy.Certificate())
	pool.AddCert(backupProxy.Certificate())
	cache, err := NewCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sources, err := ParseProxyList(badProxy.URL + "," + backupProxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := NewClient(ClientOptions{
		Cache:        cache,
		ProxySources: sources,
		HTTPClient:   &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ResolveQuery(ctx, "github.com/acme/mod", "main"); err == nil {
		t.Fatal("ResolveQuery must fail closed on HTTP 200 malformed .info JSON")
	}
	if proxy2Hit {
		t.Fatal("ResolveQuery must NOT fall through to backup proxy on HTTP 200 malformed .info JSON")
	}

	// 4. EvidenceStore.Save self-heals corrupt cached JSON while still failing on symlinks.
	evStore := NewEvidenceStore(t.TempDir())
	dig := "sha256:" + strings.Repeat("a", 64)
	evPath, err := evStore.pathForDigest(dig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(evPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evPath, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, lErr := evStore.Load(dig); !errors.Is(lErr, ErrPluginVerify) {
		t.Fatalf("Load(corrupt) = %v, want ErrPluginVerify", lErr)
	}
	freshCarrier := ocifs.Carrier{
		Kind:       ocifs.CarrierSigstoreBundle,
		Where:      "referrer",
		BundleJSON: []byte(`{"mediaType":"application/vnd.dev.sigstore.bundle+json;version=0.3"}`),
	}
	if err := evStore.Save(dig, []ocifs.Carrier{freshCarrier}); err != nil {
		t.Fatalf("Save over corrupt evidence should self-heal, got %v", err)
	}
	loaded, ok, err := evStore.Load(dig)
	if err != nil || !ok || len(loaded) != 1 || string(loaded[0].BundleJSON) != string(freshCarrier.BundleJSON) {
		t.Fatalf("Load after self-heal = (%+v, %v, %v)", loaded, ok, err)
	}
	if runtime.GOOS != "windows" {
		symDig := "sha256:" + strings.Repeat("e", 64)
		symPath, err := evStore.pathForDigest(symDig)
		if err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(t.TempDir(), "sentinel.txt")
		if err := os.WriteFile(targetFile, []byte("untouched"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetFile, symPath); err != nil {
			t.Fatal(err)
		}
		if err := evStore.Save(symDig, []ocifs.Carrier{freshCarrier}); !errors.Is(err, ErrPluginVerify) {
			t.Fatalf("Save over symlinked evidence = %v, want ErrPluginVerify", err)
		}
		if got, _ := os.ReadFile(targetFile); string(got) != "untouched" {
			t.Fatalf("Save modified symlink target: %q", got)
		}
	}

	// 5. VerifyLockedModulePin and VerifyLockedPluginPin include `pb dep update <target>` hint on ErrNoDowngrade.
	modPin := config.ModulePin{
		Path:    "custom.example.com/acme/api",
		Version: "v1.0.0",
		Digest:  "h1:" + base64.StdEncoding.EncodeToString(make([]byte, 32)),
		Provenance: config.ProvenanceRecord{
			Type:         config.ProvGitPinnedKey,
			ObjectFormat: "sha1",
			Object:       strings.Repeat("b", 40),
			Repo:         "https://custom.example.com/acme/api",
			Key:          &config.KeyRecord{Kind: "ssh", Fingerprint: "SHA256:abc"},
		},
	}
	if err := VerifyLockedModulePin(&config.TrustConfig{Posture: config.PostureAllowUnsigned}, modPin); !errors.Is(err, ErrNoDowngrade) || !strings.Contains(err.Error(), "pb dep update custom.example.com/acme/api@v1.0.0") {
		t.Fatalf("VerifyLockedModulePin ErrNoDowngrade missing remediation hint: %v", err)
	}
	plugPin := config.PluginPin{
		Ref:    "ghcr.io/thirdparty/plugin:v1.0.0",
		Scheme: "oci",
		Digest: dig,
		Provenance: config.ProvenanceRecord{
			Type: config.ProvImagePinnedKey,
			Key:  &config.KeyRecord{Kind: "pkix", Fingerprint: "sha256:" + strings.Repeat("c", 64)},
		},
	}
	if err := VerifyLockedPluginPin(&config.TrustConfig{Posture: config.PostureAllowUnsigned}, plugPin); !errors.Is(err, ErrNoDowngrade) || !strings.Contains(err.Error(), "pb dep update ghcr.io/thirdparty/plugin:v1.0.0") {
		t.Fatalf("VerifyLockedPluginPin ErrNoDowngrade missing remediation hint: %v", err)
	}
}
