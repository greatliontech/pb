package lsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/lsp/jsonrpc2"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/workspace"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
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
				if f := pctx.byURI[cu]; f != nil && (!f.editable || f.isWKT) {
					return nil, nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbols in read-only external dependencies, replacements, or well-known types")
				}
			}
		}
	}

	for _, cs := range s.snapshotContexts() {
		if cs.latest != nil {
			if f := cs.latest.byURI[cu]; f != nil && f.owned && f.editable && !f.isWKT && s.isUnmodifiedInSnapshot(snap, f) {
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
			if f := pctx.byURI[u]; f != nil {
				return f.editable && !f.isWKT
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.lastCompiling != nil {
			if f := cs.lastCompiling.byURI[u]; f != nil {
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
				candOrigin := cctx.byURI[f.uri]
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
				candDef := cctx.byURI[defF.uri]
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
			for _, ed := range edits {
				ek := editKey{u: tf.uri, sb: ed.Span.Start, eb: ed.Span.End}
				if prevText, exists := seen[ek]; exists {
					if prevText != ed.NewText {
						return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("conflicting cross-context rename edits in %s", tf.uri))
					}
					continue
				}
				seen[ek] = ed.NewText
				changes[tf.uri] = append(changes[tf.uri], protocol.TextEdit{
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
			candOrigin := candCtx.byURI[originFile.uri]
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
			if candDef := candCtx.byURI[defFile.uri]; candDef != nil && candDef.sha256 == defFile.sha256 {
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

		// (1) Deterministic rule `fix` edit.
		if pd.fix != nil && allowsKind(qfKind) &&
			pd.fix.StartByte >= 0 && pd.fix.EndByte >= pd.fix.StartByte && pd.fix.EndByte <= len(raw) {
			fixRng := mapper.OffsetRange(pd.fix.StartByte, pd.fix.EndByte)
			actions = append(actions, &protocol.CodeAction{
				Title:       fmt.Sprintf("Fix %s", pd.rule),
				Kind:        &qfKind,
				IsPreferred: boolPtr(true),
				Diagnostics: []protocol.Diagnostic{pd.diag},
				Edit: &protocol.WorkspaceEdit{
					Changes: map[uri.URI][]protocol.TextEdit{
						cu: {{Range: fixRng, NewText: pd.fix.NewText}},
					},
				},
			})
		}

		// (2) `// pb:ignore <RULE>` insertion (unless `disallow_comment_ignores: true`).
		if pd.rule != "" && !pd.disallowCommentIgnores && strings.HasSuffix(string(cu), ".proto") && allowsKind(qfKind) {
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
				actions = append(actions, &protocol.CodeAction{
					Title:       "Run pb dep tidy",
					Kind:        &qfKind,
					IsPreferred: boolPtr(true),
					Diagnostics: []protocol.Diagnostic{cd},
					Command: protocol.Command{
						Title:   "Run pb dep tidy",
						Command: "pb.dep.tidy",
					},
				})
				break
			}
		}
	}

	if readOnly || !hasRaw || mapper == nil || !strings.HasSuffix(string(cu), ".proto") {
		return actions, nil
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

	if rf, err := config.ParseRuleFile(raw); err == nil {
		for _, r := range rf.Rules {
			rng := findRuleIDLineRange(raw, r.ID, snap.enc)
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

func findRuleIDLineRange(raw []byte, ruleID string, enc protocol.PositionEncodingKind) protocol.Range {
	for _, pat := range []string{"id: " + ruleID, "id: \"" + ruleID + "\"", "id: '" + ruleID + "'"} {
		if idx := bytes.Index(raw, []byte(pat)); idx >= 0 {
			return protocol.ByteRange(raw, idx, idx+len(pat), enc)
		}
	}
	return substringRangeInBytes(raw, ruleID, enc)
}

// TestCommandResult is the structured payload returned by `workspace/executeCommand`
// for `"pb.test"` and `"pb.test.rule"` (`REQ-editor-refactoring-and-actions`).
type TestCommandResult struct {
	Passed int                    `json:"passed"`
	Failed int                    `json:"failed"`
	Cases  []check.TestCaseResult `json:"cases"`
}

// ExecuteCommand executes `"pb.test"` and `"pb.test.rule"` read-only over the active
// snapshot overlay without mutating disk (`REQ-editor-refactoring-and-actions`).
func (s *Server) ExecuteCommand(ctx context.Context, params *protocol.ExecuteCommandParams) (protocol.LSPAny, error) {
	if params == nil {
		return nil, jsonrpc2.ErrInvalidParams
	}
	switch params.Command {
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

		var cfgOverride *config.Manifest
		var cfgDir string
		if strings.TrimSpace(snap.configPath) != "" {
			if absCfg, cErr := canonicalFilePath(snap.configPath); cErr == nil {
				cfgDir = filepath.Dir(absCfg)
				if raw, exists, _, rErr := overlay.ReadRegularFile(absCfg); rErr == nil && exists {
					m, pErr := config.ParseManifest(raw)
					if pErr != nil {
						return nil, jsonrpc2.NewError(jsonrpc2.InternalError, pErr.Error())
					}
					cfgOverride = m
				}
			}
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
