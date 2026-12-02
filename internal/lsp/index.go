package lsp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/workspace"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/greatliontech/pb/internal/config"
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
	byPath   map[string]*protoFile
	byImport map[string]*protoFile
}

func (p *protoContext) fileForURI(u uri.URI) *protoFile {
	if p == nil {
		return nil
	}
	cu := uri.Canonicalize(string(u))
	if f := p.byURI[cu]; f != nil {
		return f
	}
	if abs, ok := uriToFilePath(cu); ok {
		if f := p.byPath[abs]; f != nil {
			return f
		}
	}
	return nil
}

func (p *protoContext) sameFile(f *protoFile) *protoFile {
	if p == nil || f == nil {
		return nil
	}
	if f.absPath != "" && !f.isWKT {
		if cf := p.byPath[f.absPath]; cf != nil {
			return cf
		}
	}
	return p.byURI[f.uri]
}

func buildProtoContext(
	snap *Snapshot,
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
		byPath:   make(map[string]*protoFile),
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
				fileURI := snap.fileURI(absPath)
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
				pctx.byPath[absPath] = pf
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
			if absPath != "" {
				pctx.byPath[absPath] = pf
			}
			pctx.byImport[impPath] = pf
		}
	}

	return pctx
}

func (s *Server) wktProtoContext(enc protocol.PositionEncodingKind) *protoContext {
	if s.wkt == nil || s.wktWS == nil {
		return nil
	}
	return buildProtoContext(nil, nil, s.wktWS.Snapshot(), nil, s.wkt, enc)
}

func (s *Server) ephemeralSnapshot(raw []byte) (*workspace.Snapshot, string) {
	if s == nil || s.wktWS == nil {
		return nil, ""
	}
	const virtualPath = "buffer.proto"
	wsSnap, err := s.wktWS.Snapshot().Open(virtualPath, raw)
	if err != nil {
		return nil, ""
	}
	return wsSnap, virtualPath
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
			if f := cs.latest.fileForURI(cu); matchesCur(f) && f.owned {
				return cs.latest, f
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.latest != nil {
			if f := cs.latest.fileForURI(cu); matchesCur(f) {
				return cs.latest, f
			}
		}
	}
	if hasBytes {
		for _, cs := range ctxStates {
			if cs.lastCompiling != nil {
				if f := cs.lastCompiling.fileForURI(cu); f != nil && f.sha256 == curHash {
					return cs.lastCompiling, f
				}
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.current != nil {
			if f := cs.current.fileForURI(cu); matchesCur(f) && f.owned {
				return cs.current, f
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.current != nil {
			if f := cs.current.fileForURI(cu); matchesCur(f) {
				return cs.current, f
			}
		}
	}

	if s.wkt != nil {
		if _, isWKT := s.wkt.imByURI[cu]; isWKT {
			if wktCtx := s.wktProtoContext(snap.enc); wktCtx != nil {
				if f := wktCtx.fileForURI(cu); f != nil {
					return wktCtx, f
				}
			}
		}
	}

	// Live-buffer overlay: when `DidOpen`/`DidChange` updated `snap` (including brand-new unsaved
	// `.proto` buffers not yet on disk) before async `runEvaluation` has committed `s.contexts`,
	// overlay `curBytes` onto the matching `workspace.Snapshot` so `Completion`, `SemanticTokensFull`,
	// `Hover`, `DocumentHighlight`, and `Definition` retain full multi-file context!
	if hasBytes {
		var baseCS *contextState
		pickCandidate := func(requireOwned bool) (*protoContext, *protoFile) {
			for _, cs := range ctxStates {
				for _, cand := range []*protoContext{cs.current, cs.latest, cs.lastCompiling, cs.lastProto} {
					if cand == nil || cand.wsSnap == nil {
						continue
					}
					f := cand.fileForURI(cu)
					if f == nil || f.isWKT || (requireOwned && !f.owned) || cand.wsSnap.IsReadOnly(f.importPath) {
						continue
					}
					baseCS = cs
					return cand, f
				}
			}
			return nil, nil
		}
		baseCtx, baseF := pickCandidate(true)
		if baseCtx == nil {
			baseCtx, baseF = pickCandidate(false)
		}
		if baseCtx == nil && !s.isReadOnlyURI(cu) {
			if absPath, okAbs := uriToFilePath(cu); okAbs && strings.HasSuffix(absPath, ".proto") {
				bestLen := -1
				for _, cs := range ctxStates {
					w := cs.effectiveWorld()
					if w == nil {
						continue
					}
					impPath, incLen, okImp := deriveOwnedImportPath(w, absPath)
					if !okImp || incLen <= bestLen {
						continue
					}
					for _, cand := range []*protoContext{cs.current, cs.latest, cs.lastCompiling, cs.lastProto} {
						if cand == nil || cand.wsSnap == nil || cand.wsSnap.IsReadOnly(impPath) {
							continue
						}
						bestLen = incLen
						baseCS = cs
						baseCtx = cand
						baseF = &protoFile{
							importPath: impPath,
							absPath:    absPath,
							uri:        cu,
							owned:      true,
							editable:   true,
						}
						break
					}
				}
			}
		}
		if baseCtx != nil && baseF != nil {
			if liveSnap, err := overlayWorkspaceProto(baseCtx.wsSnap, baseF.importPath, curBytes); err == nil {
				byURI := maps.Clone(baseCtx.byURI)
				byPath := maps.Clone(baseCtx.byPath)
				byImport := maps.Clone(baseCtx.byImport)
				liveF := &protoFile{
					importPath: baseF.importPath,
					absPath:    baseF.absPath,
					uri:        cu,
					text:       curBytes,
					sha256:     curHash,
					owned:      baseF.owned,
					editable:   baseF.editable,
					mapper:     protocol.NewMapper(curBytes, snap.enc),
				}
				byURI[cu] = liveF
				if liveF.absPath != "" {
					byPath[liveF.absPath] = liveF
				}
				byImport[baseF.importPath] = liveF
				overlaid := map[string]bool{baseF.importPath: true}

				for _, absKey := range slices.Sorted(maps.Keys(snap.openDocs)) {
					if absKey == baseF.absPath {
						continue
					}
					doc := snap.openDocs[absKey]
					openU := doc.uri
					if openU == cu || s.isReadOnlyURI(openU) {
						continue
					}
					oh := sha256.Sum256(doc.text)
					of := baseCtx.fileForURI(openU)
					if of == nil && baseCS != nil && config.IsProtoFileName(filepath.Base(doc.absPath)) {
						if w := baseCS.effectiveWorld(); w != nil {
							if impPath, _, okImp := deriveOwnedImportPath(w, doc.absPath); okImp && !baseCtx.wsSnap.IsReadOnly(impPath) {
								of = &protoFile{
									importPath: impPath,
									absPath:    doc.absPath,
									uri:        openU,
									owned:      true,
									editable:   true,
								}
							}
						}
					}
					if of == nil || of.isWKT || overlaid[of.importPath] || baseCtx.wsSnap.IsReadOnly(of.importPath) {
						continue
					}
					if len(of.text) > 0 && oh == of.sha256 {
						overlaid[of.importPath] = true
						continue
					}
					if nextSnap, oErr := overlayWorkspaceProto(liveSnap, of.importPath, doc.text); oErr == nil {
						overlaid[of.importPath] = true
						liveSnap = nextSnap
						olf := &protoFile{
							importPath: of.importPath,
							absPath:    of.absPath,
							uri:        openU,
							text:       doc.text,
							sha256:     oh,
							owned:      of.owned,
							editable:   of.editable,
							mapper:     protocol.NewMapper(doc.text, snap.enc),
						}
						byURI[openU] = olf
						if olf.absPath != "" {
							byPath[olf.absPath] = olf
						}
						byImport[of.importPath] = olf
					}
				}

				return &protoContext{
					enc:      snap.enc,
					wsSnap:   liveSnap,
					byURI:    byURI,
					byPath:   byPath,
					byImport: byImport,
				}, liveF
			}
		}
	}

	return nil, nil
}

func overlayWorkspaceProto(wsSnap *workspace.Snapshot, importPath string, content []byte) (*workspace.Snapshot, error) {
	if wsSnap.Exists(importPath) {
		return wsSnap.Open(importPath, content)
	}
	return wsSnap.Create(importPath, content)
}

func deriveOwnedImportPath(world *schema.World, absPath string) (string, int, bool) {
	if world == nil || !config.IsProtoFileName(filepath.Base(absPath)) {
		return "", 0, false
	}
	cleanFile, err := canonicalFilePath(absPath)
	if err != nil {
		return "", 0, false
	}
	maxUnownedLen := -1
	for _, src := range world.Sources {
		if src.IsOwned() {
			continue
		}
		for _, rawDir := range []string{src.IncludeDir, src.ModuleDir} {
			uDir := canonicalDirPath(rawDir)
			if uDir == "" {
				continue
			}
			rel, rErr := filepath.Rel(uDir, cleanFile)
			if rErr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				if len(uDir) > maxUnownedLen {
					maxUnownedLen = len(uDir)
				}
			}
		}
	}

	bestImp := ""
	bestLen := -1
	for _, src := range world.Sources {
		if !src.IsOwned() || src.IncludeDir == "" {
			continue
		}
		// Consumer manifests (`module == ""`) collect zero `.proto` files (`REQ-schema-worlds`).
		if src.Kind == schema.SourceOwned && src.Module == "" {
			continue
		}
		incDir := canonicalDirPath(src.IncludeDir)
		if incDir == "" || len(incDir) <= maxUnownedLen {
			continue
		}
		rel, rErr := filepath.Rel(incDir, cleanFile)
		if rErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		imp := filepath.ToSlash(rel)
		skippedSubtree := false
		for seg := range strings.SplitSeq(imp, "/") {
			if seg == ".git" || seg == "@v" || seg == "node_modules" {
				skippedSubtree = true
				break
			}
		}
		if skippedSubtree || schema.IsWellKnownImport(imp) || source.ValidatePath(imp) != nil {
			continue
		}
		if len(incDir) > bestLen {
			bestLen = len(incDir)
			bestImp = imp
		}
	}
	if bestLen < 0 {
		return "", 0, false
	}
	return bestImp, bestLen, true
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
	targetURI := snap.protoURI(f)
	cur, ok := s.currentBytesForURI(snap, targetURI)
	if !ok || sha256.Sum256(cur) != f.sha256 {
		return false
	}
	if snap != nil && f.absPath != "" && !f.isWKT {
		for _, doc := range snap.openByURI {
			if doc.absPath == f.absPath && sha256.Sum256(doc.text) != f.sha256 {
				return false
			}
		}
	}
	return true
}

// Definition resolves `textDocument/definition` across owned modules, `replace` directories,
// materialized read-only cached dependencies, and embedded WKTs (`REQ-editor-navigation`).
func (s *Server) Definition(ctx context.Context, params *protocol.DefinitionParams) (protocol.DefinitionResult, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.snapshotForRequest(ctx)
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
		targetURI := snap.protoURI(tf)
		var rng protocol.Range
		if curLoc != nil && curLoc.Kind == workspace.TargetImport {
			if _, ok := s.currentBytesForURI(snap, targetURI); !ok {
				continue
			}
			rng = protocol.Range{}
		} else if s.isUnmodifiedInSnapshot(snap, tf) {
			rng = tf.mapper.OffsetRange(d.NameSpan.Start, d.NameSpan.End)
		} else {
			curBytes, ok := s.currentBytesForURI(snap, targetURI)
			if !ok {
				continue
			}
			liveRng, found := s.resolveLiveDefinitionRange(curBytes, snap.enc, curLoc)
			if !found {
				continue
			}
			rng = liveRng
		}
		key := fmt.Sprintf("%s:%d:%d:%d:%d", targetURI, rng.Start.Line, rng.Start.Character, rng.End.Line, rng.End.Character)
		if !seen[key] {
			seen[key] = true
			locs = append(locs, protocol.Location{URI: targetURI, Range: rng})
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

func (s *Server) resolveLiveDefinitionRange(curBytes []byte, enc protocol.PositionEncodingKind, curLoc *workspace.CursorTarget) (protocol.Range, bool) {
	if curLoc == nil {
		return protocol.Range{}, false
	}
	m := protocol.NewMapper(curBytes, enc)
	switch curLoc.Kind {
	case workspace.TargetPackage:
		t := parseProtoLenient("buffer.proto", curBytes)
		if t == nil {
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
		wsSnap, _ := s.ephemeralSnapshot(curBytes)
		if wsSnap == nil {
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
func (s *Server) References(ctx context.Context, params *protocol.ReferenceParams) ([]protocol.Location, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.snapshotForRequest(ctx)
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

	addLocations := func(cctx *protoContext, refs []workspace.Location) {
		for _, r := range refs {
			tf := cctx.byImport[r.File]
			if tf == nil || !s.isUnmodifiedInSnapshot(snap, tf) {
				continue
			}
			targetURI := snap.protoURI(tf)
			rng := tf.mapper.OffsetRange(r.NameSpan.Start, r.NameSpan.End)
			lk := locKey{targetURI, rng.Start.Line, rng.Start.Character, rng.End.Line, rng.End.Character}
			if !seen[lk] {
				seen[lk] = true
				out = append(out, protocol.Location{URI: targetURI, Range: rng})
			}
		}
	}

	if primaryRefs, rErr := pctx.wsSnap.References(f.importPath, offset, includeDecl); rErr == nil {
		addLocations(pctx, primaryRefs)
	}
	for _, candCtx := range s.allActiveContexts() {
		if candCtx == nil || candCtx == pctx || candCtx.wsSnap == nil {
			continue
		}
		switch curLoc.Kind {
		case workspace.TargetImport:
			if impF := pctx.byImport[curLoc.ImportPath]; impF != nil {
				if candImpF := candCtx.sameFile(impF); candImpF != nil && candImpF.sha256 == impF.sha256 {
					if refs, rErr := candCtx.wsSnap.ReferencesToFile(candImpF.importPath, includeDecl); rErr == nil {
						addLocations(candCtx, refs)
					}
				}
			}
		case workspace.TargetSymbolDecl, workspace.TargetSymbolRef:
			if curLoc.Symbol != nil {
				if defF := pctx.byImport[curLoc.Symbol.File]; defF != nil {
					if candDefF := candCtx.sameFile(defF); candDefF != nil && candDefF.sha256 == defF.sha256 {
						if refs, rErr := candCtx.wsSnap.ReferencesToSymbol(curLoc.Symbol.FullName, includeDecl); rErr == nil {
							addLocations(candCtx, refs)
						}
					}
				}
			}
		case workspace.TargetPackage:
			candOrigin := candCtx.sameFile(f)
			if (candOrigin != nil && candOrigin.sha256 == f.sha256) || contextsSharePackageDecl(pctx, candCtx, curLoc.PackageName) {
				if refs, rErr := candCtx.wsSnap.ReferencesToPackage(curLoc.PackageName, includeDecl); rErr == nil {
					addLocations(candCtx, refs)
				}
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

// contextsSharePackageDecl reports whether `primaryCtx` and `candCtx` share at least one
// physical `.proto` file (matching canonical path/URI and `sha256`) declaring `package <pkgName>;`.
func contextsSharePackageDecl(primaryCtx, candCtx *protoContext, pkgName protoreflect.FullName) bool {
	if primaryCtx == nil || primaryCtx.wsSnap == nil || candCtx == nil || candCtx.wsSnap == nil || pkgName == "" {
		return false
	}
	for _, imp := range slices.Sorted(maps.Keys(primaryCtx.byImport)) {
		pf := primaryCtx.byImport[imp]
		if pf == nil {
			continue
		}
		cf := candCtx.sameFile(pf)
		if cf == nil || cf.sha256 != pf.sha256 {
			continue
		}
		t, err := candCtx.wsSnap.Tree(cf.importPath)
		if err != nil || t == nil {
			continue
		}
		for pkgDecl := range t.View().Packages() {
			if q, ok := pkgDecl.Name(); ok && protoreflect.FullName(q.Text()) == pkgName {
				return true
			}
		}
	}
	return false
}

// DocumentSymbol serves hierarchical document symbols for `.proto` files (`REQ-editor-navigation`).
func (s *Server) DocumentSymbol(ctx context.Context, params *protocol.DocumentSymbolParams) (protocol.DocumentSymbolResult, error) {
	if params == nil {
		return protocol.DocumentSymbolSlice{}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		if syms, err := pctx.wsSnap.DocumentSymbols(f.importPath); err == nil {
			return protocol.DocumentSymbolSlice(convertDocumentSymbols(syms, f.mapper)), nil
		}
	}
	if strings.HasSuffix(string(cu), ".proto") {
		if raw, ok := s.currentBytesForURI(snap, cu); ok {
			syms := workspace.DocumentSymbolsFromTree(parseProtoLenient(string(cu), raw))
			m := protocol.NewMapper(raw, snap.enc)
			return protocol.DocumentSymbolSlice(convertDocumentSymbols(syms, m)), nil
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
		var tags []protocol.SymbolTag
		if ds.Deprecated {
			tags = []protocol.SymbolTag{protocol.SymbolTagDeprecated}
		}
		out = append(out, protocol.DocumentSymbol{
			Name:           ds.Name,
			Detail:         detPtr,
			Kind:           sk,
			Tags:           tags,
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
func (s *Server) Symbols(ctx context.Context, params *protocol.WorkspaceSymbolParams) (protocol.WorkspaceSymbolResult, error) {
	snap := s.snapshotForRequest(ctx)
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
			targetURI := snap.protoURI(tf)
			selRng := tf.mapper.OffsetRange(ws.SelectionSpan.Start, ws.SelectionSpan.End)
			wk := wsKey{targetURI, selRng.Start.Line, selRng.Start.Character, selRng.End.Line, selRng.End.Character}

			var containerPtr *string
			if ws.ContainerName != "" {
				c := string(ws.ContainerName)
				containerPtr = &c
			}
			var tags []protocol.SymbolTag
			if ws.Deprecated {
				tags = []protocol.SymbolTag{protocol.SymbolTagDeprecated}
			}
			sym := protocol.WorkspaceSymbol{
				BaseSymbolInformation: protocol.BaseSymbolInformation{
					Name:          ws.Name,
					Kind:          compileSymbolKindToLSP(ws.Kind),
					Tags:          tags,
					ContainerName: containerPtr,
				},
				Location: &protocol.Location{
					URI:   targetURI,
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

// DocumentHighlight serves single-file `read`/`write` symbol, package, and import highlights
// for `.proto` buffers (`REQ-editor-navigation`).
func (s *Server) DocumentHighlight(ctx context.Context, params *protocol.DocumentHighlightParams) ([]protocol.DocumentHighlight, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	raw, hasRaw := s.currentBytesForURI(snap, cu)

	var wsSnap *workspace.Snapshot
	var impPath string
	var mapper *protocol.Mapper
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil && (!hasRaw || bytes.Equal(f.text, raw)) {
		wsSnap = pctx.wsSnap
		impPath = f.importPath
		mapper = f.mapper
	} else if hasRaw && strings.HasSuffix(string(cu), ".proto") {
		wsSnap, impPath = s.ephemeralSnapshot(raw)
		mapper = protocol.NewMapper(raw, snap.enc)
	}
	if wsSnap == nil || mapper == nil {
		return nil, nil
	}
	offset := mapper.PositionOffset(params.Position)
	hls, err := wsSnap.DocumentHighlights(impPath, offset)
	if err != nil || len(hls) == 0 {
		return nil, nil
	}
	out := make([]protocol.DocumentHighlight, 0, len(hls))
	for _, h := range hls {
		kind := protocol.DocumentHighlightKindText
		switch h.Kind {
		case workspace.HighlightWrite:
			kind = protocol.DocumentHighlightKindWrite
		case workspace.HighlightRead:
			kind = protocol.DocumentHighlightKindRead
		}
		out = append(out, protocol.DocumentHighlight{
			Range: mapper.OffsetRange(h.Span.Start, h.Span.End),
			Kind:  kind,
		})
	}
	return out, nil
}

// SelectionRange computes strictly expanding inner-to-outer syntactic selection ranges
// for `.proto` buffers (`REQ-editor-intelligence`).
func (s *Server) SelectionRange(ctx context.Context, params *protocol.SelectionRangeParams) ([]protocol.SelectionRange, error) {
	if params == nil || len(params.Positions) == 0 {
		return []protocol.SelectionRange{}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	raw, ok := s.currentBytesForURI(snap, cu)
	if !ok || !strings.HasSuffix(string(cu), ".proto") {
		return []protocol.SelectionRange{}, nil
	}
	mapper := protocol.NewMapper(raw, snap.enc)
	offsets := make([]int, len(params.Positions))
	for i, pos := range params.Positions {
		offsets[i] = mapper.PositionOffset(pos)
	}

	var chains [][]span.Span
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil && bytes.Equal(f.text, raw) {
		if res, err := pctx.wsSnap.SelectionRanges(f.importPath, offsets); err == nil {
			chains = res
		}
	}
	if chains == nil {
		chains = workspace.SelectionRangesFromTree(parseProtoLenient(string(cu), raw), offsets)
	}

	out := make([]protocol.SelectionRange, len(params.Positions))
	for i, chain := range chains {
		if len(chain) == 0 {
			pos := params.Positions[i]
			out[i] = protocol.SelectionRange{Range: protocol.Range{Start: pos, End: pos}}
			continue
		}
		var parent *protocol.SelectionRange
		for j := len(chain) - 1; j >= 0; j-- {
			rng := mapper.OffsetRange(chain[j].Start, chain[j].End)
			if parent != nil && parent.Range == rng {
				continue
			}
			cur := &protocol.SelectionRange{
				Range:  rng,
				Parent: parent,
			}
			parent = cur
		}
		if parent != nil {
			out[i] = *parent
		}
	}
	return out, nil
}
