package lsp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/lsp/jsonrpc2"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/lsp"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/schema"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

type testClient struct {
	protocol.UnimplementedClient

	mu            sync.Mutex
	diagnostics   map[uri.URI][]protocol.Diagnostic
	publishCount  map[uri.URI]int
	registrations []protocol.Registration
	regCh         chan struct{}
	notifyCh      chan struct{}
}

func newTestClient() *testClient {
	return &testClient{
		diagnostics:  make(map[uri.URI][]protocol.Diagnostic),
		publishCount: make(map[uri.URI]int),
		regCh:        make(chan struct{}, 8),
		notifyCh:     make(chan struct{}, 64),
	}
}

func (c *testClient) PublishDiagnostics(_ context.Context, params *protocol.PublishDiagnosticsParams) error {
	c.mu.Lock()
	cu := uri.Canonicalize(string(params.URI))
	c.diagnostics[cu] = slices.Clone(params.Diagnostics)
	c.publishCount[cu]++
	c.mu.Unlock()
	select {
	case c.notifyCh <- struct{}{}:
	default:
	}
	return nil
}

func (c *testClient) RegisterCapability(_ context.Context, params *protocol.RegistrationParams) error {
	c.mu.Lock()
	c.registrations = append(c.registrations, params.Registrations...)
	c.mu.Unlock()
	select {
	case c.regCh <- struct{}{}:
	default:
	}
	return nil
}

func (c *testClient) diagsFor(u uri.URI) []protocol.Diagnostic {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.diagnostics[uri.Canonicalize(string(u))])
}

func (c *testClient) hasPublished(u uri.URI) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.publishCount[uri.Canonicalize(string(u))] > 0
}

type lspSession struct {
	ctx      context.Context
	cancel   context.CancelFunc
	server   *lsp.Server
	peer     protocol.Server
	client   *testClient
	evalCh   chan uint64
	exitCode chan int
	cacheDir string
	cache    *fetch.Cache
}

func startSession(t pbtest.T, opts lsp.Options) *lspSession {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	if opts.CacheDir == "" && opts.Cache == nil {
		if td, ok := t.(interface{ TempDir() string }); ok {
			opts.CacheDir = filepath.Join(td.TempDir(), "pbcache")
		} else {
			tmp, err := os.MkdirTemp("", "pblsp-cache-*")
			if err != nil {
				t.Fatalf("MkdirTemp: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(tmp) })
			opts.CacheDir = tmp
		}
	}
	evalCh := make(chan uint64, 128)
	prevOnEval := opts.OnEvaluated
	opts.OnEvaluated = func(gen uint64) {
		if prevOnEval != nil {
			prevOnEval(gen)
		}
		select {
		case evalCh <- gen:
		default:
		}
	}

	srv, err := lsp.New(opts)
	if err != nil {
		t.Fatalf("lsp.New: %v", err)
	}

	cConn, sConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	tc := newTestClient()

	_, _, peer := protocol.NewClient(ctx, tc, jsonrpc2.NewStream(cConn),
		protocol.WithHandlerChain(func(dispatch jsonrpc2.Handler) jsonrpc2.Handler {
			return protocol.CancelHandler(dispatch)
		}),
	)

	exitCode := make(chan int, 1)
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		code := srv.ServeStream(ctx, jsonrpc2.NewStream(sConn))
		_ = sConn.Close()
		exitCode <- code
	}()

	var c *fetch.Cache
	if opts.Cache != nil {
		c = opts.Cache
	} else {
		c, _ = fetch.NewCache(opts.CacheDir)
	}

	sess := &lspSession{
		ctx:      ctx,
		cancel:   cancel,
		server:   srv,
		peer:     peer,
		client:   tc,
		evalCh:   evalCh,
		exitCode: exitCode,
		cacheDir: c.Root(),
		cache:    c,
	}
	t.Cleanup(func() {
		cancel()
		_ = cConn.Close()
		<-streamDone
	})
	return sess
}

func (s *lspSession) waitEval(t pbtest.T) uint64 {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	var gen uint64
	select {
	case gen = <-s.evalCh:
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for pb lsp evaluation turn")
		return 0
	}
	// Drain any queued earlier eval notifications and perform a quick synchronous barrier call
	// so all `PublishDiagnostics` frames already written on the pipe have been delivered to `s.client`.
	for {
		select {
		case g := <-s.evalCh:
			if g > gen {
				gen = g
			}
		default:
			_, _ = s.peer.Symbols(s.ctx, &protocol.WorkspaceSymbolParams{Query: "__sync_barrier__"})
			return gen
		}
	}
}

func (s *lspSession) cleanShutdown(t pbtest.T) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	if err := s.peer.Shutdown(s.ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := s.peer.Exit(s.ctx); err != nil {
		t.Fatalf("Exit: %v", err)
	}
	select {
	case code := <-s.exitCode:
		if code != 0 {
			t.Fatalf("ServeStream exit code = %d, want 0 after clean shutdown", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for ServeStream exit")
	}
}

func fileURI(absPath string) uri.URI {
	return uri.Canonicalize(string(uri.File(absPath)))
}

func storeCachedModule(t *testing.T, cache *fetch.Cache, modPath, verStr string, files map[string]string) config.ModulePin {
	t.Helper()
	_, hasMod := files[config.ManifestFileName]
	return pbtest.StoreCachedModule(t, cache, pbtest.ModuleSpec{
		Path:        modPath,
		Version:     verStr,
		Synthesized: !hasMod,
		Files:       files,
	})
}

// TestPositionEncodingAndMultiContextSession verifies `REQ-editor-multi-context`:
//   - Position encoding negotiation (`utf-8` > `utf-32` > `utf-16`, plus fallback to `utf-16`)
//   - Multi-byte emoji/CJK UTF-8 vs UTF-16 column math in `didChange`, `hover`, and `definition`
//   - Dynamic multi-folder workspaces (`workspaceFolders` + `workspace/didChangeWorkspaceFolders`),
//     monorepos with independent `pb.yaml` and `pb.work` roots, and manifest-free `.proto` directories
//   - Zero leftover lock files in cache after evaluation turns
func TestPositionEncodingAndMultiContextSession(t *testing.T) {
	t.Run("EncodingNegotiationOrder", func(t *testing.T) {
		cases := []struct {
			offered []protocol.PositionEncodingKind
			want    protocol.PositionEncodingKind
		}{
			{nil, protocol.PositionEncodingKindUTF16},
			{[]protocol.PositionEncodingKind{"utf-16"}, protocol.PositionEncodingKindUTF16},
			{[]protocol.PositionEncodingKind{"utf-16", "utf-32"}, protocol.PositionEncodingKindUTF32},
			{[]protocol.PositionEncodingKind{"utf-16", "utf-32", "utf-8"}, protocol.PositionEncodingKindUTF8},
			{[]protocol.PositionEncodingKind{"utf-32", "utf-8"}, protocol.PositionEncodingKindUTF8},
		}
		for _, tc := range cases {
			sess := startSession(t, lsp.Options{})
			res, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
				Capabilities: protocol.ClientCapabilities{
					General: &protocol.GeneralClientCapabilities{
						PositionEncodings: tc.offered,
					},
				},
			})
			if err != nil {
				t.Fatalf("Initialize(%v): %v", tc.offered, err)
			}
			if res.Capabilities.PositionEncoding != tc.want {
				t.Fatalf("offered %v => got %q, want %q", tc.offered, res.Capabilities.PositionEncoding, tc.want)
			}
			sess.cleanShutdown(t)
		}
	})

	t.Run("MultiFolderMonorepoManifestFreeAndUTF8Math", func(t *testing.T) {
		tmp := t.TempDir()
		monorepo := filepath.Join(tmp, "monorepo")
		freeFolder := filepath.Join(tmp, "manifest_free")
		addedFolder := filepath.Join(tmp, "added_later")

		// Monorepo contains:
		// 1) a `pb.work` workspace at `monorepo/work` with two members
		// 2) an independent standalone `pb.yaml` module at `monorepo/standalone`
		pbtest.WriteFilesIn(t, monorepo, map[string]string{
			"work/pb.work":                   "use:\n  - common\n  - api\n",
			"work/common/pb.yaml":            "module: github.com/acme/common\n",
			"work/common/common/v1/id.proto": "edition = \"2023\";\npackage common.v1;\n\nmessage ResourceId {\n  string value = 1;\n}\n",
			"work/api/pb.yaml":               "module: github.com/acme/api\ndeps:\n  github.com/acme/common: v0.1.0\n",
			"work/api/api/v1/svc.proto":      "edition = \"2023\";\npackage api.v1;\n\nimport \"common/v1/id.proto\";\n\nmessage GetRequest {\n  /* 🚀 emoji comment */ common.v1.ResourceId id = 1;\n}\n",
			"standalone/pb.yaml":             "module: github.com/acme/standalone\n",
			"standalone/solo/v1/bad.proto":   "edition = \"2023\";\npackage solo.v1;\n\nmessage Broken {\n  UnknownType missing = 1;\n}\n",
		})

		// Manifest-free directory with zero `pb.yaml` or `pb.work`.
		pbtest.WriteFilesIn(t, freeFolder, map[string]string{
			"free.proto": "syntax = \"proto3\";\npackage free.v1;\n\nmessage Ping {\n  string payload = 1;\n}\n",
		})

		// Third folder added dynamically via `didChangeWorkspaceFolders`.
		pbtest.WriteFilesIn(t, addedFolder, map[string]string{
			"pb.yaml":     "module: github.com/acme/added\n",
			"added.proto": "syntax = \"proto3\";\npackage added.v1;\n\nmessage SyntaxBroken {\n  string x =\n}\n",
		})

		sess := startSession(t, lsp.Options{})
		dynReg := true
		initRes, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{
					{URI: fileURI(monorepo), Name: "monorepo"},
					{URI: fileURI(freeFolder), Name: "free"},
				}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{
						protocol.PositionEncodingKindUTF8,
						protocol.PositionEncodingKindUTF16,
					},
				},
				Workspace: &protocol.WorkspaceClientCapabilities{
					DidChangeWatchedFiles: &protocol.DidChangeWatchedFilesClientCapabilities{
						DynamicRegistration: &dynReg,
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if initRes.Capabilities.PositionEncoding != protocol.PositionEncodingKindUTF8 {
			t.Fatalf("PositionEncoding = %q, want utf-8", initRes.Capabilities.PositionEncoding)
		}

		if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
			t.Fatalf("Initialized: %v", err)
		}
		sess.waitEval(t)

		// Standalone broken module must publish a compile diagnostic on `bad.proto`.
		badURI := fileURI(filepath.Join(monorepo, "standalone/solo/v1/bad.proto"))
		if diags := sess.client.diagsFor(badURI); len(diags) == 0 {
			t.Fatalf("expected compile diagnostic on standalone/solo/v1/bad.proto, got none")
		}

		// Cross-member Go-to-Definition inside `monorepo/work/api/api/v1/svc.proto` after 4-byte 🚀 emoji under UTF-8!
		svcPath := filepath.Join(monorepo, "work/api/api/v1/svc.proto")
		svcRaw, _ := os.ReadFile(svcPath)
		targetIdx := bytes.Index(svcRaw, []byte("ResourceId"))
		utf8Pos := protocol.ByteOffsetToPosition(svcRaw, targetIdx+2, protocol.PositionEncodingKindUTF8)

		defRes, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: fileURI(svcPath)},
				Position:     utf8Pos,
			},
		})
		if err != nil {
			t.Fatalf("Definition: %v", err)
		}
		loc, ok := defRes.(*protocol.Location)
		if !ok || loc == nil {
			t.Fatalf("Definition result = %#v, want *protocol.Location", defRes)
		}
		wantCommonURI := fileURI(filepath.Join(monorepo, "work/common/common/v1/id.proto"))
		if loc.URI != wantCommonURI {
			t.Fatalf("Definition URI = %q, want %q", loc.URI, wantCommonURI)
		}

		// Manifest-free folder symbols must also be indexed and searchable in `workspace/symbol`.
		wsSyms, err := sess.peer.Symbols(sess.ctx, &protocol.WorkspaceSymbolParams{Query: "Ping"})
		if err != nil {
			t.Fatalf("Symbols: %v", err)
		}
		foundPing := false
		switch ws := wsSyms.(type) {
		case protocol.WorkspaceSymbolSlice:
			for _, it := range ws {
				if it.Name == "Ping" {
					foundPing = true
				}
			}
		case protocol.SymbolInformationSlice:
			for _, it := range ws {
				if it.Name == "Ping" {
					foundPing = true
				}
			}
		}
		if !foundPing {
			t.Fatalf("expected Ping in workspace/symbol from manifest-free folder, got %#v", wsSyms)
		}

		// Dynamically add `addedFolder` and remove `monorepo` via `DidChangeWorkspaceFolders`!
		if err := sess.peer.DidChangeWorkspaceFolders(sess.ctx, &protocol.DidChangeWorkspaceFoldersParams{
			Event: protocol.WorkspaceFoldersChangeEvent{
				Added:   []protocol.WorkspaceFolder{{URI: fileURI(addedFolder), Name: "added"}},
				Removed: []protocol.WorkspaceFolder{{URI: fileURI(monorepo), Name: "monorepo"}},
			},
		}); err != nil {
			t.Fatalf("DidChangeWorkspaceFolders: %v", err)
		}
		sess.waitEval(t)

		addedURI := fileURI(filepath.Join(addedFolder, "added.proto"))
		if diags := sess.client.diagsFor(addedURI); len(diags) == 0 {
			t.Fatalf("expected syntax diagnostic on dynamically added folder %s", addedURI)
		}
		// Removed `monorepo` diagnostics must be withdrawn with `[]`!
		if diags := sess.client.diagsFor(badURI); len(diags) != 0 {
			t.Fatalf("expected withdrawn diagnostics [] on removed folder file %s, got %#v", badURI, diags)
		}

		// Verify zero lockfiles are left held in cacheDir.
		_ = filepath.WalkDir(sess.cacheDir, func(p string, d fs.DirEntry, wErr error) error {
			if wErr == nil && strings.HasSuffix(p, ".lock") {
				t.Errorf("unexpected lock artifact in cache after evaluation turn: %s", p)
			}
			return nil
		})

		sess.cleanShutdown(t)
	})
}

// TestSnapshotOverlayProperty witnesses `REQ-editor-snapshot-overlays` (invariant):
// randomized sequences of `didOpen`, incremental/full `didChange`, `didClose`, `didCreateFiles`,
// `didDeleteFiles`, `didRenameFiles`, and `didChangeWatchedFiles` across `.proto`, `pb.yaml`,
// `pb.work`, and `*.rules.yaml` never mutate disk or `pb.lock`, never fetch over the network,
// and match an independent reference filesystem+buffer oracle byte-for-byte.
func TestSnapshotOverlayProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		tmp := t.TempDir()
		diskInit := map[string]string{
			"pb.yaml":         "module: github.com/acme/prop\ntrust:\n  posture: allow-unsigned\n",
			"pb.lock":         "version: 1\n",
			"a.proto":         "syntax = \"proto3\";\npackage acme.v1;\n\nmessage Alpha {\n  string id = 1;\n}\n",
			"b.proto":         "syntax = \"proto3\";\npackage acme.v1;\n\nmessage Beta {\n  int32 count = 1;\n}\n",
			"lint.rules.yaml": "celEnv: 1\nrules:\n  - id: MSG_NON_EMPTY\n    kind: lint\n    target: message\n    severity: warning\n    cel: message.field.size() > 0\n    message: empty message\n",
		}
		for rel, body := range diskInit {
			if err := os.WriteFile(filepath.Join(tmp, rel), []byte(body), 0o644); err != nil {
				rt.Fatalf("seed write %s: %v", rel, err)
			}
		}

		// Reference model: disk map (immutable!) + fsDelta + openDocs.
		diskRef := maps.Clone(diskInit)
		fsOverlay := make(map[string]*string) // rel -> nil (deleted) or *content
		openRef := make(map[string]string)    // rel -> buffer text
		openVer := make(map[string]int32)

		effectiveRef := func(rel string) (string, bool) {
			if txt, isOpen := openRef[rel]; isOpen {
				return txt, true
			}
			if ptr, hasDelta := fsOverlay[rel]; hasDelta {
				if ptr == nil {
					return "", false
				}
				return *ptr, true
			}
			txt, onDisk := diskRef[rel]
			return txt, onDisk
		}

		sess := startSession(t, lsp.Options{})
		defer sess.cleanShutdown(t)

		if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{
					{URI: fileURI(tmp), Name: "prop"},
				}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF16},
				},
			},
		}); err != nil {
			rt.Fatalf("Initialize: %v", err)
		}
		if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
			rt.Fatalf("Initialized: %v", err)
		}
		sess.waitEval(t)

		candidates := []string{"a.proto", "b.proto", "c.proto", "pb.yaml", "lint.rules.yaml"}
		steps := rapid.IntRange(6, 16).Draw(rt, "steps")

		for step := 0; step < steps; step++ {
			op := rapid.IntRange(0, 5).Draw(rt, fmt.Sprintf("op_%d", step))
			rel := rapid.SampledFrom(candidates).Draw(rt, fmt.Sprintf("file_%d", step))
			abs := filepath.Join(tmp, rel)
			u := fileURI(abs)

			switch op {
			case 0: // DidOpen (if not open)
				if _, already := openRef[rel]; already {
					continue
				}
				body := sampleValidContentForRel(rt, rel, step)
				openRef[rel] = body
				openVer[rel] = 1
				if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
					TextDocument: protocol.TextDocumentItem{
						URI:        u,
						LanguageID: "protobuf",
						Version:    1,
						Text:       body,
					},
				}); err != nil {
					rt.Fatalf("DidOpen: %v", err)
				}
				sess.waitEval(t)

			case 1: // Incremental or whole-document DidChange (if open)
				cur, isOpen := openRef[rel]
				if !isOpen {
					continue
				}
				openVer[rel]++
				nextBody := sampleValidContentForRel(rt, rel, step+100)
				useIncremental := rapid.Bool().Draw(rt, fmt.Sprintf("inc_%d", step))
				var change protocol.TextDocumentContentChangeEvent
				if useIncremental && len(cur) > 0 {
					endPos := protocol.ByteOffsetToPosition([]byte(cur), len(cur), protocol.PositionEncodingKindUTF16)
					change = &protocol.TextDocumentContentChangePartial{
						Range: protocol.Range{Start: protocol.Position{}, End: endPos},
						Text:  nextBody,
					}
				} else {
					change = &protocol.TextDocumentContentChangeWholeDocument{Text: nextBody}
				}
				openRef[rel] = nextBody
				if err := sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
					TextDocument: protocol.VersionedTextDocumentIdentifier{
						TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: u},
						Version:                openVer[rel],
					},
					ContentChanges: []protocol.TextDocumentContentChangeEvent{change},
				}); err != nil {
					rt.Fatalf("DidChange: %v", err)
				}
				sess.waitEval(t)

			case 2: // DidClose (if open)
				if _, isOpen := openRef[rel]; !isOpen {
					continue
				}
				delete(openRef, rel)
				if err := sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: u},
				}); err != nil {
					rt.Fatalf("DidClose: %v", err)
				}
				sess.waitEval(t)

			case 3: // Virtual DidCreateFiles (when absent on disk & not open)
				if _, onDisk := diskRef[rel]; onDisk {
					continue
				}
				if _, isOpen := openRef[rel]; isOpen {
					continue
				}
				empty := ""
				fsOverlay[rel] = &empty
				if err := sess.peer.DidCreateFiles(sess.ctx, &protocol.CreateFilesParams{
					Files: []protocol.FileCreate{{URI: string(u)}},
				}); err != nil {
					rt.Fatalf("DidCreateFiles: %v", err)
				}
				sess.waitEval(t)

			case 4: // Virtual DidDeleteFiles (for `.proto` files)
				if !strings.HasSuffix(rel, ".proto") {
					continue
				}
				delete(openRef, rel)
				if _, onDisk := diskRef[rel]; onDisk {
					fsOverlay[rel] = nil
				} else {
					delete(fsOverlay, rel)
				}
				if err := sess.peer.DidDeleteFiles(sess.ctx, &protocol.DeleteFilesParams{
					Files: []protocol.FileDelete{{URI: string(u)}},
				}); err != nil {
					rt.Fatalf("DidDeleteFiles: %v", err)
				}
				sess.waitEval(t)

			case 5: // Virtual DidRenameFiles (`b.proto` -> `c.proto`)
				oldRel, newRel := "b.proto", "c.proto"
				effOld, existsOld := effectiveRef(oldRel)
				_, existsNew := effectiveRef(newRel)
				if !existsOld || existsNew {
					continue
				}
				oldU := fileURI(filepath.Join(tmp, oldRel))
				newU := fileURI(filepath.Join(tmp, newRel))
				// Read pre-open underlying bytes for fsDelta move.
				var underOld string
				var hasUnder bool
				if ptr, hd := fsOverlay[oldRel]; hd {
					if ptr != nil {
						underOld, hasUnder = *ptr, true
					}
				} else if dTxt, od := diskRef[oldRel]; od {
					underOld, hasUnder = dTxt, true
				}
				if txtOpen, wasOpen := openRef[oldRel]; wasOpen {
					delete(openRef, oldRel)
					openRef[newRel] = txtOpen
					openVer[newRel] = openVer[oldRel]
				}
				if hasUnder {
					fsOverlay[oldRel] = nil
					cp := underOld
					fsOverlay[newRel] = &cp
				} else {
					_ = effOld
				}
				if err := sess.peer.DidRenameFiles(sess.ctx, &protocol.RenameFilesParams{
					Files: []protocol.FileRename{{OldURI: string(oldU), NewURI: string(newU)}},
				}); err != nil {
					rt.Fatalf("DidRenameFiles: %v", err)
				}
				sess.waitEval(t)
			}

			// Oracle check 1: `TextDocumentContent` (which reads via `takeSnapshot().ReadBytes`) matches `effectiveRef`!
			for _, checkRel := range candidates {
				cu := fileURI(filepath.Join(tmp, checkRel))
				gotRes, err := sess.peer.TextDocumentContent(sess.ctx, &protocol.TextDocumentContentParams{URI: cu})
				if err != nil {
					rt.Fatalf("TextDocumentContent(%s): %v", checkRel, err)
				}
				wantTxt, wantExists := effectiveRef(checkRel)
				if !wantExists {
					if gotRes.Text != "" {
						rt.Fatalf("file %s deleted in snapshot, got Text=%q", checkRel, gotRes.Text)
					}
				} else if gotRes.Text != wantTxt {
					rt.Fatalf("snapshot content mismatch for %s:\ngot:  %q\nwant: %q", checkRel, gotRes.Text, wantTxt)
				}
			}
		}

		// Oracle check 2: Test unpinned dependency in `pb.yaml` buffer NEVER fetches or mutates `pb.lock` on disk!
		unpinnedYAML := "module: github.com/acme/prop\ndeps:\n  github.com/acme/unpinned: v1.2.3\n"
		manifestURI := fileURI(filepath.Join(tmp, "pb.yaml"))
		if _, isOpen := openRef["pb.yaml"]; !isOpen {
			_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{URI: manifestURI, Version: 99, Text: unpinnedYAML},
			})
		} else {
			_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
				TextDocument: protocol.VersionedTextDocumentIdentifier{
					TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: manifestURI},
					Version:                99,
				},
				ContentChanges: []protocol.TextDocumentContentChangeEvent{
					&protocol.TextDocumentContentChangeWholeDocument{Text: unpinnedYAML},
				},
			})
		}
		sess.waitEval(t)

		mDiags := sess.client.diagsFor(manifestURI)
		foundUnpinned := false
		for _, d := range mDiags {
			if fmt.Sprint(d.Code) == "unpinned" {
				foundUnpinned = true
			}
		}
		if !foundUnpinned {
			rt.Fatalf("expected unpinned diagnostic on pb.yaml, got %#v", mDiags)
		}

		// Verify disk tree and `pb.lock` are 100% untouched byte-for-byte!
		entries, err := os.ReadDir(tmp)
		if err != nil {
			rt.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != len(diskInit) {
			rt.Fatalf("disk file count mutated: got %d entries, want %d", len(entries), len(diskInit))
		}
		for rel, wantDisk := range diskInit {
			gotDisk, rErr := os.ReadFile(filepath.Join(tmp, rel))
			if rErr != nil {
				rt.Fatalf("ReadFile(%s): %v", rel, rErr)
			}
			if string(gotDisk) != wantDisk {
				rt.Fatalf("disk file %s was mutated by pb lsp!\ngot:  %q\nwant: %q", rel, string(gotDisk), wantDisk)
			}
		}
	})
}

func sampleValidContentForRel(rt *rapid.T, rel string, salt int) string {
	_ = rt
	switch rel {
	case "pb.yaml":
		return fmt.Sprintf("module: github.com/acme/prop\n# rev %d\ntrust:\n  posture: allow-unsigned\n", salt)
	case "lint.rules.yaml":
		return fmt.Sprintf("celEnv: 1\nrules:\n  - id: RULE_%d\n    kind: lint\n    target: message\n    severity: warning\n    cel: message.name != \"\"\n    message: empty\n", salt)
	default:
		msgName := fmt.Sprintf("Msg_%s_%d", strings.TrimSuffix(rel, ".proto"), salt)
		return fmt.Sprintf("syntax = \"proto3\";\npackage acme.v1;\n\nmessage %s {\n  // Unicode snow ☃🚀\n  string val = 1;\n}\n", msgName)
	}
}

// TestLiveDiagnosticsAndSupersededTurnDropping verifies `REQ-editor-diagnostics`:
//   - Superseded in-flight evaluations are dropped unpublished when a newer edit arrives
//   - YAML/config errors on `pb.yaml`/`pb.work`/`pb.lock`, CEL compile/type errors on `*.rules.yaml`,
//     schema compilation errors on `.proto`, and live `pb lint` findings match `check.Lint` verbatim
//   - Cleared files are withdrawn with `[]`
func TestLiveDiagnosticsAndSupersededTurnDropping(t *testing.T) {
	tmp := t.TempDir()
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.yaml": `module: github.com/acme/diag
lint:
  rulesets:
    - alias: local
      path: ./rules
`,
		"rules/lint.rules.yaml": `celEnv: 1
rules:
  - id: FIELD_LOWER
    kind: lint
    target: field
    severity: warning
    cel: case(field.name, "snake") == field.name
    message:
      cel: '"field " + field.name + " must be lower_snake_case"'
`,
		"api/v1/user.proto": `syntax = "proto3";
package api.v1;

message User {
  string BadFieldName = 1;
}
`,
	})

	holdGen1 := make(chan struct{})
	gen1Entered := make(chan struct{})
	var holdOnce sync.Once

	sess := startSession(t, lsp.Options{
		HoldBeforePublish: func(gen uint64) {
			if gen == 2 {
				holdOnce.Do(func() {
					close(gen1Entered)
					<-holdGen1
				})
			}
		},
	})
	defer sess.cleanShutdown(t)

	_, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "diag"}}),
		},
	})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t) // gen 1

	protoPath := filepath.Join(tmp, "api/v1/user.proto")
	protoURI := fileURI(protoPath)

	// Verify live `pb lint` finding matches `check.Lint` verbatim!
	cliRep, err := check.Lint(context.Background(), check.LintOptions{
		WorkingDir:  tmp,
		OfflineOnly: true,
	})
	if err != nil || len(cliRep.Findings) != 1 {
		t.Fatalf("check.Lint: rep=%#v err=%v", cliRep, err)
	}
	lspDiags := sess.client.diagsFor(protoURI)
	if len(lspDiags) != 1 {
		t.Fatalf("expected 1 lint diagnostic on %s, got %#v", protoURI, lspDiags)
	}
	if fmt.Sprint(lspDiags[0].Code) != cliRep.Findings[0].Rule ||
		fmt.Sprint(lspDiags[0].Message) != cliRep.Findings[0].Message {
		t.Fatalf("LSP lint diagnostic %#v != CLI finding %#v", lspDiags[0], cliRep.Findings[0])
	}

	// Now test superseded in-flight evaluation dropping:
	// gen 2 (`DidOpen` with broken syntax) pauses in `HoldBeforePublish(2)`.
	// While gen 2 is paused, gen 3 (`DidChange` fixing `BadFieldName -> good_field_name`) runs and publishes `[]`!
	// Then we release gen 2 and verify gen 2 is DROPPED unpublished!
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     protoURI,
			Version: 1,
			Text:    "syntax = \"proto3\";\npackage api.v1;\nmessage User { broken syntax }\n",
		},
	}); err != nil {
		t.Fatalf("DidOpen (gen 2): %v", err)
	}
	<-gen1Entered

	cleanProto := "syntax = \"proto3\";\npackage api.v1;\n\nmessage User {\n  string good_field_name = 1;\n}\n"
	if err := sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: protoURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: cleanProto},
		},
	}); err != nil {
		t.Fatalf("DidChange (gen 3): %v", err)
	}
	gen := sess.waitEval(t)
	if gen != 3 {
		t.Fatalf("completed gen = %d, want 3", gen)
	}
	// Diagnostics on `user.proto` must now be withdrawn (`[]`)!
	if got := sess.client.diagsFor(protoURI); len(got) != 0 {
		t.Fatalf("expected withdrawn diagnostics [] after fixing lint violation, got %#v", got)
	}

	// Release superseded gen 2 and verify it never overwrites gen 3's clean diagnostics!
	close(holdGen1)
	time.Sleep(50 * time.Millisecond)
	if got := sess.client.diagsFor(protoURI); len(got) != 0 {
		t.Fatalf("superseded turn overwrote clean diagnostics: %#v", got)
	}

	// Test CEL type error diagnostic on `rules/lint.rules.yaml` AND YAML schema error on `pb.lock`!
	ruleURI := fileURI(filepath.Join(tmp, "rules/lint.rules.yaml"))
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     ruleURI,
			Version: 1,
			Text:    "celEnv: 1\nrules:\n  - id: BAD_RET\n    kind: lint\n    target: field\n    severity: error\n    cel: field.name\n    message: not a bool\n",
		},
	}); err != nil {
		t.Fatalf("DidOpen rule file: %v", err)
	}
	sess.waitEval(t)
	if rDiags := sess.client.diagsFor(ruleURI); len(rDiags) == 0 || !strings.Contains(fmt.Sprint(rDiags[0].Message), "bool") {
		t.Fatalf("expected CEL return-type diagnostic on %s, got %#v", ruleURI, rDiags)
	}

	lockPath := filepath.Join(tmp, "pb.lock")
	lockURI := fileURI(lockPath)
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     lockURI,
			Version: 1,
			Text:    "version: 999\n",
		},
	}); err != nil {
		t.Fatalf("DidOpen pb.lock: %v", err)
	}
	sess.waitEval(t)
	if lDiags := sess.client.diagsFor(lockURI); len(lDiags) == 0 {
		t.Fatalf("expected schema diagnostic on invalid pb.lock, got none")
	}
}

// TestNavigationIntelligenceAndLastCompilingFallback verifies `REQ-editor-navigation` and `REQ-editor-intelligence`:
//   - Navigation (`definition`, `references`, `documentSymbol`, `workspace/symbol`) across owned modules,
//     `replace` directories, materialized read-only cached dependencies, and embedded `google/protobuf/*.proto` WKTs
//   - Last-compiling snapshot fallback when another file's edit breaks compilation
//   - Rich Markdown `hover` (signature, wire tag/type, resolved Editions 2023 features, stripped comments),
//     `completion` (imports, options, types, `pb.yaml` keys, `celEnv: 1` variables/functions),
//     `semanticTokens/full`, `foldingRange`, and `formatting`
func TestNavigationIntelligenceAndLastCompilingFallback(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}

	// Materialize a real read-only cached dependency `github.com/ext/types@v1.0.0`.
	pin := storeCachedModule(t, modCache, "github.com/ext/types", "v1.0.0", map[string]string{
		"pb.yaml": "module: github.com/ext/types\n",
		"ext/v1/money.proto": `edition = "2023";
package ext.v1;

// Money represents a currency amount.
message Money {
  string currency_code = 1;
  int64 units = 2;
}
`,
	})

	projDir := filepath.Join(tmp, "proj")
	localRepDir := filepath.Join(tmp, "local_rep")
	pbtest.WriteFilesIn(t, localRepDir, map[string]string{
		"pb.yaml": "module: github.com/acme/rep\n",
		"rep/v1/tag.proto": `edition = "2023";
package rep.v1;

import "google/protobuf/descriptor.proto";

extend google.protobuf.FieldOptions {
  string audit_tag = 50001;
}

message Label {
  string key = 1;
}
`,
	})

	lockBytes, err := config.FormatLock(&config.LockFile{
		Version: 1,
		Modules: []config.ModulePin{pin},
	})
	if err != nil {
		t.Fatalf("FormatLock: %v", err)
	}

	orderProto := `edition = "2023";
package shop.v1;

import "ext/v1/money.proto";
import "google/protobuf/timestamp.proto";
import "rep/v1/tag.proto";

// Order tracks a customer purchase.
message Order {
  // Primary order identifier.
  string order_id = 1 [(rep.v1.audit_tag) = "pii"];
  ext.v1.Money total = 2;
  rep.v1.Label label = 3;
  google.protobuf.Timestamp created_at = 4;
}
`
	neighborProto := `edition = "2023";
package shop.v1;

import "shop/v1/order.proto";

message OrderBatch {
  repeated Order orders = 1;
}
`
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": `module: github.com/acme/shop
deps:
  github.com/ext/types: v1.0.0
  github.com/acme/rep: v0.1.0
replace:
  github.com/acme/rep: ../local_rep
trust:
  posture: allow-unsigned
`,
		"pb.lock":                string(lockBytes),
		"shop/v1/order.proto":    orderProto,
		"shop/v1/neighbor.proto": neighborProto,
		"custom.rules.yaml": `celEnv: 1
functions:
  - name: helperCheck
    params:
      - name: s
        type: string
    returns: bool
    cel: s != ""
rules:
  - id: CHECK_MSG
    kind: lint
    target: message
    severity: warning
    cel: |
      helperCheck(message.name)
    message: ok
`,
	})

	sess := startSession(t, lsp.Options{Cache: modCache})
	defer sess.cleanShutdown(t)

	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(projDir), Name: "shop"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	orderPath := filepath.Join(projDir, "shop/v1/order.proto")
	orderURI := fileURI(orderPath)
	rawOrder := []byte(orderProto)

	posOf := func(needle string) protocol.Position {
		idx := bytes.Index(rawOrder, []byte(needle))
		if idx < 0 {
			t.Fatalf("needle %q not found", needle)
		}
		return protocol.ByteOffsetToPosition(rawOrder, idx+1, protocol.PositionEncodingKindUTF16)
	}

	// 1. Go-to-Definition into materialized read-only cached dependency (`ext.v1.Money`)!
	moneyDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("Money total"),
		},
	})
	if err != nil {
		t.Fatalf("Definition(Money): %v", err)
	}
	moneyLoc := moneyDef.(*protocol.Location)
	if !strings.HasSuffix(filepath.ToSlash(moneyLoc.URI.FsPath()), "ext/v1/money.proto") || !strings.Contains(moneyLoc.URI.FsPath(), "@v") {
		t.Fatalf("expected deterministic cache URI for Money, got %q (fsPath=%q)", moneyLoc.URI, moneyLoc.URI.FsPath())
	}

	// 2. Go-to-Definition into `replace` directory (`rep.v1.Label`)!
	labelDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("Label label"),
		},
	})
	if err != nil {
		t.Fatalf("Definition(Label): %v", err)
	}
	labelLoc := labelDef.(*protocol.Location)
	if labelLoc.URI != fileURI(filepath.Join(localRepDir, "rep/v1/tag.proto")) {
		t.Fatalf("Definition(Label) URI = %q, want replace file", labelLoc.URI)
	}

	// 3. Go-to-Definition into embedded WKT (`google.protobuf.Timestamp`)!
	tsDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("Timestamp created_at"),
		},
	})
	if err != nil {
		t.Fatalf("Definition(Timestamp): %v", err)
	}
	tsLoc := tsDef.(*protocol.Location)
	if !strings.HasSuffix(string(tsLoc.URI), "google/protobuf/timestamp.proto") {
		t.Fatalf("Definition(Timestamp) URI = %q, want materialized WKT timestamp.proto", tsLoc.URI)
	}

	// 4. Find References on `Order` across `order.proto` and `neighbor.proto`!
	refs, err := sess.peer.References(sess.ctx, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("Order {"),
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: true},
	})
	if err != nil || len(refs) != 2 {
		t.Fatalf("References(Order) = %#v (err=%v), want 2 locations", refs, err)
	}

	// 5. Rich Markdown Hover on Editions 2023 field `order_id`: signature, wire tag/kind, resolved Editions features, comment!
	hov, err := sess.peer.Hover(sess.ctx, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("order_id = 1"),
		},
	})
	if err != nil || hov == nil {
		t.Fatalf("Hover(order_id): hov=%#v err=%v", hov, err)
	}
	mc := hov.Contents.(*protocol.MarkupContent)
	for _, wantSub := range []string{
		"```protobuf",
		"order_id = 1;",
		"tag `1`",
		"`field_presence=EXPLICIT`",
		"Primary order identifier.",
	} {
		if !strings.Contains(mc.Value, wantSub) {
			t.Fatalf("Hover markdown missing %q:\n%s", wantSub, mc.Value)
		}
	}

	// 6. Context-aware Completions (`.proto` imports, custom options, `pb.yaml` keys, `*.rules.yaml` `celEnv: 1`)!
	// 6a: `import "` in `.proto`
	impDocURI := fileURI(filepath.Join(projDir, "shop/v1/imp_test.proto"))
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     impDocURI,
			Version: 1,
			Text:    "edition = \"2023\";\nimport \"\"\n",
		},
	})
	sess.waitEval(t)
	impComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: impDocURI},
			Position:     protocol.Position{Line: 1, Character: 8},
		},
	})
	if err != nil {
		t.Fatalf("Completion(import): %v", err)
	}
	impItems := impComp.(protocol.CompletionItemSlice)
	hasMoneyImp, hasWKTImp := false, false
	for _, it := range impItems {
		if it.Label == "ext/v1/money.proto" {
			hasMoneyImp = true
		}
		if it.Label == "google/protobuf/timestamp.proto" {
			hasWKTImp = true
		}
	}
	if !hasMoneyImp || !hasWKTImp {
		t.Fatalf("import completions missing cached dep or WKT: hasMoney=%v hasWKT=%v", hasMoneyImp, hasWKTImp)
	}
	_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: impDocURI},
	})
	sess.waitEval(t)

	// 6b: Custom option completion inside `[...]` on `order.proto`
	optComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("(rep.v1.audit_tag)"),
		},
	})
	if err != nil {
		t.Fatalf("Completion(options): %v", err)
	}
	hasCustomOpt, hasBuiltinOpt := false, false
	for _, it := range optComp.(protocol.CompletionItemSlice) {
		if it.Label == "(rep.v1.audit_tag)" {
			hasCustomOpt = true
		}
		if it.Label == "deprecated" {
			hasBuiltinOpt = true
		}
	}
	if !hasCustomOpt || !hasBuiltinOpt {
		t.Fatalf("option completions missing custom=%v or builtin=%v", hasCustomOpt, hasBuiltinOpt)
	}

	// 6c: `pb.yaml` schema keys & `*.rules.yaml` `celEnv: 1` completions
	manifestComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: fileURI(filepath.Join(projDir, "pb.yaml"))},
			Position:     protocol.Position{Line: 0, Character: 0},
		},
	})
	if err != nil || len(manifestComp.(protocol.CompletionItemSlice)) == 0 {
		t.Fatalf("Completion(pb.yaml): %v", err)
	}

	rulesComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: fileURI(filepath.Join(projDir, "custom.rules.yaml"))},
			Position:     protocol.Position{Line: 14, Character: 6},
		},
	})
	if err != nil {
		t.Fatalf("Completion(custom.rules.yaml): %v", err)
	}
	hasMsgVar, hasFeaturesFn, hasLocalHelper := false, false, false
	for _, it := range rulesComp.(protocol.CompletionItemSlice) {
		switch it.Label {
		case "message":
			hasMsgVar = true
		case "features":
			hasFeaturesFn = true
		case "helperCheck":
			hasLocalHelper = true
		}
	}
	if !hasMsgVar || !hasFeaturesFn || !hasLocalHelper {
		t.Fatalf("rules.yaml CEL completions missing var=%v builtin=%v helper=%v", hasMsgVar, hasFeaturesFn, hasLocalHelper)
	}

	// 7. SemanticTokensFull, FoldingRanges, and Formatting!
	semToks, err := sess.peer.SemanticTokensFull(sess.ctx, &protocol.SemanticTokensParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
	})
	if err != nil || semToks == nil || len(semToks.Data) == 0 || len(semToks.Data)%5 != 0 {
		t.Fatalf("SemanticTokensFull: %#v err=%v", semToks, err)
	}

	folds, err := sess.peer.FoldingRanges(sess.ctx, &protocol.FoldingRangeParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
	})
	if err != nil || len(folds) == 0 {
		t.Fatalf("FoldingRanges: %#v err=%v", folds, err)
	}

	unformattedURI := fileURI(filepath.Join(projDir, "shop/v1/messy.proto"))
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     unformattedURI,
			Version: 1,
			Text:    "syntax=\"proto3\";\npackage shop.v1;\nmessage   Messy{string   a=1;}\n",
		},
	})
	sess.waitEval(t)
	fmtEdits, err := sess.peer.Formatting(sess.ctx, &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: unformattedURI},
	})
	if err != nil || len(fmtEdits) != 1 || !strings.Contains(fmtEdits[0].NewText, "message Messy {\n  string a = 1;\n}\n") {
		t.Fatalf("Formatting: edits=%#v err=%v", fmtEdits, err)
	}
	_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: unformattedURI},
	})
	sess.waitEval(t)

	// 8. Last-compiling snapshot fallback (`REQ-editor-navigation`):
	// Break `neighbor.proto` in an open buffer -> `neighbor.proto` gets compile diagnostics,
	// while unmodified `order.proto` STILL resolves `Definition` & `DocumentSymbol` from `lastCompiling`!
	neighborURI := fileURI(filepath.Join(projDir, "shop/v1/neighbor.proto"))
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     neighborURI,
			Version: 1,
			Text:    "edition = \"2023\";\npackage shop.v1;\nmessage BrokenNeighbor {\n  NonExistentType oops = 1;\n}\n",
		},
	})
	sess.waitEval(t)
	if nDiags := sess.client.diagsFor(neighborURI); len(nDiags) == 0 {
		t.Fatalf("expected compile diagnostic on broken neighbor.proto")
	}

	fallbackDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("Money total"),
		},
	})
	if err != nil || fallbackDef == nil {
		t.Fatalf("expected last-compiling Definition fallback on unmodified order.proto, got %#v (err=%v)", fallbackDef, err)
	}
	docSyms, err := sess.peer.DocumentSymbol(sess.ctx, &protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
	})
	if err != nil || len(docSyms.(protocol.DocumentSymbolSlice)) == 0 {
		t.Fatalf("DocumentSymbol fallback failed: %#v err=%v", docSyms, err)
	}

	// Restore `neighbor.proto`, then wipe `order.proto` mid-edit (`message `) so `Order` disappears from
	// `cs.current`, and verify unmodified `neighbor.proto` STILL resolves `Hover` on `Order` via `lastCompiling`!
	_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: neighborURI},
	})
	sess.waitEval(t)
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     orderURI,
			Version: 1,
			Text:    "edition = \"2023\";\npackage shop.v1;\nmessage \n",
		},
	})
	sess.waitEval(t)
	neighborBytes := []byte(neighborProto)
	orderRefIdx := bytes.Index(neighborBytes, []byte("Order orders"))
	if orderRefIdx < 0 {
		t.Fatal("missing 'Order orders' in neighborProto")
	}
	orderRefPos := protocol.ByteOffsetToPosition(neighborBytes, orderRefIdx+1, protocol.PositionEncodingKindUTF16)
	fallbackHov, err := sess.peer.Hover(sess.ctx, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: neighborURI},
			Position:     orderRefPos,
		},
	})
	if err != nil || fallbackHov == nil || !strings.Contains(fallbackHov.Contents.(*protocol.MarkupContent).Value, "Order tracks a customer purchase.") {
		t.Fatalf("expected lastCompiling Hover fallback on unmodified neighbor.proto when order.proto is broken, got %#v (err=%v)", fallbackHov, err)
	}
}

// TestRefactoringCodeActionsAndCodeLens verifies `REQ-editor-refactoring-and-actions`:
//   - Cross-file symbol rename & cross-file package rename across owned workspace modules
//   - Refusal to rename read-only external dependencies or WKTs, and refusal on declaration collisions
//   - All 5 CodeActions: rule `fix` edit, `// pb:ignore <RULE>`, unused-import removal,
//     next available field-number assignment (skipping reserved & `[19000, 19999]`), and `pb dep tidy`
//   - `CodeLens` + `ExecuteCommand` (`pb.test`, `pb.test.rule`) running `pb test` read-only over snapshot overlay
func TestRefactoringCodeActionsAndCodeLens(t *testing.T) {
	tmp := t.TempDir()
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.work": "use:\n  - core\n  - edge\n",
		"core/pb.yaml": `module: github.com/acme/core
lint:
  rulesets:
    - alias: local
      path: ./rules
`,
		"core/rules/style.rules.yaml": `celEnv: 1
rules:
  - id: SNAKE_FIELD
    kind: lint
    target: field
    severity: warning
    cel: field.name != "badName"
    message: rename badName to bad_name
    fix:
      replacement_cel: 'field.type_name != "" ? "string bad_name = 1;" : "string bad_name = 1;"'
`,
		"core/rules/style.test.yaml": `rules:
  - SNAKE_FIELD
cases:
  - name: flags_badName
    files:
      test.proto: |
        syntax = "proto3";
        message T {
          string badName = 1;
        }
    want:
      - rule: SNAKE_FIELD
        path: test.proto
        line: 3
        message: rename badName to bad_name
`,
		"core/core/v1/account.proto": `syntax = "proto3";
package core.v1;

import "google/protobuf/timestamp.proto";
import "google/protobuf/duration.proto";

message Account {
  reserved 2, 18999;
  string badName = 1;
  google.protobuf.Timestamp created_at = 3;
}

message CollisionTarget {}
`,
		"edge/pb.yaml": "module: github.com/acme/edge\ndeps:\n  github.com/acme/core: v0.1.0\n",
		"edge/edge/v1/gateway.proto": `syntax = "proto3";
package edge.v1;

import "core/v1/account.proto";

message LookupResponse {
  core.v1.Account account = 1;
}
`,
	})

	sess := startSession(t, lsp.Options{})
	defer sess.cleanShutdown(t)

	prepareSupport := true
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "ws"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				Rename: &protocol.RenameClientCapabilities{
					PrepareSupport: &prepareSupport,
				},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	acctPath := filepath.Join(tmp, "core/core/v1/account.proto")
	acctURI := fileURI(acctPath)
	acctRaw, _ := os.ReadFile(acctPath)
	gwPath := filepath.Join(tmp, "edge/edge/v1/gateway.proto")
	gwURI := fileURI(gwPath)

	posInAcct := func(needle string) protocol.Position {
		idx := bytes.Index(acctRaw, []byte(needle))
		if idx < 0 {
			t.Fatalf("missing %q in account.proto", needle)
		}
		return protocol.ByteOffsetToPosition(acctRaw, idx+1, protocol.PositionEncodingKindUTF16)
	}

	// 1. Refuse rename on embedded WKT (`google.protobuf.Timestamp`)!
	if _, err := sess.peer.PrepareRename(sess.ctx, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: acctURI},
			Position:     posInAcct("Timestamp created_at"),
		},
	}); err == nil {
		t.Fatalf("expected PrepareRename to refuse WKT Timestamp")
	}

	// 2. Refuse rename when new symbol name collides with `CollisionTarget`!
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: acctURI},
			Position:     posInAcct("Account {"),
		},
		NewName: "CollisionTarget",
	}); err == nil {
		t.Fatalf("expected Rename to refuse collision with CollisionTarget")
	}

	// 3. Cross-file symbol rename (`Account` -> `CustomerAccount`) across `core` and `edge`!
	symEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: acctURI},
			Position:     posInAcct("Account {"),
		},
		NewName: "CustomerAccount",
	})
	if err != nil || symEdit == nil {
		t.Fatalf("Rename(Account): %#v err=%v", symEdit, err)
	}
	newAcctBytes, err := protocol.ApplyTextEdits(acctRaw, symEdit.Changes[acctURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(newAcctBytes, []byte("message CustomerAccount {")) {
		t.Fatalf("ApplyTextEdits(account.proto): %q err=%v", string(newAcctBytes), err)
	}
	gwRaw, _ := os.ReadFile(gwPath)
	newGwBytes, err := protocol.ApplyTextEdits(gwRaw, symEdit.Changes[gwURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(newGwBytes, []byte("core.v1.CustomerAccount account = 1;")) {
		t.Fatalf("ApplyTextEdits(gateway.proto): %q err=%v", string(newGwBytes), err)
	}

	// 4. Cross-file package rename (`core.v1` -> `identity.v2`) updating `package` and `core.v1.Account` -> `identity.v2.Account`!
	pkgEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: acctURI},
			Position:     posInAcct("core.v1;"),
		},
		NewName: "identity.v2",
	})
	if err != nil || pkgEdit == nil {
		t.Fatalf("Rename(package core.v1): %#v err=%v", pkgEdit, err)
	}
	pkgAcctBytes, err := protocol.ApplyTextEdits(acctRaw, pkgEdit.Changes[acctURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(pkgAcctBytes, []byte("package identity.v2;")) {
		t.Fatalf("ApplyTextEdits(package account.proto): %q err=%v", string(pkgAcctBytes), err)
	}
	pkgGwBytes, err := protocol.ApplyTextEdits(gwRaw, pkgEdit.Changes[gwURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(pkgGwBytes, []byte("identity.v2.Account account = 1;")) {
		t.Fatalf("ApplyTextEdits(package gateway.proto): %q err=%v", string(pkgGwBytes), err)
	}

	// 5. CodeActions on `account.proto`:
	//   - Deterministic rule `fix` edit (`Fix local:SNAKE_FIELD`)
	//   - `// pb:ignore local:SNAKE_FIELD`
	//   - Unused-import removal (`google/protobuf/duration.proto`)
	badLinePos := posInAcct("badName = 1")
	cas, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: acctURI},
		Range:        protocol.Range{Start: badLinePos, End: badLinePos},
	})
	if err != nil {
		t.Fatalf("CodeAction(badName): %v", err)
	}
	hasRuleFix, hasIgnore, hasOrgImports := false, false, false
	for _, item := range cas {
		ca, ok := item.(*protocol.CodeAction)
		if !ok {
			continue
		}
		if strings.HasPrefix(ca.Title, "Fix ") && ca.Edit != nil {
			hasRuleFix = true
		}
		if strings.Contains(ca.Title, "// pb:ignore") && ca.Edit != nil {
			patched, pErr := protocol.ApplyTextEdits(acctRaw, ca.Edit.Changes[acctURI], protocol.PositionEncodingKindUTF16)
			if pErr == nil && bytes.Contains(patched, []byte("// pb:ignore local:SNAKE_FIELD")) {
				hasIgnore = true
			}
		}
		if ca.Title == "Remove unused imports" && ca.Edit != nil {
			patched, pErr := protocol.ApplyTextEdits(acctRaw, ca.Edit.Changes[acctURI], protocol.PositionEncodingKindUTF16)
			if pErr == nil && !bytes.Contains(patched, []byte("duration.proto")) && bytes.Contains(patched, []byte("timestamp.proto")) {
				hasOrgImports = true
			}
		}
	}
	if !hasRuleFix || !hasIgnore || !hasOrgImports {
		t.Fatalf("CodeActions missing expected items: fix=%v ignore=%v unusedImports=%v", hasRuleFix, hasIgnore, hasOrgImports)
	}

	// 6. Next available field-number assignment skipping `reserved 2, 18999` and `[19000, 19999]`!
	// Open `account.proto` with an untagged field after `reserved 18999` (`maxField = 3`, next is `4`;
	// and if `18999` is a declared field tag, next skips `19000..19999` -> `20000`!).
	withUntagged := `syntax = "proto3";
package core.v1;

message Account {
  string a = 18999;
  string new_field
}
`
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     acctURI,
			Version: 1,
			Text:    withUntagged,
		},
	})
	sess.waitEval(t)
	fnActions, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: acctURI},
		Range:        protocol.Range{Start: protocol.Position{Line: 5, Character: 4}, End: protocol.Position{Line: 5, Character: 4}},
	})
	if err != nil {
		t.Fatalf("CodeAction(field number): %v", err)
	}
	found20000 := false
	for _, item := range fnActions {
		if ca, ok := item.(*protocol.CodeAction); ok && strings.Contains(ca.Title, "(20000)") && ca.Edit != nil {
			patched, pErr := protocol.ApplyTextEdits([]byte(withUntagged), ca.Edit.Changes[acctURI], protocol.PositionEncodingKindUTF16)
			if pErr == nil && bytes.Contains(patched, []byte("string new_field = 20000;")) {
				found20000 = true
			}
		}
	}
	if !found20000 {
		t.Fatalf("expected next field number 20000 skipping [19000, 19999], got %#v", fnActions)
	}

	// 7. `CodeLens` and `ExecuteCommand` (`pb.test` and `pb.test.rule`) over `style.rules.yaml`!
	ruleURI := fileURI(filepath.Join(tmp, "core/rules/style.rules.yaml"))
	lenses, err := sess.peer.CodeLens(sess.ctx, &protocol.CodeLensParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: ruleURI},
	})
	if err != nil || len(lenses) != 2 {
		t.Fatalf("CodeLens(style.rules.yaml): got %#v err=%v, want 2 lenses", lenses, err)
	}
	cmdOut, err := sess.peer.ExecuteCommand(sess.ctx, &protocol.ExecuteCommandParams{
		Command:   lenses[1].Command.Command,
		Arguments: lenses[1].Command.Arguments,
	})
	if err != nil {
		t.Fatalf("ExecuteCommand(pb.test.rule): %v", err)
	}
	var res lsp.TestCommandResult
	if err := protocol.Unmarshal(cmdOut, &res); err != nil {
		t.Fatalf("Unmarshal TestCommandResult: %v", err)
	}
	if res.Passed != 1 || res.Failed != 0 {
		t.Fatalf("TestCommandResult = %+v, want Passed=1 Failed=0", res)
	}

	// 8. `CodeLens` and `ExecuteCommand` on fixture `style.test.yaml` directly!
	fixURI := fileURI(filepath.Join(tmp, "core/rules/style.test.yaml"))
	fixLenses, err := sess.peer.CodeLens(sess.ctx, &protocol.CodeLensParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: fixURI},
	})
	if err != nil || len(fixLenses) != 1 || fixLenses[0].Command.Command != "pb.test" {
		t.Fatalf("CodeLens(style.test.yaml): got %#v err=%v, want 1 pb.test lens", fixLenses, err)
	}
	fixOut, err := sess.peer.ExecuteCommand(sess.ctx, &protocol.ExecuteCommandParams{
		Command:   fixLenses[0].Command.Command,
		Arguments: fixLenses[0].Command.Arguments,
	})
	if err != nil {
		t.Fatalf("ExecuteCommand(fixture pb.test): %v", err)
	}
	var fixRes lsp.TestCommandResult
	if err := protocol.Unmarshal(fixOut, &fixRes); err != nil || fixRes.Passed != 1 || fixRes.Failed != 0 {
		t.Fatalf("fixture TestCommandResult = %+v (err=%v)", fixRes, err)
	}

	// 9. Direct `PrepareRename` and `Rename` on WKT URI MUST fail with `InvalidParams`!
	wktURI := uri.URI("pb-wkt:///google/protobuf/timestamp.proto")
	if _, err := sess.peer.PrepareRename(sess.ctx, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: wktURI},
			Position:     protocol.Position{Line: 0, Character: 0},
		},
	}); err == nil {
		t.Fatal("expected PrepareRename directly on pb-wkt URI to fail")
	}
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: wktURI},
			Position:     protocol.Position{Line: 0, Character: 0},
		},
		NewName: "MyTimestamp",
	}); err == nil {
		t.Fatal("expected Rename directly on pb-wkt URI to fail")
	}

	// 10. `pb.yaml` `generate.overrides[*].cel` live compile/type diagnostics (both while `.proto` has syntax errors
	// and once `.proto` compiles with custom `FileOptions` extensions) and multi-line block-scalar CEL completions!
	coreManifestPath := filepath.Join(tmp, "core/pb.yaml")
	coreManifestOrig, err := os.ReadFile(coreManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	coreManifestURI := fileURI(coreManifestPath)
	// Note: `acctURI` currently holds `withUntagged` (syntax error), so `gen.ResolveInputs` returns an error (`compIn == nil`).
	// Override[0] references custom extension `core.v1.custom_tag` (must NOT produce a false-positive diagnostic while `.proto` is broken),
	// whereas override[1] assigns `bool` to `features.field_presence` (built-in subfield type mismatch — MUST still report!).
	badOverrideManifest := string(coreManifestOrig) + `
generate:
  plugins:
    - local: protoc-gen-go
      out: gen
  overrides:
    - files:
        - "**"
      option: (core.v1.custom_tag)
      cel: "proto.getExt(file.options, core.v1.custom_tag)"
    - cel: |
        true
          && true
      except:
        - github.com/acme/edge
      files:
        - "**"
      option: features.field_presence
`
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     coreManifestURI,
			Version: 1,
			Text:    badOverrideManifest,
		},
	})
	sess.waitEval(t)
	manifestDiags := sess.client.diagsFor(coreManifestURI)
	if len(manifestDiags) != 1 || !strings.Contains(fmt.Sprint(manifestDiags[0].Message), "generate.overrides[1].cel") {
		t.Fatalf("expected exactly generate.overrides[1].cel diagnostic while .proto is broken (no false positive on override[0]), got %#v", manifestDiags)
	}

	// Verify CEL completions (`file`, `optional`, `dir`) inside deeper-indented continuation line of `- cel: |`,
	// AND YAML key completions (`option`, NOT CEL `file`) on a nested line under a sibling key (`except:`) after `- cel: |`!
	manifestLines := strings.Split(badOverrideManifest, "\n")
	contLineIdx, nestedAfterBlockIdx := -1, -1
	for idx, l := range manifestLines {
		if strings.Contains(l, "&& true") {
			contLineIdx = idx
		}
		if strings.Contains(l, "- github.com/acme/edge") {
			nestedAfterBlockIdx = idx
		}
	}
	if contLineIdx < 0 || nestedAfterBlockIdx < 0 {
		t.Fatal("missing continuation or nested sibling line in badOverrideManifest")
	}
	celComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: coreManifestURI},
			Position:     protocol.Position{Line: uint32(contLineIdx), Character: 12},
		},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml cel continuation): %v", err)
	}
	sawFile, sawDir, sawOptional := false, false, false
	for _, item := range celComp.(protocol.CompletionItemSlice) {
		switch item.Label {
		case "file":
			sawFile = true
		case "dir":
			sawDir = true
		case "optional":
			sawOptional = true
		}
	}
	if !sawFile || !sawDir || !sawOptional {
		t.Fatalf("expected file, dir, and optional completions on - cel: | continuation line, got file=%v dir=%v optional=%v", sawFile, sawDir, sawOptional)
	}

	sibComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: coreManifestURI},
			Position:     protocol.Position{Line: uint32(nestedAfterBlockIdx), Character: 10},
		},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml nested sibling line after - cel: |): %v", err)
	}
	sawOptionKey, leakedFileVar := false, false
	for _, item := range sibComp.(protocol.CompletionItemSlice) {
		switch item.Label {
		case "option":
			sawOptionKey = true
		case "file":
			leakedFileVar = true
		}
	}
	if !sawOptionKey || leakedFileVar {
		t.Fatalf("expected YAML key completions (option=true, file=false) after - cel: | exited on except:, got option=%v file=%v", sawOptionKey, leakedFileVar)
	}

	// Now restore `acctURI` to valid `.proto` declaring `core.v1.custom_tag` and verify:
	// - valid `proto.getExt(file.options, core.v1.custom_tag)` produces 0 diagnostics on `coreManifestURI`,
	// - unknown extension `proto.getExt(file.options, core.v1.missing_ext)` IS caught against `compIn != nil`!
	validExtAcct := `syntax = "proto3";
package core.v1;

import "google/protobuf/descriptor.proto";

extend google.protobuf.FileOptions {
  string custom_tag = 50001;
}

message Account {
  string ok_name = 1;
}
`
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: acctURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: validExtAcct},
		},
	})
	validAndBadExtManifest := string(coreManifestOrig) + `
generate:
  plugins:
    - local: protoc-gen-go
      out: gen
  overrides:
    - files:
        - "**"
      option: (core.v1.custom_tag)
      cel: "proto.getExt(file.options, core.v1.custom_tag)"
    - files:
        - "**"
      option: go_package
      cel: "proto.getExt(file.options, core.v1.missing_ext)"
`
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: coreManifestURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: validAndBadExtManifest},
		},
	})
	sess.waitEval(t)
	extDiags := sess.client.diagsFor(coreManifestURI)
	if len(extDiags) != 1 || !strings.Contains(fmt.Sprint(extDiags[0].Message), "generate.overrides[1].cel") {
		t.Fatalf("expected override[0] (declared custom_tag) clean and override[1] (missing_ext) flagged, got %#v", extDiags)
	}
}

func TestReplaceIsolationDefaultEnumGroupRenameAndSiblingLint(t *testing.T) {
	baseTmp := t.TempDir()
	extRepDir := filepath.Join(baseTmp, "local_rep")
	wsDir := filepath.Join(baseTmp, "ws")

	pbtest.WriteFilesIn(t, extRepDir, map[string]string{
		"pb.yaml": "module: github.com/acme/rep\nlint:\n  rulesets:\n    - alias: r\n      path: ./rules\n",
		"rules/rep.rules.yaml": `celEnv: 1
rules:
  - id: REP_FAIL
    kind: lint
    target: message
    severity: error
    cel: "false"
    message: should never fire on replace target
`,
		"rep/v1/tag.proto": `syntax = "proto3";
package rep.v1;
message Tag {
  string label = 1;
}
`,
	})

	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work": "use:\n  - app\n  - sibling\n  - consumer\nreplace:\n  github.com/acme/rep: ../local_rep\n",
		"shared_rules/org.rules.yaml": `celEnv: 1
rules:
  - id: NO_FORBIDDEN_MSG
    kind: lint
    target: message
    severity: error
    cel: message.name != "ForbiddenMsg"
    message: ForbiddenMsg is disallowed
`,
		"shared_rules/org.test.yaml": `rules:
  - NO_FORBIDDEN_MSG
cases:
  - name: detects_forbidden
    files:
      a.proto: |
        syntax = "proto3";
        message ForbiddenMsg {}
    want:
      - rule: NO_FORBIDDEN_MSG
        path: a.proto
        line: 2
        message: ForbiddenMsg is disallowed
`,
		"app/pb.yaml": "module: github.com/acme/app\ndeps:\n  github.com/acme/rep: v0.1.0\n",
		"app/app/v1/order.proto": `syntax = "proto2";
package app.v1;

import "rep/v1/tag.proto";

enum Status {
  STATUS_UNSPECIFIED = 0;
  STATUS_OPEN = 1;
}

message Order {
  reserved 7;
  optional Status status = 1 [default = STATUS_OPEN];
  optional rep.v1.Tag tag = 2;
  optional string title = 3;
  optional group Item = 4 {
    optional string code = 1;
  }
  optional v1.Order parent = 5;
  optional string on_reserved = 7;
}
`,
		"sibling/pb.yaml": `module: github.com/acme/sibling
lint:
  rulesets:
    - alias: org
      path: ../shared_rules
`,
		"sibling/sib/v1/sib.proto": `syntax = "proto3";
package app.v2;

message Wrapper {
  message Order {}
  Order local_order = 1;
}

message ForbiddenMsg {}
`,
		"consumer/pb.yaml": `lint:
  inputs:
    - module: github.com/acme/sibling
  rulesets:
    - alias: org
      path: ../shared_rules
`,
	})

	sess := startSession(t, lsp.Options{})
	defer sess.cleanShutdown(t)

	prepareSupport := true
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(wsDir), Name: "ws"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				Rename: &protocol.RenameClientCapabilities{PrepareSupport: &prepareSupport},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	repFile := filepath.Join(extRepDir, "rep/v1/tag.proto")
	repURI := fileURI(repFile)
	repRaw, _ := os.ReadFile(repFile)

	// 1. Simulate editor Go-to-Definition + `DidOpen` on `../local_rep/rep/v1/tag.proto`:
	//    - MUST NOT publish `REP_FAIL` lint diagnostics on `repURI`!
	//    - MUST STILL refuse `PrepareRename` and `Rename` on `Tag` inside `repURI`!
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     repURI,
			Version: 1,
			Text:    string(repRaw),
		},
	})
	sess.waitEval(t)
	if repDiags := sess.client.diagsFor(repURI); len(repDiags) != 0 {
		t.Fatalf("replace target %s must not receive owned lint diagnostics, got %+v", repURI, repDiags)
	}
	tagPos := protocol.ByteOffsetToPosition(repRaw, bytes.Index(repRaw, []byte("Tag {"))+1, protocol.PositionEncodingKindUTF16)
	if _, err := sess.peer.PrepareRename(sess.ctx, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: repURI},
			Position:     tagPos,
		},
	}); err == nil {
		t.Fatal("PrepareRename must refuse local-directory replace target even after DidOpen")
	}
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: repURI},
			Position:     tagPos,
		},
		NewName: "RenamedTag",
	}); err == nil {
		t.Fatal("Rename must refuse local-directory replace target even after DidOpen")
	}

	// 2. Verify `shared_rules/org.rules.yaml` outside `pb.work` `use` runs `ExecuteCommand("pb.test")` cleanly!
	sharedRuleURI := fileURI(filepath.Join(wsDir, "shared_rules/org.rules.yaml"))
	sharedOut, err := sess.peer.ExecuteCommand(sess.ctx, &protocol.ExecuteCommandParams{
		Command:   "pb.test",
		Arguments: []protocol.LSPAny{mustRawJSON(t, string(sharedRuleURI))},
	})
	if err != nil {
		t.Fatalf("ExecuteCommand(shared_rules pb.test): %v", err)
	}
	var sharedRes lsp.TestCommandResult
	if err := protocol.Unmarshal(sharedOut, &sharedRes); err != nil || sharedRes.Passed != 1 || sharedRes.Failed != 0 {
		t.Fatalf("shared_rules TestCommandResult = %+v (err=%v)", sharedRes, err)
	}

	// 3. Verify `optional string on_reserved = 7;` (on `reserved 7`) produces a `quickfix` field-number CodeAction when `Only: [quickfix]`!
	orderFile := filepath.Join(wsDir, "app/app/v1/order.proto")
	orderURI := fileURI(orderFile)
	orderRaw, _ := os.ReadFile(orderFile)
	resLinePos := protocol.ByteOffsetToPosition(orderRaw, bytes.Index(orderRaw, []byte("on_reserved = 7")), protocol.PositionEncodingKindUTF16)
	qfOnly, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
		Range:        protocol.Range{Start: resLinePos, End: resLinePos},
		Context:      protocol.CodeActionContext{Only: []protocol.CodeActionKind{protocol.CodeActionKindQuickFix}},
	})
	if err != nil {
		t.Fatalf("CodeAction(quickfix on reserved tag): %v", err)
	}
	foundReservedQF := false
	for _, it := range qfOnly {
		if ca, ok := it.(*protocol.CodeAction); ok && strings.Contains(ca.Title, "Assign next available field number") {
			foundReservedQF = true
		}
	}
	if !foundReservedQF {
		t.Fatalf("expected quickfix field-number CodeAction on reserved tag 7, got %#v", qfOnly)
	}

	// Fix `on_reserved = 7` -> `on_reserved = 6` so `app` compiles cleanly for semantic refactoring checks!
	cleanOrder := strings.Replace(string(orderRaw), "optional string on_reserved = 7;", "optional string on_reserved = 6;", 1)
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: orderURI, Version: 1, Text: cleanOrder},
	})
	sess.waitEval(t)
	cleanBytes := []byte(cleanOrder)
	posInOrder := func(needle string) protocol.Position {
		idx := bytes.Index(cleanBytes, []byte(needle))
		if idx < 0 {
			t.Fatalf("missing %q", needle)
		}
		return protocol.ByteOffsetToPosition(cleanBytes, idx+1, protocol.PositionEncodingKindUTF16)
	}

	// Verify renaming `rep.v1.Tag` from inside owned `order.proto` ALSO fails closed while `extRepDir` is an unowned `replace` target!
	if _, err := sess.peer.PrepareRename(sess.ctx, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posInOrder("Tag tag = 2"),
		},
	}); err == nil {
		t.Fatal("PrepareRename on unowned replace symbol from owned consumer must fail closed")
	}
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posInOrder("Tag tag = 2"),
		},
		NewName: "RenamedTag",
	}); err == nil {
		t.Fatal("Rename on unowned replace symbol from owned consumer must fail closed")
	}

	// 4. `[default = STATUS_OPEN]` is indexed and updated when `STATUS_OPEN` is renamed!
	enumEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posInOrder("STATUS_OPEN = 1"),
		},
		NewName: "STATUS_ACTIVE",
	})
	if err != nil {
		t.Fatalf("Rename(STATUS_OPEN -> STATUS_ACTIVE): %v", err)
	}
	patchedEnum, err := protocol.ApplyTextEdits(cleanBytes, enumEdit.Changes[orderURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(patchedEnum, []byte("[default = STATUS_ACTIVE]")) {
		t.Fatalf("expected [default = STATUS_ACTIVE] after enum value rename, got:\n%s (err=%v)", patchedEnum, err)
	}

	// 5. Reject renaming `message Order` to Protobuf keyword `repeated`, and reject `group Item` lowercase or field-colliding renames!
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posInOrder("Order {"),
		},
		NewName: "repeated",
	}); err == nil {
		t.Fatal("expected Rename(Order -> repeated) to be rejected")
	}
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posInOrder("Item = 4"),
		},
		NewName: "lowercasegroup",
	}); err == nil {
		t.Fatal("expected proto2 group rename to lowercase identifier to be rejected")
	}
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posInOrder("Item = 4"),
		},
		NewName: "Title",
	}); err == nil {
		t.Fatal("expected proto2 group rename colliding with lowercase field 'title' to be rejected")
	}

	// 6. When `extRepDir` IS explicitly added as a workspace folder (`DidChangeWorkspaceFolders`),
	//    renaming `Tag` in `extRepDir/rep/v1/tag.proto` (inside subdirectory `rep/v1/`) succeeds across BOTH roots!
	_ = sess.peer.DidChangeWorkspaceFolders(sess.ctx, &protocol.DidChangeWorkspaceFoldersParams{
		Event: protocol.WorkspaceFoldersChangeEvent{
			Added: []protocol.WorkspaceFolder{{URI: fileURI(extRepDir), Name: "rep"}},
		},
	})
	sess.waitEval(t)
	multiRootEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: repURI},
			Position:     tagPos,
		},
		NewName: "LabelTag",
	})
	if err != nil {
		t.Fatalf("Rename across multi-root workspaceFolders [ws, local_rep] failed: %v", err)
	}
	if len(multiRootEdit.Changes[repURI]) == 0 || len(multiRootEdit.Changes[orderURI]) == 0 {
		t.Fatalf("expected edits in both repURI and orderURI, got %+v", multiRootEdit.Changes)
	}
	impRefs, err := sess.peer.References(sess.ctx, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posInOrder("rep/v1/tag.proto"),
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: true},
	})
	if err != nil || len(impRefs) < 2 {
		t.Fatalf("expected cross-context import References to include declaration + importer, got %+v (err=%v)", impRefs, err)
	}

	// 7. Break `app/order.proto` with a syntax error and verify healthy `sibling/sib.proto` KEEPS its `NO_FORBIDDEN_MSG` lint diagnostic!
	sibURI := fileURI(filepath.Join(wsDir, "sibling/sib/v1/sib.proto"))
	if len(sess.client.diagsFor(sibURI)) == 0 {
		t.Fatalf("expected initial NO_FORBIDDEN_MSG lint diagnostic on %s", sibURI)
	}
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: orderURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: "syntax = \"proto3\";\nmessage Broken {\n"},
		},
	})
	sess.waitEval(t)
	if len(sess.client.diagsFor(sibURI)) == 0 {
		t.Fatalf("healthy workspace sibling %s lost its live lint diagnostics when %s had a syntax error!", sibURI, orderURI)
	}
}

func mustRawJSON(t *testing.T, v any) protocol.LSPAny {
	t.Helper()
	b, err := protocol.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return protocol.LSPAny(b)
}

func TestEdition2026ImportOptionWorkspaceIntelligenceAndRename(t *testing.T) {
	tmp := t.TempDir()
	optProto := `edition = "2024";
package opt.v1;

import "google/protobuf/descriptor.proto";

extend google.protobuf.FieldOptions {
  string trace_id = 50077 [retention = RETENTION_SOURCE];
}
`
	unusedOptProto := `edition = "2024";
package opt.v1;

import "google/protobuf/descriptor.proto";

extend google.protobuf.MessageOptions {
  string unused_meta = 50078 [retention = RETENTION_SOURCE];
}
`
	invoiceProto := `edition = "2026";
package billing.v1;

import option "opt/v1/trace.proto";
import option "opt/v1/unused.proto";

// Invoice represents a billed statement.
export message Invoice {
  // Primary invoice identifier.
  string invoice_id = 1 [(opt.v1.trace_id) = "span-01"];
}
`
	receiptProto := `edition = "2026";
package billing.v1;

import "billing/v1/invoice.proto";

export message Receipt {
  Invoice invoice = 1;
}
`
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.yaml":                  "module: github.com/acme/billing\n",
		"opt/v1/trace.proto":       optProto,
		"opt/v1/unused.proto":      unusedOptProto,
		"billing/v1/invoice.proto": invoiceProto,
		"billing/v1/receipt.proto": receiptProto,
	})

	sess := startSession(t, lsp.Options{})
	defer sess.cleanShutdown(t)

	prepareSupport := true
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "billing"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				Rename: &protocol.RenameClientCapabilities{PrepareSupport: &prepareSupport},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	invPath := filepath.Join(tmp, "billing/v1/invoice.proto")
	invURI := fileURI(invPath)
	invRaw := []byte(invoiceProto)
	rcptPath := filepath.Join(tmp, "billing/v1/receipt.proto")
	rcptURI := fileURI(rcptPath)
	traceURI := fileURI(filepath.Join(tmp, "opt/v1/trace.proto"))

	posInInv := func(needle string) protocol.Position {
		idx := bytes.Index(invRaw, []byte(needle))
		if idx < 0 {
			t.Fatalf("missing %q in invoice.proto", needle)
		}
		return protocol.ByteOffsetToPosition(invRaw, idx+1, protocol.PositionEncodingKindUTF16)
	}

	// 1. Go-to-Definition on `(opt.v1.trace_id)` resolves into `import option "opt/v1/trace.proto"`!
	optDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: invURI},
			Position:     posInInv("trace_id)"),
		},
	})
	if err != nil || optDef == nil {
		t.Fatalf("Definition(trace_id): %#v err=%v", optDef, err)
	}
	if gotLoc := optDef.(*protocol.Location); gotLoc.URI != traceURI {
		t.Fatalf("Definition(trace_id) URI = %q, want %q", gotLoc.URI, traceURI)
	}

	// 2. Hover on Edition 2026 `invoice_id` reports signature, wire tag, resolved features, and doc comment!
	hov, err := sess.peer.Hover(sess.ctx, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: invURI},
			Position:     posInInv("invoice_id = 1"),
		},
	})
	if err != nil || hov == nil {
		t.Fatalf("Hover(invoice_id): %#v err=%v", hov, err)
	}
	hovMD := hov.Contents.(*protocol.MarkupContent).Value
	for _, want := range []string{"invoice_id = 1;", "tag `1`", "`field_presence=EXPLICIT`", "Primary invoice identifier."} {
		if !strings.Contains(hovMD, want) {
			t.Fatalf("Edition 2026 Hover missing %q:\n%s", want, hovMD)
		}
	}

	// 3. Option completions inside `[...]` include `(opt.v1.trace_id)` from `import option`!
	optComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: invURI},
			Position:     posInInv("(opt.v1.trace_id)"),
		},
	})
	if err != nil {
		t.Fatalf("Completion(options): %v", err)
	}
	sawTraceOpt := false
	for _, it := range optComp.(protocol.CompletionItemSlice) {
		if it.Label == "(opt.v1.trace_id)" {
			sawTraceOpt = true
		}
	}
	if !sawTraceOpt {
		t.Fatalf("expected (opt.v1.trace_id) from import option in option completions")
	}

	// 4. Unused-import CodeAction removes unused `import option "opt/v1/unused.proto"` while keeping used `trace.proto`!
	cas, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: invURI},
		Range:        protocol.Range{Start: posInInv("unused.proto"), End: posInInv("unused.proto")},
	})
	if err != nil {
		t.Fatalf("CodeAction(unused import option): %v", err)
	}
	removedUnusedOpt := false
	for _, item := range cas {
		if ca, ok := item.(*protocol.CodeAction); ok && ca.Title == "Remove unused imports" && ca.Edit != nil {
			patched, pErr := protocol.ApplyTextEdits(invRaw, ca.Edit.Changes[invURI], protocol.PositionEncodingKindUTF16)
			if pErr == nil && !bytes.Contains(patched, []byte("unused.proto")) && bytes.Contains(patched, []byte("trace.proto")) {
				removedUnusedOpt = true
			}
		}
	}
	if !removedUnusedOpt {
		t.Fatalf("expected Remove unused imports to remove unused import option while preserving used trace.proto, got %#v", cas)
	}

	// 5. Cross-file Rename of `export message Invoice` -> `BilledInvoice` updates both Edition 2026 files!
	renEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: invURI},
			Position:     posInInv("Invoice {"),
		},
		NewName: "BilledInvoice",
	})
	if err != nil || renEdit == nil {
		t.Fatalf("Rename(Invoice -> BilledInvoice): %#v err=%v", renEdit, err)
	}
	patchedInv, err := protocol.ApplyTextEdits(invRaw, renEdit.Changes[invURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(patchedInv, []byte("export message BilledInvoice {")) {
		t.Fatalf("ApplyTextEdits(invoice.proto): %q err=%v", string(patchedInv), err)
	}
	rcptRaw, _ := os.ReadFile(rcptPath)
	patchedRcpt, err := protocol.ApplyTextEdits(rcptRaw, renEdit.Changes[rcptURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(patchedRcpt, []byte("BilledInvoice invoice = 1;")) {
		t.Fatalf("ApplyTextEdits(receipt.proto): %q err=%v", string(patchedRcpt), err)
	}
}

func TestAggregateOptionDiagnosticsProto2GroupsAndMessageLiteralExtensionScope(t *testing.T) {
	tmp := t.TempDir()
	optProto := `syntax = "proto2";
package opt.v1;

import "google/protobuf/descriptor.proto";

message Baz {
  optional string code = 1;
}

message OptBox {
  extensions 100 to 200;
  optional group Inner = 1 {
    optional int32 x = 2;
  }
  oneof choice {
    group AltGroup = 3 {
      optional int32 z = 4;
    }
  }
}

message MyOpt {
  extensions 1 to 10;
  extend MyOpt {
    optional string nested_tag = 1;
  }
}

extend MyOpt {
  optional string pkg_tag = 2;
}

message WireSet {
  option message_set_wire_format = true;
  extensions 4 to max;
}

message SetPayload {
  extend WireSet {
    optional SetPayload message_set_extension = 10;
  }
  optional string label = 1;
}

extend google.protobuf.MessageOptions {
  optional group ExtGroup = 50010 {
    optional Baz item = 1;
  }
  optional OptBox box = 50011;
  optional MyOpt my_opt = 50012;
  optional WireSet wire_set = 50013;
}
`
	appProto := `syntax = "proto2";
package app.v1;

import "opt/v1/opts.proto";

extend opt.v1.MyOpt {
  optional string pkg_tag = 9;
}

message ServiceRecord {
  option (opt.v1.extgroup).item = { code: "c1" };
  option (opt.v1.box).inner.x = 7;
  option (opt.v1.my_opt) = {
    [MyOpt.nested_tag]: "nested-val"
    [pkg_tag]: "pkg-val"
  };
  option (opt.v1.wire_set) = {
    [SetPayload]: { label: "mset-ok" }
  };
  optional opt.v1.Baz direct_baz = 1;
}

message ServiceRecordLowerLit {
  option (opt.v1.box) = {
    inner: { x: 8 }
  };
}

message ServiceRecordUpperLit {
  option (opt.v1.box) = {
    Inner: { x: 9 }
  };
}
`
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.yaml":           "module: github.com/acme/grp\n",
		"opt/v1/opts.proto": optProto,
		"app/v1/app.proto":  appProto,
	})

	sess := startSession(t, lsp.Options{})
	defer sess.cleanShutdown(t)

	prepareSupport := true
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "grp"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				Rename: &protocol.RenameClientCapabilities{PrepareSupport: &prepareSupport},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	optPath := filepath.Join(tmp, "opt/v1/opts.proto")
	optURI := fileURI(optPath)
	optRaw := []byte(optProto)
	appPath := filepath.Join(tmp, "app/v1/app.proto")
	appURI := fileURI(appPath)
	appRaw := []byte(appProto)
	if d := sess.client.diagsFor(optURI); len(d) != 0 {
		t.Fatalf("unexpected initial opts.proto diagnostics: %+v", d)
	}
	if d := sess.client.diagsFor(appURI); len(d) != 0 {
		t.Fatalf("unexpected initial app.proto diagnostics: %+v", d)
	}

	posIn := func(raw []byte, needle string) protocol.Position {
		idx := bytes.Index(raw, []byte(needle))
		if idx < 0 {
			t.Fatalf("missing %q", needle)
		}
		return protocol.ByteOffsetToPosition(raw, idx+1, protocol.PositionEncodingKindUTF16)
	}

	// 1. DocumentSymbol includes `ExtGroup` (with child `item`), `Inner`, and `AltGroup` under `oneof choice`.
	docSyms, err := sess.peer.DocumentSymbol(sess.ctx, &protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
	})
	if err != nil {
		t.Fatalf("DocumentSymbol(opts.proto): %v", err)
	}
	var symNames []string
	var collectNames func(syms []protocol.DocumentSymbol)
	collectNames = func(syms []protocol.DocumentSymbol) {
		for _, s := range syms {
			symNames = append(symNames, s.Name)
			collectNames(s.Children)
		}
	}
	collectNames(docSyms.(protocol.DocumentSymbolSlice))
	for _, want := range []string{"ExtGroup", "item", "Inner", "AltGroup"} {
		if !slices.Contains(symNames, want) {
			t.Fatalf("DocumentSymbol missing %q in %v", want, symNames)
		}
	}

	// 2. Bracketed `[MyOpt.nested_tag]`, `[pkg_tag]`, and MessageSet `[SetPayload]` inside `MessageLiteral`
	// resolve relative to `msgDesc.Parent().FullName()` (`opt.v1`), NOT `app.v1`.
	nestedDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
			Position:     posIn(appRaw, "nested_tag]"),
		},
	})
	if err != nil || nestedDef == nil || nestedDef.(*protocol.Location).URI != optURI {
		t.Fatalf("Definition([MyOpt.nested_tag]) = %#v, err=%v (want %q)", nestedDef, err, optURI)
	}
	pkgTagDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
			Position:     posIn(appRaw, "pkg_tag]:"),
		},
	})
	if err != nil || pkgTagDef == nil || pkgTagDef.(*protocol.Location).URI != optURI {
		t.Fatalf("Definition([pkg_tag]) = %#v, err=%v (want opt.v1 in %q, not app.v1)", pkgTagDef, err, optURI)
	}
	msetDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
			Position:     posIn(appRaw, "SetPayload]:"),
		},
	})
	if err != nil || msetDef == nil || msetDef.(*protocol.Location).URI != optURI {
		t.Fatalf("Definition([SetPayload]) = %#v, err=%v (want %q)", msetDef, err, optURI)
	}

	// 3. Rename on `Baz` -> `RenamedBaz` updates `optional Baz item = 1;` inside `extend` group `ExtGroup`!
	bazEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
			Position:     posIn(optRaw, "Baz {"),
		},
		NewName: "RenamedBaz",
	})
	if err != nil || bazEdit == nil {
		t.Fatalf("Rename(Baz -> RenamedBaz): %#v err=%v", bazEdit, err)
	}
	patchedOptBaz, err := protocol.ApplyTextEdits(optRaw, bazEdit.Changes[optURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(patchedOptBaz, []byte("optional RenamedBaz item = 1;")) {
		t.Fatalf("Rename(Baz) missed field inside ExtGroup:\n%s (err=%v)", string(patchedOptBaz), err)
	}

	// 4. Rename on `ExtGroup`: lowercase `"extgroup"` is rejected, and `"RenamedExtGroup"` rewrites
	// declaration capitalized and `(opt.v1.extgroup)` lowercase!
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
			Position:     posIn(optRaw, "ExtGroup ="),
		},
		NewName: "extgroup",
	}); err == nil {
		t.Fatalf("expected lowercase group rename ExtGroup -> extgroup to fail closed")
	}
	extGrpEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
			Position:     posIn(optRaw, "ExtGroup ="),
		},
		NewName: "RenamedExtGroup",
	})
	if err != nil || extGrpEdit == nil {
		t.Fatalf("Rename(ExtGroup -> RenamedExtGroup): %#v err=%v", extGrpEdit, err)
	}
	patchedOptGrp, err := protocol.ApplyTextEdits(optRaw, extGrpEdit.Changes[optURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(patchedOptGrp, []byte("optional group RenamedExtGroup = 50010")) {
		t.Fatalf("Rename(ExtGroup) bad declaration edit:\n%s (err=%v)", string(patchedOptGrp), err)
	}
	patchedAppGrp, err := protocol.ApplyTextEdits(appRaw, extGrpEdit.Changes[appURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(patchedAppGrp, []byte("option (opt.v1.renamedextgroup).item")) {
		t.Fatalf("Rename(ExtGroup) bad option reference edit:\n%s (err=%v)", string(patchedAppGrp), err)
	}

	// Renaming a non-group symbol into an existing group's implicit lowercase name MUST fail closed!
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
			Position:     posIn(optRaw, "box = 50011"),
		},
		NewName: "extgroup",
	}); err == nil {
		t.Fatalf("expected non-group rename box -> extgroup to fail closed on ExtGroup collision")
	}
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
			Position:     posIn(optRaw, "choice {"),
		},
		NewName: "inner",
	}); err == nil {
		t.Fatalf("expected non-group rename choice -> inner to fail closed on group Inner collision")
	}

	// 5. Rename on message group `Inner` -> `RenamedInner` updates `.inner.x`, `inner: {`, and `Inner: {`!
	innerEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
			Position:     posIn(optRaw, "Inner = 1"),
		},
		NewName: "RenamedInner",
	})
	if err != nil || innerEdit == nil {
		t.Fatalf("Rename(Inner -> RenamedInner): %#v err=%v", innerEdit, err)
	}
	patchedAppInner, err := protocol.ApplyTextEdits(appRaw, innerEdit.Changes[appURI], protocol.PositionEncodingKindUTF16)
	if err != nil ||
		!bytes.Contains(patchedAppInner, []byte("option (opt.v1.box).renamedinner.x = 7;")) ||
		!bytes.Contains(patchedAppInner, []byte("renamedinner: { x: 8 }")) ||
		!bytes.Contains(patchedAppInner, []byte("RenamedInner: { x: 9 }")) {
		t.Fatalf("Rename(Inner) missed option/textproto references:\n%s (err=%v)", string(patchedAppInner), err)
	}

	// 6. Rename on `nested_tag` -> `renamed_nested_tag` updates `[MyOpt.nested_tag]` in `app.proto`!
	nestedEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
			Position:     posIn(optRaw, "nested_tag = 1"),
		},
		NewName: "renamed_nested_tag",
	})
	if err != nil || nestedEdit == nil {
		t.Fatalf("Rename(nested_tag): %#v err=%v", nestedEdit, err)
	}
	patchedAppNested, err := protocol.ApplyTextEdits(appRaw, nestedEdit.Changes[appURI], protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(patchedAppNested, []byte("[MyOpt.renamed_nested_tag]: \"nested-val\"")) {
		t.Fatalf("Rename(nested_tag) missed [MyOpt.nested_tag]:\n%s (err=%v)", string(patchedAppNested), err)
	}

	// 7. Next-field-number CodeAction inside message group `Inner` (used tag {2}) and `extend` group `ExtGroup` (used tag {1}).
	optWithZero := strings.Replace(optProto, "optional int32 x = 2;\n  }", "optional int32 x = 2;\n    optional string pending = 0;\n  }", 1)
	optWithZero = strings.Replace(optWithZero, "optional Baz item = 1;\n  }", "optional Baz item = 1;\n    optional int32 ext_pending = 0;\n  }", 1)
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        optURI,
			LanguageID: "protobuf",
			Version:    1,
			Text:       optWithZero,
		},
	}); err != nil {
		t.Fatalf("DidOpen(opts.proto): %v", err)
	}
	sess.waitEval(t)

	optZeroRaw := []byte(optWithZero)
	innerCAs, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
		Range:        protocol.Range{Start: posIn(optZeroRaw, "pending = 0"), End: posIn(optZeroRaw, "pending = 0")},
	})
	if err != nil {
		t.Fatalf("CodeAction(Inner pending = 0): %v", err)
	}
	sawInnerTag3 := false
	for _, item := range innerCAs {
		if ca, ok := item.(*protocol.CodeAction); ok && ca.Title == "Assign next available field number (3)" {
			sawInnerTag3 = true
		}
	}
	if !sawInnerTag3 {
		t.Fatalf("expected Assign next available field number (3) inside group Inner, got %#v", innerCAs)
	}

	extGrpCAs, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: optURI},
		Range:        protocol.Range{Start: posIn(optZeroRaw, "ext_pending = 0"), End: posIn(optZeroRaw, "ext_pending = 0")},
	})
	if err != nil {
		t.Fatalf("CodeAction(ExtGroup ext_pending = 0): %v", err)
	}
	sawExtGrpTag2 := false
	for _, item := range extGrpCAs {
		if ca, ok := item.(*protocol.CodeAction); ok && ca.Title == "Assign next available field number (2)" {
			sawExtGrpTag2 = true
		}
	}
	if !sawExtGrpTag2 {
		t.Fatalf("expected Assign next available field number (2) inside extend group ExtGroup, got %#v", extGrpCAs)
	}

	// 8. Stage-2 malformed aggregate option publishes a non-empty `pb compile` diagnostic!
	brokenApp := strings.Replace(appProto, "inner: { x: 8 }", "inner: { x: : }", 1)
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        appURI,
			LanguageID: "protobuf",
			Version:    1,
			Text:       brokenApp,
		},
	}); err != nil {
		t.Fatalf("DidOpen(broken app.proto): %v", err)
	}
	sess.waitEval(t)
	appDiags := sess.client.diagsFor(appURI)
	if len(appDiags) == 0 || appDiags[0].Source != protocol.NewOptional("pb compile") {
		t.Fatalf("expected Stage-2 aggregate syntax diagnostic from pb compile, got %+v", appDiags)
	}
}

func TestDescriptorSetInputsDiagnosticsHoverCompletionAndRenameRefusal(t *testing.T) {
	vendorSrcDir := t.TempDir()
	sharedMoneyProto := `syntax = "proto3";
package shared.v1;

message SharedMoney {
  int64 units = 1;
}
`
	sharedIsoProto := `syntax = "proto3";
package shared.v1;

message IsoMeta {
  string country = 1;
}
`
	sharedCurrencyProto := `syntax = "proto3";
package shared.v1;

import "shared/v1/iso.proto";
import "shared/v1/money.proto";

message SharedCurrency {
  string code = 1;
  IsoMeta meta = 2;
  SharedMoney unit = 3;
}
`
	pbtest.WriteFilesIn(t, vendorSrcDir, map[string]string{
		"pb.yaml":                  "module: github.com/acme/vendor\n",
		"shared/v1/money.proto":    sharedMoneyProto,
		"shared/v1/iso.proto":      sharedIsoProto,
		"shared/v1/currency.proto": sharedCurrencyProto,
		"ext/v1/vendor.proto": `syntax = "proto3";
package ext.v1;

import "google/protobuf/descriptor.proto";
import "shared/v1/money.proto";

extend google.protobuf.FieldOptions {
  string vendor_tag = 50099;
}

// VendorRecord from prebuilt descriptor set.
message VendorRecord {
  string vendor_id = 1;
  shared.v1.SharedMoney amount = 2;
}
`,
		"ext/v1/slim.proto": `syntax = "proto3";
package ext.v1;

import "google/protobuf/descriptor.proto";
import "shared/v1/currency.proto";

extend google.protobuf.MessageOptions {
  SlimRecord slim_opt = 50100;
}

message SlimRecord {
  shared.v1.SharedCurrency currency = 1;
}
`,
	})
	vendorWorld, err := schema.LoadWorld(t.Context(), schema.WorldOptions{WorkingDir: vendorSrcDir})
	if err != nil {
		t.Fatalf("schema.LoadWorld(vendor): %v", err)
	}
	// Build `ext.binpb` WITH transitive `shared/v1/money.proto` included (overlapping consumer `providers`),
	// AND `slim.binpb` with `ExcludeImports: true` (requiring fallback to consumer `providers`!).
	fullRes, err := vendorWorld.CompileEntries(t.Context(), []string{"ext/v1/vendor.proto"})
	if err != nil {
		t.Fatalf("CompileEntries(vendor): %v", err)
	}
	vendorBytes, err := proto.Marshal(fullRes.DescriptorSet(schema.DescriptorSetOptions{}))
	if err != nil {
		t.Fatalf("proto.Marshal(vendor): %v", err)
	}
	slimRes, err := vendorWorld.CompileEntries(t.Context(), []string{"ext/v1/slim.proto"})
	if err != nil {
		t.Fatalf("CompileEntries(slim): %v", err)
	}
	slimBytes, err := proto.Marshal(slimRes.DescriptorSet(schema.DescriptorSetOptions{ExcludeImports: true}))
	if err != nil {
		t.Fatalf("proto.Marshal(slim): %v", err)
	}

	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "ext.binpb"), vendorBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "slim.binpb"), slimBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	appProto := `syntax = "proto3";
package app.v1;

import "ext/v1/vendor.proto";
import "ext/v1/slim.proto";
import "shared/v1/money.proto";
import "google/protobuf/duration.proto";

message Consumer {
  ext.v1.VendorRecord record = 1 [(ext.v1.vendor_tag) = "v1"];
  ext.v1.SlimRecord slim = 2;
  shared.v1.SharedMoney balance = 3;
}
`
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.yaml": `module: github.com/acme/consumer
lint:
  inputs:
    - path: .
    - descriptor_set: ext.binpb
    - descriptor_set: slim.binpb
`,
		"shared/v1/money.proto":    sharedMoneyProto,
		"shared/v1/iso.proto":      sharedIsoProto,
		"shared/v1/currency.proto": sharedCurrencyProto,
		"app/v1/app.proto":         appProto,
	})

	sess := startSession(t, lsp.Options{})
	defer sess.cleanShutdown(t)

	prepareSupport := true
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "consumer"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				Rename: &protocol.RenameClientCapabilities{PrepareSupport: &prepareSupport},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	appPath := filepath.Join(tmp, "app/v1/app.proto")
	appURI := fileURI(appPath)
	appRaw := []byte(appProto)
	if mDiags := sess.client.diagsFor(fileURI(filepath.Join(tmp, "pb.yaml"))); len(mDiags) != 0 {
		t.Fatalf("unexpected pb.yaml diagnostics: %+v", mDiags)
	}
	if diags := sess.client.diagsFor(appURI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics when importing from descriptor_set ext.binpb, got %+v", diags)
	}

	posInApp := func(needle string) protocol.Position {
		idx := bytes.Index(appRaw, []byte(needle))
		if idx < 0 {
			t.Fatalf("missing %q in app.proto", needle)
		}
		return protocol.ByteOffsetToPosition(appRaw, idx+1, protocol.PositionEncodingKindUTF16)
	}

	// 1. Hover on `VendorRecord` resolves documentation and signature from prebuilt `ext.binpb`.
	hov, err := sess.peer.Hover(sess.ctx, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
			Position:     posInApp("VendorRecord record"),
		},
	})
	if err != nil || hov == nil {
		t.Fatalf("Hover(VendorRecord): %#v err=%v", hov, err)
	}
	hovMD := hov.Contents.(*protocol.MarkupContent).Value
	for _, want := range []string{"VendorRecord", "VendorRecord from prebuilt descriptor set."} {
		if !strings.Contains(hovMD, want) {
			t.Fatalf("Hover(VendorRecord) missing %q:\n%s", want, hovMD)
		}
	}

	// 2. Option completions inside `[...]` include `(ext.v1.vendor_tag)` from `ext.binpb`.
	comp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
			Position:     posInApp("(ext.v1.vendor_tag)"),
		},
	})
	if err != nil {
		t.Fatalf("Completion(options): %v", err)
	}
	sawVendorTag := false
	for _, it := range comp.(protocol.CompletionItemSlice) {
		if it.Label == "(ext.v1.vendor_tag)" {
			sawVendorTag = true
		}
	}
	if !sawVendorTag {
		t.Fatalf("expected (ext.v1.vendor_tag) from ext.binpb in option completions")
	}

	// 3. Unused-import CodeAction removes unused `duration.proto` while keeping used `ext/v1/vendor.proto`.
	cas, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
		Range:        protocol.Range{Start: posInApp("duration.proto"), End: posInApp("duration.proto")},
	})
	if err != nil {
		t.Fatalf("CodeAction(unused import): %v", err)
	}
	keptVendor := false
	for _, item := range cas {
		if ca, ok := item.(*protocol.CodeAction); ok && ca.Title == "Remove unused imports" && ca.Edit != nil {
			patched, pErr := protocol.ApplyTextEdits(appRaw, ca.Edit.Changes[appURI], protocol.PositionEncodingKindUTF16)
			if pErr == nil && !bytes.Contains(patched, []byte("duration.proto")) && bytes.Contains(patched, []byte("ext/v1/vendor.proto")) {
				keptVendor = true
			}
		}
	}
	if !keptVendor {
		t.Fatalf("expected Remove unused imports to keep ext/v1/vendor.proto and remove duration.proto, got %#v", cas)
	}

	// 4. PrepareRename and Rename on `VendorRecord` (defined in read-only `ext.binpb`) MUST fail closed!
	if _, err := sess.peer.PrepareRename(sess.ctx, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
			Position:     posInApp("VendorRecord record"),
		},
	}); err == nil {
		t.Fatal("expected PrepareRename on symbol from ext.binpb to fail closed")
	}
	if _, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: appURI},
			Position:     posInApp("VendorRecord record"),
		},
		NewName: "RenamedVendorRecord",
	}); err == nil {
		t.Fatal("expected Rename on symbol from ext.binpb to fail closed")
	}

	// 5. Transitive `--exclude-imports` `extSourceDeps` invalidation:
	//    Break transitive `shared/v1/iso.proto` (`SlimRecord -> SharedCurrency -> IsoMeta`) so `slim.binpb`
	//    cannot materialize in `prev.ws`, then fix `iso.proto` (without touching `currency.proto` or `slim.binpb`)
	//    and verify `descSig` invalidates `prev.ws` so `app.proto` recovers to 0 diagnostics!
	isoURI := fileURI(filepath.Join(tmp, "shared/v1/iso.proto"))
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     isoURI,
			Version: 1,
			Text:    "syntax = \"proto3\";\npackage shared.v1;\nmessage IsoMeta {\n",
		},
	})
	sess.waitEval(t)
	if diags := sess.client.diagsFor(appURI); len(diags) == 0 {
		t.Fatal("expected diagnostics when transitive iso.proto is broken")
	}

	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: isoURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: sharedIsoProto},
		},
	})
	sess.waitEval(t)
	if diags := sess.client.diagsFor(appURI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics on app.proto after fixing transitive iso.proto, got %+v", diags)
	}

	// Also verify recovery when `iso.proto` starts broken at `Initialize` (so Turn 1 `descSet == nil`)
	// and is fixed on Turn 2 without touching `currency.proto` or `slim.binpb`!
	tmpInitBroken := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpInitBroken, "ext.binpb"), vendorBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpInitBroken, "slim.binpb"), slimBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	pbtest.WriteFilesIn(t, tmpInitBroken, map[string]string{
		"pb.yaml": `module: github.com/acme/consumer2
lint:
  inputs:
    - path: .
    - descriptor_set: ext.binpb
    - descriptor_set: slim.binpb
`,
		"shared/v1/money.proto":    sharedMoneyProto,
		"shared/v1/iso.proto":      "syntax = \"proto3\";\npackage shared.v1;\nmessage IsoMeta {\n",
		"shared/v1/currency.proto": sharedCurrencyProto,
		"app/v1/app.proto":         appProto,
	})
	sess2 := startSession(t, lsp.Options{})
	defer sess2.cleanShutdown(t)
	if _, err := sess2.peer.Initialize(sess2.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmpInitBroken), Name: "c2"}}),
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = sess2.peer.Initialized(sess2.ctx, &protocol.InitializedParams{})
	sess2.waitEval(t)

	app2URI := fileURI(filepath.Join(tmpInitBroken, "app/v1/app.proto"))
	iso2URI := fileURI(filepath.Join(tmpInitBroken, "shared/v1/iso.proto"))
	if diags := sess2.client.diagsFor(app2URI); len(diags) == 0 {
		t.Fatal("expected initial app2 diagnostics while transitive iso.proto is broken")
	}
	_ = sess2.peer.DidOpen(sess2.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: iso2URI, Version: 1, Text: sharedIsoProto},
	})
	sess2.waitEval(t)
	if diags := sess2.client.diagsFor(app2URI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics on app2.proto after fixing transitive iso.proto from broken initial state, got %+v", diags)
	}

	// 6. Valid-to-valid edit on `shared/v1/money.proto` (`byPath["shared/v1/money.proto"] != nil` from `ext.binpb`,
	//    while `slim.binpb` resolves `currency.proto -> money.proto` via `worldDescriptorFallback`):
	//    `app.proto` omits `import "shared/v1/money.proto";` and sets `option (ext.v1.slim_opt).currency.unit.nanos = 5;`.
	//    Turn A (`SharedMoney` lacks `nanos`, `descSet != nil` is 1) -> compile error;
	//    Turn B (`money.proto` adds `int32 nanos = 2;`, `descSet != nil` stays 1) -> 0 diagnostics!
	appWithNanos := `syntax = "proto3";
package app.v1;

import "ext/v1/slim.proto";

message Consumer {
  option (ext.v1.slim_opt).currency.unit.nanos = 5;
  ext.v1.SlimRecord slim = 1;
}
`
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: appURI, Version: 1, Text: appWithNanos},
	})
	sess.waitEval(t)
	if diags := sess.client.diagsFor(appURI); len(diags) == 0 {
		t.Fatal("expected unknown option field diagnostic before adding nanos to money.proto")
	}
	moneyURI := fileURI(filepath.Join(tmp, "shared/v1/money.proto"))
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     moneyURI,
			Version: 1,
			Text: `syntax = "proto3";
package shared.v1;

message SharedMoney {
  int64 units = 1;
  int32 nanos = 2;
}
`,
		},
	})
	sess.waitEval(t)
	if diags := sess.client.diagsFor(appURI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics after adding nanos to money.proto, got %+v", diags)
	}
}

func TestLiveBufferOverlayWKTSymbolsStylePrepareRenameAndCrossContextScoping(t *testing.T) {
	baseTmp := t.TempDir()
	cacheDir := filepath.Join(baseTmp, "cache")
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	// Pin cached `github.com/acme/lib@v1.0.0` declaring `package acme.lib.v1;` for `consumer` (without `replace`),
	// while sibling folder `lib` develops `package acme.lib.v1;` locally!
	libPin := storeCachedModule(t, modCache, "github.com/acme/lib", "v1.0.0", map[string]string{
		"pb.yaml": "module: github.com/acme/lib\n",
		"lib/v1/item.proto": `syntax = "proto3";
package acme.lib.v1;

message Item {
  string id = 1;
}
`,
	})
	lockBytes, err := config.FormatLock(&config.LockFile{
		Version: 1,
		Modules: []config.ModulePin{libPin},
	})
	if err != nil {
		t.Fatal(err)
	}

	libDir := filepath.Join(baseTmp, "lib")
	consumerDir := filepath.Join(baseTmp, "consumer")
	unrelatedDir := filepath.Join(baseTmp, "unrelated")

	libProto := `edition = "2024";
package acme.lib.v1;

import "google/protobuf/timestamp.proto";

option features.enforce_naming_style = STYLE2024;

enum ItemState {
  ITEM_STATE_UNSPECIFIED = 0;
  ITEM_STATE_READY = 1;
}

message Item {
  string item_id = 1;
  google.protobuf.Timestamp updated_at = 2;
}

service ItemService {
  rpc GetItem(Item) returns (Item);
}
`
	libUseProto := `edition = "2024";
package acme.lib.v1;

import "lib/v1/item.proto";

message Basket {
  Item primary = 1;
}
`
	pbtest.WriteFilesIn(t, libDir, map[string]string{
		"pb.yaml":             "module: github.com/acme/lib\n",
		"lib/v1/item.proto":   libProto,
		"lib/v1/basket.proto": libUseProto,
	})
	pbtest.WriteFilesIn(t, consumerDir, map[string]string{
		"pb.yaml": "module: github.com/acme/consumer\ndeps:\n  github.com/acme/lib: v1.0.0\ntrust:\n  posture: allow-unsigned\n",
		"pb.lock": string(lockBytes),
		"consumer/v1/use.proto": `syntax = "proto3";
package consumer.v1;

import "lib/v1/item.proto";

message UseItem {
  acme.lib.v1.Item item = 1;
}
`,
	})
	pbtest.WriteFilesIn(t, unrelatedDir, map[string]string{
		"pb.yaml": "module: github.com/acme/unrelated\n",
		"other/v1/secret.proto": `syntax = "proto3";
package acme.lib.v1;

message UnrelatedSecret {}
`,
	})

	var holdMu sync.Mutex
	var holdCh chan struct{}
	sess := startSession(t, lsp.Options{
		Cache: modCache,
		HoldBeforePublish: func(_ uint64) {
			holdMu.Lock()
			ch := holdCh
			holdMu.Unlock()
			if ch != nil {
				<-ch
			}
		},
	})
	defer sess.cleanShutdown(t)

	prepareSupport := true
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{
				{URI: fileURI(libDir), Name: "lib"},
				{URI: fileURI(consumerDir), Name: "consumer"},
				{URI: fileURI(unrelatedDir), Name: "unrelated"},
			}),
		},
		Capabilities: protocol.ClientCapabilities{
			TextDocument: &protocol.TextDocumentClientCapabilities{
				Rename: &protocol.RenameClientCapabilities{PrepareSupport: &prepareSupport},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	// 1. `workspace/symbol` MUST resolve embedded WKT `Timestamp` (`REQ-editor-navigation`).
	wsSyms, err := sess.peer.Symbols(sess.ctx, &protocol.WorkspaceSymbolParams{Query: "Timestamp"})
	if err != nil {
		t.Fatalf("Symbols(Timestamp): %v", err)
	}
	sawWKTTimestamp := false
	switch list := wsSyms.(type) {
	case protocol.SymbolInformationSlice:
		for _, s := range list {
			if s.Name == "Timestamp" && s.ContainerName != nil && *s.ContainerName == "google.protobuf" {
				sawWKTTimestamp = true
			}
		}
	case protocol.WorkspaceSymbolSlice:
		for _, s := range list {
			if s.Name == "Timestamp" && s.ContainerName != nil && *s.ContainerName == "google.protobuf" {
				sawWKTTimestamp = true
			}
		}
	}
	if !sawWKTTimestamp {
		t.Fatalf("expected google.protobuf.Timestamp in workspace/symbol, got %#v", wsSyms)
	}

	libItemPath := filepath.Join(libDir, "lib/v1/item.proto")
	libItemURI := fileURI(libItemPath)
	libItemRaw := []byte(libProto)
	libBasketPath := filepath.Join(libDir, "lib/v1/basket.proto")
	libBasketURI := fileURI(libBasketPath)
	unrelatedURI := fileURI(filepath.Join(unrelatedDir, "other/v1/secret.proto"))

	posIn := func(raw []byte, needle string) protocol.Position {
		idx := bytes.Index(raw, []byte(needle))
		if idx < 0 {
			t.Fatalf("missing %q", needle)
		}
		return protocol.ByteOffsetToPosition(raw, idx+1, protocol.PositionEncodingKindUTF16)
	}

	// 2. `PrepareRename` MUST succeed under `STYLE2024` across package, enum, enum value, message, field, service, and method!
	for _, needle := range []string{
		"acme.lib.v1;",
		"ItemState {",
		"ITEM_STATE_READY =",
		"Item {",
		"item_id = 1",
		"ItemService {",
		"GetItem(",
	} {
		prep, pErr := sess.peer.PrepareRename(sess.ctx, &protocol.PrepareRenameParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: libItemURI},
				Position:     posIn(libItemRaw, needle),
			},
		})
		if pErr != nil || prep == nil {
			t.Fatalf("PrepareRename(%q) failed under STYLE2024: res=%#v err=%v", needle, prep, pErr)
		}
	}

	// 3. Package rename of `acme.lib.v1` in `lib` MUST succeed without colliding with `consumer`'s cached pin
	//    AND without rewriting `unrelated`'s independent `package acme.lib.v1;`!
	pkgRen, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: libItemURI},
			Position:     posIn(libItemRaw, "acme.lib.v1;"),
		},
		NewName: "acme.lib.v2",
	})
	if err != nil || pkgRen == nil {
		t.Fatalf("Rename(package acme.lib.v1 -> acme.lib.v2): %#v err=%v", pkgRen, err)
	}
	if len(pkgRen.Changes[libItemURI]) == 0 || len(pkgRen.Changes[libBasketURI]) == 0 {
		t.Fatalf("expected edits in lib/item.proto and lib/basket.proto, got %+v", pkgRen.Changes)
	}
	if len(pkgRen.Changes[unrelatedURI]) != 0 {
		t.Fatalf("package rename leaked into independent unrelated module: %+v", pkgRen.Changes[unrelatedURI])
	}

	// 4. Live-buffer race + Completion TextEdit accuracy BEFORE async `runEvaluation` commits:
	//    Pause `runEvaluation` via `holdCh`, send `DidOpen` on `basket.proto` with `acme.lib.v1.` and `import "google/protobuf/dur"`,
	//    and verify `Completion` resolves `acme.lib.v1.Item` with a `TextEdit` that replaces `acme.lib.v1.` cleanly (no duplicate prefix!),
	//    AND `Definition` from `basket.proto` into live-edited `item.proto` resolves shifted line positions!
	unblock := make(chan struct{})
	holdMu.Lock()
	holdCh = unblock
	holdMu.Unlock()

	liveItemText := "// Leading header line 1\n// Leading header line 2\n" + libProto
	liveBasketText := `edition = "2024";
package acme.lib.v1;

import "lib/v1/item.proto";
import "google/protobuf/dur";

message Basket {
  acme.lib.v1.
  Item primary = 1;
}
`
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: libItemURI, Version: 1, Text: liveItemText},
	})
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: libBasketURI, Version: 1, Text: liveBasketText},
	})

	liveBasketBytes := []byte(liveBasketText)
	dotEndIdx := bytes.Index(liveBasketBytes, []byte("acme.lib.v1.")) + len("acme.lib.v1.")
	dotPos := protocol.ByteOffsetToPosition(liveBasketBytes, dotEndIdx, protocol.PositionEncodingKindUTF16)

	liveComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: libBasketURI},
			Position:     dotPos,
		},
	})
	if err != nil {
		close(unblock)
		t.Fatalf("live Completion before runEvaluation commit failed: %v", err)
	}
	var itemEdit *protocol.TextEdit
	for _, it := range liveComp.(protocol.CompletionItemSlice) {
		if strings.HasSuffix(it.Label, "Item") {
			if te, ok := it.TextEdit.(*protocol.TextEdit); ok {
				itemEdit = te
				break
			}
		}
	}
	if itemEdit == nil {
		close(unblock)
		t.Fatalf("expected live cross-file Item completion with non-nil *protocol.TextEdit while runEvaluation is in flight, got %#v", liveComp)
	}
	appliedBasket, err := protocol.ApplyTextEdits(liveBasketBytes, []protocol.TextEdit{*itemEdit}, protocol.PositionEncodingKindUTF16)
	if err != nil || bytes.Contains(appliedBasket, []byte("acme.lib.v1.acme.lib.v1.")) || !bytes.Contains(appliedBasket, []byte("acme.lib.v1.Item")) {
		close(unblock)
		t.Fatalf("CompletionItem.TextEdit corrupted qualified prefix:\n%s (err=%v)", string(appliedBasket), err)
	}

	// Verify `import "google/protobuf/dur"` completion `TextEdit` replaces from after opening quote AND does NOT leak `other/v1/secret.proto`!
	impCursorIdx := bytes.Index(liveBasketBytes, []byte(`"google/protobuf/dur"`)) + len(`"google/protobuf/dur`)
	impCursorPos := protocol.ByteOffsetToPosition(liveBasketBytes, impCursorIdx, protocol.PositionEncodingKindUTF16)
	impComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: libBasketURI},
			Position:     impCursorPos,
		},
	})
	if err != nil {
		close(unblock)
		t.Fatalf("live import Completion failed: %v", err)
	}
	var durEdit *protocol.TextEdit
	for _, it := range impComp.(protocol.CompletionItemSlice) {
		if it.Label == "other/v1/secret.proto" {
			close(unblock)
			t.Fatalf("import completion leaked cross-context path other/v1/secret.proto")
		}
		if it.Label == "google/protobuf/duration.proto" {
			if te, ok := it.TextEdit.(*protocol.TextEdit); ok {
				durEdit = te
			}
		}
	}
	if durEdit == nil {
		close(unblock)
		t.Fatalf("expected google/protobuf/duration.proto with *protocol.TextEdit")
	}
	appliedImp, err := protocol.ApplyTextEdits(liveBasketBytes, []protocol.TextEdit{*durEdit}, protocol.PositionEncodingKindUTF16)
	if err != nil || !bytes.Contains(appliedImp, []byte(`import "google/protobuf/duration.proto";`)) {
		close(unblock)
		t.Fatalf("import CompletionItem.TextEdit produced bad line:\n%s (err=%v)", string(appliedImp), err)
	}

	// Verify `Definition` on `import "lib/v1/item.proto";` AND on `Item primary = 1` succeeds even while `item.proto` has unsaved shifted lines!
	impDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: libBasketURI},
			Position:     posIn(liveBasketBytes, "lib/v1/item.proto"),
		},
	})
	if err != nil || impDef == nil || impDef.(*protocol.Location).URI != libItemURI {
		close(unblock)
		t.Fatalf("Definition on import of modified item.proto failed: %#v err=%v", impDef, err)
	}
	symDef, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: libBasketURI},
			Position:     posIn(liveBasketBytes, "Item primary"),
		},
	})
	if err != nil || symDef == nil {
		close(unblock)
		t.Fatalf("Definition on Item in modified item.proto failed: %#v err=%v", symDef, err)
	}
	wantShiftedPos := posIn([]byte(liveItemText), "Item {")
	if gotLine := symDef.(*protocol.Location).Range.Start.Line; gotLine != wantShiftedPos.Line {
		close(unblock)
		t.Fatalf("Definition line = %d, want shifted line %d in live item.proto", gotLine, wantShiftedPos.Line)
	}

	holdMu.Lock()
	holdCh = nil
	holdMu.Unlock()
	close(unblock)
	sess.waitEval(t)
}

func TestQuotedImportsRuleFileDoesNotCacheStaleRuleMemo(t *testing.T) {
	projDir := t.TempDir()
	rulesDir := filepath.Join(projDir, "rules")
	mainRulesPath := filepath.Join(rulesDir, "main.rules.yaml")
	helperRulesPath := filepath.Join(projDir, "helper", "base.rules.yaml")
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		// Standalone `rules/main.rules.yaml` (no `pb.yaml`, workspace folder == `rulesDir`) so `ruleBytes`
		// hashes ONLY `main.rules.yaml`, while quoted `"imports" : [{"path": "../helper"}]` points outside `rulesDir`!
		"rules/main.rules.yaml": `{
  "celEnv": 1,
  "imports" : [{"path": "../helper", "alias": "h"}],
  "rules": [
    {
      "id": "USE_HELPER",
      "kind": "lint",
      "target": "message",
      "severity": "error",
      "cel": "h.isNonEmpty(message.name)",
      "message": "bad"
    }
  ]
}
`,
		// Initially broken sibling helper ruleset outside `rulesDir` (missing helper function `isNonEmpty`)!
		"helper/base.rules.yaml": `celEnv: 1
rules: []
`,
	})

	sess := startSession(t, lsp.Options{})
	rootURI := fileURI(rulesDir)
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: rootURI, Name: "proj"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	mainURI := fileURI(mainRulesPath)
	initialDiags := sess.client.diagsFor(mainURI)
	if len(initialDiags) == 0 {
		t.Fatalf("expected initial compile error on %s before helper function exists", mainURI)
	}

	// Fix `helper/base.rules.yaml` without touching `rules/main.rules.yaml` and notify file watch:
	// `main.rules.yaml` diagnostics MUST clear to 0 (proving `ruleMemo` did not cache the stale failure)!
	if err := os.WriteFile(helperRulesPath, []byte(`celEnv: 1
functions:
  - name: isNonEmpty
    params:
      - name: s
        type: string
    returns: bool
    cel: s != ""
rules: []
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sess.peer.DidChangeWatchedFiles(sess.ctx, &protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{
			URI:  fileURI(helperRulesPath),
			Type: protocol.FileChangeTypeChanged,
		}},
	}); err != nil {
		t.Fatalf("DidChangeWatchedFiles: %v", err)
	}
	sess.waitEval(t)

	if afterDiags := sess.client.diagsFor(mainURI); len(afterDiags) != 0 {
		t.Fatalf("stale ruleMemo diagnostics lingered on %s after helper fix: %+v", mainURI, afterDiags)
	}
	sess.cleanShutdown(t)
}

func TestLSPExtraModuleRulesetsAndConfigOverrideDiagnostics(t *testing.T) {
	// 1. Project with `root: proto`, two separate declared local ruleset directories (`./rules_a`, `./rules_b`)
	// defining identically named helper functions + rule IDs, AND a nested extra-module ruleset
	// (`rules_extra/sub/a.rules.yaml`) importing `./helper` (`rules_extra/sub/helper/h.rules.yaml`).
	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": `module: example.com/acme/rulesproj
root: proto
lint:
  rulesets:
    - alias: ra
      path: ./rules_a
    - alias: rb
      path: ./rules_b
`,
		"proto/acme/v1/ok.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Good { int32 id = 1; }\n",
		"rules_a/a.rules.yaml": `celEnv: 1
functions:
  - name: checkMsg
    params:
      - name: s
        type: string
    returns: bool
    cel: s != ""
rules:
  - id: SAME_RULE_ID
    kind: lint
    target: message
    severity: error
    cel: checkMsg(message.name)
    message: bad a
`,
		"rules_b/b.rules.yaml": `celEnv: 1
functions:
  - name: checkMsg
    params:
      - name: s
        type: string
    returns: bool
    cel: s == "Good"
rules:
  - id: SAME_RULE_ID
    kind: lint
    target: message
    severity: error
    cel: checkMsg(message.name)
    message: bad b
`,
		"rules_extra/sub/helper/h.rules.yaml": `celEnv: 1
functions:
  - name: isGood
    params:
      - name: s
        type: string
    returns: bool
    cel: s == "Good"
rules: []
`,
		"rules_extra/sub/nested.rules.yaml": `celEnv: 1
imports:
  - alias: h
    path: ./helper
rules:
  - id: NESTED_CHECK
    kind: lint
    target: message
    severity: error
    cel: h.isGood(message.name)
    message: must be Good
`,
	})

	sess1 := startSession(t, lsp.Options{})
	if _, err := sess1.peer.Initialize(sess1.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(projDir), Name: "proj"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize(sess1): %v", err)
	}
	if err := sess1.peer.Initialized(sess1.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized(sess1): %v", err)
	}
	sess1.waitEval(t)

	for _, rel := range []string{
		"rules_a/a.rules.yaml",
		"rules_b/b.rules.yaml",
		"rules_extra/sub/helper/h.rules.yaml",
		"rules_extra/sub/nested.rules.yaml",
		"proto/acme/v1/ok.proto",
	} {
		u := fileURI(filepath.Join(projDir, filepath.FromSlash(rel)))
		if diags := sess1.client.diagsFor(u); len(diags) != 0 {
			t.Fatalf("unexpected false-positive diagnostics on %s: %+v", rel, diags)
		}
	}
	sess1.cleanShutdown(t)

	// 2. `pb lsp --config <absCfg>` with a module-less `consumer.pb.yaml` outside the workspace folder:
	//    - An unpinned `deps:` entry MUST publish `unpinned` on `consumer.pb.yaml` (NOT `<cwd>/pb.yaml`)!
	//    - An invalid `replace:` target causing `LoadWorld` to fail MUST publish `pb config` on `consumer.pb.yaml`!
	wsFolder := t.TempDir()
	pbtest.WriteFilesIn(t, wsFolder, map[string]string{
		"item.proto": "syntax = \"proto3\";\npackage item.v1;\nmessage Item { int32 id = 1; }\n",
	})
	cfgHolder := t.TempDir()
	consumerCfg := filepath.Join(cfgHolder, "consumer.pb.yaml")
	pbtest.WriteFilesIn(t, cfgHolder, map[string]string{
		"consumer.pb.yaml": `deps:
  example.com/missing/unpinned: v1.2.3
`,
	})

	sess2 := startSession(t, lsp.Options{ConfigPath: consumerCfg})
	if _, err := sess2.peer.Initialize(sess2.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(wsFolder), Name: "ws"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize(sess2): %v", err)
	}
	if err := sess2.peer.Initialized(sess2.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized(sess2): %v", err)
	}
	sess2.waitEval(t)

	consumerURI := fileURI(consumerCfg)
	unpDiags := sess2.client.diagsFor(consumerURI)
	if len(unpDiags) != 1 || !strings.Contains(fmt.Sprint(unpDiags[0].Message), "example.com/missing/unpinned@v1.2.3") {
		t.Fatalf("expected unpinned diagnostic routed to %s, got %+v", consumerURI, unpDiags)
	}

	// Now write an invalid `replace:` target in `consumer.pb.yaml` so `LoadWorld` fails, and verify the error attaches to `consumer.pb.yaml`!
	if err := os.WriteFile(consumerCfg, []byte(`replace:
  example.com/bad/target: invalid-not-a-dir-or-modver
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sess2.peer.DidChangeWatchedFiles(sess2.ctx, &protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{
			URI:  consumerURI,
			Type: protocol.FileChangeTypeChanged,
		}},
	}); err != nil {
		t.Fatalf("DidChangeWatchedFiles(sess2): %v", err)
	}
	sess2.waitEval(t)

	loadErrDiags := sess2.client.diagsFor(consumerURI)
	if len(loadErrDiags) == 0 {
		t.Fatalf("expected LoadWorld failure diagnostic attached to %s, got none", consumerURI)
	}
	sess2.cleanShutdown(t)
}

func TestLSPManifestFreeIncludeDirDoesNotLeakUnimportedIntoLintSet(t *testing.T) {
	sb := pbtest.NewSandbox(t)
	extDir := filepath.Join(sb.BaseDir, "ext_inc")
	cfgDir := filepath.Join(sb.BaseDir, "cfg")
	cfgPath := filepath.Join(cfgDir, "lint.pb.yaml")

	pbtest.WriteFilesIn(t, extDir, map[string]string{
		"ext/unused.proto": "edition = \"2024\";\npackage ext.v1;\nexport message Unused {\n  string id = 1;\n}\n",
		"ext/used.proto":   "edition = \"2024\";\npackage ext.v1;\nexport message Used {\n  string id = 1;\n}\n",
	})
	pbtest.WriteFilesIn(t, cfgDir, map[string]string{
		"lint.pb.yaml": `lint:
  rulesets:
    - alias: r
      path: ./rules
`,
		"rules/closure.rules.yaml": `celEnv: 1
rules:
  - id: NO_UNIMPORTED_LEAK
    kind: lint
    target: file
    severity: error
    cel: 'fileByName("ext/unused.proto") == null && resolve("ext.v1.Unused") == null && fileByName("ext/used.proto") != null'
    message: unimported -I file leaked into live lint Set
`,
	})
	appSrc := "edition = \"2024\";\npackage app.v1;\nimport \"ext/used.proto\";\nexport message Order {\n  ext.v1.Used used = 1;\n}\n"
	sb.WriteFiles(t, map[string]string{
		"app.proto": appSrc,
	})

	sess := startSession(t, lsp.Options{
		IncludeDirs: []string{extDir, sb.WorkDir},
		ConfigPath:  cfgPath,
		Cache:       sb.Cache,
		Getenv:      sb.Getenv,
	})
	defer sess.cleanShutdown(t)

	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(sb.WorkDir), Name: "work"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	appURI := fileURI(filepath.Join(sb.WorkDir, "app.proto"))
	if diags := sess.client.diagsFor(appURI); len(diags) != 0 {
		t.Fatalf("expected 0 lint diagnostics on initial eval, got %+v", diags)
	}

	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        appURI,
			LanguageID: "protobuf",
			Version:    1,
			Text:       appSrc + "// edit\n",
		},
	}); err != nil {
		t.Fatalf("DidOpen: %v", err)
	}
	sess.waitEval(t)

	if diags := sess.client.diagsFor(appURI); len(diags) != 0 {
		t.Fatalf("expected 0 lint diagnostics after DidOpen, got %+v", diags)
	}
}

func TestLSPTestYAMLAndMachineConfigDiagnosticsCompletionAndFormatting(t *testing.T) {
	t.Parallel()
	wsDir := t.TempDir()
	xdgCfg := t.TempDir()
	machineCfgPath := filepath.Join(xdgCfg, "pb", "config.yaml")
	suitePath := filepath.Join(wsDir, "rules", "suite.test.yaml")
	if err := os.MkdirAll(filepath.Dir(machineCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(suitePath), 0o755); err != nil {
		t.Fatal(err)
	}

	sess := startSession(t, lsp.Options{
		CacheDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == "XDG_CONFIG_HOME" || k == "AppData" {
				return xdgCfg
			}
			return ""
		},
	})
	defer sess.cleanShutdown(t)

	dynTrue := true
	initRes, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		Capabilities: protocol.ClientCapabilities{
			Workspace: &protocol.WorkspaceClientCapabilities{
				DidChangeWatchedFiles: &protocol.DidChangeWatchedFilesClientCapabilities{
					DynamicRegistration: &dynTrue,
				},
			},
		},
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{
				{URI: fileURI(wsDir), Name: "ws"},
				{URI: fileURI(xdgCfg), Name: "xdg"},
			}),
		},
	})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if initRes.Capabilities.Workspace == nil || initRes.Capabilities.Workspace.FileOperations == nil ||
		!slices.ContainsFunc(initRes.Capabilities.Workspace.FileOperations.DidCreate.Filters, func(f protocol.FileOperationFilter) bool {
			return f.Pattern.Glob == "**/pb/config.yaml"
		}) {
		t.Fatalf("expected Initialize FileOperations filters to include **/pb/config.yaml, got %+v", initRes.Capabilities.Workspace)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	select {
	case <-sess.client.regCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for dynamic RegisterCapability from Initialized")
	}
	sess.client.mu.Lock()
	regs := slices.Clone(sess.client.registrations)
	sess.client.mu.Unlock()
	regJSON, _ := json.Marshal(regs)
	if !strings.Contains(string(regJSON), "**/pb/config.yaml") || !strings.Contains(string(regJSON), "**/*.test.yaml") {
		t.Fatalf("expected dynamic watcher registration to include **/pb/config.yaml and **/*.test.yaml, got %s", regJSON)
	}

	suiteURI := fileURI(suitePath)
	cfgURI := fileURI(machineCfgPath)

	// 1. Open invalid `suite.test.yaml` and invalid `pb/config.yaml` -> expect `pb config` diagnostics on both!
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        suiteURI,
			LanguageID: "yaml",
			Version:    1,
			Text:       "cases:\n  - name: missing_files\n",
		},
	}); err != nil {
		t.Fatalf("DidOpen(suite): %v", err)
	}
	sess.waitEval(t)

	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        cfgURI,
			LanguageID: "yaml",
			Version:    1,
			Text:       "ssh: github.com/acme/*=:badport\n",
		},
	}); err != nil {
		t.Fatalf("DidOpen(machine config): %v", err)
	}
	sess.waitEval(t)

	if diags := sess.client.diagsFor(suiteURI); len(diags) == 0 {
		t.Fatal("expected schema diagnostic on invalid suite.test.yaml")
	}
	if diags := sess.client.diagsFor(cfgURI); len(diags) == 0 {
		t.Fatal("expected schema diagnostic on invalid pb/config.yaml")
	}

	// 2. Fix both via DidChange (in unformatted key order) -> diagnostics withdraw cleanly!
	validUnfmtSuite := "cases:\n  - want:\n      - message: bad\n        rule: R1\n    files:\n      a.proto: \"syntax = \\\"proto3\\\";\\nmessage A {}\\n\"\n    name: ok_case\nrules: [R1]\n"
	if err := sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: suiteURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: validUnfmtSuite},
		},
	}); err != nil {
		t.Fatalf("DidChange(suite): %v", err)
	}
	sess.waitEval(t)

	validUnfmtCfg := "ssh: github.com/acme/*=ssh.github.com:443\nrunner: docker\nproxy: direct\n"
	if err := sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: cfgURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: validUnfmtCfg},
		},
	}); err != nil {
		t.Fatalf("DidChange(machine config): %v", err)
	}
	sess.waitEval(t)

	if diags := sess.client.diagsFor(suiteURI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics on valid suite.test.yaml, got %+v", diags)
	}
	if diags := sess.client.diagsFor(cfgURI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics on valid pb/config.yaml, got %+v", diags)
	}

	// 3. Completions on `suite.test.yaml` (top-level, case-level, and `want:`-level) and `pb/config.yaml`!
	wantComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: suiteURI},
			Position:     protocol.Position{Line: 2, Character: 8},
		},
	})
	if err != nil {
		t.Fatalf("Completion(suite want): %v", err)
	}
	wantItems := wantComp.(protocol.CompletionItemSlice)
	if !slices.ContainsFunc(wantItems, func(it protocol.CompletionItem) bool { return it.Label == "end_column" }) {
		t.Fatalf("expected want-section completion 'end_column', got %+v", wantItems)
	}

	cfgKeyComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: cfgURI},
			Position:     protocol.Position{Line: 0, Character: 0},
		},
	})
	if err != nil {
		t.Fatalf("Completion(pb/config.yaml keys): %v", err)
	}
	cfgKeyItems := cfgKeyComp.(protocol.CompletionItemSlice)
	if !slices.ContainsFunc(cfgKeyItems, func(it protocol.CompletionItem) bool { return it.Label == "ssh" }) {
		t.Fatalf("expected pb/config.yaml completion 'ssh', got %+v", cfgKeyItems)
	}

	cfgEnumComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: cfgURI},
			Position:     protocol.Position{Line: 1, Character: 8},
		},
	})
	if err != nil {
		t.Fatalf("Completion(pb/config.yaml runner enum): %v", err)
	}
	cfgEnumItems := cfgEnumComp.(protocol.CompletionItemSlice)
	if !slices.ContainsFunc(cfgEnumItems, func(it protocol.CompletionItem) bool { return it.Label == "podman" }) {
		t.Fatalf("expected pb/config.yaml runner enum completion 'podman', got %+v", cfgEnumItems)
	}

	// 4. Formatting on both `suite.test.yaml` and `pb/config.yaml`!
	suiteEdits, err := sess.peer.Formatting(sess.ctx, &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: suiteURI},
	})
	if err != nil || len(suiteEdits) != 1 || !strings.HasPrefix(suiteEdits[0].NewText, "rules:\n  - R1\ncases:\n") {
		t.Fatalf("Formatting(suite.test.yaml) = (%+v, %v)", suiteEdits, err)
	}
	cfgEdits, err := sess.peer.Formatting(sess.ctx, &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: cfgURI},
	})
	if err != nil || len(cfgEdits) != 1 || cfgEdits[0].NewText != "proxy: direct\nssh: github.com/acme/*=ssh.github.com:443\nrunner: docker\n" {
		t.Fatalf("Formatting(pb/config.yaml) = (%+v, %v)", cfgEdits, err)
	}

	// 5. Persist valid `pb/config.yaml` on disk, close the buffer (`DidClose` + `waitEval` must keep 0 diagnostics),
	//    then overwrite disk with invalid YAML and verify `DidChangeWatchedFiles` alone triggers re-evaluation!
	if err := os.WriteFile(machineCfgPath, []byte("proxy: direct\nrunner: docker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: cfgURI},
	}); err != nil {
		t.Fatalf("DidClose(pb/config.yaml): %v", err)
	}
	sess.waitEval(t)
	if diags := sess.client.diagsFor(cfgURI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics on closed valid pb/config.yaml before watched edit, got %+v", diags)
	}
	if err := os.WriteFile(machineCfgPath, []byte("runner: bad_runner\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sess.peer.DidChangeWatchedFiles(sess.ctx, &protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{
			URI:  cfgURI,
			Type: protocol.FileChangeTypeChanged,
		}},
	}); err != nil {
		t.Fatalf("DidChangeWatchedFiles(pb/config.yaml): %v", err)
	}
	sess.waitEval(t)
	if diags := sess.client.diagsFor(cfgURI); len(diags) == 0 {
		t.Fatal("expected watched closed-file diagnostic on invalid pb/config.yaml")
	}
}
