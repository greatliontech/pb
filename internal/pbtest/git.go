package pbtest

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/transport"

	"github.com/greatliontech/pb/internal/fetch"
)

// RepoFile describes one regular file, executable, symlink, or gitlink entry in an in-memory Git tree.
type RepoFile struct {
	Path string
	Mode object.Mode // defaults to object.ModeRegular when zero
	Data []byte
	Link object.ID // used when Mode == object.ModeGitlink
}

// GitOrigin hosts a real SHA-1 or SHA-256 Git repository in memory via git-go's
// NewHTTPHandler + NewUploadPackHandler over TLS HTTP (`BasePath: "/"` so any
// `<URL>/<repo>.git` path serves the repository), suitable for testing direct VCS
// resolution, pseudo-versions, monorepo tag layouts, and signed commits/tags.
type GitOrigin struct {
	format object.Format
	store  *objmem.Store
	srv    *httptest.Server

	mu        sync.Mutex
	repoPath  string // optional explicit `<owner>/<repo>` path; when empty, matches `>= 2` path segments
	refs      map[string]transport.ServedRef
	approvals []transport.UploadApprovalRequest
}

// NewGitOrigin creates an in-memory Git origin with the given object format
// (defaults to object.SHA1 when FormatUnset) and starts its TLS HTTP server.
func NewGitOrigin(tb T, format object.Format) *GitOrigin {
	markHelper(tb)
	if format == object.FormatUnset {
		format = object.SHA1
	}
	g := &GitOrigin{
		format: format,
		store:  objmem.NewStore(format),
		refs:   make(map[string]transport.ServedRef),
	}
	opts := transport.DefaultHTTPServerOptions()
	opts.BasePath = "/repo.git"
	opts.SmartHandler = g.serviceHandler()
	gitHandler := transport.NewHTTPHandler(opts, nil)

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
				// so `fetch.DiscoverOrigin`'s increasing-prefix `ls-remote` selects `<owner>/<repo>`.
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

// Approvals returns a snapshot of recorded upload-pack approval requests.
func (g *GitOrigin) Approvals() []transport.UploadApprovalRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.approvals)
}

// Commit builds a tree from files, persists an unsigned Git commit with parents, and returns its ID.
func (g *GitOrigin) Commit(tb T, parents []object.ID, message string, when time.Time, files map[string]string, extra ...RepoFile) object.ID {
	markHelper(tb)
	var entries []RepoFile
	for _, p := range slices.Sorted(maps.Keys(files)) {
		entries = append(entries, RepoFile{
			Path: p,
			Mode: object.ModeRegular,
			Data: []byte(files[p]),
		})
	}
	entries = append(entries, extra...)
	tree := g.buildTree(tb, entries)
	if when.IsZero() {
		when = DefaultCommitTime
	}
	raw := formatUnsignedCommitPayload(tree.ID(), parents, when, message)
	return g.PersistRawCommit(tb, raw).ID()
}

// PersistRawCommit hashes and persists a raw Git commit payload (including signed commits).
func (g *GitOrigin) PersistRawCommit(tb T, raw []byte) object.Commit {
	markHelper(tb)
	ctx := context.Background()
	id, err := object.HashObject(ctx, g.format, object.KindCommit, int64(len(raw)), bytes.NewReader(raw))
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawCommit: HashObject: %v", err)
	}
	lazy, err := object.NewLazyObject(id, object.KindCommit, object.NewBytesContent(raw), g.store)
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawCommit: NewLazyObject: %v", err)
	}
	if err := g.store.Persist(ctx, lazy); err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawCommit: Persist: %v", err)
	}
	obj, err := g.store.Object(ctx, id)
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawCommit: Object: %v", err)
	}
	return obj.(object.Commit)
}

// PersistRawTag hashes and persists a raw Git annotated tag payload (including signed tags).
func (g *GitOrigin) PersistRawTag(tb T, raw []byte) object.Tag {
	markHelper(tb)
	ctx := context.Background()
	id, err := object.HashObject(ctx, g.format, object.KindTag, int64(len(raw)), bytes.NewReader(raw))
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawTag: HashObject: %v", err)
	}
	lazy, err := object.NewLazyObject(id, object.KindTag, object.NewBytesContent(raw), g.store)
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawTag: NewLazyObject: %v", err)
	}
	if err := g.store.Persist(ctx, lazy); err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawTag: Persist: %v", err)
	}
	obj, err := g.store.Object(ctx, id)
	if err != nil {
		tb.Fatalf("pbtest.GitOrigin.PersistRawTag: Object: %v", err)
	}
	return obj.(object.Tag)
}

// SetBranch sets `refs/heads/<branch>` (and `HEAD` if not yet set) to commitID.
func (g *GitOrigin) SetBranch(branch string, commitID object.ID) {
	refName := "refs/heads/" + strings.TrimPrefix(branch, "refs/heads/")
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refs[refName] = transport.ServedRef{
		Name: reference.MustNewName(refName),
		ID:   commitID,
	}
	if _, hasHead := g.refs["HEAD"]; !hasHead {
		g.refs["HEAD"] = transport.ServedRef{
			Name:         reference.MustNewName("HEAD"),
			ID:           commitID,
			SymrefTarget: reference.MustNewName(refName),
		}
	}
}

// Tag sets lightweight tag `refs/tags/<tagName>` to commitID.
func (g *GitOrigin) Tag(tagName string, commitID object.ID) {
	refName := "refs/tags/" + strings.TrimPrefix(tagName, "refs/tags/")
	g.mu.Lock()
	g.refs[refName] = transport.ServedRef{
		Name: reference.MustNewName(refName),
		ID:   commitID,
	}
	g.mu.Unlock()
}

// AnnotatedTag creates and persists an unsigned annotated tag object pointing at commitID and sets `refs/tags/<tagName>`.
func (g *GitOrigin) AnnotatedTag(tb T, tagName string, commitID object.ID, message string, when time.Time) object.ID {
	markHelper(tb)
	if when.IsZero() {
		when = DefaultCommitTime
	}
	cleanTag := strings.TrimPrefix(tagName, "refs/tags/")
	raw := formatUnsignedTagPayload(commitID, cleanTag, when, message)
	tg := g.PersistRawTag(tb, raw)
	refName := "refs/tags/" + cleanTag
	g.mu.Lock()
	g.refs[refName] = transport.ServedRef{
		Name:            reference.MustNewName(refName),
		ID:              tg.ID(),
		PeeledID:        commitID,
		HasPeeled:       true,
		PeeledCertified: true,
	}
	g.mu.Unlock()
	return tg.ID()
}

func formatUnsignedCommitPayload(treeID object.ID, parents []object.ID, when time.Time, msg string) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "tree %s\n", treeID)
	for _, p := range parents {
		fmt.Fprintf(&buf, "parent %s\n", p)
	}
	sec := when.UTC().Unix()
	fmt.Fprintf(&buf, "author pbtest <pbtest@example.com> %d +0000\n", sec)
	fmt.Fprintf(&buf, "committer pbtest <pbtest@example.com> %d +0000\n\n%s", sec, msg)
	return buf.Bytes()
}

func formatUnsignedTagPayload(targetCommitID object.ID, tagName string, when time.Time, msg string) []byte {
	var buf bytes.Buffer
	sec := when.UTC().Unix()
	fmt.Fprintf(&buf, "object %s\ntype commit\ntag %s\ntagger pbtest <pbtest@example.com> %d +0000\n\n%s",
		targetCommitID, tagName, sec, msg)
	return buf.Bytes()
}

func (g *GitOrigin) buildTree(tb T, files []RepoFile) object.Tree {
	ctx := context.Background()
	type dirNode struct {
		files map[string]RepoFile
		dirs  map[string]*dirNode
	}
	newNode := func() *dirNode {
		return &dirNode{
			files: make(map[string]RepoFile),
			dirs:  make(map[string]*dirNode),
		}
	}
	root := newNode()
	for _, f := range files {
		segs := strings.Split(strings.Trim(f.Path, "/"), "/")
		cur := root
		for _, d := range segs[:len(segs)-1] {
			next, ok := cur.dirs[d]
			if !ok {
				next = newNode()
				cur.dirs[d] = next
			}
			cur = next
		}
		cur.files[segs[len(segs)-1]] = f
	}

	var persistNode func(n *dirNode) object.Tree
	persistNode = func(n *dirNode) object.Tree {
		var entries []object.Entry
		for name, child := range n.dirs {
			sub := persistNode(child)
			ent, err := object.NewEntry(name, object.ModeDir, sub)
			if err != nil {
				tb.Fatalf("pbtest.GitOrigin.buildTree: NewEntry(dir %s): %v", name, err)
			}
			entries = append(entries, ent)
		}
		for name, f := range n.files {
			mode := f.Mode
			if mode == 0 {
				mode = object.ModeRegular
			}
			if mode == object.ModeGitlink {
				ent, err := object.NewGitlink(g.format, name, f.Link)
				if err != nil {
					tb.Fatalf("pbtest.GitOrigin.buildTree: NewGitlink(%s): %v", name, err)
				}
				entries = append(entries, ent)
				continue
			}
			blob, bErr := object.NewBlob(ctx, g.format, object.NewBytesContent(f.Data))
			if bErr != nil {
				tb.Fatalf("pbtest.GitOrigin.buildTree: NewBlob(%s): %v", name, bErr)
			}
			if pErr := g.store.Persist(ctx, blob); pErr != nil {
				tb.Fatalf("pbtest.GitOrigin.buildTree: Persist(blob %s): %v", name, pErr)
			}
			ent, err := object.NewEntry(name, mode, blob)
			if err != nil {
				tb.Fatalf("pbtest.GitOrigin.buildTree: NewEntry(file %s): %v", name, err)
			}
			entries = append(entries, ent)
		}
		tr, err := object.NewTree(ctx, g.format, entries)
		if err != nil {
			tb.Fatalf("pbtest.GitOrigin.buildTree: NewTree: %v", err)
		}
		if err := g.store.Persist(ctx, tr); err != nil {
			tb.Fatalf("pbtest.GitOrigin.buildTree: Persist(tree): %v", err)
		}
		return tr
	}
	return persistNode(root)
}

func (g *GitOrigin) serviceHandler() transport.ServiceHandler {
	return transport.ServiceHandlerFunc(func(ctx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		g.mu.Lock()
		refs := make([]transport.ServedRef, 0, len(g.refs))
		for _, k := range slices.Sorted(maps.Keys(g.refs)) {
			refs = append(refs, g.refs[k])
		}
		g.mu.Unlock()

		view, err := transport.NewServedView(g.format, refs...)
		if err != nil {
			return err
		}
		uopts := transport.DefaultUploadPackOptions()
		uopts.Format = g.format
		uopts.Objects = g.store
		uopts.References = view
		uopts.IDPolicy = transport.IDPolicyWithinView
		uopts.Approver = transport.RequestApproverFunc(func(_ context.Context, areq transport.UploadApprovalRequest) (transport.UploadApprovalDecision, error) {
			g.mu.Lock()
			g.approvals = append(g.approvals, areq)
			g.mu.Unlock()
			return transport.UploadApprovalDecision{Approved: true}, nil
		})
		return transport.NewUploadPackHandler(uopts).ServeGitService(ctx, req, streams)
	})
}
