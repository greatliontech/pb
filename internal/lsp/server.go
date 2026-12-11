package lsp

import (
	"container/list"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/greatliontech/lsp/jsonrpc2"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/workspace"
	"github.com/greatliontech/provenance"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/schema"
)

// Options configures a `pb lsp` language server instance (`docs/specs/lsp.md`).
type Options struct {
	IncludeDirs     []string
	ConfigPath      string
	CacheDir        string
	Cache           *fetch.Cache
	ClientOptions   *fetch.ClientOptions
	OCITransport    http.RoundTripper
	MachineSettings *config.MachineSettings
	TrustedRoot     *provenance.TrustedRoot
	Logger          *slog.Logger
	Getenv          func(string) string

	// Optional synchronization hooks for deterministic tests.
	HoldBeforePublish func(gen uint64)
	OnEvaluated       func(gen uint64)
}

type serverState uint8

const (
	stateUninitialized serverState = iota
	stateServing
	stateShutdown
)

// semanticTokenTypes and semanticTokenModifiers define the LSP SemanticTokensLegend (`REQ-editor-intelligence`).
var (
	semanticTokenTypes = []string{
		"namespace",  // 0: package
		"type",       // 1: message
		"enum",       // 2: enum
		"enumMember", // 3: enum value
		"struct",     // 4: oneof / group
		"interface",  // 5: service
		"method",     // 6: rpc
		"property",   // 7: field / extension / option field
		"keyword",    // 8: syntax, edition, message, enum, etc.
		"string",     // 9: string literal
		"number",     // 10: numeric literal / tag
		"comment",    // 11: line or block comment
		"decorator",  // 12: custom option / extension reference
	}
	semanticTokenModifiers = []string{
		"declaration",    // 1 << 0
		"readonly",       // 1 << 1
		"deprecated",     // 1 << 2
		"defaultLibrary", // 1 << 3
	}
)

const (
	tokNamespace uint32 = iota
	tokType
	tokEnum
	tokEnumMember
	tokStruct
	tokInterface
	tokMethod
	tokProperty
	tokKeyword
	tokString
	tokNumber
	tokComment
	tokDecorator
)

const (
	modDeclaration uint32 = 1 << iota
	modReadonly
	modDeprecated
	modDefaultLib
)

// Server implements `protocol.Server` over stdio or an arbitrary `jsonrpc2.Stream`.
type Server struct {
	protocol.UnimplementedServer

	opts        Options
	cacheDir    string
	modCache    *fetch.Cache
	trustedRoot *provenance.TrustedRoot
	wkt         *wktBundle
	wktWS       *workspace.Workspace
	logger      *slog.Logger
	getenv      func(string) string

	conn      jsonrpc2.Conn
	client    protocol.Client
	serveCtx  context.Context
	stopServe context.CancelFunc

	pubMu               sync.Mutex // serializes (published-state commit + PublishDiagnostics wire writes); lock order: pubMu -> mu
	mu                  sync.Mutex
	state               serverState
	enc                 protocol.PositionEncodingKind
	snippetSupport      bool
	snippetAdjustIndent bool
	snippetSupportsAsIs bool
	snippetAsIsOnly     bool
	dynamicWatch        bool
	clientFolders       []clientFolder
	workspaceFolders    []string
	folderAliases       map[string]string
	fsDelta             *schema.Overlay
	docSeq              uint64
	openDocs            map[uri.URI]*openDoc              // canonical client URI -> openDoc
	published           map[uri.URI][]protocol.Diagnostic // currently published non-empty diagnostics per URI
	diagFixes           map[uri.URI][]publishedDiagnostic // enriched metadata (fixes, rules, project root) for CodeAction
	contexts            map[string]*contextState          // evalContextSpec.key() -> latest + lastCompiling state
	ruleMemo            map[[32]byte]*list.Element
	ruleMemoLRU         *list.List
	gen                 uint64
	evalCancel          context.CancelFunc
	evalDone            chan struct{}
	watchRegDone        chan struct{}
	initializedStarted  bool
}

type contextState struct {
	spec          evalContextSpec
	world         *schema.World
	lastWorld     *schema.World // retained across broken manifest/workspace edits
	ws            *workspace.Workspace
	wsSnap        *workspace.Snapshot
	readOnlySig   [32]byte
	current       *protoContext // active turn's URI/mapper view over wsSnap (even when broken)
	latest        *protoContext // non-nil only if the latest turn compiled cleanly
	lastCompiling *protoContext // retained across broken compiles (`REQ-editor-navigation`)
	lastProto     *protoContext // last built protoContext (even if broken), retained across broken manifest edits
}

func (cs *contextState) effectiveWorld() *schema.World {
	if cs == nil {
		return nil
	}
	if cs.world != nil {
		return cs.world
	}
	return cs.lastWorld
}

// New constructs a `Server` from `opts`.
func New(opts Options) (*Server, error) {
	getenv := opts.Getenv
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	ms := opts.MachineSettings
	if ms == nil {
		loadedMS, msErr := config.LoadMachineSettingsWithEnv(runtime.GOOS, getenv)
		if msErr != nil {
			// If `<UserConfigDir>/pb/config.yaml` has a YAML or schema error on non-trust keys,
			// preserve any `trusted_root` override (failing closed if malformed/unreadable per
			// `REQ-trust-offline-root`) while allowing `pb lsp` to launch and publish the diagnostic.
			fbMS, fbErr := config.FallbackMachineSettingsPreservingTrustedRoot(runtime.GOOS, getenv, msErr)
			if fbErr != nil {
				return nil, fbErr
			}
			ms = fbMS
		} else {
			ms = loadedMS
		}
	}
	env, err := fetch.BootstrapEnv(fetch.BootstrapOptions{
		MachineSettings: ms,
		TrustedRoot:     opts.TrustedRoot,
		Cache:           opts.Cache,
		CacheDir:        opts.CacheDir,
		Getenv:          getenv,
	})
	if err != nil {
		return nil, err
	}
	tr := env.TrustedRoot
	modCache := env.Cache
	wkt, err := materializeWKTs(modCache.Root())
	if err != nil {
		return nil, err
	}
	wktWS, err := workspace.New(workspace.Options{
		ReadOnlyFiles:          schema.WellKnownPaths(),
		IncludeStandardImports: true,
	})
	if err != nil {
		return nil, err
	}

	return &Server{
		opts:          opts,
		cacheDir:      modCache.Root(),
		modCache:      modCache,
		trustedRoot:   tr,
		wkt:           wkt,
		wktWS:         wktWS,
		logger:        logger,
		getenv:        getenv,
		enc:           protocol.PositionEncodingKindUTF16,
		folderAliases: make(map[string]string),
		fsDelta:       schema.NewOverlay(),
		openDocs:      make(map[uri.URI]*openDoc),
		published:     make(map[uri.URI][]protocol.Diagnostic),
		diagFixes:     make(map[uri.URI][]publishedDiagnostic),
		contexts:      make(map[string]*contextState),
		ruleMemo:      make(map[[32]byte]*list.Element),
		ruleMemoLRU:   list.New(),
	}, nil
}

// CurrentGeneration returns the latest scheduled evaluation generation number.
func (s *Server) CurrentGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

const maxRuleMemoEntries = 256

type ruleMemoEntry struct {
	key   [32]byte
	diags map[uri.URI][]publishedDiagnostic
}

func (s *Server) getRuleMemo(key [32]byte) (map[uri.URI][]publishedDiagnostic, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.ruleMemo[key]
	if !ok {
		return nil, false
	}
	s.ruleMemoLRU.MoveToFront(el)
	return el.Value.(*ruleMemoEntry).diags, true
}

func (s *Server) putRuleMemo(key [32]byte, diags map[uri.URI][]publishedDiagnostic) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.ruleMemo[key]; ok {
		el.Value.(*ruleMemoEntry).diags = diags
		s.ruleMemoLRU.MoveToFront(el)
		return
	}
	for s.ruleMemoLRU.Len() >= maxRuleMemoEntries {
		back := s.ruleMemoLRU.Back()
		if back == nil {
			break
		}
		delete(s.ruleMemo, back.Value.(*ruleMemoEntry).key)
		s.ruleMemoLRU.Remove(back)
	}
	s.ruleMemo[key] = s.ruleMemoLRU.PushFront(&ruleMemoEntry{key: key, diags: diags})
}

type readWriteCloser struct {
	io.Reader
	io.Writer
}

func (readWriteCloser) Close() error { return nil }

// Serve runs `pb lsp` over `r` and `w` using LSP `Content-Length` header framing (`jsonrpc2.NewStream`),
// returning exit code `0` after clean `shutdown` + `exit` and `1` otherwise.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) int {
	return s.ServeStream(ctx, jsonrpc2.NewStream(readWriteCloser{Reader: r, Writer: w}))
}

// ServeStream runs `pb lsp` over `stream` until disconnection or `exit`.
func (s *Server) ServeStream(ctx context.Context, stream jsonrpc2.Stream) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	s.mu.Lock()
	srvCtx, conn, client := protocol.NewServer(ctx, s, stream,
		protocol.WithHandlerChain(func(dispatch jsonrpc2.Handler) jsonrpc2.Handler {
			return protocol.CancelHandler(s.chain(dispatch))
		}),
		protocol.WithErrorObserver(func(err error) {
			s.logger.Warn("lsp message error", "error", err)
		}),
	)
	s.conn = conn
	s.client = client
	s.serveCtx = srvCtx
	s.stopServe = stop
	s.mu.Unlock()

	<-conn.Done()

	s.mu.Lock()
	if s.evalCancel != nil {
		s.evalCancel()
	}
	finalState := s.state
	s.state = stateShutdown
	evalDone := s.evalDone
	watchRegDone := s.watchRegDone
	s.mu.Unlock()

	if evalDone != nil {
		<-evalDone
	}
	if watchRegDone != nil {
		<-watchRegDone
	}
	if finalState == stateShutdown {
		return 0
	}
	return 1
}

type snapshotCtxKey struct{}

func isOrderedStateSyncMethod(method string) bool {
	switch method {
	case protocol.MethodInitialize,
		protocol.MethodInitialized,
		protocol.MethodExit,
		protocol.MethodTextDocumentDidOpen,
		protocol.MethodTextDocumentDidChange,
		protocol.MethodTextDocumentDidClose,
		protocol.MethodTextDocumentDidSave,
		protocol.MethodWorkspaceDidChangeWatchedFiles,
		protocol.MethodWorkspaceDidCreateFiles,
		protocol.MethodWorkspaceDidDeleteFiles,
		protocol.MethodWorkspaceDidRenameFiles,
		protocol.MethodWorkspaceDidChangeWorkspaceFolders,
		protocol.MethodWorkspaceDidChangeConfiguration:
		return true
	default:
		return false
	}
}

func (s *Server) chain(dispatch jsonrpc2.Handler) jsonrpc2.Handler {
	return func(ctx context.Context, req *jsonrpc2.Request) (any, error) {
		s.mu.Lock()
		st := s.state
		s.mu.Unlock()

		switch req.Method() {
		case protocol.MethodExit:
			return dispatch(ctx, req)
		case protocol.MethodInitialize:
			if st != stateUninitialized {
				if req.IsCall() {
					return nil, jsonrpc2.ErrInvalidRequest
				}
				return nil, nil
			}
			return dispatch(ctx, req)
		default:
			switch st {
			case stateUninitialized:
				if req.IsCall() {
					return nil, jsonrpc2.NewError(jsonrpc2.Code(protocol.ErrorCodesServerNotInitialized), "server not initialized")
				}
				return nil, nil
			case stateShutdown:
				if req.IsCall() {
					return nil, jsonrpc2.ErrInvalidRequest
				}
				return nil, nil
			}
			if isOrderedStateSyncMethod(req.Method()) || req.Method() == protocol.MethodShutdown {
				return dispatch(ctx, req)
			}
			ctx = context.WithValue(ctx, snapshotCtxKey{}, s.takeSnapshot())
			jsonrpc2.Async(ctx)
			return dispatch(ctx, req)
		}
	}
}

func boolPtr(v bool) *bool { return &v }

func syncKindPtr(v protocol.TextDocumentSyncKind) *protocol.TextDocumentSyncKind { return &v }

// Initialize negotiates position encoding (`utf-8` > `utf-32` > `utf-16`), records initial
// workspace folders, and advertises `pb lsp`'s capabilities (`REQ-editor-multi-context`).
func (s *Server) Initialize(_ context.Context, params *protocol.InitializeParams) (*protocol.InitializeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var offered []protocol.PositionEncodingKind
	if params != nil && params.Capabilities.General != nil {
		offered = params.Capabilities.General.PositionEncodings
	}
	s.enc = protocol.NegotiatePositionEncoding(offered)

	if params != nil {
		s.clientFolders = extractInitialFolders(params)
		s.rebuildWorkspaceFoldersLocked()
		if w := params.Capabilities.Workspace; w != nil && w.DidChangeWatchedFiles != nil && w.DidChangeWatchedFiles.DynamicRegistration != nil {
			s.dynamicWatch = *w.DidChangeWatchedFiles.DynamicRegistration
		}
		if td := params.Capabilities.TextDocument; td != nil && td.Completion != nil {
			if ci := td.Completion.CompletionItem; ci != nil {
				if ci.SnippetSupport != nil {
					s.snippetSupport = *ci.SnippetSupport
				}
				for _, m := range ci.InsertTextModeSupport.ValueSet {
					switch m {
					case protocol.InsertTextModeAdjustIndentation:
						s.snippetAdjustIndent = true
					case protocol.InsertTextModeAsIs:
						s.snippetSupportsAsIs = true
					}
				}
			}
			if !s.snippetAdjustIndent && (td.Completion.InsertTextMode == protocol.InsertTextModeAsIs || s.snippetSupportsAsIs) {
				s.snippetAsIsOnly = true
			}
		}
	}
	s.state = stateServing

	var renameProv protocol.RenameProvider = protocol.Boolean(true)
	if params != nil && params.Capabilities.TextDocument != nil &&
		params.Capabilities.TextDocument.Rename != nil &&
		params.Capabilities.TextDocument.Rename.PrepareSupport != nil &&
		*params.Capabilities.TextDocument.Rename.PrepareSupport {
		renameProv = &protocol.RenameOptions{PrepareProvider: boolPtr(true)}
	}

	var codeActionProv protocol.CodeActionProvider = protocol.Boolean(true)
	if params != nil && params.Capabilities.TextDocument != nil &&
		params.Capabilities.TextDocument.CodeAction != nil &&
		params.Capabilities.TextDocument.CodeAction.CodeActionLiteralSupport.CodeActionKind.ValueSet != nil {
		codeActionProv = &protocol.CodeActionOptions{
			CodeActionKinds: []protocol.CodeActionKind{
				protocol.CodeActionKindQuickFix,
				protocol.CodeActionKindRefactorRewrite,
				protocol.CodeActionKindSourceOrganizeImports,
			},
		}
	}

	fileFilters := []protocol.FileOperationFilter{
		{Pattern: protocol.FileOperationPattern{Glob: "**/*.proto"}},
		{Pattern: protocol.FileOperationPattern{Glob: "**/pb.yaml"}},
		{Pattern: protocol.FileOperationPattern{Glob: "**/pb.work"}},
		{Pattern: protocol.FileOperationPattern{Glob: "**/pb.lock"}},
		{Pattern: protocol.FileOperationPattern{Glob: "**/*.rules.yaml"}},
		{Pattern: protocol.FileOperationPattern{Glob: "**/*.test.yaml"}},
		{Pattern: protocol.FileOperationPattern{Glob: "**/pb/config.yaml"}},
	}

	caps := protocol.ServerCapabilities{
		PositionEncoding: s.enc,
		TextDocumentSync: &protocol.TextDocumentSyncOptions{
			OpenClose: boolPtr(true),
			Change:    syncKindPtr(protocol.TextDocumentSyncKindIncremental),
			Save:      protocol.Boolean(true),
		},
		DefinitionProvider:         protocol.Boolean(true),
		ReferencesProvider:         protocol.Boolean(true),
		DocumentHighlightProvider:  protocol.Boolean(true),
		DocumentSymbolProvider:     protocol.Boolean(true),
		WorkspaceSymbolProvider:    protocol.Boolean(true),
		HoverProvider:              protocol.Boolean(true),
		DocumentFormattingProvider: protocol.Boolean(true),
		FoldingRangeProvider:       protocol.Boolean(true),
		SelectionRangeProvider:     protocol.Boolean(true),
		RenameProvider:             renameProv,
		CodeActionProvider:         codeActionProv,
		CodeLensProvider:           &protocol.CodeLensOptions{},
		CompletionProvider: &protocol.CompletionOptions{
			TriggerCharacters: []string{`"`, ".", "(", ":", " ", "/", "[", "{"},
		},
		SemanticTokensProvider: &protocol.SemanticTokensOptions{
			Legend: protocol.SemanticTokensLegend{
				TokenTypes:     slices.Clone(semanticTokenTypes),
				TokenModifiers: slices.Clone(semanticTokenModifiers),
			},
			Full: protocol.Boolean(true),
		},
		ExecuteCommandProvider: protocol.ExecuteCommandOptions{
			Commands: []string{"pb.test", "pb.test.rule", "pb.dep.tidy", "pb.dep.download"},
		},
		Workspace: &protocol.WorkspaceOptions{
			WorkspaceFolders: &protocol.WorkspaceFoldersServerCapabilities{
				Supported:           boolPtr(true),
				ChangeNotifications: protocol.Boolean(true),
			},
			FileOperations: &protocol.FileOperationOptions{
				DidCreate: protocol.FileOperationRegistrationOptions{Filters: fileFilters},
				DidRename: protocol.FileOperationRegistrationOptions{Filters: fileFilters},
				DidDelete: protocol.FileOperationRegistrationOptions{Filters: fileFilters},
			},
		},
	}

	return &protocol.InitializeResult{
		Capabilities: caps,
		ServerInfo: protocol.ServerInfo{
			Name: "pb",
		},
	}, nil
}

func normalizeRawFolderPath(rawDir string) string {
	if abs, err := filepath.Abs(rawDir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(rawDir)
}

func extractInitialFolders(params *protocol.InitializeParams) []clientFolder {
	var folders []clientFolder
	add := func(rawDir string) {
		rawDir = normalizeRawFolderPath(rawDir)
		c := canonicalDirPath(rawDir)
		if c == "" {
			return
		}
		if !slices.ContainsFunc(folders, func(cf clientFolder) bool { return cf.rawDir == rawDir }) {
			folders = append(folders, clientFolder{rawDir: rawDir, canonDir: c})
		}
	}
	if wfs, ok := params.WorkspaceFolders.Get(); ok && len(wfs) > 0 {
		for _, wf := range wfs {
			if rawP, ok := rawFilePathFromURI(uri.URI(wf.URI)); ok {
				add(rawP)
			}
		}
		return folders
	}
	if params.RootURI != nil && *params.RootURI != "" {
		if rawP, ok := rawFilePathFromURI(*params.RootURI); ok {
			add(rawP)
			return folders
		}
	}
	if rawPath, ok := params.RootPath.Get(); ok && rawPath != "" {
		add(rawPath)
	}
	return folders
}

func (s *Server) rebuildWorkspaceFoldersLocked() {
	folders := make([]string, 0, len(s.clientFolders))
	aliases := make(map[string]string, len(s.clientFolders))
	for _, cf := range s.clientFolders {
		if cf.canonDir == "" {
			continue
		}
		if !slices.Contains(folders, cf.canonDir) {
			folders = append(folders, cf.canonDir)
		}
		if _, exists := aliases[cf.canonDir]; !exists {
			aliases[cf.canonDir] = cf.rawDir
		}
	}
	s.workspaceFolders = folders
	s.folderAliases = aliases
}

// Initialized registers dynamic file watchers when supported and triggers the initial
// workspace evaluation (`REQ-editor-diagnostics`).
func (s *Server) Initialized(_ context.Context, _ *protocol.InitializedParams) error {
	s.mu.Lock()
	s.initializedStarted = true
	watch := s.dynamicWatch
	client := s.client
	serveCtx := s.serveCtx
	var regDone chan struct{}
	if watch && client != nil && serveCtx != nil {
		regDone = make(chan struct{})
		s.watchRegDone = regDone
	}
	s.mu.Unlock()

	if regDone != nil {
		go func() {
			defer close(regDone)
			_ = client.RegisterCapability(serveCtx, &protocol.RegistrationParams{
				Registrations: []protocol.Registration{{
					ID:     "pb-watched-files",
					Method: protocol.MethodWorkspaceDidChangeWatchedFiles,
					RegisterOptions: mustLSPAny(protocol.DidChangeWatchedFilesRegistrationOptions{
						Watchers: []protocol.FileSystemWatcher{
							{GlobPattern: protocol.Pattern("**/*.proto")},
							{GlobPattern: protocol.Pattern("**/pb.yaml")},
							{GlobPattern: protocol.Pattern("**/pb.work")},
							{GlobPattern: protocol.Pattern("**/pb.lock")},
							{GlobPattern: protocol.Pattern("**/*.rules.yaml")},
							{GlobPattern: protocol.Pattern("**/*.test.yaml")},
							{GlobPattern: protocol.Pattern("**/pb/config.yaml")},
						},
					}),
				}},
			})
		}()
	}

	s.triggerEvaluation()
	return nil
}

// Shutdown cancels any in-flight evaluation, waits for it to finish cleanly, and transitions to shutdown.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.evalCancel != nil {
		s.evalCancel()
	}
	s.state = stateShutdown
	done := s.evalDone
	s.mu.Unlock()

	jsonrpc2.Async(ctx)
	if done != nil {
		<-done
	}
	return nil
}

// Exit closes the underlying JSON-RPC connection cleanly.
func (s *Server) Exit(_ context.Context) error {
	s.mu.Lock()
	stop := s.stopServe
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	return nil
}

// DidOpen records an open buffer in the snapshot overlay and triggers evaluation (`REQ-editor-snapshot-overlays`).
func (s *Server) DidOpen(_ context.Context, params *protocol.DidOpenTextDocumentParams) error {
	if params == nil {
		return nil
	}
	u := uri.Canonicalize(string(params.TextDocument.URI))
	absPath, ok := uriToFilePath(u)
	if !ok {
		return nil
	}
	s.mu.Lock()
	s.docSeq++
	s.openDocs[u] = &openDoc{
		uri:     u,
		absPath: absPath,
		version: params.TextDocument.Version,
		seq:     s.docSeq,
		text:    []byte(params.TextDocument.Text),
	}
	ready := s.initializedStarted
	s.mu.Unlock()

	if ready {
		s.triggerEvaluation()
	}
	return nil
}

// DidChange applies sequential full or incremental changes via `protocol.ApplyContentChanges`
// and triggers evaluation (`REQ-editor-snapshot-overlays`).
func (s *Server) DidChange(_ context.Context, params *protocol.DidChangeTextDocumentParams) error {
	if params == nil {
		return nil
	}
	u := uri.Canonicalize(string(params.TextDocument.URI))
	s.mu.Lock()
	doc, ok := s.openDocs[u]
	if ok {
		s.docSeq++
		doc.text = protocol.ApplyContentChanges(doc.text, params.ContentChanges, s.enc)
		doc.version = params.TextDocument.Version
		doc.seq = s.docSeq
	}
	ready := s.initializedStarted
	s.mu.Unlock()

	if ok && ready {
		s.triggerEvaluation()
	}
	return nil
}

// DidClose removes the open buffer overlay so subsequent evaluations observe `fsDelta` + disk (`REQ-editor-snapshot-overlays`).
func (s *Server) DidClose(_ context.Context, params *protocol.DidCloseTextDocumentParams) error {
	if params == nil {
		return nil
	}
	u := uri.Canonicalize(string(params.TextDocument.URI))
	s.mu.Lock()
	_, existed := s.openDocs[u]
	delete(s.openDocs, u)
	ready := s.initializedStarted
	s.mu.Unlock()

	if existed && ready {
		s.triggerEvaluation()
	}
	return nil
}

// DidSave reconciles `fsDelta` with disk for the saved path and triggers evaluation.
func (s *Server) DidSave(_ context.Context, params *protocol.DidSaveTextDocumentParams) error {
	if params == nil {
		return nil
	}
	u := uri.Canonicalize(string(params.TextDocument.URI))
	if absPath, ok := uriToFilePath(u); ok {
		s.mu.Lock()
		if _, stErr := os.Lstat(absPath); stErr == nil {
			if next, err := s.fsDelta.Without(absPath); err == nil {
				s.fsDelta = next
			}
		}
		ready := s.initializedStarted
		s.mu.Unlock()
		if ready {
			s.triggerEvaluation()
		}
	}
	return nil
}

// DidChangeWatchedFiles applies watched file create/change/delete events into the snapshot and triggers evaluation (`REQ-editor-snapshot-overlays`).
func (s *Server) DidChangeWatchedFiles(_ context.Context, params *protocol.DidChangeWatchedFilesParams) error {
	if params == nil || len(params.Changes) == 0 {
		return nil
	}
	s.mu.Lock()
	for _, ev := range params.Changes {
		absPath, ok := uriToFilePath(ev.URI)
		if !ok {
			continue
		}
		switch ev.Type {
		case protocol.FileChangeTypeDeleted:
			// If the file still exists on disk (synthetic/pre-unlink notification), mask it in `fsDelta`;
			// if already gone from disk, drop any stale `fsDelta` entry so disk's deletion is observed.
			if _, stErr := os.Lstat(absPath); stErr == nil {
				if next, err := s.fsDelta.WithDeleted(absPath); err == nil {
					s.fsDelta = next
				}
			} else if next, err := s.fsDelta.Without(absPath); err == nil {
				s.fsDelta = next
			}
		default:
			// Created or Changed on disk: clear any prior virtual delete/create so fresh disk bytes are read.
			if _, stErr := os.Lstat(absPath); stErr == nil {
				if next, err := s.fsDelta.Without(absPath); err == nil {
					s.fsDelta = next
				}
			}
		}
	}
	ready := s.initializedStarted
	s.mu.Unlock()

	if ready {
		s.triggerEvaluation()
	}
	return nil
}

// DidCreateFiles records workspace file creation events and triggers evaluation (`REQ-editor-snapshot-overlays`).
func (s *Server) DidCreateFiles(_ context.Context, params *protocol.CreateFilesParams) error {
	if params == nil || len(params.Files) == 0 {
		return nil
	}
	s.mu.Lock()
	for _, f := range params.Files {
		absPath, ok := uriToFilePath(uri.URI(f.URI))
		if !ok {
			continue
		}
		if _, stErr := os.Lstat(absPath); stErr == nil {
			if next, err := s.fsDelta.Without(absPath); err == nil {
				s.fsDelta = next
			}
		} else {
			if next, err := s.fsDelta.WithFile(absPath, nil); err == nil {
				s.fsDelta = next
			}
		}
	}
	ready := s.initializedStarted
	s.mu.Unlock()

	if ready {
		s.triggerEvaluation()
	}
	return nil
}

// DidDeleteFiles records workspace file deletion events and triggers evaluation (`REQ-editor-snapshot-overlays`).
func (s *Server) DidDeleteFiles(_ context.Context, params *protocol.DeleteFilesParams) error {
	if params == nil || len(params.Files) == 0 {
		return nil
	}
	s.mu.Lock()
	for _, f := range params.Files {
		u := uri.Canonicalize(f.URI)
		delete(s.openDocs, u)
		absPath, ok := uriToFilePath(u)
		if !ok {
			continue
		}
		for docU, doc := range s.openDocs {
			if doc.absPath == absPath {
				delete(s.openDocs, docU)
			}
		}
		if _, stErr := os.Lstat(absPath); stErr == nil {
			if next, err := s.fsDelta.WithDeleted(absPath); err == nil {
				s.fsDelta = next
			}
		} else if next, err := s.fsDelta.Without(absPath); err == nil {
			s.fsDelta = next
		}
	}
	ready := s.initializedStarted
	s.mu.Unlock()

	if ready {
		s.triggerEvaluation()
	}
	return nil
}

// DidRenameFiles records workspace file rename events (moving open/delta state when needed) and triggers evaluation (`REQ-editor-snapshot-overlays`).
func (s *Server) DidRenameFiles(_ context.Context, params *protocol.RenameFilesParams) error {
	if params == nil || len(params.Files) == 0 {
		return nil
	}
	s.mu.Lock()
	for _, rf := range params.Files {
		oldU := uri.Canonicalize(rf.OldURI)
		newU := uri.Canonicalize(rf.NewURI)
		oldAbs, okOld := uriToFilePath(oldU)
		newAbs, okNew := uriToFilePath(newU)
		if !okOld || !okNew {
			continue
		}
		var picked *openDoc
		if doc, wasOpen := s.openDocs[oldU]; wasOpen {
			picked = doc
		} else {
			for _, doc := range s.openDocs {
				if doc.absPath == oldAbs && (picked == nil || doc.seq > picked.seq) {
					picked = doc
				}
			}
		}
		if picked != nil {
			delete(s.openDocs, oldU)
			for docU, doc := range s.openDocs {
				if doc.absPath == oldAbs {
					delete(s.openDocs, docU)
				}
			}
			s.docSeq++
			s.openDocs[newU] = &openDoc{
				uri:     newU,
				absPath: newAbs,
				version: picked.version,
				seq:     s.docSeq,
				text:    slices.Clone(picked.text),
			}
		}
		_, oldOnDisk := os.Lstat(oldAbs)
		_, newOnDisk := os.Lstat(newAbs)
		if oldOnDisk != nil && newOnDisk == nil {
			if next, err := s.fsDelta.Without(oldAbs); err == nil {
				s.fsDelta = next
			}
			if next, err := s.fsDelta.Without(newAbs); err == nil {
				s.fsDelta = next
			}
		} else if next, err := s.fsDelta.WithRenamed(oldAbs, newAbs); err == nil {
			s.fsDelta = next
		}
	}
	ready := s.initializedStarted
	s.mu.Unlock()

	if ready {
		s.triggerEvaluation()
	}
	return nil
}

// DidChangeWorkspaceFolders dynamically adds and removes multi-root workspace folders (`REQ-editor-multi-context`).
func (s *Server) DidChangeWorkspaceFolders(_ context.Context, params *protocol.DidChangeWorkspaceFoldersParams) error {
	if params == nil {
		return nil
	}
	s.mu.Lock()
	for _, rem := range params.Event.Removed {
		rawRem, okRaw := rawFilePathFromURI(uri.URI(rem.URI))
		if !okRaw {
			continue
		}
		rawRem = normalizeRawFolderPath(rawRem)
		before := len(s.clientFolders)
		s.clientFolders = slices.DeleteFunc(s.clientFolders, func(cf clientFolder) bool {
			return cf.rawDir == rawRem
		})
		if len(s.clientFolders) == before {
			canonRem := canonicalDirPath(rawRem)
			if canonRem != "" {
				s.clientFolders = slices.DeleteFunc(s.clientFolders, func(cf clientFolder) bool {
					return cf.canonDir == canonRem
				})
			}
		}
	}
	for _, add := range params.Event.Added {
		if rawAdd, okRaw := rawFilePathFromURI(uri.URI(add.URI)); okRaw {
			rawAdd = normalizeRawFolderPath(rawAdd)
			c := canonicalDirPath(rawAdd)
			if c != "" {
				idx := slices.IndexFunc(s.clientFolders, func(cf clientFolder) bool { return cf.rawDir == rawAdd })
				if idx >= 0 {
					s.clientFolders[idx].canonDir = c
				} else {
					s.clientFolders = append(s.clientFolders, clientFolder{rawDir: rawAdd, canonDir: c})
				}
			}
		}
	}
	s.rebuildWorkspaceFoldersLocked()
	ready := s.initializedStarted
	s.mu.Unlock()

	if ready {
		s.triggerEvaluation()
	}
	return nil
}

// TextDocumentContent serves read-only embedded WKT or cached dependency contents on demand.
func (s *Server) TextDocumentContent(ctx context.Context, params *protocol.TextDocumentContentParams) (*protocol.TextDocumentContentResult, error) {
	if params == nil {
		return &protocol.TextDocumentContentResult{}, nil
	}
	u := uri.Canonicalize(string(params.URI))
	if imp, ok := s.wkt.imByURI[u]; ok {
		return &protocol.TextDocumentContentResult{Text: string(s.wkt.byPath[imp])}, nil
	}
	if absPath, ok := uriToFilePath(u); ok {
		snap := s.snapshotForRequest(ctx)
		if raw, exists, err := snap.ReadBytes(absPath); err == nil && exists {
			return &protocol.TextDocumentContentResult{Text: string(raw)}, nil
		}
	}
	return &protocol.TextDocumentContentResult{}, nil
}

func (s *Server) snapshotForRequest(ctx context.Context) *Snapshot {
	if ctx != nil {
		if snap, ok := ctx.Value(snapshotCtxKey{}).(*Snapshot); ok && snap != nil {
			return snap
		}
	}
	return s.takeSnapshot()
}

// takeSnapshot captures an immutable `Snapshot` under `s.mu`.
func (s *Server) takeSnapshot() *Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.takeSnapshotLocked()
}

func (s *Server) takeSnapshotLocked() *Snapshot {
	openByAbs := make(map[string]openDoc, len(s.openDocs))
	openByURI := make(map[uri.URI]openDoc, len(s.openDocs))
	for u, doc := range s.openDocs {
		cp := openDoc{
			uri:     u,
			absPath: doc.absPath,
			version: doc.version,
			seq:     doc.seq,
			text:    slices.Clone(doc.text),
		}
		openByURI[u] = cp
		if prev, exists := openByAbs[doc.absPath]; !exists || cp.seq > prev.seq {
			openByAbs[doc.absPath] = cp
		}
	}
	return &Snapshot{
		gen:                 s.gen,
		enc:                 s.enc,
		snippetSupport:      s.snippetSupport,
		snippetAdjustIndent: s.snippetAdjustIndent,
		snippetSupportsAsIs: s.snippetSupportsAsIs,
		snippetAsIsOnly:     s.snippetAsIsOnly,
		workspaceFolders:    slices.Clone(s.workspaceFolders),
		folderAliases:       maps.Clone(s.folderAliases),
		includeDirs:         slices.Clone(s.opts.IncludeDirs),
		configPath:          s.opts.ConfigPath,
		fsDelta:             s.fsDelta.Clone(),
		openDocs:            openByAbs,
		openByURI:           openByURI,
	}
}
