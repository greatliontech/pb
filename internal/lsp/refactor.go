package lsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/lsp/jsonrpc2"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"github.com/greatliontech/protoc-go/workspace"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/schema"
)

var untaggedFieldRe = regexp.MustCompile(`^(\s*(?:(?:optional|repeated|required)\s+)?(?:map\s*<\s*[A-Za-z0-9_]+\s*,\s*\.*[A-Za-z0-9_.]+\s*>|\.*[A-Za-z_][A-Za-z0-9_.]*)\s+[A-Za-z_][A-Za-z0-9_]*)(\s*=\s*(?:0\s*)?)?(;)?\s*$`)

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
func (s *Server) PrepareRename(_ context.Context, params *protocol.PrepareRenameParams) (protocol.PrepareRenameResult, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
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
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "imports cannot be renamed as symbols")
	}

	contexts, err := s.allCompilingContexts()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(contexts, pctx) {
		contexts = append([]*protoContext{pctx}, contexts...)
	}

	if loc.Kind == workspace.TargetPackage {
		probePkg := prepareRenameProbeName(loc, nil, pctx)
		if _, pErr := s.planCrossContextRename(snap, contexts, pctx, f, loc, offset, probePkg); pErr != nil {
			return nil, pErr
		}
		return &protocol.PrepareRenamePlaceholder{
			Range:       f.mapper.OffsetRange(loc.RefSpan.Start, loc.RefSpan.End),
			Placeholder: string(loc.PackageName),
		}, nil
	}

	if loc.Symbol == nil || loc.Symbol.IsWKT || loc.Symbol.IsReadOnly {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
	}
	defF := pctx.byImport[loc.Symbol.File]
	if defF == nil || defF.isWKT || !s.isOwnedAcrossWorkspace(defF.uri) {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
	}
	probeSym := prepareRenameProbeName(loc, defF, pctx)
	if _, pErr := s.planCrossContextRename(snap, contexts, pctx, f, loc, offset, probeSym); pErr != nil {
		return nil, pErr
	}

	placeholder := loc.Symbol.Name
	if ns := loc.Symbol.NameSpan; ns.Start >= 0 && ns.End > ns.Start && ns.End <= len(defF.text) {
		placeholder = string(defF.text[ns.Start:ns.End])
	}
	return &protocol.PrepareRenamePlaceholder{
		Range:       f.mapper.OffsetRange(loc.TokenSpan.Start, loc.TokenSpan.End),
		Placeholder: placeholder,
	}, nil
}

func prepareRenameProbeName(loc *workspace.CursorTarget, defF *protoFile, pctx *protoContext) string {
	if loc.Kind == workspace.TargetPackage {
		probePkg := string(loc.PackageName) + ".pb_prepare_rename_probe"
		if loc.PackageName == "" || len(probePkg) > 500 {
			probePkg = "pb_prepare_rename_probe"
		}
		return probePkg
	}
	if loc.Symbol == nil {
		return "PbPrepareRenameProbe"
	}
	if isProto2GroupSymbol(loc.Symbol, defF, pctx) {
		return "PbPrepareRenameProbe"
	}
	switch loc.Symbol.Kind {
	case compile.SymbolMessage, compile.SymbolEnum, compile.SymbolService, compile.SymbolMethod:
		return "PbPrepareRenameProbe"
	case compile.SymbolEnumValue:
		return "PB_PREPARE_RENAME_PROBE"
	default:
		return "pb_prepare_rename_probe"
	}
}

func isProto2GroupSymbol(sym *workspace.SymbolInfo, defF *protoFile, pctx *protoContext) bool {
	if sym == nil || defF == nil || pctx == nil || pctx.wsSnap == nil {
		return false
	}
	t, err := pctx.wsSnap.Tree(defF.importPath)
	if err != nil || t == nil {
		return false
	}
	tok, ok := t.Root().TokenAtOffset(sym.NameSpan.Start)
	if !ok || tok.Span() != sym.NameSpan {
		return false
	}
	parent, ok := tok.Parent()
	return ok && parent.Kind() == cst.KindGroupDecl
}

// Rename performs safe cross-file symbol and package renames across owned workspace modules,
// updating qualified and unqualified type references while refusing read-only dependencies/WKTs
// or declaration collisions (`REQ-editor-refactoring-and-actions`).
func (s *Server) Rename(_ context.Context, params *protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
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
	var defOffset int
	if (loc.Kind == workspace.TargetSymbolDecl || loc.Kind == workspace.TargetSymbolRef) && loc.Symbol != nil {
		defFile = primaryCtx.byImport[loc.Symbol.File]
		defOffset = loc.Symbol.NameSpan.Start
	}

	for _, candCtx := range contexts {
		if candCtx == nil || candCtx == primaryCtx || candCtx.wsSnap == nil {
			continue
		}
		switch loc.Kind {
		case workspace.TargetPackage:
			if candOrigin := candCtx.byURI[originFile.uri]; candOrigin != nil && candOrigin.sha256 == originFile.sha256 {
				candPlan, cErr := candCtx.wsSnap.Rename(candOrigin.importPath, offset, newName)
				if cErr != nil {
					return nil, mapWorkspaceRenameError(cErr)
				}
				if mErr := mergePlan(candCtx, candPlan); mErr != nil {
					return nil, mErr
				}
				continue
			}
			if pkgFile, pkgOff, ok := sharesPackageDeclWithContext(primaryCtx, candCtx, loc.PackageName); ok {
				candPlan, cErr := candCtx.wsSnap.Rename(pkgFile, pkgOff, newName)
				if cErr != nil {
					return nil, mapWorkspaceRenameError(cErr)
				}
				if mErr := mergePlan(candCtx, candPlan); mErr != nil {
					return nil, mErr
				}
			}

		case workspace.TargetSymbolDecl, workspace.TargetSymbolRef:
			if defFile == nil {
				continue
			}
			if candDef := candCtx.byURI[defFile.uri]; candDef != nil && candDef.sha256 == defFile.sha256 {
				candPlan, cErr := candCtx.wsSnap.Rename(candDef.importPath, defOffset, newName)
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
func (s *Server) CodeAction(_ context.Context, params *protocol.CodeActionParams) ([]protocol.CommandOrCodeAction, error) {
	if params == nil {
		return []protocol.CommandOrCodeAction{}, nil
	}
	snap := s.takeSnapshot()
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
		if fnAction := computeNextFieldNumberAction(cu, raw, mapper, params.Range, qfKind, refactorKind, allowsKind); fnAction != nil {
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

type tagInterval struct {
	lo int64
	hi int64
}

func computeNextFieldNumberAction(
	cu uri.URI,
	raw []byte,
	mapper *protocol.Mapper,
	reqRange protocol.Range,
	qfKind, refactorKind protocol.CodeActionKind,
	allowsKind func(protocol.CodeActionKind) bool,
) *protocol.CodeAction {
	cursorLine := int(reqRange.Start.Line)
	cursorOffset := mapper.PositionOffset(reqRange.Start)
	lineStartB := mapper.PositionOffset(protocol.Position{Line: reqRange.Start.Line, Character: 0})
	lineEndB := lineStartB
	for lineEndB < len(raw) && raw[lineEndB] != '\n' && raw[lineEndB] != '\r' {
		lineEndB++
	}
	lineStr := string(raw[lineStartB:lineEndB])

	// Find enclosing `message` / `group` `{ ... }` body around `cursorOffset` and collect used/reserved/extension tag intervals.
	intervals, maxFieldTag, insideMsg := collectEnclosingMessageTags(string(cu), raw, cursorOffset, cursorLine+1)
	if !insideMsg {
		return nil
	}
	nextTag, okTag := pickNextAvailableFieldTag(intervals, maxFieldTag)
	if !okTag {
		return nil
	}

	// Pattern A: incomplete or `= 0` field line (`string foo`, `string foo =`, `string foo = ;`, `string foo = 0;`).
	if m := untaggedFieldRe.FindStringSubmatch(lineStr); m != nil {
		if allowsKind(qfKind) {
			prefix := m[1]
			newLine := fmt.Sprintf("%s = %d;", prefix, nextTag)
			return &protocol.CodeAction{
				Title:       fmt.Sprintf("Assign next available field number (%d)", nextTag),
				Kind:        &qfKind,
				IsPreferred: boolPtr(true),
				Edit: &protocol.WorkspaceEdit{
					Changes: map[uri.URI][]protocol.TextEdit{
						cu: {{
							Range:   mapper.OffsetRange(lineStartB, lineEndB),
							NewText: newLine,
						}},
					},
				},
			}
		}
	}

	// Pattern B: existing CST field on `cursorLine` whose tag is duplicate/reserved/zero or requested as a refactor!
	tree := parseProtoLenient(string(cu), raw)
	if tree != nil {
		if tagSpan, isInvalidOrDup, foundTag := findFieldTagSpanAtLine(tree, cursorLine, cursorOffset); foundTag {
			chosenKind := refactorKind
			if isInvalidOrDup && allowsKind(qfKind) {
				chosenKind = qfKind
			}
			if allowsKind(chosenKind) {
				return &protocol.CodeAction{
					Title:       fmt.Sprintf("Assign next available field number (%d)", nextTag),
					Kind:        &chosenKind,
					IsPreferred: boolPtr(isInvalidOrDup),
					Edit: &protocol.WorkspaceEdit{
						Changes: map[uri.URI][]protocol.TextEdit{
							cu: {{
								Range:   mapper.OffsetRange(tagSpan.Start, tagSpan.End),
								NewText: strconv.FormatInt(nextTag, 10),
							}},
						},
					},
				}
			}
		}
	}

	return nil
}

func collectEnclosingMessageTags(name string, raw []byte, cursorOffset int, cursorLine1 int) ([]tagInterval, int64, bool) {
	// If the incomplete line prevents full parse, also try parsing with `cursorLine` blanked out so we still get the exact CST of the enclosing message!
	tree := parseProtoLenient(name, raw)
	var targetMsg cst.Node
	if tree != nil {
		targetMsg = innermostMessageContaining(tree.Root(), cursorOffset)
	}
	if targetMsg.IsZero() {
		blanked := blankSingleLine(raw, cursorLine1)
		if altTree := parseProtoLenient(name, blanked); altTree != nil {
			targetMsg = innermostMessageContaining(altTree.Root(), cursorOffset)
		}
	}
	if targetMsg.IsZero() {
		return nil, 0, false
	}

	var intervals []tagInterval
	var maxField int64

	recordTag := func(tagTok cst.Token, ok bool) {
		if !ok {
			return
		}
		u, okU := token.ParseUintLiteral(tagTok.Text(), math.MaxInt64)
		if !okU || u == 0 {
			return
		}
		v := int64(u)
		intervals = append(intervals, tagInterval{lo: v, hi: v})
		if v > maxField && v < 19000 {
			maxField = v
		} else if v > maxField && v <= 536_870_911 {
			maxField = v
		}
	}

	for ch := range targetMsg.ChildNodes() {
		switch ch.Kind() {
		case cst.KindFieldDecl:
			fd, _ := syntax.CastFieldDecl(ch)
			recordTag(fd.TagToken())
		case cst.KindGroupDecl:
			gd, _ := syntax.CastGroupDecl(ch)
			recordTag(gd.TagToken())
		case cst.KindOneofDecl:
			for och := range ch.ChildNodes() {
				switch och.Kind() {
				case cst.KindFieldDecl:
					fd, _ := syntax.CastFieldDecl(och)
					recordTag(fd.TagToken())
				case cst.KindGroupDecl:
					gd, _ := syntax.CastGroupDecl(och)
					recordTag(gd.TagToken())
				}
			}
		case cst.KindReservedDecl:
			rd, _ := syntax.CastReservedDecl(ch)
			intervals = append(intervals, extractReservedRangeIntervals(rd)...)
		case cst.KindExtensionsDecl:
			xd, _ := syntax.CastExtensionsDecl(ch)
			intervals = append(intervals, extractExtensionRangeIntervals(xd)...)
		}
	}
	return intervals, maxField, true
}

func extractReservedRangeIntervals(rd syntax.ReservedDecl) []tagInterval {
	var out []tagInterval
	for r := range rd.Ranges() {
		sEl, okS := r.StartElement()
		if !okS {
			continue
		}
		lo, okLo := intValOfRangeElement(sEl)
		if !okLo {
			continue
		}
		hi := lo
		if r.IsMax() {
			hi = 536_870_911
		} else if eEl, okE := r.EndElement(); okE {
			if e, okHi := intValOfRangeElement(eEl); okHi {
				hi = e
			}
		}
		if hi >= lo {
			out = append(out, tagInterval{lo: lo, hi: hi})
		}
	}
	return out
}

func extractExtensionRangeIntervals(xd syntax.ExtensionsDecl) []tagInterval {
	var out []tagInterval
	for r := range xd.Ranges() {
		sTok, okS := r.StartToken()
		if !okS {
			continue
		}
		uLo, okLo := token.ParseUintLiteral(sTok.Text(), math.MaxInt64)
		if !okLo {
			continue
		}
		lo := int64(uLo)
		hi := lo
		if r.IsMax() {
			hi = 536_870_911
		} else if eTok, okE := r.EndToken(); okE && eTok.Kind() == token.KindInt {
			if uHi, okHi := token.ParseUintLiteral(eTok.Text(), math.MaxInt64); okHi {
				hi = int64(uHi)
			}
		}
		if hi >= lo {
			out = append(out, tagInterval{lo: lo, hi: hi})
		}
	}
	return out
}

func intValOfRangeElement(el cst.Element) (int64, bool) {
	if tok, ok := el.AsToken(); ok && tok.Kind() == token.KindInt {
		u, okU := token.ParseUintLiteral(tok.Text(), math.MaxInt64)
		return int64(u), okU
	}
	if nd, ok := el.AsNode(); ok && nd.Kind() == cst.KindSignedNumber {
		sn, _ := syntax.CastSignedNumber(nd)
		lit, okL := sn.Literal()
		if !okL || lit.Kind() != token.KindInt {
			return 0, false
		}
		_, hasMinus := sn.Minus()
		if hasMinus {
			u, okU := token.ParseUintLiteral(lit.Text(), uint64(-math.MinInt64))
			if !okU {
				return 0, false
			}
			return -int64(u), true
		}
		u, okU := token.ParseUintLiteral(lit.Text(), math.MaxInt64)
		return int64(u), okU
	}
	return 0, false
}

func innermostMessageContaining(root cst.Node, offset int) cst.Node {
	var best cst.Node
	var walk func(parent cst.Node)
	walk = func(parent cst.Node) {
		for ch := range parent.ChildNodes() {
			switch ch.Kind() {
			case cst.KindMessageDecl:
				md, _ := syntax.CastMessageDecl(ch)
				bodyStart := ch.Span().Start
				bodyEnd := ch.Span().End
				if lb, hasLB := md.LBrace(); hasLB {
					bodyStart = lb.Span().End
				}
				if rb, hasRB := md.RBrace(); hasRB {
					bodyEnd = rb.Span().Start
				}
				if bodyStart <= offset && offset <= bodyEnd {
					best = ch
					walk(ch)
				}
			case cst.KindGroupDecl:
				gd, _ := syntax.CastGroupDecl(ch)
				lb, hasLB := gd.LBrace()
				if !hasLB {
					continue
				}
				bodyStart := lb.Span().End
				bodyEnd := ch.Span().End
				if rb, hasRB := gd.RBrace(); hasRB {
					bodyEnd = rb.Span().Start
				}
				if bodyStart <= offset && offset <= bodyEnd {
					best = ch
					walk(ch)
				}
			case cst.KindOneofDecl, cst.KindExtendDecl:
				sp := ch.Span()
				if sp.Start <= offset && offset <= sp.End {
					walk(ch)
				}
			}
		}
	}
	walk(root)
	return best
}

func blankSingleLine(raw []byte, targetLine1 int) []byte {
	cp := slices.Clone(raw)
	line := 1
	for i := 0; i < len(cp); i++ {
		if line == targetLine1 && cp[i] != '\n' && cp[i] != '\r' {
			cp[i] = ' '
		}
		if cp[i] == '\n' {
			line++
		} else if cp[i] == '\r' {
			if i+1 < len(cp) && cp[i+1] == '\n' {
				i++
			}
			line++
		}
	}
	return cp
}

func findFieldTagSpanAtLine(tree *syntax.Tree, line0 int, cursorOffset int) (span.Span, bool, bool) {
	targetMsg := innermostMessageContaining(tree.Root(), cursorOffset)
	if targetMsg.IsZero() {
		return span.Span{}, false, false
	}
	li := tree.LineIndex()

	type tagCand struct {
		val      uint64
		sp       span.Span
		declSpan span.Span
	}

	tagCounts := make(map[uint64]int)
	var fields []tagCand
	var blocked []tagInterval
	addTag := func(tok cst.Token, ok bool, declSp span.Span) {
		if !ok {
			return
		}
		u, okU := token.ParseUintLiteral(tok.Text(), math.MaxUint64)
		if !okU {
			return
		}
		tagCounts[u]++
		fields = append(fields, tagCand{val: u, sp: tok.Span(), declSpan: declSp})
	}
	groupHeaderSpan := func(ch cst.Node, gd syntax.GroupDecl) span.Span {
		sp := ch.Span()
		if lb, hasLB := gd.LBrace(); hasLB {
			sp.End = lb.Span().Start
		}
		return sp
	}
	for ch := range targetMsg.ChildNodes() {
		switch ch.Kind() {
		case cst.KindFieldDecl:
			fd, _ := syntax.CastFieldDecl(ch)
			tok, ok := fd.TagToken()
			addTag(tok, ok, ch.Span())
		case cst.KindGroupDecl:
			gd, _ := syntax.CastGroupDecl(ch)
			tok, ok := gd.TagToken()
			addTag(tok, ok, groupHeaderSpan(ch, gd))
		case cst.KindOneofDecl:
			for och := range ch.ChildNodes() {
				switch och.Kind() {
				case cst.KindFieldDecl:
					fd, _ := syntax.CastFieldDecl(och)
					tok, ok := fd.TagToken()
					addTag(tok, ok, och.Span())
				case cst.KindGroupDecl:
					gd, _ := syntax.CastGroupDecl(och)
					tok, ok := gd.TagToken()
					addTag(tok, ok, groupHeaderSpan(och, gd))
				}
			}
		case cst.KindReservedDecl:
			rd, _ := syntax.CastReservedDecl(ch)
			blocked = append(blocked, extractReservedRangeIntervals(rd)...)
		case cst.KindExtensionsDecl:
			xd, _ := syntax.CastExtensionsDecl(ch)
			blocked = append(blocked, extractExtensionRangeIntervals(xd)...)
		}
	}
	isInBlockedRange := func(v int64) bool {
		for _, iv := range blocked {
			if v >= iv.lo && v <= iv.hi {
				return true
			}
		}
		return false
	}

	var foundSpan span.Span
	found := false
	invalidOrDup := false
	matchedCursor := false
	for _, t := range fields {
		pos, okP := li.OffsetToPos(t.sp.Start)
		if !okP || pos.Line != line0 {
			continue
		}
		inDecl := t.declSpan.Start <= cursorOffset && cursorOffset <= t.declSpan.End
		if !found || (inDecl && !matchedCursor) {
			foundSpan = t.sp
			found = true
			matchedCursor = inDecl
			invalidOrDup = t.val == 0 ||
				(t.val >= 19000 && t.val <= 19999) ||
				t.val > 536_870_911 ||
				tagCounts[t.val] > 1 ||
				isInBlockedRange(int64(t.val))
		}
	}
	return foundSpan, invalidOrDup, found
}

func pickNextAvailableFieldTag(intervals []tagInterval, maxField int64) (int64, bool) {
	const (
		firstReservedImpl int64 = 19000
		lastReservedImpl  int64 = 19999
		maxProtoTag       int64 = 536_870_911
	)
	isBlocked := func(cand int64) (int64, bool) {
		if cand >= firstReservedImpl && cand <= lastReservedImpl {
			return lastReservedImpl + 1, true
		}
		for _, iv := range intervals {
			if cand >= iv.lo && cand <= iv.hi {
				return iv.hi + 1, true
			}
		}
		return cand, false
	}

	searchFrom := func(start int64) (int64, bool) {
		cand := max(1, start)
		for cand <= maxProtoTag {
			next, blocked := isBlocked(cand)
			if !blocked {
				return cand, true
			}
			cand = next
		}
		return 0, false
	}

	if cand, ok := searchFrom(maxField + 1); ok {
		return cand, true
	}
	if cand, ok := searchFrom(1); ok {
		return cand, true
	}
	return 0, false
}

// CodeLens serves `pb test` lenses on `*.rules.yaml`, `*_test.proto`, and `*.test.yaml` files (`REQ-editor-refactoring-and-actions`).
func (s *Server) CodeLens(_ context.Context, params *protocol.CodeLensParams) ([]protocol.CodeLens, error) {
	if params == nil {
		return []protocol.CodeLens{}, nil
	}
	snap := s.takeSnapshot()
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
		snap := s.takeSnapshot()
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
			ClientOptions:     s.opts.ClientOptions,
			TrustedRoot:       s.trustedRoot,
			OfflineOnly:       true,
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
				ClientOptions:     s.opts.ClientOptions,
				TrustedRoot:       s.trustedRoot,
				OfflineOnly:       true,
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
