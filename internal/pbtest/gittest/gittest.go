// Package gittest provides hermetic Git fixture builders and upload-pack
// servers backed directly by git-go's domain constructors, tree modifiers, and
// in-memory/on-disk stores without importing internal/fetch.
package gittest

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	git "github.com/greatliontech/git-go"
	gitconfig "github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/transport"
)

// T is the minimal test lifecycle interface satisfied by *testing.T, *testing.B,
// testing.TB, *rapid.T, and pbtest.T.
type T interface {
	Cleanup(func())
	Context() context.Context
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
}

func markHelper(tb T) {
	if h, ok := tb.(interface{ Helper() }); ok {
		h.Helper()
	}
}

// DefaultCommitTime is the deterministic default timestamp used when a zero time.Time is supplied.
var DefaultCommitTime = time.Date(2026, 2, 1, 3, 4, 5, 0, time.UTC)

// File describes one regular file, executable, symlink, or gitlink entry in a Git tree.
type File struct {
	Path string
	Mode object.Mode // defaults to object.ModeRegular when zero
	Data []byte
	Link object.ID // used when Mode == object.ModeGitlink
}

// PersistTree builds a nested Git tree hierarchy from files via object.PutPaths and
// persists the root tree along with all unpersisted child trees and blobs into store.
func PersistTree(tb T, store object.Persister, format object.Format, files []File) object.Tree {
	markHelper(tb)
	ctx := context.Background()
	updates := make([]object.PathEntry, 0, len(files))
	for _, f := range files {
		cleanPath := strings.Trim(f.Path, "/")
		baseName := cleanPath
		if idx := strings.LastIndexByte(cleanPath, '/'); idx >= 0 {
			baseName = cleanPath[idx+1:]
		}
		mode := f.Mode
		if mode == 0 {
			mode = object.ModeRegular
		}
		var (
			ent object.Entry
			err error
		)
		if mode == object.ModeGitlink {
			ent, err = object.NewGitlink(format, baseName, f.Link)
			if err != nil {
				tb.Fatalf("gittest.PersistTree: NewGitlink(%s): %v", cleanPath, err)
			}
		} else {
			blob, bErr := object.NewBlob(ctx, format, object.NewBytesContent(f.Data))
			if bErr != nil {
				tb.Fatalf("gittest.PersistTree: NewBlob(%s): %v", cleanPath, bErr)
			}
			ent, err = object.NewEntry(baseName, mode, blob)
			if err != nil {
				tb.Fatalf("gittest.PersistTree: NewEntry(%s): %v", cleanPath, err)
			}
		}
		updates = append(updates, object.PathEntry{Path: cleanPath, Entry: ent})
	}
	tr, err := object.PutPaths(ctx, format, nil, updates...)
	if err != nil {
		tb.Fatalf("gittest.PersistTree: PutPaths: %v", err)
	}
	if err := store.Persist(ctx, tr); err != nil {
		tb.Fatalf("gittest.PersistTree: Persist: %v", err)
	}
	return tr
}

// InitRepoWithOrigin initializes an on-disk Git repository at dir using git.DefaultInitOptions
// (overriding Format when non-unset and writing remote.origin.url via InitialConfig when non-empty)
// and closes the open repository handle cleanly.
func InitRepoWithOrigin(tb T, dir, originURL string, format object.Format) {
	markHelper(tb)
	ctx := context.Background()
	opts := git.DefaultInitOptions()
	if format != object.FormatUnset {
		opts.Format = format
	}
	if originURL != "" {
		key, err := gitconfig.NewKey("remote", "origin", "url")
		if err != nil {
			tb.Fatalf("gittest.InitRepoWithOrigin: NewKey: %v", err)
		}
		opts.InitialConfig = []gitconfig.Entry{{
			Key:   key,
			Value: originURL,
		}}
	}
	repo, err := git.Init(ctx, dir, opts)
	if err != nil {
		tb.Fatalf("gittest.InitRepoWithOrigin: git.Init(%s): %v", dir, err)
	}
	if err := gitdir.Close(repo); err != nil {
		tb.Fatalf("gittest.InitRepoWithOrigin: gitdir.Close(%s): %v", dir, err)
	}
}

// Repo builds real SHA-1 or SHA-256 Git objects in an in-memory objmem.Store and
// serves them through git-go's upload-pack protocol handlers.
type Repo struct {
	format object.Format
	store  *objmem.Store

	mu        sync.Mutex
	refs      map[string]transport.ServedRef
	approvals []transport.UploadApprovalRequest
}

// NewRepo creates an in-memory Git repository with the given object format
// (defaulting to object.SHA1 when FormatUnset).
func NewRepo(tb T, format object.Format) *Repo {
	markHelper(tb)
	if format == object.FormatUnset {
		format = object.SHA1
	}
	st, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		tb.Fatalf("gittest.NewRepo: objmem.New(%v): %v", format, err)
	}
	return &Repo{
		format: format,
		store:  st,
		refs:   make(map[string]transport.ServedRef),
	}
}

// Format returns the repository's Git object hash format.
func (r *Repo) Format() object.Format { return r.format }

// Store returns the underlying in-memory object store.
func (r *Repo) Store() *objmem.Store { return r.store }

// PutBlob creates and persists a blob object containing data.
func (r *Repo) PutBlob(tb T, data []byte) object.Blob {
	markHelper(tb)
	ctx := context.Background()
	b, err := object.NewBlob(ctx, r.format, object.NewBytesContent(data))
	if err != nil {
		tb.Fatalf("gittest.Repo.PutBlob: NewBlob: %v", err)
	}
	if err := r.store.Persist(ctx, b); err != nil {
		tb.Fatalf("gittest.Repo.PutBlob: Persist: %v", err)
	}
	return b
}

// BuildTree builds and persists a nested Git tree from files.
func (r *Repo) BuildTree(tb T, files []File) object.Tree {
	markHelper(tb)
	return PersistTree(tb, r.store, r.format, files)
}

func defaultIdent(name, email string, when time.Time) object.Identity {
	if when.IsZero() {
		when = DefaultCommitTime
	}
	return object.Identity{
		Name:  name,
		Email: email,
		When:  object.RecordedTime{Seconds: when.UTC().Unix()},
	}
}

func (r *Repo) resolveParentCommits(tb T, parentIDs []object.ID) []object.Commit {
	markHelper(tb)
	if len(parentIDs) == 0 {
		return nil
	}
	ctx := context.Background()
	out := make([]object.Commit, 0, len(parentIDs))
	for _, pid := range parentIDs {
		obj, err := r.store.Object(ctx, pid)
		if err != nil {
			tb.Fatalf("gittest.Repo: parent %s not found in store: %v", pid, err)
		}
		cm, ok := obj.(object.Commit)
		if !ok {
			tb.Fatalf("gittest.Repo: parent %s has kind %s, want commit", pid, obj.Kind())
		}
		out = append(out, cm)
	}
	return out
}

// UnsignedCommit constructs an in-memory unsigned Git commit object via object.NewCommit without persisting it.
func (r *Repo) UnsignedCommit(tb T, tree object.Tree, parentIDs []object.ID, when time.Time, msg string) object.Commit {
	markHelper(tb)
	ctx := context.Background()
	cm, err := object.NewCommit(ctx, r.format, object.CommitSpec{
		Tree:      tree,
		Parents:   r.resolveParentCommits(tb, parentIDs),
		Author:    defaultIdent("Test Author", "author@example.com", when),
		Committer: defaultIdent("Test Committer", "committer@example.com", when),
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("gittest.Repo.UnsignedCommit: NewCommit: %v", err)
	}
	return cm
}

// UnsignedCommitBytes constructs an unsigned Git commit via object.NewCommit and returns its canonical raw wire payload.
func (r *Repo) UnsignedCommitBytes(tb T, tree object.Tree, parentIDs []object.ID, when time.Time, msg string) []byte {
	markHelper(tb)
	raw, err := object.ReadAll(context.Background(), r.UnsignedCommit(tb, tree, parentIDs, when, msg))
	if err != nil {
		tb.Fatalf("gittest.Repo.UnsignedCommitBytes: ReadAll: %v", err)
	}
	return raw
}

// PersistUnsignedCommit constructs and persists an unsigned Git commit in the store.
func (r *Repo) PersistUnsignedCommit(tb T, tree object.Tree, parentIDs []object.ID, when time.Time, msg string) object.Commit {
	markHelper(tb)
	cm := r.UnsignedCommit(tb, tree, parentIDs, when, msg)
	if err := r.store.Persist(context.Background(), cm); err != nil {
		tb.Fatalf("gittest.Repo.PersistUnsignedCommit: Persist: %v", err)
	}
	return cm
}

// UnsignedTag constructs an in-memory unsigned Git annotated tag via object.NewTag without persisting it.
func (r *Repo) UnsignedTag(tb T, target object.Object, tagName string, when time.Time, msg string) object.Tag {
	markHelper(tb)
	tagger := defaultIdent("Test Tagger", "tagger@example.com", when)
	tg, err := object.NewTag(context.Background(), r.format, object.TagSpec{
		Target:  target,
		Name:    tagName,
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("gittest.Repo.UnsignedTag: NewTag: %v", err)
	}
	return tg
}

// UnsignedTagBytes constructs an unsigned Git annotated tag via object.NewTag and returns its canonical raw wire payload.
func (r *Repo) UnsignedTagBytes(tb T, target object.Object, tagName string, when time.Time, msg string) []byte {
	markHelper(tb)
	raw, err := object.ReadAll(context.Background(), r.UnsignedTag(tb, target, tagName, when, msg))
	if err != nil {
		tb.Fatalf("gittest.Repo.UnsignedTagBytes: ReadAll: %v", err)
	}
	return raw
}

// PersistUnsignedTag constructs and persists an unsigned Git annotated tag in the store.
func (r *Repo) PersistUnsignedTag(tb T, target object.Object, tagName string, when time.Time, msg string) object.Tag {
	markHelper(tb)
	tg := r.UnsignedTag(tb, target, tagName, when, msg)
	if err := r.store.Persist(context.Background(), tg); err != nil {
		tb.Fatalf("gittest.Repo.PersistUnsignedTag: Persist: %v", err)
	}
	return tg
}

// MustUnsignedCommitBytes constructs canonical unsigned Git commit wire bytes for treeID
// and parentIDs (inferring object.Format from treeID) via object.NewCommit.
func MustUnsignedCommitBytes(treeID object.ID, parentIDs []object.ID, when time.Time, msg string) []byte {
	ctx := context.Background()
	fmtAlg := treeID.Format()
	treeLazy, err := object.NewLazyObject(treeID, object.KindTree, object.NewStringContent(""), nil)
	if err != nil {
		panic("gittest.MustUnsignedCommitBytes: NewLazyObject(tree): " + err.Error())
	}
	parents := make([]object.Commit, 0, len(parentIDs))
	for _, pid := range parentIDs {
		pLazy, pErr := object.NewLazyObject(pid, object.KindCommit, object.NewStringContent(""), nil)
		if pErr != nil {
			panic("gittest.MustUnsignedCommitBytes: NewLazyObject(parent): " + pErr.Error())
		}
		parents = append(parents, pLazy.(object.Commit))
	}
	cm, err := object.NewCommit(ctx, fmtAlg, object.CommitSpec{
		Tree:      treeLazy.(object.Tree),
		Parents:   parents,
		Author:    defaultIdent("Test Author", "author@example.com", when),
		Committer: defaultIdent("Test Committer", "committer@example.com", when),
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		panic("gittest.MustUnsignedCommitBytes: NewCommit: " + err.Error())
	}
	raw, err := object.ReadAll(ctx, cm)
	if err != nil {
		panic("gittest.MustUnsignedCommitBytes: ReadAll: " + err.Error())
	}
	return raw
}

// MustUnsignedTagBytes constructs canonical unsigned Git annotated tag wire bytes targeting
// targetCommitID (inferring object.Format from targetCommitID) via object.NewTag.
func MustUnsignedTagBytes(targetCommitID object.ID, tagName string, when time.Time, msg string) []byte {
	ctx := context.Background()
	fmtAlg := targetCommitID.Format()
	targetLazy, err := object.NewLazyObject(targetCommitID, object.KindCommit, object.NewStringContent(""), nil)
	if err != nil {
		panic("gittest.MustUnsignedTagBytes: NewLazyObject(target): " + err.Error())
	}
	tagger := defaultIdent("Test Tagger", "tagger@example.com", when)
	tg, err := object.NewTag(ctx, fmtAlg, object.TagSpec{
		Target:  targetLazy,
		Name:    tagName,
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent(msg),
	})
	if err != nil {
		panic("gittest.MustUnsignedTagBytes: NewTag: " + err.Error())
	}
	raw, err := object.ReadAll(ctx, tg)
	if err != nil {
		panic("gittest.MustUnsignedTagBytes: ReadAll: " + err.Error())
	}
	return raw
}

// PersistRawCommit hashes and persists a raw Git commit payload (including signed or adversarial commits).
func (r *Repo) PersistRawCommit(tb T, raw []byte) object.Commit {
	markHelper(tb)
	ctx := context.Background()
	id, err := object.ComputeID(ctx, r.format, object.KindCommit, object.NewBytesContent(raw))
	if err != nil {
		tb.Fatalf("gittest.Repo.PersistRawCommit: ComputeID: %v", err)
	}
	lazy, err := object.NewLazyObject(id, object.KindCommit, object.NewBytesContent(raw), r.store)
	if err != nil {
		tb.Fatalf("gittest.Repo.PersistRawCommit: NewLazyObject: %v", err)
	}
	if err := r.store.Persist(ctx, lazy); err != nil {
		tb.Fatalf("gittest.Repo.PersistRawCommit: Persist: %v", err)
	}
	obj, err := r.store.Object(ctx, id)
	if err != nil {
		tb.Fatalf("gittest.Repo.PersistRawCommit: Object: %v", err)
	}
	return obj.(object.Commit)
}

// PersistRawTag hashes and persists a raw Git annotated tag payload (including signed or adversarial tags).
func (r *Repo) PersistRawTag(tb T, raw []byte) object.Tag {
	markHelper(tb)
	ctx := context.Background()
	id, err := object.ComputeID(ctx, r.format, object.KindTag, object.NewBytesContent(raw))
	if err != nil {
		tb.Fatalf("gittest.Repo.PersistRawTag: ComputeID: %v", err)
	}
	lazy, err := object.NewLazyObject(id, object.KindTag, object.NewBytesContent(raw), r.store)
	if err != nil {
		tb.Fatalf("gittest.Repo.PersistRawTag: NewLazyObject: %v", err)
	}
	if err := r.store.Persist(ctx, lazy); err != nil {
		tb.Fatalf("gittest.Repo.PersistRawTag: Persist: %v", err)
	}
	obj, err := r.store.Object(ctx, id)
	if err != nil {
		tb.Fatalf("gittest.Repo.PersistRawTag: Object: %v", err)
	}
	return obj.(object.Tag)
}

// SetRef sets an advertised reference in the served view, optionally marking a certified peeled target.
func (r *Repo) SetRef(name string, id object.ID, peeled *object.ID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sr := transport.ServedRef{
		Name: reference.MustNewName(name),
		ID:   id,
	}
	if peeled != nil {
		sr.PeeledID = *peeled
		sr.HasPeeled = true
		sr.PeeledCertified = true
	}
	r.refs[name] = sr
}

// SetSymref sets an advertised symbolic reference (such as HEAD -> refs/heads/main).
func (r *Repo) SetSymref(name string, id object.ID, target string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refs[name] = transport.ServedRef{
		Name:         reference.MustNewName(name),
		ID:           id,
		SymrefTarget: reference.MustNewName(target),
	}
}

// HasRef reports whether name is currently present in the served reference map.
func (r *Repo) HasRef(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.refs[name]
	return ok
}

// DeleteRef removes name from the served reference map.
func (r *Repo) DeleteRef(name string) {
	r.mu.Lock()
	delete(r.refs, name)
	r.mu.Unlock()
}

// ResetApprovals clears recorded upload-pack approval requests.
func (r *Repo) ResetApprovals() {
	r.mu.Lock()
	r.approvals = nil
	r.mu.Unlock()
}

// Approvals returns a snapshot of recorded upload-pack approval requests.
func (r *Repo) Approvals() []transport.UploadApprovalRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.approvals)
}

// ServiceHandler returns a git-go upload-pack transport.ServiceHandler backed by r.
func (r *Repo) ServiceHandler() transport.ServiceHandler {
	return transport.ServiceHandlerFunc(func(ctx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		r.mu.Lock()
		refs := make([]transport.ServedRef, 0, len(r.refs))
		for _, k := range slices.Sorted(maps.Keys(r.refs)) {
			refs = append(refs, r.refs[k])
		}
		r.mu.Unlock()

		view, err := transport.NewServedView(r.format, refs...)
		if err != nil {
			return err
		}
		uopts := transport.DefaultUploadPackOptions()
		uopts.Format = r.format
		uopts.Objects = r.store
		uopts.References = view
		uopts.IDPolicy = transport.IDPolicyWithinView
		uopts.Approver = transport.RequestApproverFunc(func(_ context.Context, areq transport.UploadApprovalRequest) (transport.UploadApprovalDecision, error) {
			r.mu.Lock()
			r.approvals = append(r.approvals, areq)
			r.mu.Unlock()
			return transport.UploadApprovalDecision{Approved: true}, nil
		})
		return transport.NewUploadPackHandler(uopts).ServeGitService(ctx, req, streams)
	})
}

// HTTPHandler returns a Smart HTTP Git handler mounted at basePath.
func (r *Repo) HTTPHandler(basePath string) http.Handler {
	opts := transport.DefaultHTTPServerOptions()
	opts.BasePath = basePath
	opts.SmartHandler = r.ServiceHandler()
	return transport.NewHTTPHandler(opts, nil)
}
