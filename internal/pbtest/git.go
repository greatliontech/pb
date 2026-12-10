package pbtest

import (
	"context"
	"crypto/x509"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"

	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
)

// RepoFile describes one regular file, executable, symlink, or gitlink entry in an in-memory Git tree.
type RepoFile = gittest.File

// InitGitRepoWithOrigin initializes an on-disk Git repository at dir using git.DefaultInitOptions
// (overriding Format when supplied and writing remote.origin.url via InitialConfig when non-empty)
// and closes the open repository handle cleanly.
func InitGitRepoWithOrigin(tb T, dir, originURL string, format ...object.Format) {
	markHelper(tb)
	fmtAlg := object.FormatUnset
	if len(format) > 0 {
		fmtAlg = format[0]
	}
	gittest.InitRepoWithOrigin(tb, dir, originURL, fmtAlg)
}

// GitOrigin hosts a real SHA-1 or SHA-256 Git repository in memory via git-go's
// NewHTTPHandler + NewUploadPackHandler over TLS HTTP, suitable for testing direct VCS
// resolution, pseudo-versions, monorepo tag layouts, and signed commits/tags.
type GitOrigin struct {
	repo *gittest.Repo
	srv  *httptest.Server

	mu       sync.Mutex
	repoPath string // optional explicit `<owner>/<repo>` path; when empty, matches `>= 2` path segments
}

// NewGitOrigin creates an in-memory Git origin with the given object format
// (defaults to object.SHA1 when FormatUnset) and starts its TLS HTTP server.
func NewGitOrigin(tb T, format object.Format) *GitOrigin {
	markHelper(tb)
	g := &GitOrigin{
		repo: gittest.NewRepo(tb, format),
	}
	gitHandler := g.repo.HTTPHandler("/repo.git")

	g.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var svcSuffix, rawPrefix string
		switch {
		case strings.HasSuffix(r.URL.Path, "/info/refs"):
			svcSuffix = "/info/refs"
			rawPrefix = strings.TrimSuffix(r.URL.Path, "/info/refs")
		case strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
			svcSuffix = "/git-upload-pack"
			rawPrefix = strings.TrimSuffix(r.URL.Path, "/git-upload-pack")
		default:
			http.NotFound(w, r)
			return
		}
		cleanPrefix := strings.TrimSuffix(strings.Trim(rawPrefix, "/"), ".git")
		g.mu.Lock()
		wantRepo := g.repoPath
		g.mu.Unlock()

		matched := cleanPrefix == "repo"
		if !matched {
			if wantRepo != "" {
				matched = cleanPrefix == wantRepo
			} else {
				// Default forge layout (`<owner>/<repo>`): reject 1-segment `<owner>` prefix probes
				// so `fetch`'s increasing-prefix `ls-remote` origin discovery selects `<owner>/<repo>`.
				matched = strings.Count(cleanPrefix, "/") >= 1
			}
		}
		if !matched {
			http.NotFound(w, r)
			return
		}
		clone := r.Clone(r.Context())
		clone.URL.Path = "/repo.git" + svcSuffix
		gitHandler.ServeHTTP(w, clone)
	}))
	tb.Cleanup(g.srv.Close)
	return g
}

// Repo returns the underlying gittest.Repo.
func (g *GitOrigin) Repo() *gittest.Repo {
	return g.repo
}

// SetRepoPath configures the exact `<owner>/<repo>` path answered by `ls-remote` / `upload-pack`
// (for example `"acme/mono"` when testing monorepo subpath modules like `example.com/acme/mono/sub/v1`).
func (g *GitOrigin) SetRepoPath(repoPath string) {
	g.mu.Lock()
	g.repoPath = strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git")
	g.mu.Unlock()
}

// URL returns the base HTTPS URL of the Git origin.
func (g *GitOrigin) URL() string {
	return g.srv.URL
}

// RepoURL returns `<URL>/repo.git`.
func (g *GitOrigin) RepoURL() string {
	return g.srv.URL + "/repo.git"
}

// HTTPClient returns an *http.Client trusting the Git origin's self-signed TLS certificate.
func (g *GitOrigin) HTTPClient() *http.Client {
	return g.srv.Client()
}

// DirectClientOptions returns *fetch.ClientOptions configured for hermetic `direct`
// VCS resolution against g without outbound network I/O.
func (g *GitOrigin) DirectClientOptions(tb T) *fetch.ClientOptions {
	markHelper(tb)
	srcs, err := fetch.ParseProxyList("direct")
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.DirectClientOptions: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(g.srv.Certificate())
	direct := fetch.NewDirectGitSource(fetch.DirectGitOptions{
		RootCAs: pool,
		HTTPSDialURLMapper: func(orig fetch.Origin) string {
			return g.srv.URL + "/" + orig.DialRepoPath
		},
	})
	return &fetch.ClientOptions{
		ProxySources:  srcs,
		HTTPClient:    g.srv.Client(),
		RootCAs:       pool,
		Direct:        direct,
		MetaURLMapper: func(string) string { return "" },
	}
}

// MultiGitDirectClientOptions returns *fetch.ClientOptions routing direct VCS
// resolution across multiple in-memory GitOrigins keyed by `<owner>/<repo>`.
func MultiGitDirectClientOptions(tb T, byRepoPath map[string]*GitOrigin) *fetch.ClientOptions {
	markHelper(tb)
	srcs, err := fetch.ParseProxyList("direct")
	if err != nil {
		tb.Fatalf("pbtest.MultiGitDirectClientOptions: %v", err)
	}
	pool := x509.NewCertPool()
	norm := make(map[string]*GitOrigin, len(byRepoPath))
	var fallback *GitOrigin
	for _, k := range slices.Sorted(maps.Keys(byRepoPath)) {
		g := byRepoPath[k]
		pool.AddCert(g.srv.Certificate())
		clean := strings.TrimSuffix(strings.Trim(k, "/"), ".git")
		norm[clean] = g
		if fallback == nil {
			fallback = g
		}
	}
	direct := fetch.NewDirectGitSource(fetch.DirectGitOptions{
		RootCAs: pool,
		HTTPSDialURLMapper: func(orig fetch.Origin) string {
			clean := strings.TrimSuffix(strings.Trim(orig.RepoPath, "/"), ".git")
			if g, ok := norm[clean]; ok {
				return g.srv.URL + "/" + orig.DialRepoPath
			}
			if fallback != nil {
				return fallback.srv.URL + "/" + orig.DialRepoPath
			}
			return orig.HTTPSDialURL
		},
	})
	return &fetch.ClientOptions{
		ProxySources:  srcs,
		RootCAs:       pool,
		Direct:        direct,
		MetaURLMapper: func(string) string { return "" },
	}
}

// Approvals returns a snapshot of recorded upload-pack approval requests.
func (g *GitOrigin) Approvals() []transport.UploadApprovalRequest {
	return g.repo.Approvals()
}

// ResetApprovals clears recorded upload-pack approval requests.
func (g *GitOrigin) ResetApprovals() {
	g.repo.ResetApprovals()
}

// Commit builds a tree from files, persists an unsigned Git commit with parents, and returns its ID.
func (g *GitOrigin) Commit(tb T, parents []object.ID, message string, when time.Time, files map[string]string, extra ...RepoFile) object.ID {
	markHelper(tb)
	entries := make([]RepoFile, 0, len(files)+len(extra))
	for _, p := range slices.Sorted(maps.Keys(files)) {
		entries = append(entries, RepoFile{
			Path: p,
			Mode: object.ModeRegular,
			Data: []byte(files[p]),
		})
	}
	entries = append(entries, extra...)
	tree := g.repo.BuildTree(tb, entries)
	return g.repo.PersistUnsignedCommit(tb, tree, parents, when, message).ID()
}

// PersistRawCommit hashes and persists a raw Git commit payload (including signed commits).
func (g *GitOrigin) PersistRawCommit(tb T, raw []byte) object.Commit {
	markHelper(tb)
	return g.repo.PersistRawCommit(tb, raw)
}

// PersistRawTag hashes and persists a raw Git annotated tag payload (including signed tags).
func (g *GitOrigin) PersistRawTag(tb T, raw []byte) object.Tag {
	markHelper(tb)
	return g.repo.PersistRawTag(tb, raw)
}

// SetBranch sets `refs/heads/<branch>` (and `HEAD` if not yet set) to commitID.
func (g *GitOrigin) SetBranch(branch string, commitID object.ID) {
	refName := "refs/heads/" + strings.TrimPrefix(branch, "refs/heads/")
	g.repo.SetRef(refName, commitID, nil)
	if !g.repo.HasRef("HEAD") {
		g.repo.SetSymref("HEAD", commitID, refName)
	}
}

// Tag sets lightweight tag `refs/tags/<tagName>` to commitID.
func (g *GitOrigin) Tag(tagName string, commitID object.ID) {
	refName := "refs/tags/" + strings.TrimPrefix(tagName, "refs/tags/")
	g.repo.SetRef(refName, commitID, nil)
}

// AnnotatedTag creates and persists an unsigned annotated tag object pointing at commitID and sets `refs/tags/<tagName>`.
func (g *GitOrigin) AnnotatedTag(tb T, tagName string, commitID object.ID, message string, when time.Time) object.ID {
	markHelper(tb)
	target, err := g.repo.Store().Object(context.Background(), commitID)
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.AnnotatedTag: Object(%s): %v", commitID, err)
	}
	cleanTag := strings.TrimPrefix(tagName, "refs/tags/")
	tg := g.repo.PersistUnsignedTag(tb, target, cleanTag, when, message)
	g.repo.SetRef("refs/tags/"+cleanTag, tg.ID(), &commitID)
	return tg.ID()
}
