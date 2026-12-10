package lsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-yaml/ast"
	"github.com/greatliontech/lsp/jsonrpc2"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/workspace"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/dep"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

func parseProtoLenient(name string, raw []byte) *syntax.Tree {
	return syntax.Parse(raw, syntax.Options{
		File: name,
	})
}

func (s *Server) resolveCompilingFileForRefactor(snap *Snapshot, docURI uri.URI) (*protoContext, *protoFile, error) {
	cu := uri.Canonicalize(string(docURI))
	if s.isReadOnlyURI(cu) || !s.isOwnedAcrossWorkspace(cu) {
		if s.isReadOnlyURI(cu) {
			return nil, nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbols in read-only external dependencies, replacements, or well-known types")
		}
		for _, cs := range s.snapshotContexts() {
			pctx := cs.latest
			if pctx == nil {
				pctx = cs.current
			}
			if pctx == nil {
				pctx = cs.lastCompiling
			}
			if pctx != nil {
				if f := pctx.fileForURI(cu); f != nil && (!f.editable || f.isWKT) {
					return nil, nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbols in read-only external dependencies, replacements, or well-known types")
				}
			}
		}
	}

	for _, cs := range s.snapshotContexts() {
		if cs.latest != nil {
			if f := cs.latest.fileForURI(cu); f != nil && f.owned && f.editable && !f.isWKT && s.isUnmodifiedInSnapshot(snap, f) {
				return cs.latest, f, nil
			}
		}
	}
	return nil, nil, jsonrpc2.NewError(jsonrpc2.InvalidRequest, "cannot rename while workspace schema has compilation errors")
}

func (s *Server) snapshotContexts() []*contextState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*contextState, 0, len(s.contexts))
	for _, k := range slices.Sorted(maps.Keys(s.contexts)) {
		out = append(out, s.contexts[k])
	}
	return out
}

func (s *Server) isOwnedAcrossWorkspace(u uri.URI) bool {
	if s.isReadOnlyURI(u) {
		return false
	}
	ctxStates := s.snapshotContexts()
	for _, cs := range ctxStates {
		pctx := cs.latest
		if pctx == nil {
			pctx = cs.current
		}
		if pctx != nil {
			if f := pctx.fileForURI(u); f != nil {
				return f.editable && !f.isWKT
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.lastCompiling != nil {
			if f := cs.lastCompiling.fileForURI(u); f != nil {
				return f.editable && !f.isWKT
			}
		}
	}
	return false
}

func (s *Server) allCompilingContexts() ([]*protoContext, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*protoContext
	for _, k := range slices.Sorted(maps.Keys(s.contexts)) {
		cs := s.contexts[k]
		if cs.latest == nil || cs.latest.wsSnap == nil {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidRequest, "cannot perform cross-file rename while a workspace context has compilation errors")
		}
		out = append(out, cs.latest)
	}
	return out, nil
}

// PrepareRename validates whether the symbol or package at `params.Position` can be safely renamed
// across owned workspace modules (`REQ-editor-refactoring-and-actions`).
func (s *Server) PrepareRename(ctx context.Context, params *protocol.PrepareRenameParams) (protocol.PrepareRenameResult, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.snapshotForRequest(ctx)
	pctx, f, err := s.resolveCompilingFileForRefactor(snap, params.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	offset := f.mapper.PositionOffset(params.Position)
	target, err := pctx.wsSnap.PrepareRename(f.importPath, offset)
	if err != nil {
		return nil, mapWorkspaceRenameError(err)
	}

	contexts, err := s.allCompilingContexts()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(contexts, pctx) {
		contexts = append([]*protoContext{pctx}, contexts...)
	}

	checkRefsOwnedAndClean := func(cctx *protoContext, refs []workspace.Location) error {
		for _, r := range refs {
			tf := cctx.byImport[r.File]
			if tf == nil || tf.isWKT || !s.isOwnedAcrossWorkspace(tf.uri) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("cannot rename because read-only dependency %s references it", r.File))
			}
			if !s.isUnmodifiedInSnapshot(snap, tf) {
				return jsonrpc2.NewError(jsonrpc2.InvalidRequest, "cannot rename while workspace files have unsaved concurrent edits")
			}
		}
		return nil
	}

	switch target.Kind {
	case workspace.TargetPackage:
		for _, cctx := range contexts {
			if cctx == nil || cctx.wsSnap == nil {
				continue
			}
			if cctx != pctx {
				candOrigin := cctx.sameFile(f)
				if (candOrigin == nil || candOrigin.sha256 != f.sha256) && !contextsSharePackageDecl(pctx, cctx, target.PackageName) {
					continue
				}
				if cErr := cctx.wsSnap.CheckRenamePackage(target.PackageName); cErr != nil {
					return nil, mapWorkspaceRenameError(cErr)
				}
			}
			refs, rErr := cctx.wsSnap.ReferencesToPackage(target.PackageName, true)
			if rErr != nil {
				return nil, mapWorkspaceRenameError(rErr)
			}
			if oErr := checkRefsOwnedAndClean(cctx, refs); oErr != nil {
				return nil, oErr
			}
		}

	case workspace.TargetSymbolDecl, workspace.TargetSymbolRef:
		if target.Symbol == nil || target.Symbol.IsWKT || target.Symbol.IsReadOnly {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
		}
		defF := pctx.byImport[target.Symbol.File]
		if defF == nil || defF.isWKT || !s.isOwnedAcrossWorkspace(defF.uri) {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
		}
		for _, cctx := range contexts {
			if cctx == nil || cctx.wsSnap == nil {
				continue
			}
			if cctx != pctx {
				candDef := cctx.sameFile(defF)
				if candDef == nil || candDef.sha256 != defF.sha256 {
					continue
				}
				if cErr := cctx.wsSnap.CheckRenameSymbol(target.Symbol.FullName); cErr != nil {
					return nil, mapWorkspaceRenameError(cErr)
				}
			}
			refs, rErr := cctx.wsSnap.ReferencesToSymbol(target.Symbol.FullName, true)
			if rErr != nil {
				return nil, mapWorkspaceRenameError(rErr)
			}
			if oErr := checkRefsOwnedAndClean(cctx, refs); oErr != nil {
				return nil, oErr
			}
		}
	}

	return &protocol.PrepareRenamePlaceholder{
		Range:       f.mapper.OffsetRange(target.Span.Start, target.Span.End),
		Placeholder: target.Placeholder,
	}, nil
}

// Rename performs safe cross-file symbol and package renames across owned workspace modules,
// updating qualified and unqualified type references while refusing read-only dependencies/WKTs
// or declaration collisions (`REQ-editor-refactoring-and-actions`).
func (s *Server) Rename(ctx context.Context, params *protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.snapshotForRequest(ctx)
	pctx, f, err := s.resolveCompilingFileForRefactor(snap, params.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	offset := f.mapper.PositionOffset(params.Position)
	loc, err := pctx.wsSnap.Locate(f.importPath, offset)
	if err != nil || loc == nil || loc.Kind == workspace.TargetNone {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "no renameable symbol at cursor")
	}
	if loc.Kind == workspace.TargetImport {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "symbol at cursor cannot be renamed")
	}
	if loc.Kind == workspace.TargetSymbolDecl || loc.Kind == workspace.TargetSymbolRef {
		if loc.Symbol == nil || loc.Symbol.IsWKT || loc.Symbol.IsReadOnly {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
		}
		defF := pctx.byImport[loc.Symbol.File]
		if defF == nil || defF.isWKT || !s.isOwnedAcrossWorkspace(defF.uri) {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
		}
	}

	contexts, err := s.allCompilingContexts()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(contexts, pctx) {
		contexts = append([]*protoContext{pctx}, contexts...)
	}

	newName := strings.TrimSpace(params.NewName)
	changes, err := s.planCrossContextRename(snap, contexts, pctx, f, loc, offset, newName)
	if err != nil {
		return nil, err
	}
	if err := validateWorkspaceEdits(snap, changes); err != nil {
		return nil, err
	}
	return &protocol.WorkspaceEdit{Changes: changes}, nil
}

func (s *Server) planCrossContextRename(
	snap *Snapshot,
	contexts []*protoContext,
	primaryCtx *protoContext,
	originFile *protoFile,
	loc *workspace.CursorTarget,
	offset int,
	newName string,
) (map[uri.URI][]protocol.TextEdit, error) {
	type editKey struct {
		u  uri.URI
		sb int
		eb int
	}
	seen := make(map[editKey]string)
	changes := make(map[uri.URI][]protocol.TextEdit)

	mergePlan := func(cctx *protoContext, plan *workspace.RenamePlan) error {
		if plan == nil {
			return nil
		}
		for _, impPath := range slices.Sorted(maps.Keys(plan.Changes)) {
			edits := plan.Changes[impPath]
			if len(edits) == 0 {
				continue
			}
			tf := cctx.byImport[impPath]
			if tf == nil || tf.isWKT || !s.isOwnedAcrossWorkspace(tf.uri) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("cannot rename because read-only dependency %s references it", impPath))
			}
			if !s.isUnmodifiedInSnapshot(snap, tf) {
				return jsonrpc2.NewError(jsonrpc2.InvalidRequest, "cannot rename while workspace files have unsaved concurrent edits")
			}
			targetURI := snap.protoURI(tf)
			for _, ed := range edits {
				ek := editKey{u: targetURI, sb: ed.Span.Start, eb: ed.Span.End}
				if prevText, exists := seen[ek]; exists {
					if prevText != ed.NewText {
						return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("conflicting cross-context rename edits in %s", targetURI))
					}
					continue
				}
				seen[ek] = ed.NewText
				changes[targetURI] = append(changes[targetURI], protocol.TextEdit{
					Range:   tf.mapper.OffsetRange(ed.Span.Start, ed.Span.End),
					NewText: ed.NewText,
				})
			}
		}
		return nil
	}

	primaryPlan, err := primaryCtx.wsSnap.Rename(originFile.importPath, offset, newName)
	if err != nil {
		return nil, mapWorkspaceRenameError(err)
	}
	if err := mergePlan(primaryCtx, primaryPlan); err != nil {
		return nil, err
	}

	var defFile *protoFile
	if (loc.Kind == workspace.TargetSymbolDecl || loc.Kind == workspace.TargetSymbolRef) && loc.Symbol != nil {
		defFile = primaryCtx.byImport[loc.Symbol.File]
	}

	for _, candCtx := range contexts {
		if candCtx == nil || candCtx == primaryCtx || candCtx.wsSnap == nil {
			continue
		}
		switch loc.Kind {
		case workspace.TargetPackage:
			candOrigin := candCtx.sameFile(originFile)
			if (candOrigin != nil && candOrigin.sha256 == originFile.sha256) || contextsSharePackageDecl(primaryCtx, candCtx, loc.PackageName) {
				candPlan, cErr := candCtx.wsSnap.RenamePackage(loc.PackageName, newName)
				if cErr != nil {
					return nil, mapWorkspaceRenameError(cErr)
				}
				if mErr := mergePlan(candCtx, candPlan); mErr != nil {
					return nil, mErr
				}
			}

		case workspace.TargetSymbolDecl, workspace.TargetSymbolRef:
			if defFile == nil || loc.Symbol == nil {
				continue
			}
			if candDef := candCtx.sameFile(defFile); candDef != nil && candDef.sha256 == defFile.sha256 {
				candPlan, cErr := candCtx.wsSnap.RenameSymbol(loc.Symbol.FullName, newName)
				if cErr != nil {
					return nil, mapWorkspaceRenameError(cErr)
				}
				if mErr := mergePlan(candCtx, candPlan); mErr != nil {
					return nil, mErr
				}
			}
		}
	}

	return changes, nil
}

func mapWorkspaceRenameError(err error) error {
	if err == nil {
		return nil
	}
	return jsonrpc2.NewError(jsonrpc2.InvalidParams, err.Error())
}

func mustLSPAny(v any) protocol.LSPAny {
	b, _ := protocol.Marshal(v)
	return protocol.LSPAny(b)
}

func decodeLSPAnyString(v protocol.LSPAny) (string, bool) {
	var s string
	if err := protocol.Unmarshal(v, &s); err != nil {
		return "", false
	}
	return s, true
}

func validateWorkspaceEdits(snap *Snapshot, changes map[uri.URI][]protocol.TextEdit) error {
	for u, edits := range changes {
		absPath, ok := uriToFilePath(u)
		if !ok {
			continue
		}
		raw, exists, err := snap.ReadBytes(absPath)
		if err != nil || !exists {
			continue
		}
		edited, err := protocol.ApplyTextEdits(raw, edits, snap.enc)
		if err != nil {
			return jsonrpc2.NewError(jsonrpc2.InternalError, fmt.Sprintf("conflicting rename edits in %s: %v", u, err))
		}
		if strings.HasSuffix(absPath, ".proto") {
			tr := syntax.Parse(edited, syntax.Options{File: filepath.Base(absPath)})
			for _, d := range tr.Diagnostics() {
				if d.Severity == diag.SeverityError {
					return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("rename would produce invalid Protobuf syntax in %s: %s", filepath.Base(absPath), d.Message))
				}
			}
		}
	}
	return nil
}

// CodeAction serves `textDocument/codeAction` (`REQ-editor-refactoring-and-actions`):
//  1. Deterministic rule `fix` edits
//  2. `// pb:ignore <RULE>` insertion (when `disallow_comment_ignores` is false)
//  3. Unused-import removal
//  4. Next available field-number assignment
//  5. `pb dep tidy` / `pb dep download` invocation on `unpinned` diagnostics
func (s *Server) CodeAction(ctx context.Context, params *protocol.CodeActionParams) ([]protocol.CommandOrCodeAction, error) {
	if params == nil {
		return []protocol.CommandOrCodeAction{}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	readOnly := s.isReadOnlyURI(cu)
	raw, hasRaw := s.currentBytesForURI(snap, cu)

	var mapper *protocol.Mapper
	if hasRaw {
		mapper = protocol.NewMapper(raw, snap.enc)
	}

	s.mu.Lock()
	storedFixes := slices.Clone(s.diagFixes[cu])
	if len(storedFixes) == 0 {
		if absPath, okPath := uriToFilePath(cu); okPath {
			storedFixes = slices.Clone(s.diagFixes[snap.fileURI(absPath)])
			if len(storedFixes) == 0 {
				for _, k := range slices.SortedFunc(maps.Keys(s.diagFixes), func(a, b uri.URI) int {
					return strings.Compare(string(a), string(b))
				}) {
					if kAbs, okK := uriToFilePath(k); okK && kAbs == absPath {
						storedFixes = slices.Clone(s.diagFixes[k])
						break
					}
				}
			}
		}
	}
	s.mu.Unlock()

	var actions []protocol.CommandOrCodeAction
	qfKind := protocol.CodeActionKindQuickFix
	refactorKind := protocol.CodeActionKindRefactorRewrite
	orgImportsKind := protocol.CodeActionKindSourceOrganizeImports

	allowsKind := func(k protocol.CodeActionKind) bool {
		if len(params.Context.Only) == 0 {
			return true
		}
		for _, wanted := range params.Context.Only {
			if k == wanted || strings.HasPrefix(string(k), string(wanted)+".") {
				return true
			}
		}
		return false
	}

	addedUnpinned := false
	for _, pd := range storedFixes {
		if !rangesOverlap(pd.diag.Range, params.Range) {
			continue
		}

		// (5) `unpinned` -> `pb dep tidy` / `pb dep download` command actions.
		if pd.rule == "unpinned" && allowsKind(qfKind) && !addedUnpinned {
			addedUnpinned = true
			var args []protocol.LSPAny
			if pd.projectRoot != "" {
				args = []protocol.LSPAny{mustLSPAny(pd.projectRoot)}
			}
			actions = append(actions,
				&protocol.CodeAction{
					Title:       "Run pb dep tidy",
					Kind:        &qfKind,
					IsPreferred: boolPtr(true),
					Diagnostics: []protocol.Diagnostic{pd.diag},
					Command: protocol.Command{
						Title:     "Run pb dep tidy",
						Command:   "pb.dep.tidy",
						Arguments: args,
					},
				},
				&protocol.CodeAction{
					Title:       "Run pb dep download",
					Kind:        &qfKind,
					Diagnostics: []protocol.Diagnostic{pd.diag},
					Command: protocol.Command{
						Title:     "Run pb dep download",
						Command:   "pb.dep.download",
						Arguments: args,
					},
				},
			)
			continue
		}

		if readOnly || !hasRaw || mapper == nil {
			continue
		}

		// (1) Deterministic rule `fix` edit(s), including multi-file `target: package` quick-fixes.
		if len(pd.fixes) > 0 && allowsKind(qfKind) {
			changes := make(map[uri.URI][]protocol.TextEdit, len(pd.fixes))
			validAll := true
			absC, okC := uriToFilePath(cu)
			for _, pfe := range pd.fixes {
				eu := uri.Canonicalize(string(pfe.uri))
				if absE, okE := uriToFilePath(eu); okE {
					if okC && absE == absC {
						eu = cu
					} else {
						eu = snap.fileURI(absE)
					}
				}
				if eu == "" || s.isReadOnlyURI(eu) {
					validAll = false
					break
				}
				eRaw, eMapper := raw, mapper
				if eu != cu {
					var okRaw bool
					eRaw, okRaw = s.currentBytesForURI(snap, eu)
					if !okRaw {
						validAll = false
						break
					}
					eMapper = protocol.NewMapper(eRaw, snap.enc)
				}
				if pfe.edit.StartByte < 0 || pfe.edit.EndByte < pfe.edit.StartByte || pfe.edit.EndByte > len(eRaw) {
					validAll = false
					break
				}
				changes[eu] = append(changes[eu], protocol.TextEdit{
					Range:   eMapper.OffsetRange(pfe.edit.StartByte, pfe.edit.EndByte),
					NewText: pfe.edit.NewText,
				})
			}
			if validAll && len(changes) > 0 {
				actions = append(actions, &protocol.CodeAction{
					Title:       fmt.Sprintf("Fix %s", pd.rule),
					Kind:        &qfKind,
					IsPreferred: boolPtr(true),
					Diagnostics: []protocol.Diagnostic{pd.diag},
					Edit: &protocol.WorkspaceEdit{
						Changes: changes,
					},
				})
			}
		}

		// (2) `// pb:ignore <RULE>` insertion (only for located owned findings when comment ignores are allowed).
		if pd.rule != "" && pd.canCommentIgnore && strings.HasSuffix(string(cu), ".proto") && allowsKind(qfKind) {
			igEdit := buildIgnoreCommentEdit(raw, mapper, pd.diag.Range.Start.Line, pd.rule)
			actions = append(actions, &protocol.CodeAction{
				Title:       fmt.Sprintf("Suppress %s with // pb:ignore", pd.rule),
				Kind:        &qfKind,
				Diagnostics: []protocol.Diagnostic{pd.diag},
				Edit: &protocol.WorkspaceEdit{
					Changes: map[uri.URI][]protocol.TextEdit{
						cu: {igEdit},
					},
				},
			})
		}
	}

	// Also honor client-passed `unpinned` diagnostics if `storedFixes` hadn't matched yet.
	if !addedUnpinned && allowsKind(qfKind) {
		for _, cd := range params.Context.Diagnostics {
			if fmt.Sprint(cd.Code) == "unpinned" {
				var args []protocol.LSPAny
				if absPath, ok := uriToFilePath(cu); ok {
					args = []protocol.LSPAny{mustLSPAny(filepath.Dir(absPath))}
				}
				actions = append(actions,
					&protocol.CodeAction{
						Title:       "Run pb dep tidy",
						Kind:        &qfKind,
						IsPreferred: boolPtr(true),
						Diagnostics: []protocol.Diagnostic{cd},
						Command: protocol.Command{
							Title:     "Run pb dep tidy",
							Command:   "pb.dep.tidy",
							Arguments: args,
						},
					},
					&protocol.CodeAction{
						Title:       "Run pb dep download",
						Kind:        &qfKind,
						Diagnostics: []protocol.Diagnostic{cd},
						Command: protocol.Command{
							Title:     "Run pb dep download",
							Command:   "pb.dep.download",
							Arguments: args,
						},
					},
				)
				break
			}
		}
	}

	if readOnly || !hasRaw || mapper == nil || !strings.HasSuffix(string(cu), ".proto") {
		return actions, nil
	}

	// (3a) Missing-import QuickFix (`Import "<path>"`) on unresolved `.proto` references (`REQ-editor-refactoring-and-actions`).
	if allowsKind(qfKind) {
		actions = append(actions, s.computeSuggestedImportActions(snap, cu, raw, mapper, params.Range, storedFixes, qfKind)...)
	}

	// (3) Unused-import removal (`REQ-editor-refactoring-and-actions`).
	unusedEdits, unusedByLine := s.findUnusedImportEdits(snap, cu, raw, mapper)
	if len(unusedEdits) > 0 {
		if allowsKind(qfKind) {
			for _, u := range unusedByLine {
				if rangesOverlap(u.stmtRange, params.Range) {
					actions = append(actions, &protocol.CodeAction{
						Title:       fmt.Sprintf("Remove unused import %q", u.importPath),
						Kind:        &qfKind,
						IsPreferred: boolPtr(true),
						Edit: &protocol.WorkspaceEdit{
							Changes: map[uri.URI][]protocol.TextEdit{
								cu: {u.deleteEdit},
							},
						},
					})
				}
			}
		}
		if allowsKind(orgImportsKind) {
			actions = append(actions, &protocol.CodeAction{
				Title: "Remove unused imports",
				Kind:  &orgImportsKind,
				Edit: &protocol.WorkspaceEdit{
					Changes: map[uri.URI][]protocol.TextEdit{
						cu: unusedEdits,
					},
				},
			})
		}
	}

	// (4) Next available field-number assignment (`REQ-editor-refactoring-and-actions`).
	if allowsKind(qfKind) || allowsKind(refactorKind) {
		if fnAction := s.computeNextFieldNumberAction(snap, cu, raw, mapper, params.Range, qfKind, refactorKind, allowsKind); fnAction != nil {
			actions = append(actions, fnAction)
		}
	}

	return actions, nil
}

func rangesOverlap(a, b protocol.Range) bool {
	if a.End.Line < b.Start.Line || (a.End.Line == b.Start.Line && a.End.Character < b.Start.Character) {
		return false
	}
	if b.End.Line < a.Start.Line || (b.End.Line == a.Start.Line && b.End.Character < a.Start.Character) {
		return false
	}
	return true
}

func buildIgnoreCommentEdit(raw []byte, mapper *protocol.Mapper, targetLine uint32, ruleID string) protocol.TextEdit {
	lineStartB := mapper.PositionOffset(protocol.Position{Line: targetLine, Character: 0})
	indentEnd := lineStartB
	for indentEnd < len(raw) && (raw[indentEnd] == ' ' || raw[indentEnd] == '\t') {
		indentEnd++
	}
	indent := string(raw[lineStartB:indentEnd])
	nl := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		nl = "\r\n"
	}
	insertPos := mapper.OffsetPosition(lineStartB)
	return protocol.TextEdit{
		Range:   protocol.Range{Start: insertPos, End: insertPos},
		NewText: fmt.Sprintf("%s// pb:ignore %s%s", indent, ruleID, nl),
	}
}

type unusedImportEdit struct {
	importPath string
	stmtRange  protocol.Range
	deleteEdit protocol.TextEdit
}

func (s *Server) findUnusedImportEdits(snap *Snapshot, cu uri.URI, raw []byte, mapper *protocol.Mapper) ([]protocol.TextEdit, []unusedImportEdit) {
	pctx, f := s.resolveFileContext(snap, cu)
	if pctx == nil || pctx.wsSnap == nil || f == nil || !s.isUnmodifiedInSnapshot(snap, f) {
		return nil, nil
	}
	unused, err := pctx.wsSnap.UnusedImports(f.importPath)
	if err != nil || len(unused) == 0 {
		return nil, nil
	}

	var allDeletes []protocol.TextEdit
	var perImport []unusedImportEdit
	for _, u := range unused {
		if u.Span.End <= u.Span.Start {
			continue
		}
		sB, eB := fullLineDeleteBounds(raw, u.Span.Start, u.Span.End)
		delEdit := protocol.TextEdit{
			Range:   mapper.OffsetRange(sB, eB),
			NewText: "",
		}
		stmtRng := mapper.OffsetRange(u.Span.Start, u.Span.End)
		allDeletes = append(allDeletes, delEdit)
		perImport = append(perImport, unusedImportEdit{
			importPath: u.ImportPath,
			stmtRange:  stmtRng,
			deleteEdit: delEdit,
		})
	}
	return allDeletes, perImport
}

func fullLineDeleteBounds(raw []byte, startB, endB int) (int, int) {
	ls := startB
	for ls > 0 && raw[ls-1] != '\n' && raw[ls-1] != '\r' {
		ls--
	}
	le := endB
	for le < len(raw) && raw[le] != '\n' && raw[le] != '\r' {
		le++
	}
	if le < len(raw) && raw[le] == '\r' {
		le++
	}
	if le < len(raw) && raw[le] == '\n' {
		le++
	}
	return ls, le
}

func (s *Server) computeSuggestedImportActions(
	snap *Snapshot,
	cu uri.URI,
	raw []byte,
	mapper *protocol.Mapper,
	reqRange protocol.Range,
	storedFixes []publishedDiagnostic,
	qfKind protocol.CodeActionKind,
) []protocol.CommandOrCodeAction {
	pctx, f := s.resolveFileContext(snap, cu)
	if pctx == nil || pctx.wsSnap == nil || f == nil || !f.editable || f.isWKT {
		return nil
	}

	type importProbe struct {
		startOff int
		endOff   int
		diags    []protocol.Diagnostic
	}
	var probes []importProbe
	for _, pd := range storedFixes {
		if pd.rule == "" && pd.diag.Severity == protocol.DiagnosticSeverityError && rangesOverlap(pd.diag.Range, reqRange) {
			probes = append(probes, importProbe{
				startOff: mapper.PositionOffset(pd.diag.Range.Start),
				endOff:   mapper.PositionOffset(pd.diag.Range.End),
				diags:    []protocol.Diagnostic{pd.diag},
			})
		}
	}
	probes = append(probes, importProbe{
		startOff: mapper.PositionOffset(reqRange.Start),
		endOff:   mapper.PositionOffset(reqRange.End),
	})

	suggestAtProbe := func(pr importProbe) []string {
		if suggested, err := pctx.wsSnap.SuggestedImports(f.importPath, pr.startOff); err == nil && len(suggested) > 0 {
			return suggested
		}
		scanEnd := min(max(pr.startOff, pr.endOff), len(raw))
		if scanEnd == pr.startOff && pr.startOff < len(raw) && (raw[pr.startOff] == '(' || raw[pr.startOff] == '[') {
			scanEnd = pr.startOff + 1
		}
		var combined []string
		for i := max(0, pr.startOff); i < scanEnd; i++ {
			if raw[i] == '(' || raw[i] == '[' {
				if sub, err := pctx.wsSnap.SuggestedImports(f.importPath, i+1); err == nil && len(sub) > 0 {
					combined = append(combined, sub...)
				}
			}
		}
		slices.Sort(combined)
		return slices.Compact(combined)
	}

	seenImp := make(map[string]bool)
	var out []protocol.CommandOrCodeAction
	for _, pr := range probes {
		suggested := suggestAtProbe(pr)
		if len(suggested) == 0 {
			continue
		}
		for _, impPath := range suggested {
			if seenImp[impPath] {
				continue
			}
			edits, ok := buildAutoImportTextEdit(raw, mapper, impPath, nil)
			if !ok || len(edits) == 0 {
				continue
			}
			seenImp[impPath] = true
			preferred := len(suggested) == 1 && len(pr.diags) > 0
			out = append(out, &protocol.CodeAction{
				Title:       fmt.Sprintf("Import %q", impPath),
				Kind:        &qfKind,
				IsPreferred: boolPtr(preferred),
				Diagnostics: pr.diags,
				Edit: &protocol.WorkspaceEdit{
					Changes: map[uri.URI][]protocol.TextEdit{
						cu: edits,
					},
				},
			})
		}
	}
	return out
}

func (s *Server) computeNextFieldNumberAction(
	snap *Snapshot,
	cu uri.URI,
	raw []byte,
	mapper *protocol.Mapper,
	reqRange protocol.Range,
	qfKind, refactorKind protocol.CodeActionKind,
	allowsKind func(protocol.CodeActionKind) bool,
) *protocol.CodeAction {
	cursorOffset := mapper.PositionOffset(reqRange.Start)
	var sug workspace.FieldNumberSuggestion
	var ok bool
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		var err error
		sug, ok, err = pctx.wsSnap.SuggestFieldNumber(f.importPath, cursorOffset)
		if err != nil {
			ok = false
		}
	} else {
		sug, ok = workspace.SuggestFieldNumberInSource(string(cu), raw, cursorOffset)
	}
	if !ok {
		return nil
	}
	isUntagged := strings.HasPrefix(sug.Edit.NewText, " = ")
	chosenKind := refactorKind
	if isUntagged {
		if !allowsKind(qfKind) {
			return nil
		}
		chosenKind = qfKind
	} else if sug.NeedsQuickFix && allowsKind(qfKind) {
		chosenKind = qfKind
	}
	if !allowsKind(chosenKind) {
		return nil
	}
	return &protocol.CodeAction{
		Title:       fmt.Sprintf("Assign next available field number (%d)", sug.Number),
		Kind:        &chosenKind,
		IsPreferred: boolPtr(sug.NeedsQuickFix),
		Edit: &protocol.WorkspaceEdit{
			Changes: map[uri.URI][]protocol.TextEdit{
				cu: {{
					Range:   mapper.OffsetRange(sug.Edit.Span.Start, sug.Edit.Span.End),
					NewText: sug.Edit.NewText,
				}},
			},
		},
	}
}

// CodeLens serves `pb test` lenses on `*.rules.yaml`, `*_test.proto`, and `*.test.yaml` files (`REQ-editor-refactoring-and-actions`).
func (s *Server) CodeLens(ctx context.Context, params *protocol.CodeLensParams) ([]protocol.CodeLens, error) {
	if params == nil {
		return []protocol.CodeLens{}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	if s.isReadOnlyURI(cu) {
		return []protocol.CodeLens{}, nil
	}
	uStr := string(cu)
	isRulesFile := strings.HasSuffix(uStr, ".rules.yaml")
	isFixtureFile := strings.HasSuffix(uStr, "_test.proto") || strings.HasSuffix(uStr, ".test.yaml")
	if !isRulesFile && !isFixtureFile {
		return []protocol.CodeLens{}, nil
	}
	raw, ok := s.currentBytesForURI(snap, cu)
	if !ok {
		return []protocol.CodeLens{}, nil
	}

	if isFixtureFile {
		return []protocol.CodeLens{{
			Range: protocol.Range{},
			Command: protocol.Command{
				Title:     "Run rule fixture",
				Command:   "pb.test",
				Arguments: []protocol.LSPAny{mustLSPAny(uStr)},
			},
		}}, nil
	}

	var lenses []protocol.CodeLens
	// File-level suite lens at top of file.
	lenses = append(lenses, protocol.CodeLens{
		Range: protocol.Range{},
		Command: protocol.Command{
			Title:     "Run rule tests",
			Command:   "pb.test",
			Arguments: []protocol.LSPAny{mustLSPAny(uStr)},
		},
	})

	if rf, doc, err := config.ParseRuleFileWithDoc(raw); err == nil {
		idRanges := findRuleIDLineRanges(raw, doc, snap.enc)
		for _, r := range rf.Rules {
			rng, ok := idRanges[r.ID]
			if !ok {
				rng = protocol.Range{}
			}
			lenses = append(lenses, protocol.CodeLens{
				Range: rng,
				Command: protocol.Command{
					Title:     fmt.Sprintf("Run test %s", r.ID),
					Command:   "pb.test.rule",
					Arguments: []protocol.LSPAny{mustLSPAny(uStr), mustLSPAny(r.ID)},
				},
			})
		}
	}
	return lenses, nil
}

// findRuleIDLineRanges locates each rule's `id:` entry via the strict YAML AST
// so rule IDs that are prefixes of other rule IDs (e.g. `FOO` vs `FOO_BAR`) or
// appear inside comments/CEL expressions never collide.
func findRuleIDLineRanges(raw []byte, doc *ast.MappingNode, enc protocol.PositionEncodingKind) map[string]protocol.Range {
	out := make(map[string]protocol.Range)
	if doc == nil {
		return out
	}
	hasBOM := bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	for _, top := range doc.Values {
		k, ok := config.TextScalar(top.Key, false)
		if !ok || k != "rules" {
			continue
		}
		seq, ok := top.Value.(*ast.SequenceNode)
		if !ok {
			continue
		}
		for _, item := range seq.Values {
			mp, ok := item.(*ast.MappingNode)
			if !ok {
				continue
			}
			for _, ev := range mp.Values {
				ek, ok := config.TextScalar(ev.Key, false)
				if !ok || ek != "id" {
					continue
				}
				idVal, ok := config.TextScalar(ev.Value, false)
				if !ok || idVal == "" {
					continue
				}
				if _, seen := out[idVal]; seen {
					continue
				}
				kTok := ev.Key.GetToken()
				if kTok == nil || kTok.Position == nil || kTok.Position.Line <= 0 {
					continue
				}
				kp := kTok.Position
				startCol := max(1, kp.Column)
				if hasBOM && kp.Line == 1 {
					startCol++
				}
				endCol := startCol + utf8.RuneCountInString("id")
				if vTok := ev.Value.GetToken(); vTok != nil && vTok.Position != nil && vTok.Position.Line == kp.Line && vTok.Position.Column > 0 {
					vCol := vTok.Position.Column
					if hasBOM && vTok.Position.Line == 1 {
						vCol++
					}
					firstLine, _, _ := strings.Cut(strings.TrimLeft(vTok.Origin, " \t"), "\n")
					if trimmed := strings.TrimRight(firstLine, " \t\r"); trimmed != "" {
						if vEnd := vCol + utf8.RuneCountInString(trimmed); vEnd > endCol {
							endCol = vEnd
						}
					}
				}
				out[idVal] = rangeFrom1BasedUTF32(raw, kp.Line, startCol, kp.Line, endCol, enc)
			}
		}
	}
	return out
}

// TestCommandResult is the structured payload returned by `workspace/executeCommand`
// for `"pb.test"` and `"pb.test.rule"` (`REQ-editor-refactoring-and-actions`).
type TestCommandResult struct {
	Passed int                    `json:"passed"`
	Failed int                    `json:"failed"`
	Cases  []check.TestCaseResult `json:"cases"`
}

// DepCommandResult is the structured payload returned by `workspace/executeCommand`
// for `"pb.dep.tidy"` and `"pb.dep.download"` (`REQ-editor-refactoring-and-actions`).
type DepCommandResult struct {
	Modules  int `json:"modules"`
	Rulesets int `json:"rulesets"`
	Plugins  int `json:"plugins"`
}

// ExecuteCommand executes `"pb.test"` and `"pb.test.rule"` read-only over the active
// snapshot overlay without mutating disk, plus explicit user-invoked `"pb.dep.tidy"`
// and `"pb.dep.download"` dependency reconciliation (`REQ-editor-refactoring-and-actions`).
func (s *Server) ExecuteCommand(ctx context.Context, params *protocol.ExecuteCommandParams) (protocol.LSPAny, error) {
	if params == nil {
		return nil, jsonrpc2.ErrInvalidParams
	}
	switch params.Command {
	case "pb.dep.tidy", "pb.dep.download":
		snap := s.snapshotForRequest(ctx)
		workDir := ""
		if len(params.Arguments) >= 1 {
			rawArg, ok := decodeLSPAnyString(params.Arguments[0])
			if !ok || strings.TrimSpace(rawArg) == "" {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "project directory argument must be a non-empty string")
			}
			if strings.HasPrefix(rawArg, "file://") {
				p, okP := uriToFilePath(uri.URI(rawArg))
				if !okP {
					return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("invalid file URI %q", rawArg))
				}
				workDir = p
			} else {
				workDir = canonicalDirPath(rawArg)
			}
			if info, stErr := os.Stat(workDir); stErr == nil && !info.IsDir() {
				workDir = filepath.Dir(workDir)
			}
		} else if len(snap.workspaceFolders) == 1 {
			workDir = snap.workspaceFolders[0]
		} else {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "missing project directory argument")
		}

		overlay, ovErr := snap.BuildOverlay()
		if ovErr != nil {
			return nil, jsonrpc2.NewError(jsonrpc2.InternalError, ovErr.Error())
		}
		layout, err := config.Discover(workDir)
		if err != nil {
			if dirtyPath, dirty := overlay.DiffersFromDiskUnder(workDir); dirty {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidRequest, fmt.Sprintf("cannot run %s with unsaved changes in %s; save all modified project files first", params.Command, filepath.Base(dirtyPath)))
			}
			return nil, jsonrpc2.NewError(jsonrpc2.InternalError, err.Error())
		}

		checkDirs := []string{layout.RootDir}
		var replacements map[string]mod.ResolvedReplace
		if layout.Mode == config.ModeWorkspace {
			for _, mm := range layout.Members {
				checkDirs = append(checkDirs, filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir)))
			}
			replacements, _ = mod.ComposeReplacements(layout.RootDir, layout.Work, layout.Members)
		} else {
			replacements, _ = mod.ComposeReplacements(layout.RootDir, nil, []config.MemberManifest{{UseDir: ".", Manifest: layout.RootManifest}})
		}
		for _, rep := range replacements {
			if rep.IsDir() && rep.AbsDir != "" {
				checkDirs = append(checkDirs, rep.AbsDir)
			}
		}
		for _, d := range checkDirs {
			if dirtyPath, dirty := overlay.DiffersFromDiskUnder(d); dirty {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidRequest, fmt.Sprintf("cannot run %s with unsaved changes in %s; save all modified project files first", params.Command, filepath.Base(dirtyPath)))
			}
		}

		lf, err := dep.TidyProject(ctx, dep.TidyOptions{
			WorkingDir:      workDir,
			CacheDir:        s.cacheDir,
			Cache:           s.modCache,
			ClientOptions:   s.opts.ClientOptions,
			MachineSettings: s.opts.MachineSettings,
			TrustedRoot:     s.opts.TrustedRoot,
			OCITransport:    s.opts.OCITransport,
			DownloadOnly:    params.Command == "pb.dep.download",
			Getenv:          s.getenv,
		})
		if err != nil {
			return nil, jsonrpc2.NewError(jsonrpc2.InternalError, err.Error())
		}

		clearPaths := []string{layout.LockPath}
		if layout.Mode == config.ModeWorkspace {
			clearPaths = append(clearPaths, filepath.Join(layout.RootDir, config.WorkFileName))
			for _, mm := range layout.Members {
				clearPaths = append(clearPaths, filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir), config.ManifestFileName))
			}
		} else {
			clearPaths = append(clearPaths, filepath.Join(layout.RootDir, config.ManifestFileName))
		}

		s.mu.Lock()
		for _, p := range clearPaths {
			if p == "" {
				continue
			}
			if _, stErr := os.Lstat(p); stErr == nil {
				if next, dErr := s.fsDelta.Without(p); dErr == nil {
					s.fsDelta = next
				}
			}
		}
		ready := s.initializedStarted
		s.mu.Unlock()

		if ready {
			s.triggerEvaluation()
		}

		var res DepCommandResult
		if lf != nil {
			res.Modules = len(lf.Modules)
			res.Rulesets = len(lf.Rulesets)
			res.Plugins = len(lf.Plugins)
		}
		return mustLSPAny(res), nil

	case "pb.test", "pb.test.rule":
		if len(params.Arguments) < 1 {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "missing rule file URI argument")
		}
		rawURI, ok := decodeLSPAnyString(params.Arguments[0])
		if !ok || rawURI == "" {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "rule file URI argument must be a non-empty string")
		}
		var ruleIDs []string
		if params.Command == "pb.test.rule" {
			if len(params.Arguments) < 2 {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "missing rule ID argument for pb.test.rule")
			}
			rid, okR := decodeLSPAnyString(params.Arguments[1])
			if !okR || rid == "" {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "rule ID argument must be a non-empty string")
			}
			ruleIDs = []string{rid}
		}

		absFile, okPath := uriToFilePath(uri.URI(rawURI))
		if !okPath {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("invalid file URI %q", rawURI))
		}
		snap := s.snapshotForRequest(ctx)
		overlay, err := snap.BuildOverlay()
		if err != nil {
			return nil, err
		}
		fileDir := filepath.Dir(absFile)
		workDir := fileDir
		var targets []string
		forceManifestFree := false

		switch {
		case strings.HasSuffix(absFile, "_test.proto") || strings.HasSuffix(absFile, ".test.yaml"):
			targets = []string{absFile}
		case strings.HasSuffix(absFile, ".rules.yaml"):
			targets = []string{fileDir}
			if params.Command == "pb.test" {
				if raw, exists, _, rErr := overlay.ReadRegularFile(absFile); rErr == nil && exists {
					if rf, pErr := config.ParseRuleFile(raw); pErr == nil && len(rf.Rules) > 0 {
						for _, r := range rf.Rules {
							ruleIDs = append(ruleIDs, r.ID)
						}
					}
				}
			}
		}

		// If `fileDir` sits inside a `pb.work` repository outside every `use` member (e.g. `<ws>/shared_rules`),
		// resolve `WorkingDir` to the `pb.work` root (or fall back to manifest-free if unreferenced) so discovery never fails.
		if layout, found, dErr := schema.DiscoverWithOverlay(fileDir, overlay); dErr != nil {
			if errors.Is(dErr, config.ErrDiscovery) {
				// Walk up to check for an enclosing `pb.work`.
				cur := fileDir
				for {
					parent := filepath.Dir(cur)
					if parent == cur {
						break
					}
					if _, hasW, _, wErr := overlay.ReadRegularFile(filepath.Join(parent, config.WorkFileName)); wErr == nil && hasW {
						workDir = parent
						break
					}
					cur = parent
				}
				if workDir == fileDir {
					forceManifestFree = true
				}
			}
		} else if found && layout.Mode == config.ModeWorkspace {
			workDir = layout.RootDir
		}

		cfgOverride, _, cfgDir, _, cfgErr := resolveSnapshotConfigOverride(snap.configPath, overlay)
		if cfgErr != nil {
			return nil, jsonrpc2.NewError(jsonrpc2.InternalError, cfgErr.Error())
		}

		summary, runErr := check.RunTests(ctx, check.TestOptions{
			WorkingDir:        workDir,
			IncludeDirs:       slices.Clone(snap.includeDirs),
			ForceManifestFree: forceManifestFree || len(snap.includeDirs) > 0,
			ConfigOverride:    cfgOverride,
			ConfigDir:         cfgDir,
			Targets:           targets,
			RuleIDs:           ruleIDs,
			Overlay:           overlay,
			Cache:             s.modCache,
			TrustedRoot:       s.trustedRoot,
			OfflineOnly:       true,
			Getenv:            s.getenv,
		})
		if runErr != nil && errors.Is(runErr, check.ErrTestFailure) && summary == nil && workDir != fileDir {
			// If `<ws>/shared_rules` was not imported by any `use` member, run `fileDir` standalone.
			summary, runErr = check.RunTests(ctx, check.TestOptions{
				WorkingDir:        fileDir,
				IncludeDirs:       slices.Clone(snap.includeDirs),
				ForceManifestFree: true,
				ConfigOverride:    cfgOverride,
				ConfigDir:         cfgDir,
				Targets:           targets,
				RuleIDs:           ruleIDs,
				Overlay:           overlay,
				Cache:             s.modCache,
				TrustedRoot:       s.trustedRoot,
				OfflineOnly:       true,
				Getenv:            s.getenv,
			})
		}
		if runErr != nil && (summary == nil || !errors.Is(runErr, check.ErrTestFailure)) {
			return nil, jsonrpc2.NewError(jsonrpc2.InternalError, runErr.Error())
		}
		if summary == nil {
			return mustLSPAny(TestCommandResult{}), nil
		}
		return mustLSPAny(TestCommandResult{
			Passed: summary.Passed,
			Failed: summary.Failed,
			Cases:  summary.Cases,
		}), nil

	default:
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("unsupported command %q", params.Command))
	}
}
