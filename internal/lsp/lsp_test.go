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
	"runtime"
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
	lastVersion   map[uri.URI]protocol.Optional[int32]
	publishCount  map[uri.URI]int
	registrations []protocol.Registration
	regCh         chan struct{}
	notifyCh      chan struct{}
}

func newTestClient() *testClient {
	return &testClient{
		diagnostics:  make(map[uri.URI][]protocol.Diagnostic),
		lastVersion:  make(map[uri.URI]protocol.Optional[int32]),
		publishCount: make(map[uri.URI]int),
		regCh:        make(chan struct{}, 8),
		notifyCh:     make(chan struct{}, 64),
	}
}

func (c *testClient) PublishDiagnostics(_ context.Context, params *protocol.PublishDiagnosticsParams) error {
	c.mu.Lock()
	cu := uri.Canonicalize(string(params.URI))
	c.diagnostics[cu] = slices.Clone(params.Diagnostics)
	c.lastVersion[cu] = params.Version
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
	ctx         context.Context
	cancel      context.CancelFunc
	server      *lsp.Server
	peer        protocol.Server
	client      *testClient
	evalCh      chan uint64
	lastEvalGen uint64
	exitCode    chan int
	cacheDir    string
	cache       *fetch.Cache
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
	if opts.Getenv == nil {
		opts.Getenv = func(string) string { return "" }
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
	// Flush the JSON-RPC stream first so any preceding asynchronous notification
	// (`Initialized`, `DidOpen`, `DidChange`, `DidClose`, `DidChangeWatchedFiles`)
	// has been processed by `ServeStream` and reflected in `CurrentGeneration()`.
	_, _ = s.peer.Symbols(s.ctx, &protocol.WorkspaceSymbolParams{Query: "__sync_barrier__"})
	wantGen := s.server.CurrentGeneration()

	for s.lastEvalGen < wantGen {
		select {
		case g := <-s.evalCh:
			if g > s.lastEvalGen {
				s.lastEvalGen = g
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("timed out waiting for pb lsp evaluation generation %d (last=%d)", wantGen, s.lastEvalGen)
			return 0
		}
	}
	// Drain any newer completed eval notifications and perform a final synchronous barrier
	// so all `PublishDiagnostics` frames already written on the pipe have arrived at `s.client`.
	for {
		select {
		case g := <-s.evalCh:
			if g > s.lastEvalGen {
				s.lastEvalGen = g
			}
		default:
			_, _ = s.peer.Symbols(s.ctx, &protocol.WorkspaceSymbolParams{Query: "__sync_barrier__"})
			return s.lastEvalGen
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
rulesets:
  local: ./rules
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
	wantRepTagPath := filepath.Join(localRepDir, "rep/v1/tag.proto")
	if canonRepTag, cErr := config.CanonicalFilePath(wantRepTagPath); cErr == nil {
		wantRepTagPath = canonRepTag
	}
	if labelLoc.URI != fileURI(wantRepTagPath) {
		t.Fatalf("Definition(Label) URI = %q, want %q", labelLoc.URI, fileURI(wantRepTagPath))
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
rulesets:
  local: ./rules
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
	// that CEL does NOT leak onto a nested line under a sibling key (`except:`) after `- cel: |`,
	// AND that YAML override key completions (`option`, NOT CEL `file`) return on a sibling override key line!
	manifestLines := strings.Split(badOverrideManifest, "\n")
	contLineIdx, nestedAfterBlockIdx, siblingKeyIdx := -1, -1, -1
	for idx, l := range manifestLines {
		if strings.Contains(l, "&& true") {
			contLineIdx = idx
		}
		if strings.Contains(l, "- github.com/acme/edge") {
			nestedAfterBlockIdx = idx
		}
		if strings.TrimSpace(l) == "files:" && idx > nestedAfterBlockIdx && nestedAfterBlockIdx >= 0 {
			siblingKeyIdx = idx
		}
	}
	if contLineIdx < 0 || nestedAfterBlockIdx < 0 || siblingKeyIdx < 0 {
		t.Fatal("missing continuation, nested sibling, or override key line in badOverrideManifest")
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

	nestedComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: coreManifestURI},
			Position:     protocol.Position{Line: uint32(nestedAfterBlockIdx), Character: 10},
		},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml nested except item after - cel: |): %v", err)
	}
	if len(nestedComp.(protocol.CompletionItemSlice)) != 0 {
		t.Fatalf("expected no CEL or mapping-key completions inside except: string list, got %+v", nestedComp)
	}

	sibComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: coreManifestURI},
			Position:     protocol.Position{Line: uint32(siblingKeyIdx), Character: 6},
		},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml sibling override line after - cel: |): %v", err)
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
		t.Fatalf("expected YAML override key completions (option=true, file=false) after - cel: | exited on except:, got option=%v file=%v", sawOptionKey, leakedFileVar)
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
		"pb.yaml": "module: github.com/acme/rep\nrulesets:\n  r: ./rules\n",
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
rulesets:
  org: ../shared_rules
`,
		"sibling/sib/v1/sib.proto": `syntax = "proto3";
package app.v2;

message Wrapper {
  message Order {}
  Order local_order = 1;
}

message ForbiddenMsg {}
`,
		"consumer/pb.yaml": `rulesets:
  org: ../shared_rules
lint:
  inputs:
    - module: github.com/acme/sibling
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
rulesets:
  ra: ./rules_a
  rb: ./rules_b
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
		"lint.pb.yaml": `rulesets:
  r: ./rules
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
	getenv := func(k string) string {
		switch k {
		case "HOME", "USERPROFILE", "XDG_CONFIG_HOME", "AppData":
			return xdgCfg
		default:
			return ""
		}
	}
	machineCfgPath, hasMachineCfg, cErr := config.DefaultMachineConfigPath(runtime.GOOS, getenv)
	if cErr != nil || !hasMachineCfg {
		t.Fatalf("DefaultMachineConfigPath: path=%q has=%v err=%v", machineCfgPath, hasMachineCfg, cErr)
	}
	suitePath := filepath.Join(wsDir, "rules", "suite.test.yaml")
	if err := os.MkdirAll(filepath.Dir(machineCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(suitePath), 0o755); err != nil {
		t.Fatal(err)
	}

	sess := startSession(t, lsp.Options{
		CacheDir: t.TempDir(),
		Getenv:   getenv,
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

func findCompletionItemByLabel(items []protocol.CompletionItem, label string) (protocol.CompletionItem, bool) {
	for _, it := range items {
		if it.Label == label {
			return it, true
		}
	}
	return protocol.CompletionItem{}, false
}

// TestAutoImportCustomOptionAggregateAndDescriptorSetCompletions verifies `REQ-editor-intelligence`
// and `REQ-editor-navigation`:
//   - Descriptor-driven custom option & `{ ... }` / `[...]` / `[ext]` / `[type.googleapis.com/...]`
//     textformat aggregate completion across `protodb` options, Google AIP (`google.api.http` oneof
//     sibling suppression + `google.api.field_behavior` repeated enum arrays), and pre-built `.binpb`
//     `descriptor_set` inputs (with zero `.proto` source on disk)
//   - `gopls`-style `AdditionalTextEdits` auto-imports across unimported messages, enums, WKTs,
//     `Any` payloads, and custom options (including Edition 2024 `import option` ordering)
//   - Markdown `Documentation`, `CompletionItemTagDeprecated`, `SortText` tiering, and brand-new
//     unsaved `DidOpen` `.proto` buffer overlays before async `runEvaluation` commits
func TestAutoImportCustomOptionAggregateAndDescriptorSetCompletions(t *testing.T) {
	// 1. Build a pre-compiled `.binpb` `descriptor_set` with custom options & messages (source NOT copied into consumer).
	binpbSrcDir := t.TempDir()
	pbtest.WriteFilesIn(t, binpbSrcDir, map[string]string{
		"pb.yaml": "module: github.com/acme/legacybin\n",
		"legacy/v1/opts.proto": `edition = "2024";
package legacy.v1;

import "google/protobuf/descriptor.proto";

// RetentionPolicy configures archival retention from a pre-compiled descriptor_set.
export message RetentionPolicy {
  int32 days = 1;
  bool cold_storage = 2;
}

extend google.protobuf.MessageOptions {
  // retention configures table archival retention.
  RetentionPolicy retention = 53100;
}
`,
	})
	legacyWorld, err := schema.LoadWorld(t.Context(), schema.WorldOptions{WorkingDir: binpbSrcDir})
	if err != nil {
		t.Fatalf("LoadWorld(legacybin): %v", err)
	}
	legacyComp, err := legacyWorld.CompileEntries(t.Context(), []string{"legacy/v1/opts.proto"})
	if err != nil {
		t.Fatalf("CompileEntries(legacybin): %v", err)
	}
	legacyBinpb, err := proto.Marshal(legacyComp.DescriptorSet(schema.DescriptorSetOptions{
		RetainOptions: true,
	}))
	if err != nil {
		t.Fatalf("proto.Marshal(legacyBinpb): %v", err)
	}

	// 2. Populate `PBCACHE` with `protodb` and `googleapis` modules (on-the-fly `.proto` dependencies!).
	cacheDir := filepath.Join(t.TempDir(), "pbcache")
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	protodbPin := storeCachedModule(t, modCache, "github.com/greatliontech/protodb", "v0.3.0", map[string]string{
		"pb.yaml": "module: github.com/greatliontech/protodb\n",
		"protodb/v1/options.proto": `edition = "2024";
package protodb.v1;

import "google/protobuf/any.proto";
import "google/protobuf/descriptor.proto";

export enum IndexKind {
  INDEX_KIND_UNSPECIFIED = 0;
  INDEX_KIND_ORDERED = 1;
  INDEX_KIND_VECTOR = 2;
  INDEX_KIND_LEGACY = 3 [deprecated = true];
}

export message IndexSpec {
  string name = 1;
  IndexKind kind = 2;
  repeated string fields = 3;
  google.protobuf.Any plugin_config = 4;
  repeated IndexKind fallback_kinds = 5;
  extensions 100 to 199;
}

// ResourceOptions declares a protodb table resource and secondary indexes.
export message ResourceOptions {
  string pattern = 1;
  repeated IndexSpec indexes = 2;
}

extend IndexSpec {
  string tenant_key = 100;
}

extend google.protobuf.MessageOptions {
  // resource configures protodb storage for a message.
  ResourceOptions resource = 52801;
}
`,
	})
	aipPin := storeCachedModule(t, modCache, "github.com/googleapis/googleapis", "v1.0.0", map[string]string{
		"pb.yaml": "module: github.com/googleapis/googleapis\n",
		"google/api/annotations.proto": `syntax = "proto3";
package google.api;

import "google/protobuf/descriptor.proto";

message HttpRule {
  oneof pattern {
    string get = 2;
    string put = 3;
    string post = 4;
    string delete = 5;
  }
  string body = 7;
}

enum FieldBehavior {
  FIELD_BEHAVIOR_UNSPECIFIED = 0;
  OPTIONAL = 1;
  REQUIRED = 2;
  OUTPUT_ONLY = 3;
}

extend google.protobuf.MethodOptions {
  // http maps an RPC method to REST HTTP bindings.
  HttpRule http = 72295728;
}

extend google.protobuf.FieldOptions {
  repeated FieldBehavior field_behavior = 1052;
}
`,
		"google/type/money.proto": `syntax = "proto3";
package google.type;

// Money represents an amount of money with its currency type.
message Money {
  string currency_code = 1;
  int64 units = 2;
}

// LegacyAmount is a deprecated monetary representation.
message LegacyAmount {
  option deprecated = true;
  int64 cents = 1;
}
`,
	})

	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "legacy.binpb"), legacyBinpb, 0o644); err != nil {
		t.Fatal(err)
	}
	lockData, err := config.FormatLock(&config.LockFile{
		Version: 1,
		Modules: []config.ModulePin{aipPin, protodbPin},
	})
	if err != nil {
		t.Fatal(err)
	}
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": `module: github.com/acme/billing
deps:
  github.com/googleapis/googleapis: v1.0.0
  github.com/greatliontech/protodb: v0.3.0
lint:
  inputs:
    - path: .
    - descriptor_set: legacy.binpb
`,
		"pb.lock": string(lockData),
		"acme/billing/v1/opt_only.proto": `edition = "2024";
package acme.billing.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.FileOptions {
  string team_owner = 54001;
}
`,
		"acme/billing/v1/local_types.proto": `edition = "2024";
package acme.billing.v1;
export message LocalAccount {
  string id = 1;
}
`,
		"acme/billing/v1/invoice.proto": `edition = "2024";
package acme.billing.v1;

import option "acme/billing/v1/opt_only.proto";
import "acme/billing/v1/local_types.proto";

option (team_owner) = "payments";

export message Invoice {
  LocalAccount account = 1;
}
`,
	})

	// Gate evaluation when testing brand-new DidOpen buffer overlay!
	var holdNewOpen sync.Mutex
	sess := startSession(t, lsp.Options{
		Cache: modCache,
		HoldBeforePublish: func(_ uint64) {
			holdNewOpen.Lock()
			holdNewOpen.Unlock()
		},
	})
	initRes, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{
				{URI: fileURI(projDir), Name: "billing"},
			}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if initRes.Capabilities.CompletionProvider == nil ||
		!slices.Contains(initRes.Capabilities.CompletionProvider.TriggerCharacters, "[") ||
		!slices.Contains(initRes.Capabilities.CompletionProvider.TriggerCharacters, "{") {
		t.Fatalf("expected '[' and '{' in CompletionProvider.TriggerCharacters, got %+v", initRes.Capabilities.CompletionProvider)
	}
	if initRes.Capabilities.DocumentHighlightProvider == nil || initRes.Capabilities.SelectionRangeProvider == nil {
		t.Fatalf("expected DocumentHighlightProvider and SelectionRangeProvider advertised, got %+v", initRes.Capabilities)
	}
	if !slices.Contains(initRes.Capabilities.ExecuteCommandProvider.Commands, "pb.dep.tidy") ||
		!slices.Contains(initRes.Capabilities.ExecuteCommandProvider.Commands, "pb.dep.download") {
		t.Fatalf("expected pb.dep.tidy and pb.dep.download in ExecuteCommandProvider, got %+v", initRes.Capabilities.ExecuteCommandProvider)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	// 3. Auto-import unimported `Money` (preserving Edition 2024 grammar order BEFORE `import option`!),
	//    verify `Documentation`, `CompletionItemTagDeprecated` on `LegacyAmount`, and `SortText` tiering!
	invoicePath := filepath.Join(projDir, "acme/billing/v1/invoice.proto")
	invoiceURI := fileURI(invoicePath)
	draft1 := `edition = "2024";
package acme.billing.v1;

import "acme/billing/v1/local_types.proto";
import option "acme/billing/v1/opt_only.proto";

option (team_owner) = "payments";

export message Invoice {
  LocalAccount account = 1;
  Mon
}
`
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: invoiceURI, Version: 1, Text: draft1},
	}); err != nil {
		t.Fatalf("DidOpen(invoice): %v", err)
	}
	sess.waitEval(t)

	monOff := strings.Index(draft1, "  Mon\n") + len("  Mon")
	monPos := protocol.ByteOffsetToPosition([]byte(draft1), monOff, protocol.PositionEncodingKindUTF8)
	typeComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI},
			Position:     monPos,
		},
	})
	if err != nil {
		t.Fatalf("Completion(Mon): %v", err)
	}
	typeItems := typeComp.(protocol.CompletionItemSlice)
	moneyItem, ok := findCompletionItemByLabel(typeItems, "google.type.Money")
	if !ok || len(moneyItem.AdditionalTextEdits) != 1 {
		t.Fatalf("expected google.type.Money with AdditionalTextEdits, got %+v (ok=%v)", moneyItem, ok)
	}
	docContent, hasDoc := moneyItem.Documentation.(*protocol.MarkupContent)
	if !hasDoc || !strings.Contains(docContent.Value, "amount of money") {
		t.Fatalf("expected Markdown documentation on google.type.Money, got %#v", moneyItem.Documentation)
	}

	// Check `LegacyAmount` carries `CompletionItemTagDeprecated` and `LocalAccount` sorts before unimported types!
	blankFieldDraft := strings.Replace(draft1, "  Mon\n", "  \n", 1)
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: invoiceURI}, Version: 2},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: blankFieldDraft}},
	})
	blankPos := protocol.ByteOffsetToPosition([]byte(blankFieldDraft), strings.Index(blankFieldDraft, "  \n")+2, protocol.PositionEncodingKindUTF8)
	allFieldComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI},
			Position:     blankPos,
		},
	})
	if err != nil {
		t.Fatalf("Completion(blank field): %v", err)
	}
	allFieldItems := allFieldComp.(protocol.CompletionItemSlice)
	legAmt, ok := findCompletionItemByLabel(allFieldItems, "google.type.LegacyAmount")
	if !ok || !slices.Contains(legAmt.Tags, protocol.CompletionItemTagDeprecated) {
		t.Fatalf("expected CompletionItemTagDeprecated on google.type.LegacyAmount, got %+v (ok=%v)", legAmt, ok)
	}
	localAccItem, okLocal := findCompletionItemByLabel(allFieldItems, "LocalAccount")
	if !okLocal {
		t.Fatalf("expected imported LocalAccount in completions")
	}
	localSort, _ := localAccItem.SortText.Get()
	legSort, _ := legAmt.SortText.Get()
	if !strings.HasPrefix(localSort, "0_") || !strings.HasPrefix(legSort, "1_") {
		t.Fatalf("expected imported SortText 0_* < auto-import 1_*, got %q vs %q", localSort, legSort)
	}

	// Apply `google.type.Money` TextEdit + AdditionalTextEdits onto `draft1` and add `total = 2;` -> MUST compile with 0 errors!
	mainTE := moneyItem.TextEdit.(*protocol.TextEdit)
	allEdits := append([]protocol.TextEdit{*mainTE}, moneyItem.AdditionalTextEdits...)
	appliedMoney, err := protocol.ApplyTextEdits([]byte(draft1), allEdits, protocol.PositionEncodingKindUTF8)
	if err != nil {
		t.Fatalf("ApplyTextEdits(Money auto-import): %v", err)
	}
	validAfterMoney := strings.Replace(string(appliedMoney), "google.type.Money\n", "google.type.Money total = 2;\n", 1)
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: invoiceURI}, Version: 3},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: validAfterMoney}},
	})
	sess.waitEval(t)
	if diags := sess.client.diagsFor(invoiceURI); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics after applying google.type.Money auto-import, got %+v\nsource:\n%s", diags, validAfterMoney)
	}

	// 4. Unimported custom options + `{ ... }` aggregate completions across `protodb`, `googleapis`, and `.binpb` `descriptor_set`!
	optDraft := `edition = "2024";
package acme.billing.v1;

import "acme/billing/v1/local_types.proto";

export message Invoice {
  option (
  LocalAccount account = 1;
}
`
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: invoiceURI}, Version: 4},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: optDraft}},
	})
	optParenPos := protocol.ByteOffsetToPosition([]byte(optDraft), strings.Index(optDraft, "option (")+len("option ("), protocol.PositionEncodingKindUTF8)
	msgOptComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI},
			Position:     optParenPos,
		},
	})
	if err != nil {
		t.Fatalf("Completion(MessageOptions auto-import): %v", err)
	}
	msgOptItems := msgOptComp.(protocol.CompletionItemSlice)
	resOptItem, okRes := findCompletionItemByLabel(msgOptItems, "(protodb.v1.resource)")
	binpbOptItem, okBin := findCompletionItemByLabel(msgOptItems, "(legacy.v1.retention)")
	if !okRes || len(resOptItem.AdditionalTextEdits) != 1 {
		t.Fatalf("expected unimported (protodb.v1.resource) with auto-import edit, got %+v (ok=%v)", resOptItem, okRes)
	}
	if !okBin || len(binpbOptItem.AdditionalTextEdits) != 1 {
		t.Fatalf("expected unimported .binpb (legacy.v1.retention) with auto-import edit, got %+v (ok=%v)", binpbOptItem, okBin)
	}

	// Complete inside `protodb` nested aggregate `indexes: [{ kind: |, [|, plugin_config: { [| } }]` AND `google.api.http` oneof suppression!
	aggDraft := `edition = "2024";
package acme.billing.v1;

import "protodb/v1/options.proto";
import "google/api/annotations.proto";
import "legacy/v1/opts.proto";

export message Invoice {
  option (legacy.v1.retention) = {  };
  option (protodb.v1.resource) = {
    pattern: "invoices/{id}",
    indexes: [{
      kind: ,
      fallback_kinds: [INDEX_KIND_ORDERED, ],
      []: "x",
      plugin_config: { []: {} }
    }]
  };
  string id = 1 [(google.api.field_behavior) = REQUIRED, (google.api.field_behavior) = ];
}

service InvoiceService {
  rpc GetInvoice(Invoice) returns (Invoice) {
    option (google.api.http) = {
      get: "/v1/invoices/{id}",
      
    };
  }
}
`
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: invoiceURI}, Version: 5},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: aggDraft}},
	})

	// 4a. `.binpb` `legacy.v1.RetentionPolicy` aggregate keys (`days`, `cold_storage`)!
	binpbAggPos := protocol.ByteOffsetToPosition([]byte(aggDraft), strings.Index(aggDraft, "(legacy.v1.retention) = { ")+len("(legacy.v1.retention) = { "), protocol.PositionEncodingKindUTF8)
	binpbAggComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI}, Position: binpbAggPos},
	})
	if err != nil {
		t.Fatalf("Completion(.binpb aggregate): %v", err)
	}
	if _, ok := findCompletionItemByLabel(binpbAggComp.(protocol.CompletionItemSlice), "cold_storage"); !ok {
		t.Fatalf("expected 'cold_storage' from .binpb RetentionPolicy aggregate, got %+v", binpbAggComp)
	}

	// 4b. `protodb` `kind: |` enum values (`INDEX_KIND_VECTOR` + deprecated `INDEX_KIND_LEGACY`)!
	kindValPos := protocol.ByteOffsetToPosition([]byte(aggDraft), strings.Index(aggDraft, "kind: ,")+len("kind: "), protocol.PositionEncodingKindUTF8)
	kindValComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI}, Position: kindValPos},
	})
	if err != nil {
		t.Fatalf("Completion(protodb IndexKind): %v", err)
	}
	kindItems := kindValComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(kindItems, "INDEX_KIND_VECTOR"); !ok {
		t.Fatalf("expected INDEX_KIND_VECTOR in protodb indexes[].kind, got %+v", kindItems)
	}
	if legKind, ok := findCompletionItemByLabel(kindItems, "INDEX_KIND_LEGACY"); !ok || !slices.Contains(legKind.Tags, protocol.CompletionItemTagDeprecated) {
		t.Fatalf("expected CompletionItemTagDeprecated on INDEX_KIND_LEGACY, got %+v (ok=%v)", legKind, ok)
	}

	// 4c. `protodb` `[` extension (`[protodb.v1.tenant_key]`) and `Any` `[type.googleapis.com/google.type.Money]` auto-import!
	extBrackPos := protocol.ByteOffsetToPosition([]byte(aggDraft), strings.Index(aggDraft, "      []: \"x\"")+len("      ["), protocol.PositionEncodingKindUTF8)
	extBrackComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI}, Position: extBrackPos},
	})
	if err != nil {
		t.Fatalf("Completion(protodb [ext]): %v", err)
	}
	if _, ok := findCompletionItemByLabel(extBrackComp.(protocol.CompletionItemSlice), "[protodb.v1.tenant_key]"); !ok {
		t.Fatalf("expected [protodb.v1.tenant_key] inside IndexSpec aggregate, got %+v", extBrackComp)
	}

	anyBrackPos := protocol.ByteOffsetToPosition([]byte(aggDraft), strings.Index(aggDraft, "plugin_config: { [")+len("plugin_config: { ["), protocol.PositionEncodingKindUTF8)
	anyBrackComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI}, Position: anyBrackPos},
	})
	if err != nil {
		t.Fatalf("Completion(Any [type.googleapis.com/...]): %v", err)
	}
	anyMoney, okAny := findCompletionItemByLabel(anyBrackComp.(protocol.CompletionItemSlice), "[type.googleapis.com/google.type.Money]")
	if !okAny || len(anyMoney.AdditionalTextEdits) != 1 {
		t.Fatalf("expected unimported [type.googleapis.com/google.type.Money] with auto-import edit, got %+v (ok=%v)", anyMoney, okAny)
	}

	// 4d. `protodb` repeated enum array `fallback_kinds: [INDEX_KIND_ORDERED, |]` inside `{...}`,
	//     `google.api.field_behavior` compact option `[(google.api.field_behavior) = REQUIRED, (google.api.field_behavior) = |]`,
	//     and `google.api.http` `oneof pattern` suppression (`body` offered, `post`/`put` suppressed)!
	arrPos := protocol.ByteOffsetToPosition([]byte(aggDraft), strings.Index(aggDraft, "[INDEX_KIND_ORDERED, ]")+len("[INDEX_KIND_ORDERED, "), protocol.PositionEncodingKindUTF8)
	arrComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI}, Position: arrPos},
	})
	if err != nil {
		t.Fatalf("Completion(fallback_kinds array): %v", err)
	}
	if _, ok := findCompletionItemByLabel(arrComp.(protocol.CompletionItemSlice), "INDEX_KIND_VECTOR"); !ok {
		t.Fatalf("expected INDEX_KIND_VECTOR in fallback_kinds list, got %+v", arrComp)
	}

	fbPos := protocol.ByteOffsetToPosition([]byte(aggDraft), strings.Index(aggDraft, "(google.api.field_behavior) = ]")+len("(google.api.field_behavior) = "), protocol.PositionEncodingKindUTF8)
	fbComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI}, Position: fbPos},
	})
	if err != nil {
		t.Fatalf("Completion(field_behavior compact option): %v", err)
	}
	if _, ok := findCompletionItemByLabel(fbComp.(protocol.CompletionItemSlice), "OUTPUT_ONLY"); !ok {
		t.Fatalf("expected OUTPUT_ONLY in field_behavior compact option, got %+v", fbComp)
	}

	httpSibPos := protocol.ByteOffsetToPosition([]byte(aggDraft), strings.Index(aggDraft, "get: \"/v1/invoices/{id}\",\n      ")+len("get: \"/v1/invoices/{id}\",\n      "), protocol.PositionEncodingKindUTF8)
	httpSibComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI}, Position: httpSibPos},
	})
	if err != nil {
		t.Fatalf("Completion(HttpRule sibling): %v", err)
	}
	httpSibItems := httpSibComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(httpSibItems, "body"); !ok {
		t.Fatalf("expected 'body' in HttpRule aggregate, got %+v", httpSibItems)
	}
	if _, badOneof := findCompletionItemByLabel(httpSibItems, "post"); badOneof {
		t.Fatalf("HttpRule oneof sibling 'post' should be suppressed when 'get' is already set: %+v", httpSibItems)
	}
	sess.waitEval(t)

	// 5. Brand-new unsaved `DidOpen` `.proto` buffer (never written to disk!) while evaluation is held
	//    MUST immediately resolve workspace/dependency types & options via `deriveOwnedImportPath` + `Create`!
	newUnsavedURI := fileURI(filepath.Join(projDir, "acme/billing/v1/brand_new_unsaved.proto"))
	newUnsavedText := `edition = "2024";
package acme.billing.v1;

export message DraftReceipt {
  LocalAcc
}
`
	holdNewOpen.Lock()
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: newUnsavedURI, Version: 1, Text: newUnsavedText},
	}); err != nil {
		holdNewOpen.Unlock()
		t.Fatalf("DidOpen(brand_new_unsaved): %v", err)
	}
	newOff := strings.Index(newUnsavedText, "LocalAcc") + len("LocalAcc")
	newComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: newUnsavedURI},
			Position:     protocol.ByteOffsetToPosition([]byte(newUnsavedText), newOff, protocol.PositionEncodingKindUTF8),
		},
	})
	holdNewOpen.Unlock()
	if err != nil {
		t.Fatalf("Completion(brand_new_unsaved before eval commit): %v", err)
	}
	laNew, okNew := findCompletionItemByLabel(newComp.(protocol.CompletionItemSlice), "LocalAccount")
	if !okNew || len(laNew.AdditionalTextEdits) != 1 {
		t.Fatalf("expected LocalAccount auto-import in brand-new unsaved DidOpen buffer before eval committed, got %+v (ok=%v)", laNew, okNew)
	}
	_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: newUnsavedURI},
	})
	sess.waitEval(t)

	// 6. Auto-import header placement edge cases: single-line `syntax` + `message`, multi-line `/* ... */`
	//    block comment after `package`, and single-line `edition` + `import option` on line 0 MUST all compile cleanly!
	compactCases := []struct {
		name string
		src  string
	}{
		{
			name: "single-line-syntax-and-message",
			src:  "syntax = \"proto3\"; message Compact {\n  Mon\n}\n",
		},
		{
			name: "multiline-block-comment-after-package",
			src:  "edition = \"2024\";\npackage acme.billing.v1; /* multi-line\nheader comment */\nexport message Compact {\n  Mon\n}\n",
		},
		{
			name: "single-line-edition-and-import-option",
			src:  "edition = \"2024\"; import option \"acme/billing/v1/opt_only.proto\";\npackage acme.billing.v1;\noption (team_owner) = \"x\";\nexport message Compact {\n  Mon\n}\n",
		},
	}
	for idx, tc := range compactCases {
		ver := int32(20 + idx*2)
		_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: invoiceURI}, Version: ver},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: tc.src}},
		})
		off := strings.Index(tc.src, "  Mon\n") + len("  Mon")
		cRes, cErr := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: invoiceURI},
				Position:     protocol.ByteOffsetToPosition([]byte(tc.src), off, protocol.PositionEncodingKindUTF8),
			},
		})
		if cErr != nil {
			t.Fatalf("Completion(%s): %v", tc.name, cErr)
		}
		mItem, mOK := findCompletionItemByLabel(cRes.(protocol.CompletionItemSlice), "google.type.Money")
		if !mOK || len(mItem.AdditionalTextEdits) != 1 {
			t.Fatalf("%s: expected google.type.Money auto-import, got %+v (ok=%v)", tc.name, mItem, mOK)
		}
		te := mItem.TextEdit.(*protocol.TextEdit)
		edits := append([]protocol.TextEdit{*te}, mItem.AdditionalTextEdits...)
		patched, pErr := protocol.ApplyTextEdits([]byte(tc.src), edits, protocol.PositionEncodingKindUTF8)
		if pErr != nil {
			t.Fatalf("%s: ApplyTextEdits: %v", tc.name, pErr)
		}
		finalSrc := strings.Replace(string(patched), "google.type.Money\n", "google.type.Money amt = 1;\n", 1)
		_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: invoiceURI}, Version: ver + 1},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: finalSrc}},
		})
		sess.waitEval(t)
		if d := sess.client.diagsFor(invoiceURI); len(d) != 0 {
			t.Fatalf("%s: expected 0 diagnostics after auto-import, got %+v\nsource:\n%s", tc.name, d, finalSrc)
		}
	}
	sess.cleanShutdown(t)

	// 7. Colliding `importPath` across two open buffers (`-I dirA -I dirB` both opening `v1/x.proto`)
	//    MUST NOT overwrite the queried buffer's own AST/DocumentSymbol, and consumer `pb.yaml` (`module == ""`)
	//    with local `replace: ./vendor/dep` MUST NOT misclassify `./vendor/dep/...` as `"vendor/dep/..."`!
	incRoot := t.TempDir()
	dirA := filepath.Join(incRoot, "dirA")
	dirB := filepath.Join(incRoot, "dirB")
	pbtest.WriteFilesIn(t, dirA, map[string]string{"v1/seed_a.proto": "syntax = \"proto3\";\npackage v1;\nmessage SeedA {}\n"})
	pbtest.WriteFilesIn(t, dirB, map[string]string{"v1/seed_b.proto": "syntax = \"proto3\";\npackage v1;\nmessage SeedB {}\n"})
	var holdInc sync.Mutex
	incSess := startSession(t, lsp.Options{
		IncludeDirs: []string{dirA, dirB},
		HoldBeforePublish: func(_ uint64) {
			holdInc.Lock()
			holdInc.Unlock()
		},
	})
	if _, err := incSess.peer.Initialize(incSess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(incRoot), Name: "inc"}}),
		},
	}); err != nil {
		t.Fatalf("incSess Initialize: %v", err)
	}
	_ = incSess.peer.Initialized(incSess.ctx, &protocol.InitializedParams{})
	incSess.waitEval(t)

	uriAX := fileURI(filepath.Join(dirA, "v1/x.proto"))
	uriBX := fileURI(filepath.Join(dirB, "v1/x.proto"))
	holdInc.Lock()
	_ = incSess.peer.DidOpen(incSess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uriAX, Version: 1, Text: "syntax = \"proto3\";\npackage v1;\nmessage FromDirA {}\n"},
	})
	_ = incSess.peer.DidOpen(incSess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uriBX, Version: 1, Text: "syntax = \"proto3\";\npackage v1;\nmessage FromDirB {}\n"},
	})
	symsAX, err := incSess.peer.DocumentSymbol(incSess.ctx, &protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uriAX},
	})
	holdInc.Unlock()
	if err != nil {
		t.Fatalf("DocumentSymbol(dirA/v1/x.proto): %v", err)
	}
	dsAX := symsAX.(protocol.DocumentSymbolSlice)
	hasFromDirA := slices.ContainsFunc(dsAX, func(d protocol.DocumentSymbol) bool { return d.Name == "FromDirA" })
	hasFromDirB := slices.ContainsFunc(dsAX, func(d protocol.DocumentSymbol) bool { return d.Name == "FromDirB" })
	if !hasFromDirA || hasFromDirB {
		t.Fatalf("expected DocumentSymbol FromDirA (not clobbered by dirB/v1/x.proto), got %+v", dsAX)
	}
	incSess.cleanShutdown(t)

	consDir := t.TempDir()
	pbtest.WriteFilesIn(t, consDir, map[string]string{
		"pb.yaml":                      "deps:\n  github.com/acme/dep: v0.1.0\nreplace:\n  github.com/acme/dep: ./vendor/dep\n",
		"vendor/dep/pb.yaml":           "module: github.com/acme/dep\n",
		"vendor/dep/dep/v1/base.proto": "syntax = \"proto3\";\npackage dep.v1;\nmessage BaseItem {}\n",
	})
	consSess := startSession(t, lsp.Options{})
	if _, err := consSess.peer.Initialize(consSess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(consDir), Name: "cons"}}),
		},
	}); err != nil {
		t.Fatalf("consSess Initialize: %v", err)
	}
	_ = consSess.peer.Initialized(consSess.ctx, &protocol.InitializedParams{})
	consSess.waitEval(t)
	unsavedVendorURI := fileURI(filepath.Join(consDir, "vendor/dep/dep/v1/draft.proto"))
	_ = consSess.peer.DidOpen(consSess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: unsavedVendorURI, Version: 1, Text: "syntax = \"proto3\";\npackage dep.v1;\nmessage DraftVendor {}\n"},
	})
	// PrepareRename on an unowned local-replace draft under a consumer root MUST be refused!
	if _, rErr := consSess.peer.PrepareRename(consSess.ctx, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: unsavedVendorURI},
			Position:     protocol.Position{Line: 2, Character: 10},
		},
	}); rErr == nil {
		t.Fatal("expected PrepareRename refusal on unowned vendor/dep file under consumer manifest")
	}
	consSess.cleanShutdown(t)
}

// TestDocumentHighlightSelectionRangeAndDeprecatedSymbols verifies `REQ-editor-navigation`
// and `REQ-editor-intelligence`:
//   - `textDocument/documentHighlight` distinguishing `Write` (declarations & option/aggregate field assignments)
//     from `Read` (type, enum-value, and package prefix references)
//   - `textDocument/selectionRange` building strictly expanding inner-to-outer `Parent` chains across
//     strings, nested comments, blank lines, and declaration blocks
//   - `SymbolTagDeprecated` on `textDocument/documentSymbol` and `workspace/symbol`
func TestDocumentHighlightSelectionRangeAndDeprecatedSymbols(t *testing.T) {
	projDir := t.TempDir()
	protoText := `edition = "2024";
package acme.orders.v1;

import "google/protobuf/descriptor.proto";

export message OrderMeta {
  string owner = 1;
}

extend google.protobuf.MessageOptions {
  OrderMeta meta = 51001;
}

export enum OrderState {
  option deprecated = true;
  ORDER_STATE_UNSPECIFIED = 0;
  ORDER_STATE_LEGACY = 1 [deprecated = true];
}

export message Order {
  option deprecated = true;
  option (meta) = { owner: "billing-team" };
  // inner field comment
  
  Order parent_order = 1 [deprecated = true];
  acme.orders.v1.Order linked_order = 2;
}
`
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml":                    "module: github.com/acme/orders\n",
		"acme/orders/v1/order.proto": protoText,
	})

	sess := startSession(t, lsp.Options{})
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(projDir), Name: "orders"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	orderURI := fileURI(filepath.Join(projDir, "acme/orders/v1/order.proto"))
	posOf := func(sub string, delta int) protocol.Position {
		idx := strings.Index(protoText, sub)
		if idx < 0 {
			t.Fatalf("substring %q not found", sub)
		}
		return protocol.ByteOffsetToPosition([]byte(protoText), idx+delta, protocol.PositionEncodingKindUTF8)
	}

	// 1. DocumentHighlight on `Order`: 1 Write (declaration) + 2 Read (`Order parent_order` and `acme.orders.v1.Order`)!
	orderHLs, err := sess.peer.DocumentHighlight(sess.ctx, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("export message Order {", len("export message ")+2),
		},
	})
	if err != nil || len(orderHLs) != 3 {
		t.Fatalf("DocumentHighlight(Order) = %+v (err=%v), want 3 occurrences", orderHLs, err)
	}
	if orderHLs[0].Kind != protocol.DocumentHighlightKindWrite ||
		orderHLs[1].Kind != protocol.DocumentHighlightKindRead ||
		orderHLs[2].Kind != protocol.DocumentHighlightKindRead {
		t.Fatalf("unexpected DocumentHighlight kinds for Order: %+v", orderHLs)
	}

	// DocumentHighlight on `owner` inside `OrderMeta`: 2 Write (declaration + `{ owner: "billing-team" }` assignment)!
	ownerHLs, err := sess.peer.DocumentHighlight(sess.ctx, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posOf("string owner", len("string ")+2),
		},
	})
	if err != nil || len(ownerHLs) != 2 || ownerHLs[0].Kind != protocol.DocumentHighlightKindWrite || ownerHLs[1].Kind != protocol.DocumentHighlightKindWrite {
		t.Fatalf("DocumentHighlight(owner) = %+v (err=%v), want 2 Write occurrences", ownerHLs, err)
	}

	// 2. SelectionRange across `"billing-team"`, `// inner field comment`, and blank line inside `Order`!
	selRanges, err := sess.peer.SelectionRange(sess.ctx, &protocol.SelectionRangeParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
		Positions: []protocol.Position{
			posOf(`"billing-team"`, 3),
			posOf("inner field comment", 3),
			posOf("  \n  Order parent_order", 1),
		},
	})
	if err != nil || len(selRanges) != 3 {
		t.Fatalf("SelectionRange = %+v (err=%v), want 3 chains", selRanges, err)
	}
	for idx, sr := range selRanges {
		depth := 0
		for cur := &sr; cur != nil; cur = cur.Parent {
			depth++
			if cur.Parent != nil {
				p := cur.Parent.Range
				c := cur.Range
				if p.Start.Line > c.Start.Line || (p.Start.Line == c.Start.Line && p.Start.Character > c.Start.Character) ||
					p.End.Line < c.End.Line || (p.End.Line == c.End.Line && p.End.Character < c.End.Character) {
					t.Fatalf("SelectionRange[%d] parent %+v does not contain child %+v", idx, p, c)
				}
			}
		}
		if depth < 4 {
			t.Fatalf("SelectionRange[%d] depth = %d, want >= 4 nested syntactic levels", idx, depth)
		}
	}

	// 3. `SymbolTagDeprecated` on `DocumentSymbol` and `WorkspaceSymbol`!
	docSymsRes, err := sess.peer.DocumentSymbol(sess.ctx, &protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
	})
	if err != nil {
		t.Fatalf("DocumentSymbol: %v", err)
	}
	docSyms := docSymsRes.(protocol.DocumentSymbolSlice)
	sawDepOrder, sawDepParentField, sawDepEnumVal := false, false, false
	for _, ds := range docSyms {
		if ds.Name == "Order" && slices.Contains(ds.Tags, protocol.SymbolTagDeprecated) {
			sawDepOrder = true
			for _, ch := range ds.Children {
				if ch.Name == "parent_order" && slices.Contains(ch.Tags, protocol.SymbolTagDeprecated) {
					sawDepParentField = true
				}
			}
		}
		if ds.Name == "OrderState" && slices.Contains(ds.Tags, protocol.SymbolTagDeprecated) {
			for _, ch := range ds.Children {
				if ch.Name == "ORDER_STATE_LEGACY" && slices.Contains(ch.Tags, protocol.SymbolTagDeprecated) {
					sawDepEnumVal = true
				}
			}
		}
	}
	if !sawDepOrder || !sawDepParentField || !sawDepEnumVal {
		t.Fatalf("DocumentSymbol missing SymbolTagDeprecated (Order=%v, parent_order=%v, ORDER_STATE_LEGACY=%v): %+v",
			sawDepOrder, sawDepParentField, sawDepEnumVal, docSyms)
	}

	wsSymsRes, err := sess.peer.Symbols(sess.ctx, &protocol.WorkspaceSymbolParams{Query: "ORDER_STATE_LEGACY"})
	if err != nil {
		t.Fatalf("Symbols: %v", err)
	}
	sawWSDeprecated := false
	switch list := wsSymsRes.(type) {
	case protocol.SymbolInformationSlice:
		if len(list) == 1 && slices.Contains(list[0].Tags, protocol.SymbolTagDeprecated) {
			sawWSDeprecated = true
		}
	case protocol.WorkspaceSymbolSlice:
		if len(list) == 1 && slices.Contains(list[0].Tags, protocol.SymbolTagDeprecated) {
			sawWSDeprecated = true
		}
	}
	if !sawWSDeprecated {
		t.Fatalf("WorkspaceSymbol expected SymbolTagDeprecated on ORDER_STATE_LEGACY, got %#v", wsSymsRes)
	}

	sess.cleanShutdown(t)
}

// TestSuggestedImportQuickFixDynamicYAMLAndDepTidyExecuteCommand verifies `REQ-editor-refactoring-and-actions`
// and `REQ-editor-intelligence`:
//   - 1-click QuickFix `Import "<path>"` CodeActions on pasted unresolved types and custom options
//   - Dynamic YAML completions in `pb.yaml` (`lint`/`breaking` rule IDs & tags, `generate.overrides[].option`
//     `FileOptions` names & custom `FileOptions` extensions) and `*.test.yaml` (`rules` & `want[].rule`)
//   - Live `pb.dep.download` and `pb.dep.tidy` execution via `workspace/executeCommand` over a hermetic proxy,
//     withdrawing `unpinned` diagnostics and immediately powering `.proto` completions
func TestSuggestedImportQuickFixDynamicYAMLAndDepTidyExecuteCommand(t *testing.T) {
	proxySrv := pbtest.NewProxyServer(t, pbtest.ModuleSpec{
		Path:    "github.com/acme/remoteopts",
		Version: "v0.2.0",
		Files: map[string]string{
			"pb.yaml": "module: github.com/acme/remoteopts\n",
			"remote/v1/opts.proto": `edition = "2024";
package remote.v1;

import "google/protobuf/descriptor.proto";

export message RemoteIdentity {
  string subject = 1;
}

export message FileMeta {
  string env = 1;
  repeated string tags = 2;
}

extend google.protobuf.MessageOptions {
  string service_tier = 53200;
}

extend google.protobuf.FileOptions {
  string org_unit = 53201;
  repeated string ignored_list = 53202;
  FileMeta file_meta = 53203;
}

extend google.protobuf.FeatureSet {
  FileMeta custom_feat = 53210;
}
`,
		},
	})
	clientOpts := proxySrv.ClientOptions(t)

	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": `module: github.com/acme/consumer
deps:
  github.com/acme/remoteopts: v0.2.0
rulesets:
  org: ./rules
lint:
  enable:
    - org:STYLE
trust:
  allow_local: true
generate:
  plugins:
    - local: protoc-gen-go
      out: gen/go
  overrides:
    - files: ["**/*.proto"]
      option: go_package
      value: "example.com/consumer"
`,
		"rules/org.rules.yaml": `celEnv: 1
rules:
  - id: MESSAGE_PASCAL
    kind: lint
    target: message
    severity: error
    tags: [STYLE]
    params:
      - name: prefix
        type: string
        default: ""
    cel: "true"
    message: ok
  - id: NO_FILE_DELETE
    kind: breaking
    target: file
    severity: error
    tags: [WIRE]
    cel: "true"
    message: deleted
`,
		"rules/org.test.yaml": `rules:
  - MESSAGE_PASCAL
cases:
  - name: basic
    files:
      a.proto: |
        syntax = "proto3";
        message Foo {}
    want: []
`,
		"app/v1/user.proto": `edition = "2024";
package app.v1;

export message User {
  google.protobuf.Timestamp created_at = 1;
}
`,
	})

	sess := startSession(t, lsp.Options{
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	})
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(projDir), Name: "consumer"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	manifestURI := fileURI(filepath.Join(projDir, "pb.yaml"))
	userURI := fileURI(filepath.Join(projDir, "app/v1/user.proto"))
	testYAMLURI := fileURI(filepath.Join(projDir, "rules/org.test.yaml"))

	// 1. Passive evaluation MUST NOT write `pb.lock` on disk and MUST publish `unpinned` on `pb.yaml`!
	if _, stErr := os.Stat(filepath.Join(projDir, "pb.lock")); !os.IsNotExist(stErr) {
		t.Fatalf("passive LSP evaluation wrote pb.lock before user invoked pb.dep.tidy/download")
	}
	unpDiags := sess.client.diagsFor(manifestURI)
	if len(unpDiags) != 1 || fmt.Sprint(unpDiags[0].Code) != "unpinned" {
		t.Fatalf("expected unpinned diagnostic on pb.yaml, got %+v", unpDiags)
	}

	// CodeAction on `pb.yaml` returns `"Run pb dep tidy"` and `"Run pb dep download"` with arguments -> execute `"pb.dep.download"`!
	unpActions, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI},
		Range:        unpDiags[0].Range,
		Context:      protocol.CodeActionContext{Diagnostics: unpDiags},
	})
	if err != nil {
		t.Fatalf("CodeAction(unpinned): %v", err)
	}
	var downloadCmd *protocol.Command
	for _, entry := range unpActions {
		if ca, ok := entry.(*protocol.CodeAction); ok && ca.Command.Command == "pb.dep.download" {
			downloadCmd = &ca.Command
			break
		}
	}
	if downloadCmd == nil {
		t.Fatalf("expected Run pb dep download CodeAction on unpinned diagnostic, got %+v", unpActions)
	}
	depResAny, err := sess.peer.ExecuteCommand(sess.ctx, &protocol.ExecuteCommandParams{
		Command:   downloadCmd.Command,
		Arguments: downloadCmd.Arguments,
	})
	if err != nil {
		t.Fatalf("ExecuteCommand(pb.dep.download): %v", err)
	}
	var depRes lsp.DepCommandResult
	if uErr := protocol.Unmarshal(depResAny, &depRes); uErr != nil || depRes.Modules != 1 {
		t.Fatalf("DepCommandResult = %+v (err=%v), want Modules=1", depRes, uErr)
	}
	sess.waitEval(t)

	// `pb.lock` now exists AND `unpinned` diagnostic on `pb.yaml` is withdrawn (`[]`)!
	if _, stErr := os.Stat(filepath.Join(projDir, "pb.lock")); stErr != nil {
		t.Fatalf("expected pb.lock written after pb.dep.download: %v", stErr)
	}
	if afterDiags := sess.client.diagsFor(manifestURI); len(afterDiags) != 0 {
		t.Fatalf("expected 0 diagnostics on pb.yaml after pb.dep.download, got %+v", afterDiags)
	}

	// 2. QuickFix `Import "<path>"` CodeActions on unresolved `google.protobuf.Timestamp`, `remote.v1.RemoteIdentity`,
	//    whitespace-less `option(remote.v1.service_tier)`, and chained `option features.(remote.v1.custom_feat).env`!
	chainedFeatProto := `edition = "2024";
package app.v1;

option features.(remote.v1.custom_feat).env = "prod";

export message User {
  string id = 1;
}
`
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: userURI, Version: 1, Text: chainedFeatProto},
	})
	sess.waitEval(t)
	featPos := protocol.ByteOffsetToPosition([]byte(chainedFeatProto), strings.Index(chainedFeatProto, "features.(remote.v1.custom_feat)"), protocol.PositionEncodingKindUTF8)
	featCAs, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: userURI},
		Range:        protocol.Range{Start: featPos, End: featPos},
	})
	if err != nil {
		t.Fatalf("CodeAction(chained features.(remote.v1.custom_feat)): %v", err)
	}
	sawChainedImp := false
	for _, entry := range featCAs {
		if ca, ok := entry.(*protocol.CodeAction); ok && ca.Title == `Import "remote/v1/opts.proto"` {
			sawChainedImp = true
			break
		}
	}
	if !sawChainedImp {
		t.Fatalf("expected QuickFix Import \"remote/v1/opts.proto\" at start of chained features.(remote.v1.custom_feat), got %+v", featCAs)
	}

	pastedProto := `edition = "2024";
package app.v1;

export message User {
  option(remote.v1.service_tier) = "gold";
  google.protobuf.Timestamp created_at = 1;
  remote.v1.RemoteIdentity identity = 2;
}
`
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: userURI}, Version: 2},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: pastedProto}},
	})
	sess.waitEval(t)
	uDiags := sess.client.diagsFor(userURI)
	if len(uDiags) == 0 {
		t.Fatal("expected unresolved symbol diagnostics on pasted user.proto")
	}

	// Verify clicking directly on `(` of whitespace-less `option(remote.v1.service_tier)` ALSO offers `Import "remote/v1/opts.proto"`!
	parenOff := strings.Index(pastedProto, "(remote.v1.service_tier)")
	parenPos := protocol.ByteOffsetToPosition([]byte(pastedProto), parenOff, protocol.PositionEncodingKindUTF8)
	parenCAs, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: userURI},
		Range:        protocol.Range{Start: parenPos, End: parenPos},
	})
	if err != nil {
		t.Fatalf("CodeAction(option(remote.v1.service_tier) at '('): %v", err)
	}
	sawParenImp := false
	for _, entry := range parenCAs {
		if ca, ok := entry.(*protocol.CodeAction); ok && ca.Title == `Import "remote/v1/opts.proto"` {
			sawParenImp = true
			break
		}
	}
	if !sawParenImp {
		t.Fatalf("expected QuickFix Import \"remote/v1/opts.proto\" at '(' of option(remote.v1.service_tier), got %+v", parenCAs)
	}

	applyImportQuickFixAt := func(cur string, version int32, targetSub, wantTitle string) string {
		idx := strings.Index(cur, targetSub)
		if idx < 0 {
			t.Fatalf("missing %q in:\n%s", targetSub, cur)
		}
		pos := protocol.ByteOffsetToPosition([]byte(cur), idx+2, protocol.PositionEncodingKindUTF8)
		cas, cErr := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: userURI},
			Range:        protocol.Range{Start: pos, End: pos},
		})
		if cErr != nil {
			t.Fatalf("CodeAction(%s): %v", targetSub, cErr)
		}
		var chosen *protocol.CodeAction
		for _, entry := range cas {
			if ca, ok := entry.(*protocol.CodeAction); ok && ca.Title == wantTitle {
				chosen = ca
				break
			}
		}
		if chosen == nil || chosen.Edit == nil {
			t.Fatalf("expected QuickFix %q at %q, got %+v", wantTitle, targetSub, cas)
		}
		updated, aErr := protocol.ApplyTextEdits([]byte(cur), chosen.Edit.Changes[userURI], protocol.PositionEncodingKindUTF8)
		if aErr != nil {
			t.Fatalf("ApplyTextEdits(%s): %v", wantTitle, aErr)
		}
		_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: userURI}, Version: version},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: string(updated)}},
		})
		sess.waitEval(t)
		return string(updated)
	}

	step1 := applyImportQuickFixAt(pastedProto, 3, "remote.v1.service_tier", `Import "remote/v1/opts.proto"`)
	step2 := applyImportQuickFixAt(step1, 4, "Timestamp created_at", `Import "google/protobuf/timestamp.proto"`)
	if finalDiags := sess.client.diagsFor(userURI); len(finalDiags) != 0 {
		t.Fatalf("expected 0 diagnostics after applying Import QuickFixes, got %+v\nsource:\n%s", finalDiags, step2)
	}

	// 3. Dynamic YAML completions in `pb.yaml` (`lint.enable`, `lint.params`, `breaking.enable`, `generate.overrides[].option`)
	//    and `rules/org.test.yaml` (`rules` & `want[].rule`)!
	yamlDraft := `module: github.com/acme/consumer
deps:
  github.com/acme/remoteopts: v0.2.0
rulesets:
  org: ./rules
lint:
  enable:
    - org:
  params:
    
breaking:
  enable: [
generate:
  overrides:
    - files: ["**/*.proto"]
      option: 
`
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: manifestURI, Version: 1, Text: yamlDraft},
	})
	// Wait for debounced evaluation on the incomplete `yamlDraft` so `cs.world` becomes nil,
	// exercising `lastWorld` / `lastProto` retention across broken manifest edits!
	sess.waitEval(t)

	lintEnablePos := protocol.ByteOffsetToPosition([]byte(yamlDraft), strings.Index(yamlDraft, "    - org:\n")+len("    - org:"), protocol.PositionEncodingKindUTF8)
	lintEnableComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI}, Position: lintEnablePos},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml lint.enable): %v", err)
	}
	lintEnableItems := lintEnableComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(lintEnableItems, "org:MESSAGE_PASCAL"); !ok {
		t.Fatalf("expected org:MESSAGE_PASCAL in lint.enable, got %+v", lintEnableItems)
	}
	if _, ok := findCompletionItemByLabel(lintEnableItems, "org:STYLE"); !ok {
		t.Fatalf("expected org:STYLE tag in lint.enable, got %+v", lintEnableItems)
	}
	if _, badBrk := findCompletionItemByLabel(lintEnableItems, "org:NO_FILE_DELETE"); badBrk {
		t.Fatalf("breaking rule leaked into lint.enable completions: %+v", lintEnableItems)
	}

	lintParamsPos := protocol.ByteOffsetToPosition([]byte(yamlDraft), strings.Index(yamlDraft, "  params:\n    ")+len("  params:\n    "), protocol.PositionEncodingKindUTF8)
	lintParamsComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI}, Position: lintParamsPos},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml lint.params): %v", err)
	}
	if _, ok := findCompletionItemByLabel(lintParamsComp.(protocol.CompletionItemSlice), "org:MESSAGE_PASCAL"); !ok {
		t.Fatalf("expected parameterized rule org:MESSAGE_PASCAL in lint.params, got %+v", lintParamsComp)
	}

	brkEnablePos := protocol.ByteOffsetToPosition([]byte(yamlDraft), strings.Index(yamlDraft, "  enable: [")+len("  enable: ["), protocol.PositionEncodingKindUTF8)
	brkEnableComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI}, Position: brkEnablePos},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml breaking.enable): %v", err)
	}
	if _, ok := findCompletionItemByLabel(brkEnableComp.(protocol.CompletionItemSlice), "org:NO_FILE_DELETE"); !ok {
		t.Fatalf("expected org:NO_FILE_DELETE in breaking.enable, got %+v", brkEnableComp)
	}

	ovOptPos := protocol.ByteOffsetToPosition([]byte(yamlDraft), strings.Index(yamlDraft, "      option: ")+len("      option: "), protocol.PositionEncodingKindUTF8)
	ovOptComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI}, Position: ovOptPos},
	})
	if err != nil {
		t.Fatalf("Completion(pb.yaml generate.overrides[].option): %v", err)
	}
	ovOptItems := ovOptComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(ovOptItems, "go_package"); !ok {
		t.Fatalf("expected go_package in generate.overrides[].option, got %+v", ovOptItems)
	}
	if _, ok := findCompletionItemByLabel(ovOptItems, "(remote.v1.org_unit)"); !ok {
		t.Fatalf("expected custom FileOptions extension (remote.v1.org_unit) in generate.overrides[].option, got %+v", ovOptItems)
	}
	if _, ok := findCompletionItemByLabel(ovOptItems, "(remote.v1.file_meta).env"); !ok {
		t.Fatalf("expected custom message subfield (remote.v1.file_meta).env in generate.overrides[].option, got %+v", ovOptItems)
	}
	for _, invalidOpt := range []string{"(remote.v1.ignored_list)", "(remote.v1.file_meta)", "(remote.v1.file_meta).tags"} {
		if _, leaked := findCompletionItemByLabel(ovOptItems, invalidOpt); leaked {
			t.Fatalf("non-scalar/repeated FileOptions target %q leaked into generate.overrides[].option: %+v", invalidOpt, ovOptItems)
		}
	}

	// `*.test.yaml` `rules` & `want[].rule` completions from sibling `org.rules.yaml`!
	testSuiteDraft := `rules:
  - 
cases:
  - name: basic
    files:
      a.proto: "syntax = \"proto3\";\nmessage Foo {}\n"
    want:
      - rule: 
`
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: testYAMLURI, Version: 1, Text: testSuiteDraft},
	})
	suiteRulesPos := protocol.ByteOffsetToPosition([]byte(testSuiteDraft), strings.Index(testSuiteDraft, "  - \n")+len("  - "), protocol.PositionEncodingKindUTF8)
	suiteRulesComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: testYAMLURI}, Position: suiteRulesPos},
	})
	if err != nil {
		t.Fatalf("Completion(org.test.yaml rules): %v", err)
	}
	suiteRulesItems := suiteRulesComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(suiteRulesItems, "MESSAGE_PASCAL"); !ok {
		t.Fatalf("expected MESSAGE_PASCAL in org.test.yaml rules, got %+v", suiteRulesItems)
	}
	if _, ok := findCompletionItemByLabel(suiteRulesItems, "STYLE"); !ok {
		t.Fatalf("expected STYLE tag in org.test.yaml rules, got %+v", suiteRulesItems)
	}

	suiteWantRulePos := protocol.ByteOffsetToPosition([]byte(testSuiteDraft), strings.Index(testSuiteDraft, "      - rule: ")+len("      - rule: "), protocol.PositionEncodingKindUTF8)
	suiteWantRuleComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: testYAMLURI}, Position: suiteWantRulePos},
	})
	if err != nil {
		t.Fatalf("Completion(org.test.yaml want[].rule): %v", err)
	}
	suiteWantRuleItems := suiteWantRuleComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(suiteWantRuleItems, "MESSAGE_PASCAL"); !ok {
		t.Fatalf("expected MESSAGE_PASCAL in org.test.yaml want[].rule, got %+v", suiteWantRuleItems)
	}
	if _, leakedTag := findCompletionItemByLabel(suiteWantRuleItems, "STYLE"); leakedTag {
		t.Fatalf("tag STYLE should not be offered for want[].rule (which requires a concrete rule ID): %+v", suiteWantRuleItems)
	}

	// 4. `pb.dep.tidy` MUST fail closed (`InvalidRequest`) while unsaved buffer edits exist, then succeed
	//    once buffers are saved/closed, pruning unused `github.com/acme/remoteopts` from `pb.yaml`!
	if _, dirtyErr := sess.peer.ExecuteCommand(sess.ctx, &protocol.ExecuteCommandParams{
		Command:   "pb.dep.tidy",
		Arguments: []protocol.LSPAny{mustRawJSON(t, projDir)},
	}); dirtyErr == nil || !strings.Contains(dirtyErr.Error(), "unsaved changes") {
		t.Fatalf("expected pb.dep.tidy refusal on dirty buffers, got %v", dirtyErr)
	}

	for _, openU := range []uri.URI{manifestURI, userURI, testYAMLURI} {
		_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: openU},
		})
	}
	if err := os.WriteFile(filepath.Join(projDir, "app/v1/user.proto"), []byte(`edition = "2024";
package app.v1;

import "google/protobuf/timestamp.proto";

export message User {
  google.protobuf.Timestamp created_at = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	sess.waitEval(t)

	tidyResAny, err := sess.peer.ExecuteCommand(sess.ctx, &protocol.ExecuteCommandParams{
		Command:   "pb.dep.tidy",
		Arguments: []protocol.LSPAny{mustRawJSON(t, projDir)},
	})
	if err != nil {
		t.Fatalf("ExecuteCommand(pb.dep.tidy): %v", err)
	}
	var tidyRes lsp.DepCommandResult
	if uErr := protocol.Unmarshal(tidyResAny, &tidyRes); uErr != nil || tidyRes.Modules != 0 {
		t.Fatalf("DepCommandResult(tidy) = %+v (err=%v), want Modules=0", tidyRes, uErr)
	}
	sess.waitEval(t)
	tidiedManifest, err := os.ReadFile(filepath.Join(projDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(tidiedManifest, []byte("remoteopts")) {
		t.Fatalf("expected pb.dep.tidy to prune unused remoteopts from pb.yaml, got:\n%s", string(tidiedManifest))
	}
	if mDiags := sess.client.diagsFor(manifestURI); len(mDiags) != 0 {
		t.Fatalf("expected 0 diagnostics on pb.yaml after pb.dep.tidy, got %+v", mDiags)
	}

	sess.cleanShutdown(t)

	// 5. `pb.work` member `pb.yaml` dynamic completions (`lint.enable` external/sibling rulesets AND
	//    `generate.overrides[].option` custom `FileOptions` extensions from `/repo/pb.lock`)!
	binExtSrcDir := t.TempDir()
	pbtest.WriteFilesIn(t, binExtSrcDir, map[string]string{
		"pb.yaml": "module: github.com/acme/binext\n",
		"binext/v1/fopts.proto": `edition = "2024";
package binext.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.FileOptions {
  string release_track = 53300;
}
`,
	})
	binExtWorld, err := schema.LoadWorld(t.Context(), schema.WorldOptions{WorkingDir: binExtSrcDir})
	if err != nil {
		t.Fatal(err)
	}
	binExtComp, err := binExtWorld.CompileEntries(t.Context(), []string{"binext/v1/fopts.proto"})
	if err != nil {
		t.Fatal(err)
	}
	binExtBytes, err := proto.Marshal(binExtComp.DescriptorSet(schema.DescriptorSetOptions{RetainOptions: true}))
	if err != nil {
		t.Fatal(err)
	}

	wsDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work":          "use:\n  - orders\n  - rulesmod\n",
		"rulesmod/pb.yaml": "module: github.com/acme/rulesmod\n",
		"rulesmod/style.rules.yaml": `celEnv: 1
rules:
  - id: ORDER_NAMING
    kind: lint
    target: message
    severity: error
    tags: [ORDERS]
    cel: "true"
    message: ok
`,
		"orders/pb.yaml": `module: github.com/acme/orders
deps:
  github.com/acme/remoteopts: v0.2.0
rulesets:
  rmod: github.com/acme/rulesmod@v0.1.0
lint:
  inputs:
    - path: .
    - descriptor_set: binext.binpb
`,
		"orders/acme/orders/v1/order.proto": "edition = \"2024\";\npackage acme.orders.v1;\nexport message Order { string id = 1; }\n",
	})
	if err := os.WriteFile(filepath.Join(wsDir, "orders/binext.binpb"), binExtBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	wsSess := startSession(t, lsp.Options{
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	})
	if _, err := wsSess.peer.Initialize(wsSess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(wsDir), Name: "ws"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	}); err != nil {
		t.Fatalf("wsSess Initialize: %v", err)
	}
	_ = wsSess.peer.Initialized(wsSess.ctx, &protocol.InitializedParams{})
	wsSess.waitEval(t)

	// Invoke `pb.dep.download` passing the member subdirectory `orders` -> MUST write `/wsDir/pb.lock`!
	if _, err := wsSess.peer.ExecuteCommand(wsSess.ctx, &protocol.ExecuteCommandParams{
		Command:   "pb.dep.download",
		Arguments: []protocol.LSPAny{mustRawJSON(t, filepath.Join(wsDir, "orders"))},
	}); err != nil {
		t.Fatalf("ExecuteCommand(ws orders pb.dep.download): %v", err)
	}
	wsSess.waitEval(t)

	ordersManifestURI := fileURI(filepath.Join(wsDir, "orders/pb.yaml"))
	ordersDraft := `module: github.com/acme/orders
deps:
  github.com/acme/remoteopts: v0.2.0
rulesets:
  rmod: github.com/acme/rulesmod@v0.1.0
lint:
  enable:
    - rmod:
generate:
  overrides:
    - files: ["**/*.proto"]
      option: 
`
	_ = wsSess.peer.DidOpen(wsSess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: ordersManifestURI, Version: 1, Text: ordersDraft},
	})
	wsSess.waitEval(t)
	rmodPos := protocol.ByteOffsetToPosition([]byte(ordersDraft), strings.Index(ordersDraft, "    - rmod:\n")+len("    - rmod:"), protocol.PositionEncodingKindUTF8)
	rmodComp, err := wsSess.peer.Completion(wsSess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: ordersManifestURI}, Position: rmodPos},
	})
	if err != nil {
		t.Fatalf("Completion(orders/pb.yaml lint.enable): %v", err)
	}
	if _, ok := findCompletionItemByLabel(rmodComp.(protocol.CompletionItemSlice), "rmod:ORDER_NAMING"); !ok {
		t.Fatalf("expected rmod:ORDER_NAMING in pb.work member orders/pb.yaml lint.enable, got %+v", rmodComp)
	}
	wsOptPos := protocol.ByteOffsetToPosition([]byte(ordersDraft), strings.Index(ordersDraft, "      option: ")+len("      option: "), protocol.PositionEncodingKindUTF8)
	wsOptComp, err := wsSess.peer.Completion(wsSess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: ordersManifestURI}, Position: wsOptPos},
	})
	if err != nil {
		t.Fatalf("Completion(orders/pb.yaml generate.overrides[].option): %v", err)
	}
	wsOptItems := wsOptComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(wsOptItems, "(remote.v1.file_meta).env"); !ok {
		t.Fatalf("expected (remote.v1.file_meta).env in pb.work member orders/pb.yaml generate.overrides[].option, got %+v", wsOptItems)
	}
	if _, ok := findCompletionItemByLabel(wsOptItems, "(binext.v1.release_track)"); !ok {
		t.Fatalf("expected .binpb (binext.v1.release_track) retained via lastProto after broken orders/pb.yaml eval, got %+v", wsOptItems)
	}
	wsSess.cleanShutdown(t)
}

func TestLSPMalformedMachineConfigStartupAndBrokenConfigFlagDiagnostic(t *testing.T) {
	tmp := t.TempDir()
	xdgConfig := filepath.Join(tmp, "xdg_config")
	appData := filepath.Join(tmp, "appdata")
	getenv := func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME":
			return xdgConfig
		case "AppData":
			return appData
		case "HOME", "USERPROFILE":
			return tmp
		default:
			return ""
		}
	}
	machineCfgPath, hasMachineCfg, pErr := config.DefaultMachineConfigPath(runtime.GOOS, getenv)
	if pErr != nil || !hasMachineCfg {
		t.Fatalf("DefaultMachineConfigPath: path=%q has=%v err=%v", machineCfgPath, hasMachineCfg, pErr)
	}
	if err := os.MkdirAll(filepath.Dir(machineCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(machineCfgPath, []byte("runner: kubernetes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"proj/pb.yaml":            "module: github.com/acme/demo\n",
		"proj/demo/v1/item.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage Item { string id = 1; }\n",
		"proj/demo.rules.yaml":    "celEnv: 1\nrules:\n  - id: ALWAYS_OK\n    kind: lint\n    target: file\n    severity: error\n    cel: 'true'\n    message: ok\n",
		"proj/demo.test.yaml":     "rules:\n  - ALWAYS_OK\ncases:\n  - name: ok\n    files:\n      a.proto: |\n        syntax = \"proto3\";\n",
	})

	sess := startSession(t, lsp.Options{
		CacheDir: filepath.Join(tmp, "cache"),
		Getenv:   getenv,
	})
	projRoot := filepath.Join(tmp, "proj")
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(projRoot), Name: "proj"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize with malformed pb/config.yaml: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	machineURI := fileURI(machineCfgPath)
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     machineURI,
			Version: 1,
			Text:    "runner: kubernetes\n",
		},
	})
	sess.waitEval(t)
	mDiags := sess.client.diagsFor(machineURI)
	if len(mDiags) == 0 || !strings.Contains(fmt.Sprint(mDiags[0].Message), "kubernetes") {
		t.Fatalf("expected schema diagnostic on malformed pb/config.yaml, got %+v", mDiags)
	}
	sess.cleanShutdown(t)

	// Unreadable or malformed `trusted_root` in `pb/config.yaml` MUST still fail closed at `lsp.New` (`REQ-trust-offline-root`)!
	for _, badTrustedRootCfg := range []string{
		"runner: kubernetes\ntrusted_root: /nonexistent/corp-root.json\n",
		"trusted_root: \"\"\n",
		"trusted_root: [bad\n",
	} {
		if err := os.WriteFile(machineCfgPath, []byte(badTrustedRootCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := lsp.New(lsp.Options{
			CacheDir: filepath.Join(tmp, "cache_failclosed"),
			Getenv:   getenv,
		}); err == nil {
			t.Fatalf("expected lsp.New to fail closed on broken trusted_root in pb/config.yaml (%q)", badTrustedRootCfg)
		}
	}

	// Non-existent `--config` path must publish a `pb config` diagnostic on the missing path URI
	// AND fail `pb.test` closed rather than silently falling back to `proj/pb.yaml`.
	missingCfg := filepath.Join(projRoot, "does-not-exist.pb.yaml")
	missingSess := startSession(t, lsp.Options{
		ConfigPath: missingCfg,
		CacheDir:   filepath.Join(tmp, "cache2"),
	})
	if _, err := missingSess.peer.Initialize(missingSess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(projRoot), Name: "proj"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize with missing --config: %v", err)
	}
	_ = missingSess.peer.Initialized(missingSess.ctx, &protocol.InitializedParams{})
	missingSess.waitEval(t)
	missingDiags := missingSess.client.diagsFor(fileURI(missingCfg))
	if len(missingDiags) == 0 || !strings.Contains(fmt.Sprint(missingDiags[0].Message), "does not exist") {
		t.Fatalf("expected missing --config diagnostic on %s, got %+v", missingCfg, missingDiags)
	}
	if _, err := missingSess.peer.ExecuteCommand(missingSess.ctx, &protocol.ExecuteCommandParams{
		Command:   "pb.test",
		Arguments: []protocol.LSPAny{mustRawJSON(t, string(fileURI(filepath.Join(projRoot, "demo.test.yaml"))))},
	}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected pb.test with missing --config to fail closed, got %v", err)
	}
	missingSess.cleanShutdown(t)
}

func TestLSPSymlinkedWorkspaceAndConfigClientURIPreservation(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real_root")
	symRoot := filepath.Join(base, "sym_root")
	if err := os.MkdirAll(filepath.Join(realRoot, "ws"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, symRoot); err != nil {
		t.Skipf("os.Symlink unavailable: %v", err)
	}

	pbtest.WriteFilesIn(t, filepath.Join(realRoot, "ws"), map[string]string{
		"pb.yaml": "module: github.com/acme/symws\nrulesets:\n  local: ./rules\n",
		"rules/check.rules.yaml": `celEnv: 1
rules:
  - id: NO_BAD_FIELD
    kind: lint
    target: field
    severity: warning
    cel: field.name != "badName"
    message: rename badName
`,
		"acme/v1/types.proto": "syntax = \"proto3\";\npackage acme.v1;\n\nmessage SharedTag {\n  string label = 1;\n}\n",
		"acme/v1/order.proto": "syntax = \"proto3\";\npackage acme.v1;\n\nimport \"acme/v1/types.proto\";\n\nmessage Order {\n  SharedTag badName = 1;\n}\n",
	})
	pbtest.WriteFilesIn(t, realRoot, map[string]string{
		"override.pb.yaml": "deps:\n  github.com/acme/missing: v0.1.0\n",
	})

	symWS := filepath.Join(symRoot, "ws")
	orderURI := fileURI(filepath.Join(symWS, "acme/v1/order.proto"))
	typesURI := fileURI(filepath.Join(symWS, "acme/v1/types.proto"))
	orderRaw, _ := os.ReadFile(filepath.Join(symWS, "acme/v1/order.proto"))
	typesRaw, _ := os.ReadFile(filepath.Join(symWS, "acme/v1/types.proto"))

	sess := startSession(t, lsp.Options{CacheDir: filepath.Join(base, "cache")})
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(symWS), Name: "symws"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize(symWS): %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	// 1. Diagnostics on unopened file inside symlinked workspace folder MUST use client's symlinked URI!
	if diags := sess.client.diagsFor(orderURI); len(diags) == 0 {
		t.Fatalf("expected lint diagnostic on symlinked workspace URI %q, got none (all=%+v)", orderURI, sess.client.diagnostics)
	}

	// 2. Definition & Rename across symlinked workspace files (and cross-alias queries via `realRoot`)
	// MUST succeed and emit client symlinked URIs!
	idxTag := bytes.Index(orderRaw, []byte("SharedTag badName"))
	posTag := protocol.ByteOffsetToPosition(orderRaw, idxTag+1, protocol.PositionEncodingKindUTF16)
	defRes, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
			Position:     posTag,
		},
	})
	if err != nil || defRes == nil || defRes.(*protocol.Location).URI != typesURI {
		t.Fatalf("Definition via symlinked URI = %#v (err=%v), want URI %q", defRes, err, typesURI)
	}

	realOrderURI := fileURI(filepath.Join(realRoot, "ws/acme/v1/order.proto"))
	realTypesURI := fileURI(filepath.Join(realRoot, "ws/acme/v1/types.proto"))
	crossDefRes, err := sess.peer.Definition(sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: realOrderURI},
			Position:     posTag,
		},
	})
	if err != nil || crossDefRes == nil || crossDefRes.(*protocol.Location).URI != typesURI {
		t.Fatalf("Definition via realOrderURI against symWS = %#v (err=%v), want URI %q", crossDefRes, err, typesURI)
	}

	idxDecl := bytes.Index(typesRaw, []byte("SharedTag {"))
	posDecl := protocol.ByteOffsetToPosition(typesRaw, idxDecl+1, protocol.PositionEncodingKindUTF16)
	renEdit, err := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: realTypesURI},
			Position:     posDecl,
		},
		NewName: "OrderTag",
	})
	if err != nil || renEdit == nil || len(renEdit.Changes[typesURI]) == 0 || len(renEdit.Changes[orderURI]) == 0 {
		t.Fatalf("Rename via realTypesURI across symlinked workspace failed: edit=%#v err=%v", renEdit, err)
	}

	// 2b. Opening `realOrderURI` at Version 7 withdraws unopened `orderURI` WITHOUT attaching Version 7 to `orderURI`,
	// preserves CodeAction QuickFixes across alias switch, and supports coexisting alias tabs!
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     realOrderURI,
			Version: 7,
			Text:    string(orderRaw),
		},
	})
	// Before waitEval, CodeAction on `realOrderURI` still finds stored `diagFixes` via canonical path fallback!
	preEvalActions, caErr := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: realOrderURI},
		Range:        protocol.Range{Start: posTag, End: posTag},
	})
	if caErr != nil || len(preEvalActions) == 0 {
		t.Fatalf("expected CodeAction on realOrderURI immediately after DidOpen, got %+v (err=%v)", preEvalActions, caErr)
	}
	sess.waitEval(t)
	if len(sess.client.diagsFor(orderURI)) != 0 || len(sess.client.diagsFor(realOrderURI)) == 0 {
		t.Fatalf("expected diagnostics to move from orderURI to realOrderURI, got sym=%+v real=%+v", sess.client.diagsFor(orderURI), sess.client.diagsFor(realOrderURI))
	}
	sess.client.mu.Lock()
	withdrawnVer := sess.client.lastVersion[uri.Canonicalize(string(orderURI))]
	openVer := sess.client.lastVersion[uri.Canonicalize(string(realOrderURI))]
	sess.client.mu.Unlock()
	if _, hasVer := withdrawnVer.Get(); hasVer {
		t.Fatalf("withdrawn closed URI %q must not carry open tab's Version: %+v", orderURI, withdrawnVer)
	}
	if v, hasVer := openVer.Get(); !hasVer || v != 7 {
		t.Fatalf("expected Version 7 on open realOrderURI, got %+v", openVer)
	}

	// Coexisting alias tabs: keep `realOrderURI` open with clean proto text (`Version: 8`) while opening
	// `orderURI` (`Version: 9`, higher `seq`) with prepended comment + `badName` lint violation ->
	// diagnostics MUST land on `orderURI` (winning tab), NOT `realOrderURI`, and `Rename` MUST refuse
	// while a coexisting alias tab has diverging unsaved edits!
	cleanOrderText := strings.ReplaceAll(string(orderRaw), "badName", "good_name")
	_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: realOrderURI},
			Version:                8,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: cleanOrderText},
		},
	})
	sess.waitEval(t)
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:     orderURI,
			Version: 9,
			Text:    "// unsaved header\n" + string(orderRaw),
		},
	})
	// Before waitEval, Rename on `SharedTag` must refuse diverging coexisting alias buffers rather than corrupting offsets!
	if _, rErr := sess.peer.Rename(sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: typesURI},
			Position:     posDecl,
		},
		NewName: "DivergedTag",
	}); rErr == nil {
		t.Fatalf("expected Rename to refuse while coexisting alias tabs hold diverging unsaved edits")
	}
	sess.waitEval(t)
	if len(sess.client.diagsFor(orderURI)) == 0 || len(sess.client.diagsFor(realOrderURI)) != 0 {
		t.Fatalf("expected coexisting-tab diagnostics on winning orderURI only, got sym=%+v real=%+v", sess.client.diagsFor(orderURI), sess.client.diagsFor(realOrderURI))
	}
	_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
	})
	_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: realOrderURI},
	})
	sess.waitEval(t)

	// 2c. Adding a second symlink workspace folder, unlinking it, and removing it preserves `symWS`!
	symRoot2 := filepath.Join(base, "sym_root2")
	if err := os.Symlink(realRoot, symRoot2); err == nil {
		symWS2 := filepath.Join(symRoot2, "ws")
		_ = sess.peer.DidChangeWorkspaceFolders(sess.ctx, &protocol.DidChangeWorkspaceFoldersParams{
			Event: protocol.WorkspaceFoldersChangeEvent{
				Added: []protocol.WorkspaceFolder{{URI: fileURI(symWS2), Name: "symws2"}},
			},
		})
		sess.waitEval(t)
		_ = os.Remove(symRoot2)
		_ = sess.peer.DidChangeWorkspaceFolders(sess.ctx, &protocol.DidChangeWorkspaceFoldersParams{
			Event: protocol.WorkspaceFoldersChangeEvent{
				Removed: []protocol.WorkspaceFolder{{URI: fileURI(symWS2), Name: "symws2"}},
			},
		})
		sess.waitEval(t)
		if len(sess.client.diagsFor(orderURI)) == 0 {
			t.Fatalf("removing unlinked symWS2 must preserve surviving symWS diagnostics on %q", orderURI)
		}
	}
	sess.cleanShutdown(t)

	// 3. `--config` passed via symlinked path outside workspaceFolders MUST route `unpinned` diagnostic to symlinked config URI!
	symCfg := filepath.Join(symRoot, "override.pb.yaml")
	symCfgURI := fileURI(symCfg)
	cfgSess := startSession(t, lsp.Options{
		ConfigPath: symCfg,
		CacheDir:   filepath.Join(base, "cache_cfg"),
	})
	if _, err := cfgSess.peer.Initialize(cfgSess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(symWS), Name: "symws"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize(symCfg): %v", err)
	}
	_ = cfgSess.peer.Initialized(cfgSess.ctx, &protocol.InitializedParams{})
	cfgSess.waitEval(t)
	if diags := cfgSess.client.diagsFor(symCfgURI); len(diags) == 0 {
		t.Fatalf("expected unpinned diagnostic routed to symlinked --config URI %q, got none (all=%+v)", symCfgURI, cfgSess.client.diagnostics)
	}
	cfgSess.cleanShutdown(t)
}

func TestLSPNewNilGetenvHonorsAmbientCacheAndTrustedRoot(t *testing.T) {
	// Not parallel: verifies `lsp.New(lsp.Options{})` (`Getenv == nil`, as invoked by `pb lsp`)
	// honors `PBCACHE` and `PBTRUSTEDROOT` from the ambient OS environment.
	tmp := t.TempDir()
	customCache := filepath.Join(tmp, "lsp-env-cache")
	missingRoot := filepath.Join(tmp, "missing-trusted-root.json")

	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("AppData", filepath.Join(tmp, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(tmp, "localappdata"))
	t.Setenv("PBCACHE", customCache)
	t.Setenv("PBTRUSTEDROOT", missingRoot)

	if _, err := lsp.New(lsp.Options{}); err == nil {
		t.Fatal("lsp.New(Getenv: nil) must honor PBTRUSTEDROOT and fail closed when missing")
	}

	t.Setenv("PBTRUSTEDROOT", "")
	srv, err := lsp.New(lsp.Options{})
	if err != nil || srv == nil {
		t.Fatalf("lsp.New(Getenv: nil) failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(customCache, "wkt")); statErr != nil {
		t.Fatalf("expected lsp.New(Getenv: nil) to honor PBCACHE=%q and materialize wkt: %v", customCache, statErr)
	}
}

func TestLSPUnsatisfiedWellKnownImportIncludesDepGetHint(t *testing.T) {
	tmp := t.TempDir()
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.yaml": "module: github.com/acme/lsphint\n",
		"api/v1/pay.proto": `syntax = "proto3";
package api.v1;
import "google/type/money.proto";
message Pay { google.type.Money amount = 1; }
`,
	})
	sess := startSession(t, lsp.Options{})
	defer sess.cleanShutdown(t)

	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "lsphint"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	protoURI := fileURI(filepath.Join(tmp, "api/v1/pay.proto"))
	diags := sess.client.diagsFor(protoURI)
	foundHint := false
	for _, d := range diags {
		if strings.Contains(fmt.Sprint(d.Message), "try: pb dep get github.com/googleapis/googleapis@latest") {
			foundHint = true
			break
		}
	}
	if !foundHint {
		t.Fatalf("expected LSP unsatisfied import diagnostic to include googleapis hint, got %#v", diags)
	}
}

func TestLSPManifestRulesetsKeyAndFlowCompletions(t *testing.T) {
	tmp := t.TempDir()
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.yaml": "module: github.com/acme/yamlcomp\nrulesets:\n  org: ./rules\n",
		"rules/style.rules.yaml": `celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: case(message.name, "pascal") == message.name
    message: pascal
`,
		"api/v1/a.proto": "syntax = \"proto3\";\npackage api.v1;\nmessage Ok {}\n",
	})
	sess := startSession(t, lsp.Options{})
	defer sess.cleanShutdown(t)

	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "yamlcomp"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	sess.waitEval(t)

	manifestURI := fileURI(filepath.Join(tmp, "pb.yaml"))
	// 1. Top-level completions include `rulesets`; `lint:` and `breaking:` omit removed `rulesets`.
	keyDraft := "module: github.com/acme/yamlcomp\n\nlint:\n  \nbreaking:\n  \n"
	_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: manifestURI, Version: 1, Text: keyDraft},
	})
	topPos := protocol.ByteOffsetToPosition([]byte(keyDraft), strings.Index(keyDraft, "\n\n")+1, protocol.PositionEncodingKindUTF8)
	topComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI}, Position: topPos},
	})
	if err != nil {
		t.Fatalf("Completion(top-level): %v", err)
	}
	if _, ok := findCompletionItemByLabel(topComp.(protocol.CompletionItemSlice), "rulesets"); !ok {
		t.Fatalf("expected top-level completion to include rulesets, got %+v", topComp)
	}
	for _, sec := range []string{"lint:\n  ", "breaking:\n  "} {
		pos := protocol.ByteOffsetToPosition([]byte(keyDraft), strings.Index(keyDraft, sec)+len(sec), protocol.PositionEncodingKindUTF8)
		comp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI}, Position: pos},
		})
		if err != nil {
			t.Fatalf("Completion(%q): %v", sec, err)
		}
		if _, leaked := findCompletionItemByLabel(comp.(protocol.CompletionItemSlice), "rulesets"); leaked {
			t.Fatalf("removed key `rulesets` leaked into %q completions: %+v", sec, comp)
		}
	}

	// 2. Multi-line flow `rulesets: { ... }` (including closing brace comment & next-line `{`)
	// resolves inside broken `lint.enable` drafts via resilient parser.
	for idx, flowDraft := range []string{
		"module: github.com/acme/yamlcomp\nrulesets: {\n  org: ./rules\n} # local rules\nlint:\n  enable:\n    - org:\n",
		"module: github.com/acme/yamlcomp\nrulesets:\n  {\norg: ./rules\n}\nlint:\n  enable:\n    - org:\n",
	} {
		_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: manifestURI}, Version: int32(2 + idx)},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: flowDraft}},
		})
		flowPos := protocol.ByteOffsetToPosition([]byte(flowDraft), strings.Index(flowDraft, "    - org:\n")+len("    - org:"), protocol.PositionEncodingKindUTF8)
		flowComp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: manifestURI}, Position: flowPos},
		})
		if err != nil {
			t.Fatalf("Completion(flow rulesets #%d): %v", idx, err)
		}
		if _, ok := findCompletionItemByLabel(flowComp.(protocol.CompletionItemSlice), "org:MSG_PASCAL"); !ok {
			t.Fatalf("expected org:MSG_PASCAL from multi-line flow rulesets #%d, got %+v", idx, flowComp)
		}
	}
}

func TestMultiFilePackageQuickFixWorkspaceEdit(t *testing.T) {
	tmp := t.TempDir()
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"pb.yaml": "module: github.com/acme/pkgqf\nrulesets:\n  p: ./rules\n",
		"rules/p.rules.yaml": `celEnv: 1
rules:
  - id: PKG_LOWER
    kind: lint
    target: package
    severity: error
    cel: pkg == 'acme.v1'
    message: package must be acme.v1
    fix:
      replacement_cel: "'acme.v1'"
`,
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage Acme.V1;\nmessage A {}\n",
		"acme/v1/b.proto": "syntax = \"proto3\";\npackage Acme.V1;\nmessage B {}\n",
	})

	sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(tmp), Name: "pkgqf"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
	sess.waitEval(t)

	aURI := fileURI(filepath.Join(tmp, "acme/v1/a.proto"))
	bURI := fileURI(filepath.Join(tmp, "acme/v1/b.proto"))
	aDiags := sess.client.diagsFor(aURI)
	if len(aDiags) != 1 || fmt.Sprint(aDiags[0].Code) != "p:PKG_LOWER" {
		t.Fatalf("expected p:PKG_LOWER diagnostic on a.proto, got %+v", aDiags)
	}
	acts, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: aURI},
		Range:        aDiags[0].Range,
		Context:      protocol.CodeActionContext{Diagnostics: aDiags},
	})
	if err != nil {
		t.Fatalf("CodeAction: %v", err)
	}
	var foundMulti bool
	for _, item := range acts {
		ca, ok := item.(*protocol.CodeAction)
		if !ok || ca.Title != "Fix p:PKG_LOWER" || ca.Edit == nil {
			continue
		}
		if len(ca.Edit.Changes[aURI]) == 1 && len(ca.Edit.Changes[bURI]) == 1 &&
			ca.Edit.Changes[aURI][0].NewText == "acme.v1" && ca.Edit.Changes[bURI][0].NewText == "acme.v1" {
			foundMulti = true
		}
	}
	if !foundMulti {
		t.Fatalf("expected multi-file WorkspaceEdit updating both a.proto and b.proto, got %+v", acts)
	}

	// Verify symlinked workspace folder preserves client symlink URIs in `WorkspaceEdit.Changes`
	// (matching macOS `/var/folders` -> `/private/var/folders` behavior).
	linkBase := t.TempDir()
	linkDir := filepath.Join(linkBase, "ws-link")
	if err := os.Symlink(tmp, linkDir); err == nil {
		symSess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := symSess.peer.Initialize(symSess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(linkDir), Name: "pkgqf-link"}}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
				},
			},
		}); err != nil {
			t.Fatalf("Initialize(symlink): %v", err)
		}
		_ = symSess.peer.Initialized(symSess.ctx, &protocol.InitializedParams{})
		symSess.waitEval(t)

		symAURI := fileURI(filepath.Join(linkDir, "acme/v1/a.proto"))
		symBURI := fileURI(filepath.Join(linkDir, "acme/v1/b.proto"))
		symDiags := symSess.client.diagsFor(symAURI)
		if len(symDiags) != 1 || fmt.Sprint(symDiags[0].Code) != "p:PKG_LOWER" {
			t.Fatalf("symlink workspace diags for %s = %+v, want [p:PKG_LOWER]", symAURI, symDiags)
		}
		symActs, err := symSess.peer.CodeAction(symSess.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: symAURI},
			Range:        symDiags[0].Range,
			Context:      protocol.CodeActionContext{Diagnostics: symDiags},
		})
		if err != nil {
			t.Fatalf("CodeAction(symlink): %v", err)
		}
		var foundSymMulti bool
		for _, item := range symActs {
			ca, ok := item.(*protocol.CodeAction)
			if !ok || ca.Title != "Fix p:PKG_LOWER" || ca.Edit == nil {
				continue
			}
			if len(ca.Edit.Changes[symAURI]) == 1 && len(ca.Edit.Changes[symBURI]) == 1 &&
				ca.Edit.Changes[symAURI][0].NewText == "acme.v1" && ca.Edit.Changes[symBURI][0].NewText == "acme.v1" {
				foundSymMulti = true
			}
		}
		if !foundSymMulti {
			t.Fatalf("expected symlink-URI WorkspaceEdit updating %s and %s, got %+v", symAURI, symBURI, symActs)
		}
	}
}

func TestLSPQuickFixOwnershipGateAndChunk4Completions(t *testing.T) {
	hasFixAction := func(acts []protocol.CommandOrCodeAction, rule string) bool {
		want := "Fix " + rule
		for _, item := range acts {
			ca, ok := item.(*protocol.CodeAction)
			if ok && ca.Title == want && ca.Edit != nil {
				return true
			}
		}
		return false
	}

	// 1. Local `replace` dependency in `lint.inputs: [{module: ...}]` must NOT get quick-fix
	//    WorkspaceEdits (single-file OR multi-file `target: package` spanning owned + dep).
	repRoot := t.TempDir()
	pbtest.WriteFilesIn(t, repRoot, map[string]string{
		"dep/pb.yaml":         "module: github.com/acme/dep\n",
		"dep/acme/v1/b.proto": "syntax = \"proto3\";\npackage Acme.V1;\nmessage bad_dep {}\n",
		"app/pb.yaml": `module: github.com/acme/app
deps:
  github.com/acme/dep: v0.1.0
replace:
  github.com/acme/dep: ../dep
rulesets:
  p: ./rules
lint:
  inputs:
    - module: github.com/acme/app
    - module: github.com/acme/dep
`,
		"app/rules/p.rules.yaml": `celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: message.name == case(message.name, 'pascal')
    message: pascal required
    fix:
      replacement_cel: "case(message.name, 'pascal')"
  - id: PKG_LOWER
    kind: lint
    target: package
    severity: error
    cel: pkg == 'acme.v1'
    message: package must be acme.v1
    fix:
      replacement_cel: "'acme.v1'"
`,
		"app/acme/v1/a.proto": "syntax = \"proto3\";\npackage Acme.V1;\nmessage Good {}\n",
	})
	sess1 := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
	if _, err := sess1.peer.Initialize(sess1.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(filepath.Join(repRoot, "app")), Name: "app"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize(replace dep): %v", err)
	}
	_ = sess1.peer.Initialized(sess1.ctx, &protocol.InitializedParams{})
	sess1.waitEval(t)

	depBURI := fileURI(filepath.Join(repRoot, "dep/acme/v1/b.proto"))
	depDiags := sess1.client.diagsFor(depBURI)
	var depMsgDiags []protocol.Diagnostic
	for _, d := range depDiags {
		if fmt.Sprint(d.Code) == "p:MSG_PASCAL" {
			depMsgDiags = append(depMsgDiags, d)
		}
	}
	if len(depMsgDiags) != 1 {
		t.Fatalf("expected 1 p:MSG_PASCAL diagnostic on unowned local replace dep %s, got %+v", depBURI, depDiags)
	}
	depActs, err := sess1.peer.CodeAction(sess1.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: depBURI},
		Range:        depMsgDiags[0].Range,
		Context:      protocol.CodeActionContext{Diagnostics: depMsgDiags},
	})
	if err != nil {
		t.Fatalf("CodeAction(replace dep): %v", err)
	}
	if hasFixAction(depActs, "p:MSG_PASCAL") {
		t.Fatalf("unexpected Fix quick-fix offered for unowned local replace dep: %+v", depActs)
	}

	appAURI := fileURI(filepath.Join(repRoot, "app/acme/v1/a.proto"))
	appDiags := sess1.client.diagsFor(appAURI)
	var appPkgDiags []protocol.Diagnostic
	for _, d := range appDiags {
		if fmt.Sprint(d.Code) == "p:PKG_LOWER" {
			appPkgDiags = append(appPkgDiags, d)
		}
	}
	if len(appPkgDiags) != 1 {
		t.Fatalf("expected 1 p:PKG_LOWER diagnostic on app/acme/v1/a.proto, got %+v", appDiags)
	}
	pkgActs, err := sess1.peer.CodeAction(sess1.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: appAURI},
		Range:        appPkgDiags[0].Range,
		Context:      protocol.CodeActionContext{Diagnostics: appPkgDiags},
	})
	if err != nil {
		t.Fatalf("CodeAction(split owned+dep pkg): %v", err)
	}
	if hasFixAction(pkgActs, "p:PKG_LOWER") {
		t.Fatalf("unexpected partial Fix quick-fix offered for package spanning owned+dep: %+v", pkgActs)
	}

	// 2. Explicit `lint.inputs: [{path: extra}]` outside `root: proto` must NOT attach a quick-fix edit
	//    targeting an unrelated owned file when the finding's path is absent from `providers`.
	extRoot := t.TempDir()
	pbtest.WriteFilesIn(t, extRoot, map[string]string{
		"mod/extra/ext.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage bad_ext {}\n",
		"mod/pb.yaml": `module: github.com/acme/mod
root: proto
rulesets:
  p: ./rules
lint:
  inputs:
    - path: extra
`,
		"mod/rules/p.rules.yaml": `celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: message.name == case(message.name, 'pascal')
    message: pascal required
    fix:
      replacement_cel: "case(message.name, 'pascal')"
`,
		"mod/proto/acme/v1/owned.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Owned {}\n",
	})
	sess2 := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
	if _, err := sess2.peer.Initialize(sess2.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(filepath.Join(extRoot, "mod")), Name: "mod"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize(ext path): %v", err)
	}
	_ = sess2.peer.Initialized(sess2.ctx, &protocol.InitializedParams{})
	sess2.waitEval(t)

	ownedURI := fileURI(filepath.Join(extRoot, "mod/proto/acme/v1/owned.proto"))
	ownedDiags := sess2.client.diagsFor(ownedURI)
	var ownedExtDiags []protocol.Diagnostic
	for _, d := range ownedDiags {
		if fmt.Sprint(d.Code) == "p:MSG_PASCAL" {
			ownedExtDiags = append(ownedExtDiags, d)
		}
	}
	if len(ownedExtDiags) != 1 {
		t.Fatalf("expected 1 fallback p:MSG_PASCAL diagnostic on %s for out-of-module path input, got %+v", ownedURI, ownedDiags)
	}
	extActs, err := sess2.peer.CodeAction(sess2.ctx, &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: ownedURI},
		Range:        ownedExtDiags[0].Range,
		Context:      protocol.CodeActionContext{Diagnostics: ownedExtDiags},
	})
	if err != nil {
		t.Fatalf("CodeAction(ext path): %v", err)
	}
	if hasFixAction(extActs, "p:MSG_PASCAL") {
		t.Fatalf("unexpected Fix quick-fix attached to owned.proto for out-of-module path input: %+v", extActs)
	}

	// 3. Chunk 4 YAML & CEL completion synchronization checks (`breaking.disallow_comment_ignores`,
	//    `breaking.against` `<module>@<version>`, `generate` CEL `files` + `optionImports`,
	//    `*.rules.yaml` CEL `optionImports`/`packageFiles`/`oldPackageFiles`/`newPackageFiles`, and `fix.span`).
	compDir := t.TempDir()
	pbYAML := "module: github.com/acme/comp4\nbreaking:\n  \ngenerate:\n  overrides:\n    - files: ['*']\n      option: go_package\n      cel: |\n        \n"
	rulesYAML := "celEnv: 1\nrules:\n  - id: SAMPLE\n    kind: lint\n    target: package\n    severity: error\n    cel: |\n      \n    fix:\n      \n"
	pbtest.WriteFilesIn(t, compDir, map[string]string{
		"pb.yaml":      pbYAML,
		"a.rules.yaml": rulesYAML,
	})
	sess3 := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
	if _, err := sess3.peer.Initialize(sess3.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(compDir), Name: "comp4"}}),
		},
		Capabilities: protocol.ClientCapabilities{
			General: &protocol.GeneralClientCapabilities{
				PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize(comp4): %v", err)
	}
	_ = sess3.peer.Initialized(sess3.ctx, &protocol.InitializedParams{})
	sess3.waitEval(t)

	pbURI := fileURI(filepath.Join(compDir, "pb.yaml"))
	rulesURI := fileURI(filepath.Join(compDir, "a.rules.yaml"))
	_ = sess3.peer.DidOpen(sess3.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: pbURI, LanguageID: "yaml", Version: 1, Text: pbYAML},
	})
	_ = sess3.peer.DidOpen(sess3.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: rulesURI, LanguageID: "yaml", Version: 1, Text: rulesYAML},
	})

	brkPos := protocol.ByteOffsetToPosition([]byte(pbYAML), strings.Index(pbYAML, "breaking:\n  ")+len("breaking:\n  "), protocol.PositionEncodingKindUTF8)
	brkComp, err := sess3.peer.Completion(sess3.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: pbURI}, Position: brkPos},
	})
	if err != nil {
		t.Fatalf("Completion(breaking keys): %v", err)
	}
	brkItems := brkComp.(protocol.CompletionItemSlice)
	if _, ok := findCompletionItemByLabel(brkItems, "disallow_comment_ignores"); !ok {
		t.Fatalf("missing breaking.disallow_comment_ignores completion: %+v", brkItems)
	}
	if agItem, ok := findCompletionItemByLabel(brkItems, "against"); !ok {
		t.Fatalf("missing breaking.against completion: %+v", brkItems)
	} else if det, _ := agItem.Detail.Get(); !strings.Contains(det, "<module>@<version>") {
		t.Fatalf("breaking.against detail missing <module>@<version>: %q", det)
	}

	genCELPos := protocol.ByteOffsetToPosition([]byte(pbYAML), strings.Index(pbYAML, "cel: |\n        ")+len("cel: |\n        "), protocol.PositionEncodingKindUTF8)
	genComp, err := sess3.peer.Completion(sess3.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: pbURI}, Position: genCELPos},
	})
	if err != nil {
		t.Fatalf("Completion(generate CEL): %v", err)
	}
	genItems := genComp.(protocol.CompletionItemSlice)
	for _, want := range []string{"file", "files", "optionImports"} {
		if _, ok := findCompletionItemByLabel(genItems, want); !ok {
			t.Fatalf("missing %q in generate CEL completions: %+v", want, genItems)
		}
	}

	ruleCELPos := protocol.ByteOffsetToPosition([]byte(rulesYAML), strings.Index(rulesYAML, "cel: |\n      ")+len("cel: |\n      "), protocol.PositionEncodingKindUTF8)
	ruleCELComp, err := sess3.peer.Completion(sess3.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: rulesURI}, Position: ruleCELPos},
	})
	if err != nil {
		t.Fatalf("Completion(rules CEL): %v", err)
	}
	ruleCELItems := ruleCELComp.(protocol.CompletionItemSlice)
	for _, want := range []string{"optionImports", "packageFiles", "oldPackageFiles", "newPackageFiles", "files"} {
		if _, ok := findCompletionItemByLabel(ruleCELItems, want); !ok {
			t.Fatalf("missing %q in rules CEL completions: %+v", want, ruleCELItems)
		}
	}

	ruleKeyPos := protocol.ByteOffsetToPosition([]byte(rulesYAML), strings.Index(rulesYAML, "fix:\n      ")+len("fix:\n      "), protocol.PositionEncodingKindUTF8)
	ruleKeyComp, err := sess3.peer.Completion(sess3.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: rulesURI}, Position: ruleKeyPos},
	})
	if err != nil {
		t.Fatalf("Completion(rules keys): %v", err)
	}
	if _, ok := findCompletionItemByLabel(ruleKeyComp.(protocol.CompletionItemSlice), "span"); !ok {
		t.Fatalf("missing `span` key in rules YAML completions: %+v", ruleKeyComp)
	}
}

// Witnesses: REQ-editor-intelligence, REQ-editor-refactoring-and-actions, REQ-editor-diagnostics
func TestLSPSuppressGateNestedYAMLCompletionsCodeLensAndTypedErrors(t *testing.T) {
	hasActionTitle := func(acts []protocol.CommandOrCodeAction, want string) (*protocol.CodeAction, bool) {
		for _, a := range acts {
			if ca, ok := a.(*protocol.CodeAction); ok && ca.Title == want {
				return ca, true
			}
		}
		return nil, false
	}

	// 1. Gate "Suppress <RULE> with // pb:ignore":
	//    - Allowed on located `target: package` finding (inserts above `package`, NOT line 0).
	//    - Blocked on `target: set` finding on `pb.yaml`.
	//    - Blocked on out-of-module fallback finding (line 0 on owned `.proto`), allowed on owned line-2 finding.
	//    - Blocked on located finding (`Line > 0`) belonging to a non-owned local `replace` dependency.
	//    - Blocked when `disallow_comment_ignores: true`.
	t.Run("suppress_comment_quickfix_gating", func(t *testing.T) {
		pkgDir := t.TempDir()
		pbtest.WriteFilesIn(t, pkgDir, map[string]string{
			"pb.yaml": "module: github.com/acme/pkgcheck\nrulesets:\n  p: ./rules\nlint:\n  enable: [p:PKG_CHECK]\n",
			"rules/p.rules.yaml": `celEnv: 1
rules:
  - id: PKG_CHECK
    kind: lint
    target: package
    severity: error
    cel: "false"
    message: bad package
`,
			"acme/v1/a.proto": "syntax = \"proto3\";\n\npackage acme.v1;\n\nmessage A {}\n",
		})
		sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(pkgDir), Name: "pkgcheck"}}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
				},
			},
		}); err != nil {
			t.Fatalf("Initialize(pkgcheck): %v", err)
		}
		_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
		sess.waitEval(t)

		aURI := fileURI(filepath.Join(pkgDir, "acme", "v1", "a.proto"))
		pkgDiags := sess.client.diagsFor(aURI)
		if len(pkgDiags) != 1 || pkgDiags[0].Range.Start.Line != 2 {
			t.Fatalf("expected 1 package diagnostic on line 2 (0-based), got %+v", pkgDiags)
		}
		acts, err := sess.peer.CodeAction(sess.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: aURI},
			Range:        pkgDiags[0].Range,
			Context:      protocol.CodeActionContext{Diagnostics: pkgDiags},
		})
		if err != nil {
			t.Fatalf("CodeAction(pkgcheck): %v", err)
		}
		ca, ok := hasActionTitle(acts, "Suppress p:PKG_CHECK with // pb:ignore")
		if !ok || ca.Edit == nil {
			t.Fatalf("expected Suppress QuickFix for located target: package finding, got %+v", acts)
		}
		edits := ca.Edit.Changes[aURI]
		if len(edits) != 1 || edits[0].Range.Start.Line != 2 || !strings.Contains(edits[0].NewText, "// pb:ignore p:PKG_CHECK") {
			t.Fatalf("expected // pb:ignore inserted at package line 2, got %+v", edits)
		}

		// `target: set` finding + fallback line-0 finding + located non-owned `replace` dep finding
		// MUST NOT offer Suppress QuickFix, while owned line-2 finding MUST offer it.
		setDir := t.TempDir()
		pbtest.WriteFilesIn(t, setDir, map[string]string{
			"pb.yaml": `module: github.com/acme/setgate
root: proto
deps:
  github.com/acme/extdep: v0.1.0
replace:
  github.com/acme/extdep: ./vendor/extdep
rulesets:
  s: ./rules
lint:
  inputs:
    - path: proto
    - path: external
    - module: github.com/acme/extdep
  enable:
    - s:SET_FAIL
    - s:MSG_FAIL
`,
			"rules/s.rules.yaml": `celEnv: 1
rules:
  - id: SET_FAIL
    kind: lint
    target: set
    severity: error
    cel: "false"
    message: set invariant failed
  - id: MSG_FAIL
    kind: lint
    target: message
    severity: error
    cel: "false"
    message: bad message
`,
			"proto/acme/v1/a.proto":          "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
			"external/ext/v1/e.proto":        "syntax = \"proto3\";\npackage ext.v1;\nmessage E {}\n",
			"vendor/extdep/pb.yaml":          "module: github.com/acme/extdep\n",
			"vendor/extdep/dep/v1/dep.proto": "syntax = \"proto3\";\npackage dep.v1;\nmessage Dep {}\n",
		})
		sessSet := startSession(t, lsp.Options{
			Getenv: func(string) string { return "" },
		})
		if _, err := sessSet.peer.Initialize(sessSet.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(setDir), Name: "setgate"}}),
			},
		}); err != nil {
			t.Fatalf("Initialize(setgate): %v", err)
		}
		_ = sessSet.peer.Initialized(sessSet.ctx, &protocol.InitializedParams{})
		sessSet.waitEval(t)

		pbSetURI := fileURI(filepath.Join(setDir, "pb.yaml"))
		setDiags := sessSet.client.diagsFor(pbSetURI)
		if len(setDiags) != 1 || fmt.Sprint(setDiags[0].Code) != "s:SET_FAIL" {
			t.Fatalf("expected 1 target: set diag on pb.yaml, got %+v", setDiags)
		}
		setActs, err := sessSet.peer.CodeAction(sessSet.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: pbSetURI},
			Range:        setDiags[0].Range,
			Context:      protocol.CodeActionContext{Diagnostics: setDiags},
		})
		if err != nil {
			t.Fatalf("CodeAction(setgate): %v", err)
		}
		if _, leaked := hasActionTitle(setActs, "Suppress s:SET_FAIL with // pb:ignore"); leaked {
			t.Fatalf("must not offer // pb:ignore QuickFix on target: set finding: %+v", setActs)
		}

		// Non-owned local `replace` dep receives located line-2 `s:MSG_FAIL`,
		// yet `src.IsOwned()` is false so Suppress QuickFix MUST NOT be offered.
		depProtoURI := fileURI(filepath.Join(setDir, "vendor", "extdep", "dep", "v1", "dep.proto"))
		depDiags := sessSet.client.diagsFor(depProtoURI)
		if len(depDiags) != 1 || depDiags[0].Range.Start.Line != 2 || fmt.Sprint(depDiags[0].Code) != "s:MSG_FAIL" {
			t.Fatalf("expected located line-2 s:MSG_FAIL on non-owned replace dep proto, got %+v", depDiags)
		}
		depActs, err := sessSet.peer.CodeAction(sessSet.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: depProtoURI},
			Range:        depDiags[0].Range,
			Context:      protocol.CodeActionContext{Diagnostics: depDiags},
		})
		if err != nil {
			t.Fatalf("CodeAction(replace dep): %v", err)
		}
		if _, leaked := hasActionTitle(depActs, "Suppress s:MSG_FAIL with // pb:ignore"); leaked {
			t.Fatalf("must not offer // pb:ignore QuickFix on non-owned replace dependency proto: %+v", depActs)
		}

		// Owned `proto/acme/v1/a.proto` receives BOTH fallback line-0 and owned line-2 `s:MSG_FAIL`.
		ownProtoURI := fileURI(filepath.Join(setDir, "proto", "acme", "v1", "a.proto"))
		ownDiags := sessSet.client.diagsFor(ownProtoURI)
		var fallbackDiag, ownedDiag *protocol.Diagnostic
		for i := range ownDiags {
			if fmt.Sprint(ownDiags[i].Code) != "s:MSG_FAIL" {
				continue
			}
			if ownDiags[i].Range.Start.Line == 0 {
				fallbackDiag = &ownDiags[i]
			} else if ownDiags[i].Range.Start.Line == 2 {
				ownedDiag = &ownDiags[i]
			}
		}
		if fallbackDiag == nil || ownedDiag == nil {
			t.Fatalf("expected both fallback (line 0) and owned (line 2) s:MSG_FAIL diags on a.proto, got %+v", ownDiags)
		}
		fbActs, err := sessSet.peer.CodeAction(sessSet.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: ownProtoURI},
			Range:        fallbackDiag.Range,
			Context:      protocol.CodeActionContext{Diagnostics: []protocol.Diagnostic{*fallbackDiag}},
		})
		if err != nil {
			t.Fatalf("CodeAction(fallback): %v", err)
		}
		if _, leaked := hasActionTitle(fbActs, "Suppress s:MSG_FAIL with // pb:ignore"); leaked {
			t.Fatalf("must not offer // pb:ignore QuickFix on fallback line-0 .proto diagnostic: %+v", fbActs)
		}
		ownActs, err := sessSet.peer.CodeAction(sessSet.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: ownProtoURI},
			Range:        ownedDiag.Range,
			Context:      protocol.CodeActionContext{Diagnostics: []protocol.Diagnostic{*ownedDiag}},
		})
		if err != nil {
			t.Fatalf("CodeAction(owned): %v", err)
		}
		if _, ok := hasActionTitle(ownActs, "Suppress s:MSG_FAIL with // pb:ignore"); !ok {
			t.Fatalf("expected // pb:ignore QuickFix on owned .proto finding, got %+v", ownActs)
		}

		// `disallow_comment_ignores: true` blocks Suppress QuickFix even on a located message rule.
		disDir := t.TempDir()
		pbtest.WriteFilesIn(t, disDir, map[string]string{
			"pb.yaml": "module: github.com/acme/disgate\nrulesets:\n  p: ./rules\nlint:\n  enable: [p:MSG_FAIL]\n  disallow_comment_ignores: true\n",
			"rules/p.rules.yaml": `celEnv: 1
rules:
  - id: MSG_FAIL
    kind: lint
    target: message
    severity: error
    cel: "false"
    message: bad msg
`,
			"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		})
		sessDis := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := sessDis.peer.Initialize(sessDis.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(disDir), Name: "disgate"}}),
			},
		}); err != nil {
			t.Fatalf("Initialize(disgate): %v", err)
		}
		_ = sessDis.peer.Initialized(sessDis.ctx, &protocol.InitializedParams{})
		sessDis.waitEval(t)

		disURI := fileURI(filepath.Join(disDir, "acme", "v1", "a.proto"))
		disDiags := sessDis.client.diagsFor(disURI)
		if len(disDiags) != 1 {
			t.Fatalf("expected 1 message diag under disallow_comment_ignores, got %+v", disDiags)
		}
		disActs, err := sessDis.peer.CodeAction(sessDis.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: disURI},
			Range:        disDiags[0].Range,
			Context:      protocol.CodeActionContext{Diagnostics: disDiags},
		})
		if err != nil {
			t.Fatalf("CodeAction(disgate): %v", err)
		}
		if _, leaked := hasActionTitle(disActs, "Suppress p:MSG_FAIL with // pb:ignore"); leaked {
			t.Fatalf("must not offer // pb:ignore QuickFix when disallow_comment_ignores: true: %+v", disActs)
		}
	})

	// 2. Zero angle-bracket CEL types, parseable type completions, exact depth-gated nested
	//    YAML completions, indentless block sequences, hyphenated TextEdits, and `:` trigger spacing.
	t.Run("yaml_completions_cel_types_and_textedits", func(t *testing.T) {
		dir := t.TempDir()
		workYAML := "use:\n  - svc\ntrust:\n  \n  posture: allow-\n  - posture: allow-\n  modules:\n    - \n    - posture: require-\n      keys:\n        - \n"
		cfgYAML := "plugin_pull: if-\nrunner: na\nproxy: o\n"
		cfgColonYAML := "plugin_pull: # pick policy\nplugin_pull:# pick tight\nrunner: \nrunner: [\nrunner # comment\ndon't # apostrophe comment\nfoo,'bar # comma quote\nfoo[\"bar # bracket quote\nfoo{\"bar # brace quote\nproxy: \"off\" \nproxy: https://pb-proxy.corp.internal,d\nproxy: https://pb-proxy.corp.internal, \"d\n"
		cfgDashYAML := "- \n-\n# comment\n"
		pbYAML := `module: github.com/acme/compcheck
rulesets:
  p: ./rules
lint:
  enable:
    - p:OLD_RULE
    - p:
    - {p:C
  exclude: [p:CUSTOM]
  enable: ["p:OLD", ]
  enable: [# note
  enable: 
  enable: [,
  enable: [p:OLD,,
  enable: [}, 
  enable: [p:OLD}, 
  - disallow_comment_ignores: 
  severity:
    p:OLD_RULE: error
    - p:CUSTOM: 
    p:OLD # note: 
    "p: 
    "p:C": error
    'p:C': error
    "p:C\
    p:OTHER: warning
    {p:C: error}
    {p:CUSTOM: 
    "p:CUSTOM": 
    a'b: 
    : 
    "": 
    {: 
    [p:C: 
    {{p:C: 
    "p:C" extra: 
    {{p:C
    -p
    CUSTOM:
  ignore:
    - 
    - paths:
        - 
    - rules:
      - 
  inputs:
    - 
  params:
    
    p:CUSTOM:
      
      -fl
      "fl": true
      fl: true
      flag: t
      flag2:
generate:
  - clean: 
  inputs:
    - 
  plugins:
    - 
    - ref: ghcr.io/example/gen:v1
      opt:
        - 
  jobs:
    go:
      
      plugins:
        - 
        - ref: ghcr.io/example/gen:v1
          opt:
            - 
      overrides:
        - files: ['**']
          option: go_package
          preserve: 
  overrides:
    - files: ['**']
      option: (acme.v1.my_o # custom ext
      cel: |
        
    - {
      option: (acme.v1.my_o, cel: dir(file)
    }
    - {
      option: (acme.v1.my_opt), 
    }
trust:
  plugins:
    - 
    - prefix: ghcr.io/example
      keys:
        - 
`
		rulesYAML := `celEnv: 
imports:
  - 
functions:
  - name: helper
    params:
      - name: f
        type: 
      - name: m1
        type: map(string, string)
      - name: m2
        type: map(string, d # pick value type
      - name: m3
        type: map(string,
      - name: m5
        type: map(string, # pick value type
      - {
        type: map(string, d,
        name: m4
      }
      - {
        type: map(string, d, cel: dir(file)
      }
    returns: 
    cel: "true"
rules:
- 
-
- id: CUSTOM
  # comment
  kind: 
  target: enum-
  severity: w
  tags:
  - 
  params:
    - name: flag
      type: bool
      default: false
    - name: suffix
      type: string
      default: _V1
  cel: |
    
  message:
    
  fix:
    span: p
    - span: p
- {
  id: FLOW_RULE,
  kind: l}
- {
  id: FLOW_COMMA,
  kind: lint, }
`
		testYAML := `rules: 
rules: [
- rules: [
cases:
  - name: c1
    severity:
      - CUSTOM: 
      {CUSTOM: 
      "CUSTOM": 
      : 
      "": 
      [CUSTOM: 
      {{CUSTOM: 
    params:
      rules:
        - 
`
		pbtest.WriteFilesIn(t, dir, map[string]string{
			"pb.work":                "use:\n  - svc\n",
			"svc/pb.yaml":            "module: github.com/acme/compcheck\nrulesets:\n  p: ./rules\n",
			"svc/acme/v1/opts.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"google/protobuf/descriptor.proto\";\nextend google.protobuf.FileOptions {\n  string my_opt = 50001;\n}\n",
			"svc/rules/p.rules.yaml": `celEnv: 1
rules:
  - id: CUSTOM
    kind: lint
    target: message
    severity: error
    tags: [STYLE]
    params:
      - name: flag
        type: bool
        default: false
      - name: flag2
        type: bool
        default: false
      - name: suffix
        type: string
        default: _V1
    cel: "true"
    message: ok
  - id: NOPARAM
    kind: lint
    target: message
    severity: error
    tags: [PLAIN]
    cel: "true"
    message: ok
`,
			"svc/rules/p.test.yaml": testYAML,
			"pb/config.yaml":        cfgYAML,
			"draft.rules.yaml":      rulesYAML,
		})

		sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(dir), Name: "compcheck"}}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
				},
			},
		}); err != nil {
			t.Fatalf("Initialize(compcheck): %v", err)
		}
		_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
		sess.waitEval(t)

		openYAML := func(rel, content string) uri.URI {
			u := fileURI(filepath.Join(dir, filepath.FromSlash(rel)))
			_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{URI: u, LanguageID: "yaml", Version: 1, Text: content},
			})
			return u
		}
		completeAt := func(u uri.URI, text, needle string) protocol.CompletionItemSlice {
			idx := strings.Index(text, needle)
			if idx < 0 {
				t.Fatalf("needle %q not found in text", needle)
			}
			pos := protocol.ByteOffsetToPosition([]byte(text), idx+len(needle), protocol.PositionEncodingKindUTF8)
			res, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: u}, Position: pos},
			})
			if err != nil {
				t.Fatalf("Completion(%s at %q): %v", u, needle, err)
			}
			return res.(protocol.CompletionItemSlice)
		}
		assertLabels := func(ctxName string, items protocol.CompletionItemSlice, wants ...string) {
			t.Helper()
			for _, w := range wants {
				if _, ok := findCompletionItemByLabel(items, w); !ok {
					t.Fatalf("%s: missing completion %q in %+v", ctxName, w, items)
				}
			}
		}
		assertEmpty := func(ctxName string, items protocol.CompletionItemSlice) {
			t.Helper()
			if len(items) != 0 {
				t.Fatalf("%s: expected 0 completions, got %+v", ctxName, items)
			}
		}
		assertReplacedTextEdit := func(ctxName, text, needle string, items protocol.CompletionItemSlice, label, wantNewText, wantReplaced string) {
			t.Helper()
			idx := strings.Index(text, needle)
			if idx < 0 {
				t.Fatalf("%s: needle %q not found in text", ctxName, needle)
			}
			cursorOff := idx + len(needle)
			it, ok := findCompletionItemByLabel(items, label)
			if !ok {
				t.Fatalf("%s: missing completion %q in %+v", ctxName, label, items)
			}
			te, ok := it.TextEdit.(*protocol.TextEdit)
			if !ok || te == nil || te.NewText != wantNewText {
				t.Fatalf("%s: expected *protocol.TextEdit with NewText=%q, got %#v", ctxName, wantNewText, it.TextEdit)
			}
			m := protocol.NewMapper([]byte(text), protocol.PositionEncodingKindUTF8)
			startOff := m.PositionOffset(te.Range.Start)
			endOff := m.PositionOffset(te.Range.End)
			if startOff > cursorOff || cursorOff > endOff {
				t.Fatalf("%s: TextEdit range [%d,%d) does not contain cursor offset %d", ctxName, startOff, endOff, cursorOff)
			}
			gotReplaced := text[startOff:endOff]
			if gotReplaced != wantReplaced {
				t.Fatalf("%s: TextEdit replaced %q (range %+v), want %q", ctxName, gotReplaced, te.Range, wantReplaced)
			}
		}

		// pb.work trust completions, hyphenated TextEdit, and nested string-list depth gate
		workURI := openYAML("pb.work", workYAML)
		assertLabels("pb.work trust keys", completeAt(workURI, workYAML, "trust:\n  "), "posture", "allow_local", "min_tier", "modules", "plugins")
		assertReplacedTextEdit("pb.work posture", workYAML, "  posture: allow-", completeAt(workURI, workYAML, "  posture: allow-"), "allow-unsigned", "allow-unsigned", "allow-")
		assertEmpty("pb.work trust mapping rejects dash item value", completeAt(workURI, workYAML, "  - posture: allow-"))
		workModKeys := completeAt(workURI, workYAML, "  modules:\n    - ")
		assertLabels("pb.work trust.modules keys", workModKeys, "prefix", "posture", "issuer", "san", "keys")
		if _, bad := findCompletionItemByLabel(workModKeys, "min_tier"); bad {
			t.Fatalf("pb.work trust.modules leaked top-level min_tier: %+v", workModKeys)
		}
		assertReplacedTextEdit("pb.work trust.modules posture", workYAML, "    - posture: require-", completeAt(workURI, workYAML, "    - posture: require-"), "require-provenance", "require-provenance", "require-")
		assertEmpty("pb.work trust.modules.keys list", completeAt(workURI, workYAML, "      keys:\n        - "))

		// pb/config.yaml hyphenated TextEdit, `:` trigger before whitespace/comment & missing space, post-quote guard, and column-0 dash guard
		cfgURI := openYAML("pb/config.yaml", cfgYAML)
		assertReplacedTextEdit("pb/config.yaml plugin_pull", cfgYAML, "plugin_pull: if-", completeAt(cfgURI, cfgYAML, "plugin_pull: if-"), "if-not-present", "if-not-present", "if-")
		assertReplacedTextEdit("pb/config.yaml runner", cfgYAML, "runner: na", completeAt(cfgURI, cfgYAML, "runner: na"), "native", "native", "na")
		assertReplacedTextEdit("pb/config.yaml proxy", cfgYAML, "proxy: o", completeAt(cfgURI, cfgYAML, "proxy: o"), "off", "off", "o")
		_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: cfgURI}, Version: 2},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: cfgColonYAML}},
		})
		colonCfgItems := completeAt(cfgURI, cfgColonYAML, "plugin_pull:")
		assertReplacedTextEdit("pb/config.yaml colon trigger before space+comment", cfgColonYAML, "plugin_pull:", colonCfgItems, "if-not-present", " if-not-present", "")
		if it, ok := findCompletionItemByLabel(colonCfgItems, "if-not-present"); ok {
			if ft, okFT := it.FilterText.Get(); !okFT || ft != "if-not-present" {
				t.Fatalf("colon trigger item must preserve unprefixed FilterText, got %+v", it)
			}
		}
		assertReplacedTextEdit("pb/config.yaml colon trigger before trailing space", cfgColonYAML, "runner:", completeAt(cfgURI, cfgColonYAML, "runner:"), "native", " native", "")
		beforeHashItems := completeAt(cfgURI, cfgColonYAML, "plugin_pull: ")
		assertReplacedTextEdit("pb/config.yaml cursor directly before # preserves comment with trailing space", cfgColonYAML, "plugin_pull: ", beforeHashItems, "if-not-present", "if-not-present ", "")
		if it, ok := findCompletionItemByLabel(beforeHashItems, "if-not-present"); ok {
			if ft, okFT := it.FilterText.Get(); !okFT || ft != "if-not-present" {
				t.Fatalf("before-# item must preserve unprefixed FilterText, got %+v", it)
			}
		}
		assertReplacedTextEdit("pb/config.yaml colon trigger directly before # preserves comment", cfgColonYAML, "plugin_pull: # pick policy\nplugin_pull:", completeAt(cfgURI, cfgColonYAML, "plugin_pull: # pick policy\nplugin_pull:"), "if-not-present", " if-not-present ", "")
		assertEmpty("pb/config.yaml inside inline # comment", completeAt(cfgURI, cfgColonYAML, "plugin_pull: # "))
		assertEmpty("pb/config.yaml scalar-only key rejects flow sequence [", completeAt(cfgURI, cfgColonYAML, "runner: ["))
		assertEmpty("pb/config.yaml inline # comment on key line", completeAt(cfgURI, cfgColonYAML, "runner # "))
		assertEmpty("pb/config.yaml inline # comment after mid-token apostrophe", completeAt(cfgURI, cfgColonYAML, "don't # "))
		assertEmpty("pb/config.yaml inline # comment after block-context comma quote", completeAt(cfgURI, cfgColonYAML, "foo,'bar # "))
		assertEmpty("pb/config.yaml inline # comment after mid-token bracket quote", completeAt(cfgURI, cfgColonYAML, "foo[\"bar # "))
		assertEmpty("pb/config.yaml inline # comment after mid-token brace quote", completeAt(cfgURI, cfgColonYAML, "foo{\"bar # "))
		assertEmpty("pb/config.yaml immediately after closed quote", completeAt(cfgURI, cfgColonYAML, "proxy: \"off\""))
		assertEmpty("pb/config.yaml whitespace after closed quote", completeAt(cfgURI, cfgColonYAML, "proxy: \"off\" "))
		assertReplacedTextEdit("pb/config.yaml comma-separated proxy list", cfgColonYAML, "proxy: https://pb-proxy.corp.internal,d", completeAt(cfgURI, cfgColonYAML, "proxy: https://pb-proxy.corp.internal,d"), "direct", "direct", "d")
		assertEmpty("pb/config.yaml rejects quote after comma in plain proxy scalar", completeAt(cfgURI, cfgColonYAML, "proxy: https://pb-proxy.corp.internal, \"d"))
		_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: cfgURI}, Version: 3},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: cfgDashYAML}},
		})
		assertEmpty("pb/config.yaml column-0 dash space", completeAt(cfgURI, cfgDashYAML, "- "))
		assertEmpty("pb/config.yaml column-0 bare dash", completeAt(cfgURI, cfgDashYAML, "\n-"))
		assertEmpty("pb/config.yaml comment line", completeAt(cfgURI, cfgDashYAML, "# "))

		// pb.yaml nested sections, mid-token `<alias>:<RULE>` replacement, quoted/existing trailing colons,
		// bare rule key `:` trigger in severity, indentless `- rules:\n      - `, depth gates, preserve-only-true
		pbURI := openYAML("svc/pb.yaml", pbYAML)
		assertReplacedTextEdit("pb.yaml enable mid-token qualified rule", pbYAML, "    - p", completeAt(pbURI, pbYAML, "    - p"), "p:CUSTOM", "p:CUSTOM", "p:OLD_RULE")
		assertReplacedTextEdit("pb.yaml enable block item replaces trailing colon", pbYAML, "    - p:OLD_RULE\n    - p", completeAt(pbURI, pbYAML, "    - p:OLD_RULE\n    - p"), "p:CUSTOM", "p:CUSTOM", "p:")
		assertEmpty("pb.yaml enable block item rejects flow mapping {", completeAt(pbURI, pbYAML, "    - {p:C"))
		assertEmpty("pb.yaml exclude after closed flow sequence ]", completeAt(pbURI, pbYAML, "  exclude: [p:CUSTOM]"))
		assertLabels("pb.yaml enable flow sequence second item after quoted element", completeAt(pbURI, pbYAML, "  enable: [\"p:OLD\", "), "p:CUSTOM")
		assertReplacedTextEdit("pb.yaml enable flow sequence [ directly before # preserves comment", pbYAML, "  enable: [\"p:OLD\", ]\n  enable: [", completeAt(pbURI, pbYAML, "  enable: [\"p:OLD\", ]\n  enable: ["), "p:CUSTOM", "p:CUSTOM ", "")
		assertEmpty("pb.yaml enable bare scalar outside []", completeAt(pbURI, pbYAML, "  enable: [# note\n  enable: "))
		assertEmpty("pb.yaml enable colon trigger outside []", completeAt(pbURI, pbYAML, "lint:\n  enable:"))
		assertEmpty("pb.yaml enable cursor before [", completeAt(pbURI, pbYAML, "  exclude: "))
		assertEmpty("pb.yaml enable flow sequence leading comma", completeAt(pbURI, pbYAML, "  enable: [,"))
		assertEmpty("pb.yaml enable flow sequence consecutive comma", completeAt(pbURI, pbYAML, "  enable: [p:OLD,,"))
		assertEmpty("pb.yaml enable flow sequence unmatched } before comma", completeAt(pbURI, pbYAML, "  enable: [}, "))
		assertEmpty("pb.yaml enable flow sequence token+unmatched } before comma", completeAt(pbURI, pbYAML, "  enable: [p:OLD}, "))
		assertEmpty("pb.yaml lint mapping rejects dash item disallow_comment_ignores", completeAt(pbURI, pbYAML, "  - disallow_comment_ignores: "))
		assertReplacedTextEdit("pb.yaml severity mid-token key preserves trailing colon", pbYAML, "  severity:\n    p", completeAt(pbURI, pbYAML, "  severity:\n    p"), "p:CUSTOM", "p:CUSTOM", "p:OLD_RULE")
		assertEmpty("pb.yaml severity mapping rejects dash item value", completeAt(pbURI, pbYAML, "    - p:CUSTOM: "))
		assertEmpty("pb.yaml severity inline # comment containing colon", completeAt(pbURI, pbYAML, "    p:OLD # note: "))
		assertEmpty("pb.yaml severity unclosed quote containing colon space", completeAt(pbURI, pbYAML, "    \"p: "))
		assertReplacedTextEdit("pb.yaml severity double-quoted key omits inner colon", pbYAML, "    \"p:C", completeAt(pbURI, pbYAML, "    \"p:C"), "p:CUSTOM", "p:CUSTOM", "p:C")
		assertEmpty("pb.yaml severity immediately after closed quote", completeAt(pbURI, pbYAML, "    \"p:C\""))
		assertReplacedTextEdit("pb.yaml severity single-quoted key omits inner colon", pbYAML, "    'p:C", completeAt(pbURI, pbYAML, "    'p:C"), "p:CUSTOM", "p:CUSTOM", "p:C")
		assertReplacedTextEdit("pb.yaml severity trailing backslash in double-quoted key stays on line", pbYAML, "    'p:C': error\n    \"p:C", completeAt(pbURI, pbYAML, "    'p:C': error\n    \"p:C"), "p:CUSTOM", "p:CUSTOM", "p:C\\")
		assertReplacedTextEdit("pb.yaml severity flow brace key preserves braces and colon", pbYAML, "    {p:C", completeAt(pbURI, pbYAML, "    {p:C"), "p:CUSTOM", "p:CUSTOM", "p:C")
		assertEmpty("pb.yaml severity after closed flow mapping }", completeAt(pbURI, pbYAML, "    {p:C: error}"))
		assertLabels("pb.yaml severity valid flow-brace key value", completeAt(pbURI, pbYAML, "    {p:CUSTOM: "), "error", "warning")
		assertLabels("pb.yaml severity valid quoted key value", completeAt(pbURI, pbYAML, "    \"p:CUSTOM\": "), "error", "warning")
		assertLabels("pb.yaml severity valid plain apostrophe key value", completeAt(pbURI, pbYAML, "    a'b: "), "error", "warning")
		assertEmpty("pb.yaml severity empty colon key", completeAt(pbURI, pbYAML, "    : "))
		assertEmpty("pb.yaml severity empty quoted key", completeAt(pbURI, pbYAML, "    \"\": "))
		assertEmpty("pb.yaml severity empty flow-brace key", completeAt(pbURI, pbYAML, "    {: "))
		assertEmpty("pb.yaml severity bracket-prefixed key", completeAt(pbURI, pbYAML, "    [p:C: "))
		assertEmpty("pb.yaml severity double-brace key", completeAt(pbURI, pbYAML, "    {{p:C: "))
		assertEmpty("pb.yaml severity quoted key with trailing garbage", completeAt(pbURI, pbYAML, "    \"p:C\" extra: "))
		assertEmpty("pb.yaml severity nested flow brace {{", completeAt(pbURI, pbYAML, "    \"p:C\" extra: \n    {{p:C"))
		assertEmpty("pb.yaml severity non-dash -p", completeAt(pbURI, pbYAML, "    -p"))
		assertReplacedTextEdit("pb.yaml severity bare rule colon trigger", pbYAML, "    CUSTOM:", completeAt(pbURI, pbYAML, "    CUSTOM:"), "error", " error", "")
		assertLabels("pb.yaml lint.ignore", completeAt(pbURI, pbYAML, "  ignore:\n    - "), "paths", "rules")
		assertEmpty("pb.yaml lint.ignore.paths list", completeAt(pbURI, pbYAML, "    - paths:\n        - "))
		assertLabels("pb.yaml indentless lint.ignore.rules", completeAt(pbURI, pbYAML, "    - rules:\n      - "), "p:CUSTOM")
		assertLabels("pb.yaml lint.inputs", completeAt(pbURI, pbYAML, "  inputs:\n    - "), "module", "path", "descriptor_set", "files")
		paramRuleItems := completeAt(pbURI, pbYAML, "  params:\n    ")
		assertLabels("pb.yaml lint.params rule and parameterized tag keys", paramRuleItems, "p:CUSTOM", "p:STYLE")
		if _, bad := findCompletionItemByLabel(paramRuleItems, "p:NOPARAM"); bad {
			t.Fatalf("lint.params must not offer parameterless rule p:NOPARAM: %+v", paramRuleItems)
		}
		if _, bad := findCompletionItemByLabel(paramRuleItems, "p:PLAIN"); bad {
			t.Fatalf("lint.params must not offer tag p:PLAIN from parameterless rule: %+v", paramRuleItems)
		}
		assertLabels("pb.yaml lint.params.<RULE> keys", completeAt(pbURI, pbYAML, "    p:CUSTOM:\n      "), "flag", "flag2", "suffix")
		assertEmpty("pb.yaml lint.params.<RULE> non-dash -fl", completeAt(pbURI, pbYAML, "      -fl"))
		assertReplacedTextEdit("pb.yaml lint.params.<RULE> quoted key omits inner colon", pbYAML, "      \"fl", completeAt(pbURI, pbYAML, "      \"fl"), "flag", "flag", "fl")
		assertReplacedTextEdit("pb.yaml lint.params.<RULE> key preserves trailing colon", pbYAML, "      fl", completeAt(pbURI, pbYAML, "      fl"), "flag", "flag", "fl")
		assertReplacedTextEdit("pb.yaml lint.params.<RULE> bool val", pbYAML, "      flag: t", completeAt(pbURI, pbYAML, "      flag: t"), "true", "true", "t")
		assertReplacedTextEdit("pb.yaml lint.params.<RULE> colon trigger", pbYAML, "      flag2:", completeAt(pbURI, pbYAML, "      flag2:"), "true", " true", "")
		assertEmpty("pb.yaml generate mapping rejects dash item clean", completeAt(pbURI, pbYAML, "generate:\n  - clean: "))
		assertLabels("pb.yaml generate.inputs", completeAt(pbURI, pbYAML, "generate:\n  - clean: \n  inputs:\n    - "), "module", "path", "descriptor_set", "files")
		pluginItems := completeAt(pbURI, pbYAML, "  plugins:\n    - ")
		assertLabels("pb.yaml generate.plugins", pluginItems, "ref", "local", "out", "opt", "files", "include_imports", "include_wkt", "clean")
		if refIt, ok := findCompletionItemByLabel(pluginItems, "ref"); ok {
			if det, okDet := refIt.Detail.Get(); okDet && strings.Contains(det, "@sha256") {
				t.Fatalf("generate.plugins.ref detail must not advertise forbidden @sha256 digest syntax: %q", det)
			}
		}
		assertEmpty("pb.yaml generate.plugins.opt list", completeAt(pbURI, pbYAML, "      opt:\n        - "))
		jobItems := completeAt(pbURI, pbYAML, "    go:\n      ")
		assertLabels("pb.yaml generate.jobs.<name>", jobItems, "inputs", "clean", "overrides", "plugins")
		if _, bad := findCompletionItemByLabel(jobItems, "jobs"); bad {
			t.Fatalf("generate.jobs.<name> must not offer nested jobs key: %+v", jobItems)
		}
		assertLabels("pb.yaml generate.jobs.<name>.plugins", completeAt(pbURI, pbYAML, "      plugins:\n        - "), "ref", "local", "out", "opt", "files")
		assertEmpty("pb.yaml generate.jobs.<name>.plugins.opt list", completeAt(pbURI, pbYAML, "          opt:\n            - "))
		preserveItems := completeAt(pbURI, pbYAML, "          preserve: ")
		assertLabels("pb.yaml generate.overrides.preserve", preserveItems, "true")
		if _, bad := findCompletionItemByLabel(preserveItems, "false"); bad {
			t.Fatalf("generate.overrides.preserve must only offer `true`, got %+v", preserveItems)
		}
		assertReplacedTextEdit("pb.yaml generate.overrides.option unclosed paren preserves trailing comment", pbYAML, "      option: (acme.v1.my_o", completeAt(pbURI, pbYAML, "      option: (acme.v1.my_o"), "(acme.v1.my_opt)", "(acme.v1.my_opt)", "(acme.v1.my_o")
		assertReplacedTextEdit("pb.yaml generate.overrides.option unclosed paren preserves sibling flow entry with parens", pbYAML, "    - {\n      option: (acme.v1.my_o", completeAt(pbURI, pbYAML, "    - {\n      option: (acme.v1.my_o"), "(acme.v1.my_opt)", "(acme.v1.my_opt)", "(acme.v1.my_o")
		assertEmpty("pb.yaml generate.overrides.option after flow-mapping comma", completeAt(pbURI, pbYAML, "      option: (acme.v1.my_opt), "))
		assertLabels("pb.yaml trust.plugins", completeAt(pbURI, pbYAML, "trust:\n  plugins:\n    - "), "prefix", "posture", "issuer", "san", "keys")
		assertEmpty("pb.yaml trust.plugins.keys list", completeAt(pbURI, pbYAML, "      keys:\n        - "))

		// Zero angle-bracket CEL types in generate CEL completions.
		genCEL := completeAt(pbURI, pbYAML, "      cel: |\n        ")
		for _, it := range genCEL {
			if det, ok := it.Detail.Get(); ok && (strings.Contains(det, "list<") || strings.Contains(det, "map<")) {
				t.Fatalf("angle-bracket CEL type leaked in generate completion %s: %q", it.Label, det)
			}
		}

		// *.rules.yaml nested sections, indentless block sequences, depth gates, enum values, and parseable CEL types
		rulesURI := openYAML("draft.rules.yaml", rulesYAML)
		assertLabels("rules celEnv", completeAt(rulesURI, rulesYAML, "celEnv: "), "1")
		assertLabels("rules imports", completeAt(rulesURI, rulesYAML, "imports:\n  - "), "alias", "path", "version")
		fnTypeItems := completeAt(rulesURI, rulesYAML, "        type: ")
		assertLabels("functions param types", fnTypeItems, "bool", "list(string)", "map(string, dyn)", "google.protobuf.FileDescriptorProto")
		for _, it := range fnTypeItems {
			if _, pErr := check.ParseCELType(it.Label); pErr != nil {
				t.Fatalf("function type completion %q failed check.ParseCELType: %v", it.Label, pErr)
			}
		}
		assertReplacedTextEdit("functions map mid-token replacement keeps full map(...)", rulesYAML, "type: map(", completeAt(rulesURI, rulesYAML, "type: map("), "map(string, dyn)", "map(string, dyn)", "map(string, string)")
		mapAfterSpace := completeAt(rulesURI, rulesYAML, "      - name: m2\n        type: map(string, d")
		assertReplacedTextEdit("functions map unclosed paren preserves inline comment", rulesYAML, "      - name: m2\n        type: map(string, d", mapAfterSpace, "map(string, dyn)", "map(string, dyn)", "map(string, d")
		if _, bad := findCompletionItemByLabel(mapAfterSpace, "dyn"); bad {
			t.Fatalf("map(string, d must not split on space and offer bare dyn: %+v", mapAfterSpace)
		}
		mapFlowComma := completeAt(rulesURI, rulesYAML, "      - {\n        type: map(string, d")
		assertReplacedTextEdit("functions map unclosed paren in flow mapping preserves trailing comma", rulesYAML, "      - {\n        type: map(string, d", mapFlowComma, "map(string, dyn)", "map(string, dyn)", "map(string, d")
		mapFlowSiblingParen := completeAt(rulesURI, rulesYAML, "      }\n      - {\n        type: map(string, d")
		assertReplacedTextEdit("functions map unclosed paren preserves sibling flow entry with parens", rulesYAML, "      }\n      - {\n        type: map(string, d", mapFlowSiblingParen, "map(string, dyn)", "map(string, dyn)", "map(string, d")
		assertReplacedTextEdit("functions map cursor directly before # preserves comment with trailing space", rulesYAML, "      - name: m5\n        type: map(string, ", completeAt(rulesURI, rulesYAML, "      - name: m5\n        type: map(string, "), "map(string, dyn)", "map(string, dyn) ", "map(string, ")
		mapAfterComma := completeAt(rulesURI, rulesYAML, "      - name: m3\n        type: map(string,")
		assertLabels("functions map after comma offers map types", mapAfterComma, "map(string, dyn)", "map(string, int)", "map(string, string)")
		if _, bad := findCompletionItemByLabel(mapAfterComma, "bool"); bad {
			t.Fatalf("map(string, must not split on comma and offer bool: %+v", mapAfterComma)
		}
		assertLabels("rules indentless item keys", completeAt(rulesURI, rulesYAML, "rules:\n- "), "id", "kind", "target", "severity", "cel", "message", "fix")
		assertEmpty("rules bare dash without space", completeAt(rulesURI, rulesYAML, "rules:\n- \n-"))
		assertEmpty("rules comment line", completeAt(rulesURI, rulesYAML, "  # "))
		assertLabels("rules kind", completeAt(rulesURI, rulesYAML, "  kind: "), "lint", "breaking")
		assertReplacedTextEdit("rules flow mapping kind preserves closing brace", rulesYAML, "  kind: l", completeAt(rulesURI, rulesYAML, "  kind: l"), "lint", "lint", "l")
		assertEmpty("rules flow mapping after closing brace }", completeAt(rulesURI, rulesYAML, "  kind: l}"))
		assertEmpty("rules flow mapping after scalar comma", completeAt(rulesURI, rulesYAML, "  kind: lint, "))
		assertReplacedTextEdit("rules target", rulesYAML, "  target: enum-", completeAt(rulesURI, rulesYAML, "  target: enum-"), "enum-value", "enum-value", "enum-")
		assertReplacedTextEdit("rules severity", rulesYAML, "  severity: w", completeAt(rulesURI, rulesYAML, "  severity: w"), "warning", "warning", "w")
		assertEmpty("rules indentless tags list", completeAt(rulesURI, rulesYAML, "  tags:\n  - "))
		assertLabels("rules message", completeAt(rulesURI, rulesYAML, "  message:\n    "), "cel")
		assertReplacedTextEdit("rules fix.span", rulesYAML, "    span: p", completeAt(rulesURI, rulesYAML, "    span: p"), "package", "package", "p")
		assertEmpty("rules fix mapping rejects dash item span", completeAt(rulesURI, rulesYAML, "    - span: p"))
		ruleCEL := completeAt(rulesURI, rulesYAML, "  cel: |\n    ")
		for _, it := range ruleCEL {
			if det, ok := it.Detail.Get(); ok && (strings.Contains(det, "list<") || strings.Contains(det, "map<")) {
				t.Fatalf("angle-bracket CEL type leaked in rules CEL completion %s: %q", it.Label, det)
			}
		}

		// *.test.yaml exact ancPath depth gate, requireSeq, and mapping dash rejection
		testURI := openYAML("svc/rules/p.test.yaml", testYAML)
		assertEmpty("test.yaml root rules outside []", completeAt(testURI, testYAML, "rules: "))
		assertLabels("test.yaml root rules inside []", completeAt(testURI, testYAML, "rules: \nrules: ["), "CUSTOM")
		assertEmpty("test.yaml root dash item rules", completeAt(testURI, testYAML, "- rules: ["))
		assertEmpty("test.yaml cases.severity dash item value", completeAt(testURI, testYAML, "      - CUSTOM: "))
		assertLabels("test.yaml cases.severity valid flow-brace key", completeAt(testURI, testYAML, "      {CUSTOM: "), "error", "warning")
		assertLabels("test.yaml cases.severity valid quoted key", completeAt(testURI, testYAML, "      \"CUSTOM\": "), "error", "warning")
		assertEmpty("test.yaml cases.severity empty colon key", completeAt(testURI, testYAML, "      : "))
		assertEmpty("test.yaml cases.severity empty quoted key", completeAt(testURI, testYAML, "      \"\": "))
		assertEmpty("test.yaml cases.severity bracket key", completeAt(testURI, testYAML, "      [CUSTOM: "))
		assertEmpty("test.yaml cases.severity double-brace key", completeAt(testURI, testYAML, "      {{CUSTOM: "))
		assertEmpty("test.yaml cases.params.rules list", completeAt(testURI, testYAML, "      rules:\n        - "))
	})

	// 3. AST-accurate CodeLens rule ID ranges (BOM, comments, prefix collision, extra whitespace, flow mapping).
	t.Run("codelens_ast_accurate_rule_id_ranges", func(t *testing.T) {
		dir := t.TempDir()
		rulesText := "\xef\xbb\xbfcelEnv: 1\n" +
			"# id: FOO\n" +
			"rules:\n" +
			"  - id: FOO_BAR\n" +
			"    kind: lint\n" +
			"    target: file\n" +
			"    severity: error\n" +
			"    cel: \"true\"\n" +
			"    message: foobar\n" +
			"  - id: \"FOO\"\n" +
			"    kind: lint\n" +
			"    target: file\n" +
			"    severity: error\n" +
			"    cel: \"file.name != 'id: FOO'\"\n" +
			"    message: foo\n" +
			"  - id:    SPACED_ID  # note\n" +
			"    kind: lint\n" +
			"    target: file\n" +
			"    severity: error\n" +
			"    cel: \"true\"\n" +
			"    message: spaced\n" +
			"  - { id: FLOW_ID, kind: lint, target: file, severity: error, cel: \"true\", message: flow }\n"
		bomLine1Text := "\xef\xbb\xbf{ celEnv: 1, rules: [{ id: BOM_L1, kind: lint, target: file, severity: error, cel: \"true\", message: bom }] }\n"
		pbtest.WriteFilesIn(t, dir, map[string]string{
			"rules.rules.yaml":     rulesText,
			"bom_line1.rules.yaml": bomLine1Text,
		})
		sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(dir), Name: "codelens"}}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
				},
			},
		}); err != nil {
			t.Fatalf("Initialize(codelens): %v", err)
		}
		_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
		sess.waitEval(t)

		u := fileURI(filepath.Join(dir, "rules.rules.yaml"))
		lenses, err := sess.peer.CodeLens(sess.ctx, &protocol.CodeLensParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: u},
		})
		if err != nil {
			t.Fatalf("CodeLens: %v", err)
		}
		lensRange := make(map[string]protocol.Range)
		for _, l := range lenses {
			lensRange[l.Command.Title] = l.Range
		}
		assertRange := func(title string, wantLine, wantStartCol, wantEndCol uint32) {
			t.Helper()
			r, ok := lensRange[title]
			if !ok {
				t.Fatalf("missing CodeLens %q in %+v", title, lenses)
			}
			if r.Start.Line != wantLine || r.End.Line != wantLine || r.Start.Character != wantStartCol || r.End.Character != wantEndCol {
				t.Fatalf("CodeLens %q: got %d:%d-%d:%d, want %d:%d-%d:%d",
					title, r.Start.Line, r.Start.Character, r.End.Line, r.End.Character,
					wantLine, wantStartCol, wantLine, wantEndCol)
			}
		}
		// Line 3: "  - id: FOO_BAR" -> "id: FOO_BAR" is cols 4..15
		assertRange("Run test FOO_BAR", 3, 4, 15)
		// Line 9: "  - id: \"FOO\"" -> "id: \"FOO\"" is cols 4..13 (NOT comment line 1 or FOO_BAR line 3)
		assertRange("Run test FOO", 9, 4, 13)
		// Line 15: "  - id:    SPACED_ID  # note" -> "id:    SPACED_ID" is cols 4..20 (leading spaces before SPACED_ID must NOT overrun into comment)
		assertRange("Run test SPACED_ID", 15, 4, 20)
		// Line 21: "  - { id: FLOW_ID, ... }" -> "id: FLOW_ID" is cols 6..17
		assertRange("Run test FLOW_ID", 21, 6, 17)

		// Single-line UTF-8 BOM flow-root rule file exercises the line-1 BOM column shift.
		bomURI := fileURI(filepath.Join(dir, "bom_line1.rules.yaml"))
		bomLenses, err := sess.peer.CodeLens(sess.ctx, &protocol.CodeLensParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: bomURI},
		})
		if err != nil {
			t.Fatalf("CodeLens(bom_line1): %v", err)
		}
		var bomFound bool
		for _, l := range bomLenses {
			if l.Command.Title == "Run test BOM_L1" {
				bomFound = true
				// 3-byte UTF-8 BOM + "{ celEnv: 1, rules: [{ " (23 bytes) = byte 26; "id: BOM_L1" = 10 bytes -> [26, 36).
				if l.Range.Start.Line != 0 || l.Range.End.Line != 0 || l.Range.Start.Character != 26 || l.Range.End.Character != 36 {
					t.Fatalf("CodeLens(BOM_L1): got %d:%d-%d:%d, want 0:26-0:36",
						l.Range.Start.Line, l.Range.Start.Character, l.Range.End.Line, l.Range.End.Character)
				}
			}
		}
		if !bomFound {
			t.Fatalf("missing CodeLens for BOM_L1 in %+v", bomLenses)
		}
	})

	// 4. Typed `*check.FunctionCompileError` anchors helper errors accurately, deduplicates across
	//    multiple rules, isolates imported rulesets via `ScopeIdentity`, and `check.ErrOfflineUnpinned`
	//    drives the `unpinned` diagnostic + `pb dep tidy` QuickFix.
	t.Run("typed_function_compile_error_and_offline_unpinned", func(t *testing.T) {
		dir := t.TempDir()
		pbtest.WriteFilesIn(t, dir, map[string]string{
			"pb.yaml": "module: github.com/acme/fnerr\nrulesets:\n  r: ./rules\n",
			"rules/a.rules.yaml": `celEnv: 1
functions:
  - name: helper
    returns: bool
    cel: "true"
rules:
  - id: USE_BAD_1
    kind: lint
    target: file
    severity: error
    cel: helper_bad()
    message: bad 1
  - id: USE_BAD_2
    kind: lint
    target: file
    severity: error
    cel: helper_bad()
    message: bad 2
`,
			"rules/b.rules.yaml": `celEnv: 1
functions:
  - name: helper_bad
    returns: bool
    cel: "123"
rules: []
`,
		})
		sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(dir), Name: "fnerr"}}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
				},
			},
		}); err != nil {
			t.Fatalf("Initialize(fnerr): %v", err)
		}
		_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})
		sess.waitEval(t)

		aURI := fileURI(filepath.Join(dir, "rules", "a.rules.yaml"))
		bURI := fileURI(filepath.Join(dir, "rules", "b.rules.yaml"))
		if len(sess.client.diagsFor(aURI)) != 0 {
			t.Fatalf("helper_bad compile error must not anchor on a.rules.yaml (prefix 'helper'): %+v", sess.client.diagsFor(aURI))
		}
		bDiags := sess.client.diagsFor(bURI)
		if len(bDiags) != 1 || bDiags[0].Range.Start.Line != 2 || bDiags[0].Code != nil {
			t.Fatalf("expected 1 deduplicated helper_bad diagnostic with nil Code on b.rules.yaml line 2, got %+v", bDiags)
		}

		// Cross-ruleset `ScopeIdentity` isolation: a broken helper in imported `../ext-rules/b.rules.yaml`
		// MUST NOT hijack the valid local `rules/b.rules.yaml` that happens to share the relative filename.
		scopeDir := t.TempDir()
		pbtest.WriteFilesIn(t, scopeDir, map[string]string{
			"pb.yaml": "module: github.com/acme/scopeiso\nrulesets:\n  r: ./rules\n",
			"rules/a.rules.yaml": `celEnv: 1
imports:
  - alias: ext
    path: ../ext-rules
rules:
  - id: CALL_EXT
    kind: lint
    target: file
    severity: error
    cel: ext.ext_bad()
    message: bad ext
`,
			"rules/b.rules.yaml": `celEnv: 1
rules: []
`,
			"ext-rules/b.rules.yaml": `celEnv: 1
functions:
  - name: ext_bad
    returns: bool
    cel: "123"
rules: []
`,
		})
		sessScope := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := sessScope.peer.Initialize(sessScope.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(scopeDir), Name: "scopeiso"}}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{protocol.PositionEncodingKindUTF8},
				},
			},
		}); err != nil {
			t.Fatalf("Initialize(scopeiso): %v", err)
		}
		_ = sessScope.peer.Initialized(sessScope.ctx, &protocol.InitializedParams{})
		sessScope.waitEval(t)

		localAURI := fileURI(filepath.Join(scopeDir, "rules", "a.rules.yaml"))
		localBURI := fileURI(filepath.Join(scopeDir, "rules", "b.rules.yaml"))
		if diags := sessScope.client.diagsFor(localBURI); len(diags) != 0 {
			t.Fatalf("imported ruleset FunctionCompileError hijacked local rules/b.rules.yaml: %+v", diags)
		}
		if diags := sessScope.client.diagsFor(localAURI); len(diags) == 0 {
			t.Fatalf("expected diagnostic anchored on local rules/a.rules.yaml for broken imported helper")
		}

		// `check.ErrOfflineUnpinned` produces `unpinned` diagnostic + `pb dep tidy` QuickFix.
		unpinDir := t.TempDir()
		pbtest.WriteFilesIn(t, unpinDir, map[string]string{
			"pb.yaml":         "module: github.com/acme/unpinned\nrulesets:\n  ext: github.com/acme/missing-rules@v1.0.0\n",
			"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		})
		sessUnpin := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
		if _, err := sessUnpin.peer.Initialize(sessUnpin.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(unpinDir), Name: "unpinned"}}),
			},
		}); err != nil {
			t.Fatalf("Initialize(unpinned): %v", err)
		}
		_ = sessUnpin.peer.Initialized(sessUnpin.ctx, &protocol.InitializedParams{})
		sessUnpin.waitEval(t)

		unpinURI := fileURI(filepath.Join(unpinDir, "pb.yaml"))
		unpinDiags := sessUnpin.client.diagsFor(unpinURI)
		if len(unpinDiags) != 1 || fmt.Sprint(unpinDiags[0].Code) != "unpinned" {
			t.Fatalf("expected unpinned diagnostic via check.ErrOfflineUnpinned, got %+v", unpinDiags)
		}
		unpinActs, err := sessUnpin.peer.CodeAction(sessUnpin.ctx, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: unpinURI},
			Range:        unpinDiags[0].Range,
			Context:      protocol.CodeActionContext{Diagnostics: unpinDiags},
		})
		if err != nil {
			t.Fatalf("CodeAction(unpinned): %v", err)
		}
		if _, ok := hasActionTitle(unpinActs, "Run pb dep tidy"); !ok {
			t.Fatalf("expected Run pb dep tidy QuickFix on unpinned diagnostic, got %+v", unpinActs)
		}
	})
}
