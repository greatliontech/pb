package lsp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/workspace"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/greatliontech/pb/internal/schema"
)

// protoFile maps one virtual `.proto` import path in a `protoContext` to its
// canonical host/cache/WKT URI, UTF position mapper, and snapshot digest.
type protoFile struct {
	importPath string
	absPath    string
	uri        uri.URI
	text       []byte
	sha256     [32]byte
	owned      bool
	editable   bool
	isWKT      bool
	mapper     *protocol.Mapper
}

// protoContext pairs a `protoc-go/workspace` `*workspace.Snapshot` with host URI
// mappings for one evaluated schema context (`REQ-editor-navigation`).
type protoContext struct {
	enc      protocol.PositionEncodingKind
	wsSnap   *workspace.Snapshot
	byURI    map[uri.URI]*protoFile
	byImport map[string]*protoFile
}

func buildProtoContext(
	world *schema.World,
	wsSnap *workspace.Snapshot,
	editableHostPaths map[string]bool,
	wktB *wktBundle,
	enc protocol.PositionEncodingKind,
) *protoContext {
	pctx := &protoContext{
		enc:      enc,
		wsSnap:   wsSnap,
		byURI:    make(map[uri.URI]*protoFile),
		byImport: make(map[string]*protoFile),
	}

	if world != nil {
		if providers, err := world.Providers(); err == nil {
			for _, impPath := range slices.Sorted(maps.Keys(providers)) {
				if schema.IsWellKnownImport(impPath) {
					continue
				}
				src := world.Sources[providers[impPath]]
				hp := src.ProtoHostPath[impPath]
				if hp == "" {
					continue
				}
				absPath, cErr := canonicalFilePath(hp)
				if cErr != nil {
					continue
				}
				fileURI := filePathToURI(absPath)
				rawText := src.ProtoFiles[impPath]
				pf := &protoFile{
					importPath: impPath,
					absPath:    absPath,
					uri:        fileURI,
					text:       rawText,
					sha256:     sha256.Sum256(rawText),
					owned:      src.IsOwned(),
					editable:   editableHostPaths[absPath],
					mapper:     protocol.NewMapper(rawText, enc),
				}
				pctx.byURI[fileURI] = pf
				pctx.byImport[impPath] = pf
			}
		}
	}

	if wktB != nil {
		for _, impPath := range slices.Sorted(maps.Keys(wktB.byPath)) {
			fileURI := wktB.uriByIm[impPath]
			if fileURI == "" {
				continue
			}
			absPath, _ := uriToFilePath(fileURI)
			rawText := wktB.byPath[impPath]
			pf := &protoFile{
				importPath: impPath,
				absPath:    absPath,
				uri:        fileURI,
				text:       rawText,
				sha256:     sha256.Sum256(rawText),
				isWKT:      true,
				mapper:     protocol.NewMapper(rawText, enc),
			}
			pctx.byURI[fileURI] = pf
			pctx.byImport[impPath] = pf
		}
	}

	return pctx
}

func (s *Server) wktProtoContext(enc protocol.PositionEncodingKind) *protoContext {
	if s.wkt == nil || s.wktWS == nil {
		return nil
	}
	return buildProtoContext(nil, s.wktWS.Snapshot(), nil, s.wkt, enc)
}

func ephemeralSingleFileSnapshot(raw []byte) (*workspace.Snapshot, string) {
	const virtualPath = "buffer.proto"
	res, err := source.NewMap(map[string][]byte{virtualPath: raw})
	if err != nil {
		return nil, ""
	}
	ws, err := workspace.New(workspace.Options{
		Resolver:               res,
		Files:                  []string{virtualPath},
		IncludeStandardImports: true,
	})
	if err != nil {
		return nil, ""
	}
	return ws.Snapshot(), virtualPath
}

// resolveFileContext locates the active `*protoContext` and `*protoFile` for `docURI`:
//  1. Cleanly compiled `cs.latest` where `docURI` is owned and matches current snapshot bytes
//  2. Cleanly compiled `cs.latest` where `docURI` is a read-only/WKT dependency
//  3. `cs.lastCompiling` when an edit in ANOTHER file broke compilation while `docURI`'s
//     SHA-256 remains identical to `cs.lastCompiling` (`REQ-editor-navigation`)
//  4. `cs.current` when `docURI` itself is an edited/incomplete buffer
//  5. Standalone embedded WKT context when a WKT URI is queried directly
func (s *Server) resolveFileContext(snap *Snapshot, docURI uri.URI) (*protoContext, *protoFile) {
	cu := uri.Canonicalize(string(docURI))

	s.mu.Lock()
	ctxStates := make([]*contextState, 0, len(s.contexts))
	for _, k := range slices.Sorted(maps.Keys(s.contexts)) {
		ctxStates = append(ctxStates, s.contexts[k])
	}
	s.mu.Unlock()

	curBytes, hasBytes := s.currentBytesForURI(snap, cu)
	var curHash [32]byte
	if hasBytes {
		curHash = sha256.Sum256(curBytes)
	}
	matchesCur := func(f *protoFile) bool {
		return f != nil && (!hasBytes || f.sha256 == curHash)
	}

	for _, cs := range ctxStates {
		if cs.latest != nil {
			if f := cs.latest.byURI[cu]; matchesCur(f) && f.owned {
				return cs.latest, f
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.latest != nil {
			if f := cs.latest.byURI[cu]; matchesCur(f) {
				return cs.latest, f
			}
		}
	}
	if hasBytes {
		for _, cs := range ctxStates {
			if cs.lastCompiling != nil {
				if f := cs.lastCompiling.byURI[cu]; f != nil && f.sha256 == curHash {
					return cs.lastCompiling, f
				}
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.current != nil {
			if f := cs.current.byURI[cu]; matchesCur(f) && f.owned {
				return cs.current, f
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.current != nil {
			if f := cs.current.byURI[cu]; matchesCur(f) {
				return cs.current, f
			}
		}
	}

	if s.wkt != nil {
		if _, isWKT := s.wkt.imByURI[cu]; isWKT {
			if wktCtx := s.wktProtoContext(snap.enc); wktCtx != nil {
				if f := wktCtx.byURI[cu]; f != nil {
					return wktCtx, f
				}
			}
		}
	}

	// Live-buffer overlay: when `DidOpen`/`DidChange` updated `snap` before async `runEvaluation`
	// has committed `s.contexts`, overlay `curBytes` onto the matching `workspace.Snapshot` so
	// `Completion`, `SemanticTokensFull`, `Hover`, and `Definition` retain full multi-file context!
	if hasBytes {
		pickCandidate := func(requireOwned bool) (*protoContext, *protoFile) {
			for _, cs := range ctxStates {
				for _, cand := range []*protoContext{cs.current, cs.latest, cs.lastCompiling} {
					if cand == nil || cand.wsSnap == nil {
						continue
					}
					f := cand.byURI[cu]
					if f == nil || f.isWKT || (requireOwned && !f.owned) || cand.wsSnap.IsReadOnly(f.importPath) {
						continue
					}
					return cand, f
				}
			}
			return nil, nil
		}
		baseCtx, baseF := pickCandidate(true)
		if baseCtx == nil {
			baseCtx, baseF = pickCandidate(false)
		}
		if baseCtx != nil && baseF != nil {
			if liveSnap, err := baseCtx.wsSnap.Open(baseF.importPath, curBytes); err == nil {
				byURI := maps.Clone(baseCtx.byURI)
				byImport := maps.Clone(baseCtx.byImport)
				liveF := &protoFile{
					importPath: baseF.importPath,
					absPath:    baseF.absPath,
					uri:        baseF.uri,
					text:       curBytes,
					sha256:     curHash,
					owned:      baseF.owned,
					editable:   baseF.editable,
					mapper:     protocol.NewMapper(curBytes, snap.enc),
				}
				byURI[cu] = liveF
				byImport[baseF.importPath] = liveF

				for _, openU := range slices.SortedFunc(maps.Keys(snap.openByURI), func(a, b uri.URI) int {
					return strings.Compare(string(a), string(b))
				}) {
					if openU == cu {
						continue
					}
					of := baseCtx.byURI[openU]
					if of == nil || of.isWKT || baseCtx.wsSnap.IsReadOnly(of.importPath) {
						continue
					}
					doc := snap.openByURI[openU]
					oh := sha256.Sum256(doc.text)
					if oh == of.sha256 {
						continue
					}
					if nextSnap, oErr := liveSnap.Open(of.importPath, doc.text); oErr == nil {
						liveSnap = nextSnap
						olf := &protoFile{
							importPath: of.importPath,
							absPath:    of.absPath,
							uri:        of.uri,
							text:       doc.text,
							sha256:     oh,
							owned:      of.owned,
							editable:   of.editable,
							mapper:     protocol.NewMapper(doc.text, snap.enc),
						}
						byURI[openU] = olf
						byImport[of.importPath] = olf
					}
				}

				return &protoContext{
					enc:      snap.enc,
					wsSnap:   liveSnap,
					byURI:    byURI,
					byImport: byImport,
				}, liveF
			}
		}
	}

	return nil, nil
}

func (s *Server) currentBytesForURI(snap *Snapshot, cu uri.URI) ([]byte, bool) {
	if doc, isOpen := snap.OpenDocForURI(cu); isOpen {
		return doc.text, true
	}
	if s.wkt != nil {
		if imp, ok := s.wkt.imByURI[cu]; ok {
			return s.wkt.byPath[imp], true
		}
	}
	if absPath, ok := uriToFilePath(cu); ok {
		if raw, exists, err := snap.ReadBytes(absPath); err == nil && exists {
			return raw, true
		}
	}
	return nil, false
}

// allActiveContexts returns one active `*protoContext` per discovered context (`latest` if compiling,
// otherwise `lastCompiling`, otherwise `current`) in deterministic key order.
func (s *Server) allActiveContexts() []*protoContext {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*protoContext
	for _, k := range slices.Sorted(maps.Keys(s.contexts)) {
		cs := s.contexts[k]
		switch {
		case cs.latest != nil:
			out = append(out, cs.latest)
		case cs.lastCompiling != nil:
			out = append(out, cs.lastCompiling)
		case cs.current != nil:
			out = append(out, cs.current)
		}
	}
	return out
}

func (s *Server) isUnmodifiedInSnapshot(snap *Snapshot, f *protoFile) bool {
	if f == nil {
		return false
	}
	cur, ok := s.currentBytesForURI(snap, f.uri)
	if !ok {
		return false
	}
	return sha256.Sum256(cur) == f.sha256
}

// Definition resolves `textDocument/definition` across owned modules, `replace` directories,
// materialized read-only cached dependencies, and embedded WKTs (`REQ-editor-navigation`).
func (s *Server) Definition(_ context.Context, params *protocol.DefinitionParams) (protocol.DefinitionResult, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
	pctx, f := s.resolveFileContext(snap, params.TextDocument.URI)
	if pctx == nil || pctx.wsSnap == nil || f == nil {
		return nil, nil
	}
	offset := f.mapper.PositionOffset(params.Position)
	curLoc, _ := pctx.wsSnap.Locate(f.importPath, offset)
	defs, err := pctx.wsSnap.Definition(f.importPath, offset)
	if err != nil || len(defs) == 0 {
		return nil, nil
	}

	var locs protocol.LocationSlice
	seen := make(map[string]bool, len(defs))
	for _, d := range defs {
		tf := pctx.byImport[d.File]
		if tf == nil {
			continue
		}
		var rng protocol.Range
		if curLoc != nil && curLoc.Kind == workspace.TargetImport {
			if _, ok := s.currentBytesForURI(snap, tf.uri); !ok {
				continue
			}
			rng = protocol.Range{}
		} else if s.isUnmodifiedInSnapshot(snap, tf) {
			rng = tf.mapper.OffsetRange(d.NameSpan.Start, d.NameSpan.End)
		} else {
			curBytes, ok := s.currentBytesForURI(snap, tf.uri)
			if !ok {
				continue
			}
			liveRng, found := resolveLiveDefinitionRange(curBytes, snap.enc, curLoc)
			if !found {
				continue
			}
			rng = liveRng
		}
		key := fmt.Sprintf("%s:%d:%d:%d:%d", tf.uri, rng.Start.Line, rng.Start.Character, rng.End.Line, rng.End.Character)
		if !seen[key] {
			seen[key] = true
			locs = append(locs, protocol.Location{URI: tf.uri, Range: rng})
		}
	}
	if len(locs) == 0 {
		return nil, nil
	}
	if curLoc != nil && curLoc.Kind == workspace.TargetPackage {
		return locs, nil
	}
	return &locs[0], nil
}

func resolveLiveDefinitionRange(curBytes []byte, enc protocol.PositionEncodingKind, curLoc *workspace.CursorTarget) (protocol.Range, bool) {
	if curLoc == nil {
		return protocol.Range{}, false
	}
	wsSnap, vPath := ephemeralSingleFileSnapshot(curBytes)
	if wsSnap == nil {
		return protocol.Range{}, false
	}
	m := protocol.NewMapper(curBytes, enc)
	switch curLoc.Kind {
	case workspace.TargetPackage:
		t, err := wsSnap.Tree(vPath)
		if err != nil || t == nil {
			return protocol.Range{}, false
		}
		for pkgDecl := range t.View().Packages() {
			if q, ok := pkgDecl.Name(); ok && protoreflect.FullName(q.Text()) == curLoc.PackageName {
				sp := q.Node().Span()
				return m.OffsetRange(sp.Start, sp.End), true
			}
		}
	case workspace.TargetSymbolDecl, workspace.TargetSymbolRef:
		if curLoc.Symbol == nil {
			return protocol.Range{}, false
		}
		syms, err := wsSnap.WorkspaceSymbols("")
		if err != nil {
			return protocol.Range{}, false
		}
		for _, sym := range syms {
			if sym.FullName == curLoc.Symbol.FullName && sym.Kind == curLoc.Symbol.Kind {
				return m.OffsetRange(sym.SelectionSpan.Start, sym.SelectionSpan.End), true
			}
		}
		for _, sym := range syms {
			if sym.FullName == curLoc.Symbol.FullName {
				return m.OffsetRange(sym.SelectionSpan.Start, sym.SelectionSpan.End), true
			}
		}
	}
	return protocol.Range{}, false
}

// References resolves `textDocument/references` across all active contexts sharing the target declaration (`REQ-editor-navigation`).
func (s *Server) References(_ context.Context, params *protocol.ReferenceParams) ([]protocol.Location, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
	pctx, f := s.resolveFileContext(snap, params.TextDocument.URI)
	if pctx == nil || pctx.wsSnap == nil || f == nil {
		return nil, nil
	}
	offset := f.mapper.PositionOffset(params.Position)
	curLoc, err := pctx.wsSnap.Locate(f.importPath, offset)
	if err != nil || curLoc == nil || curLoc.Kind == workspace.TargetNone {
		return nil, nil
	}
	includeDecl := params.Context.IncludeDeclaration

	type locKey struct {
		u  uri.URI
		sl uint32
		sc uint32
		el uint32
		ec uint32
	}
	seen := make(map[locKey]bool)
	var out []protocol.Location

	collectFrom := func(cctx *protoContext, cPath string, cOff int) {
		if cctx == nil || cctx.wsSnap == nil {
			return
		}
		refs, rErr := cctx.wsSnap.References(cPath, cOff, includeDecl)
		if rErr != nil {
			return
		}
		for _, r := range refs {
			tf := cctx.byImport[r.File]
			if tf == nil || !s.isUnmodifiedInSnapshot(snap, tf) {
				continue
			}
			rng := tf.mapper.OffsetRange(r.NameSpan.Start, r.NameSpan.End)
			lk := locKey{tf.uri, rng.Start.Line, rng.Start.Character, rng.End.Line, rng.End.Character}
			if !seen[lk] {
				seen[lk] = true
				out = append(out, protocol.Location{URI: tf.uri, Range: rng})
			}
		}
	}

	collectFrom(pctx, f.importPath, offset)
	for _, candCtx := range s.allActiveContexts() {
		if candCtx == nil || candCtx == pctx {
			continue
		}
		if candF := candCtx.byURI[f.uri]; candF != nil && candF.sha256 == f.sha256 {
			collectFrom(candCtx, candF.importPath, offset)
			continue
		}
		switch curLoc.Kind {
		case workspace.TargetImport:
			if impF := pctx.byImport[curLoc.ImportPath]; impF != nil {
				if candImpF := candCtx.byURI[impF.uri]; candImpF != nil && candImpF.sha256 == impF.sha256 {
					if importerFile, impOff, ok := findImportDeclInSnapshot(candCtx.wsSnap, candImpF.importPath); ok {
						collectFrom(candCtx, importerFile, impOff)
					}
				}
			}
		case workspace.TargetSymbolDecl, workspace.TargetSymbolRef:
			if curLoc.Symbol != nil {
				if defF := pctx.byImport[curLoc.Symbol.File]; defF != nil {
					if candDefF := candCtx.byURI[defF.uri]; candDefF != nil && candDefF.sha256 == defF.sha256 {
						collectFrom(candCtx, candDefF.importPath, curLoc.Symbol.NameSpan.Start)
					}
				}
			}
		case workspace.TargetPackage:
			if pkgFile, pkgOff, ok := sharesPackageDeclWithContext(pctx, candCtx, curLoc.PackageName); ok {
				collectFrom(candCtx, pkgFile, pkgOff)
			}
		}
	}

	slices.SortFunc(out, func(a, b protocol.Location) int {
		return cmp.Or(
			strings.Compare(string(a.URI), string(b.URI)),
			cmp.Compare(a.Range.Start.Line, b.Range.Start.Line),
			cmp.Compare(a.Range.Start.Character, b.Range.Start.Character),
		)
	})
	return out, nil
}

// sharesPackageDeclWithContext returns a `(file, offset, true)` in `candCtx` iff `primaryCtx` and `candCtx`
// share at least one physical `.proto` file (matching `uri` and `sha256`) declaring `package <pkgName>;`.
func sharesPackageDeclWithContext(primaryCtx, candCtx *protoContext, pkgName protoreflect.FullName) (string, int, bool) {
	if primaryCtx == nil || primaryCtx.wsSnap == nil || candCtx == nil || candCtx.wsSnap == nil || pkgName == "" {
		return "", 0, false
	}
	for _, imp := range slices.Sorted(maps.Keys(primaryCtx.byImport)) {
		pf := primaryCtx.byImport[imp]
		if pf == nil {
			continue
		}
		cf := candCtx.byURI[pf.uri]
		if cf == nil || cf.sha256 != pf.sha256 {
			continue
		}
		t, err := candCtx.wsSnap.Tree(cf.importPath)
		if err != nil || t == nil {
			continue
		}
		for pkgDecl := range t.View().Packages() {
			if q, ok := pkgDecl.Name(); ok && protoreflect.FullName(q.Text()) == pkgName {
				return cf.importPath, q.Node().Span().Start, true
			}
		}
	}
	return "", 0, false
}

func findImportDeclInSnapshot(wsSnap *workspace.Snapshot, targetImportPath string) (string, int, bool) {
	if wsSnap == nil || targetImportPath == "" {
		return "", 0, false
	}
	for _, fp := range wsSnap.VisibleFiles() {
		t, err := wsSnap.Tree(fp)
		if err != nil || t == nil {
			continue
		}
		for impDecl := range t.View().Imports() {
			if unq, ok := impDecl.UnquotedPath(); ok && unq == targetImportPath {
				if pn, pOK := impDecl.Path(); pOK {
					return fp, pn.Node().Span().Start, true
				}
			}
		}
	}
	return "", 0, false
}

// DocumentSymbol serves hierarchical document symbols for `.proto` files (`REQ-editor-navigation`).
func (s *Server) DocumentSymbol(_ context.Context, params *protocol.DocumentSymbolParams) (protocol.DocumentSymbolResult, error) {
	if params == nil {
		return protocol.DocumentSymbolSlice{}, nil
	}
	snap := s.takeSnapshot()
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		if syms, err := pctx.wsSnap.DocumentSymbols(f.importPath); err == nil {
			return protocol.DocumentSymbolSlice(convertDocumentSymbols(syms, f.mapper)), nil
		}
	}
	if strings.HasSuffix(string(cu), ".proto") {
		if raw, ok := s.currentBytesForURI(snap, cu); ok {
			if wsSnap, vPath := ephemeralSingleFileSnapshot(raw); wsSnap != nil {
				if syms, err := wsSnap.DocumentSymbols(vPath); err == nil {
					m := protocol.NewMapper(raw, snap.enc)
					return protocol.DocumentSymbolSlice(convertDocumentSymbols(syms, m)), nil
				}
			}
		}
	}
	return protocol.DocumentSymbolSlice{}, nil
}

func convertDocumentSymbols(syms []workspace.DocumentSymbol, m *protocol.Mapper) []protocol.DocumentSymbol {
	if len(syms) == 0 || m == nil {
		return nil
	}
	out := make([]protocol.DocumentSymbol, 0, len(syms))
	for _, ds := range syms {
		sk := compileSymbolKindToLSP(ds.Kind)
		if ds.Detail == "group" {
			sk = protocol.SymbolKindStruct
		}
		var detPtr *string
		if ds.Detail != "" {
			d := ds.Detail
			detPtr = &d
		}
		out = append(out, protocol.DocumentSymbol{
			Name:           ds.Name,
			Detail:         detPtr,
			Kind:           sk,
			Range:          m.OffsetRange(ds.Span.Start, ds.Span.End),
			SelectionRange: m.OffsetRange(ds.SelectionSpan.Start, ds.SelectionSpan.End),
			Children:       convertDocumentSymbols(ds.Children, m),
		})
	}
	return out
}

func compileSymbolKindToLSP(k compile.SymbolKind) protocol.SymbolKind {
	switch k {
	case compile.SymbolPackage, compile.SymbolSubpackage:
		return protocol.SymbolKindNamespace
	case compile.SymbolMessage:
		return protocol.SymbolKindClass
	case compile.SymbolEnum:
		return protocol.SymbolKindEnum
	case compile.SymbolEnumValue:
		return protocol.SymbolKindEnumMember
	case compile.SymbolOneof:
		return protocol.SymbolKindStruct
	case compile.SymbolService:
		return protocol.SymbolKindInterface
	case compile.SymbolMethod:
		return protocol.SymbolKindMethod
	case compile.SymbolField, compile.SymbolExtension:
		return protocol.SymbolKindField
	default:
		return protocol.SymbolKindVariable
	}
}

// Symbols serves `workspace/symbol` queries across all discovered contexts (`REQ-editor-navigation`).
func (s *Server) Symbols(_ context.Context, params *protocol.WorkspaceSymbolParams) (protocol.WorkspaceSymbolResult, error) {
	snap := s.takeSnapshot()
	query := ""
	if params != nil {
		query = params.Query
	}

	type wsKey struct {
		u  uri.URI
		sl uint32
		sc uint32
		el uint32
		ec uint32
	}
	byLoc := make(map[wsKey]int) // wsKey -> index in out
	var out protocol.WorkspaceSymbolSlice

	contexts := s.allActiveContexts()
	if wktCtx := s.wktProtoContext(snap.enc); wktCtx != nil {
		contexts = append(contexts, wktCtx)
	}
	for _, pctx := range contexts {
		if pctx == nil || pctx.wsSnap == nil {
			continue
		}
		wsSyms, err := pctx.wsSnap.WorkspaceSymbols(query)
		if err != nil {
			continue
		}
		for _, ws := range wsSyms {
			if ws.Kind.IsPackage() {
				continue
			}
			tf := pctx.byImport[ws.File]
			if tf == nil || !s.isUnmodifiedInSnapshot(snap, tf) {
				continue
			}
			selRng := tf.mapper.OffsetRange(ws.SelectionSpan.Start, ws.SelectionSpan.End)
			wk := wsKey{tf.uri, selRng.Start.Line, selRng.Start.Character, selRng.End.Line, selRng.End.Character}

			var containerPtr *string
			if ws.ContainerName != "" {
				c := string(ws.ContainerName)
				containerPtr = &c
			}
			sym := protocol.WorkspaceSymbol{
				BaseSymbolInformation: protocol.BaseSymbolInformation{
					Name:          ws.Name,
					Kind:          compileSymbolKindToLSP(ws.Kind),
					ContainerName: containerPtr,
				},
				Location: &protocol.Location{
					URI:   tf.uri,
					Range: selRng,
				},
			}
			if prevIdx, exists := byLoc[wk]; exists {
				// For proto2 dual group declarations sharing SelectionSpan, prefer the capitalized message symbol.
				if ws.Kind == compile.SymbolMessage && out[prevIdx].Kind != protocol.SymbolKindClass {
					out[prevIdx] = sym
				}
				continue
			}
			byLoc[wk] = len(out)
			out = append(out, sym)
		}
	}

	slices.SortFunc(out, func(a, b protocol.WorkspaceSymbol) int {
		ca, cb := "", ""
		if a.ContainerName != nil {
			ca = *a.ContainerName
		}
		if b.ContainerName != nil {
			cb = *b.ContainerName
		}
		return cmp.Or(
			strings.Compare(a.Name, b.Name),
			strings.Compare(ca, cb),
		)
	})
	return out, nil
}
