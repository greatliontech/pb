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
	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/schema"
)

var protoReservedTypeNames = map[string]bool{
	"syntax": true, "edition": true, "import": true, "weak": true, "public": true,
	"package": true, "option": true, "inf": true, "max": true, "to": true,
	"message": true, "enum": true, "service": true, "rpc": true, "returns": true,
	"stream": true, "oneof": true, "map": true, "extensions": true, "extend": true,
	"reserved": true, "optional": true, "repeated": true, "required": true,
	"group": true, "export": true, "local": true,
}

var (
	protoIdentRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	untaggedFieldRe = regexp.MustCompile(`^(\s*(?:(?:optional|repeated|required)\s+)?(?:map\s*<\s*[A-Za-z0-9_]+\s*,\s*\.*[A-Za-z0-9_.]+\s*>|\.*[A-Za-z_][A-Za-z0-9_.]*)\s+[A-Za-z_][A-Za-z0-9_]*)(\s*=\s*(?:0\s*)?)?(;)?\s*$`)
)

func isValidProtoIdent(s string) bool {
	return protoIdentRe.MatchString(s)
}

func isValidProtoPackage(s string) bool {
	if s == "" {
		return false
	}
	for seg := range strings.SplitSeq(s, ".") {
		if !isValidProtoIdent(seg) {
			return false
		}
	}
	return true
}

func (s *Server) resolveCompilingFileForRefactor(snap *Snapshot, docURI uri.URI) (*semanticIndex, *indexedFile, error) {
	cu := uri.Canonicalize(string(docURI))
	if s.isReadOnlyURI(cu) || !s.isOwnedAcrossWorkspace(cu) {
		for _, cs := range s.snapshotContexts() {
			idx := cs.latest
			if idx == nil {
				idx = cs.lastCompiling
			}
			if idx != nil {
				if f := idx.byURI[cu]; f != nil && (!f.owned || f.isWKT) {
					return nil, nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbols in read-only external dependencies, replacements, or well-known types")
				}
			}
		}
		if s.isReadOnlyURI(cu) {
			return nil, nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbols in read-only external dependencies, replacements, or well-known types")
		}
	}

	ctxStates := s.snapshotContexts()
	for _, cs := range ctxStates {
		if cs.latest != nil {
			if f := cs.latest.byURI[cu]; f != nil && f.owned && !f.isWKT && s.isUnmodifiedInSnapshot(snap, f) {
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

	s.mu.Lock()
	defer s.mu.Unlock()

	explicitRoots := make(map[string]bool, len(s.workspaceFolders))
	for _, wf := range s.workspaceFolders {
		if cf := canonicalDirPath(wf); cf != "" {
			explicitRoots[cf] = true
		}
	}

	anyOwned := false
	anyUnowned := false
	ownedByExplicitRoot := false
	for _, cs := range s.contexts {
		idx := cs.latest
		if idx == nil {
			idx = cs.lastCompiling
		}
		if idx == nil {
			continue
		}
		if f := idx.byURI[u]; f != nil {
			if f.isWKT {
				return false
			}
			if f.owned {
				anyOwned = true
				if explicitRoots[canonicalDirPath(cs.spec.rootDir)] {
					ownedByExplicitRoot = true
				}
			} else {
				anyUnowned = true
			}
		}
	}
	return anyOwned && (!anyUnowned || ownedByExplicitRoot)
}

// PrepareRename validates whether the symbol or package at `params.Position` can be safely renamed
// across owned workspace modules (`REQ-editor-refactoring-and-actions`).
func (s *Server) PrepareRename(_ context.Context, params *protocol.PrepareRenameParams) (protocol.PrepareRenameResult, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
	idx, f, err := s.resolveCompilingFileForRefactor(snap, params.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	offset := f.mapper.PositionOffset(params.Position)
	sb, ok := f.spanAtOffset(offset)
	if !ok {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "no renameable symbol at cursor")
	}
	decl := idx.decls[sb.targetKey]
	if decl == nil || decl.kind == declFile {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "imports cannot be renamed as symbols")
	}

	if decl.kind == declPackage {
		if err := s.verifyPackageOwnedForRename(decl.fullName); err != nil {
			return nil, err
		}
		return &protocol.PrepareRenamePlaceholder{
			Range:       sb.rng,
			Placeholder: decl.fullName,
		}, nil
	}

	if !s.isOwnedAcrossWorkspace(decl.uri) || decl.isWKT {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
	}
	return &protocol.PrepareRenamePlaceholder{
		Range:       sb.rng,
		Placeholder: decl.name,
	}, nil
}

// Rename performs safe cross-file symbol and package renames across owned workspace modules,
// updating qualified and unqualified type references while refusing read-only dependencies/WKTs
// or declaration collisions (`REQ-editor-refactoring-and-actions`).
func (s *Server) Rename(_ context.Context, params *protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
	idx, f, err := s.resolveCompilingFileForRefactor(snap, params.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	offset := f.mapper.PositionOffset(params.Position)
	sb, ok := f.spanAtOffset(offset)
	if !ok {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "no renameable symbol at cursor")
	}
	decl := idx.decls[sb.targetKey]
	if decl == nil || decl.kind == declFile {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "symbol at cursor cannot be renamed")
	}

	newName := strings.TrimSpace(params.NewName)
	if decl.kind == declPackage {
		return s.renamePackage(snap, decl.fullName, newName)
	}
	return s.renameSymbol(snap, idx, decl, newName)
}

func (s *Server) allCompilingIndexes() ([]*semanticIndex, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*semanticIndex
	for _, k := range slices.Sorted(maps.Keys(s.contexts)) {
		cs := s.contexts[k]
		if cs.latest == nil {
			return nil, jsonrpc2.NewError(jsonrpc2.InvalidRequest, "cannot perform cross-file rename while a workspace context has compilation errors")
		}
		out = append(out, cs.latest)
	}
	return out, nil
}

func (s *Server) verifyPackageOwnedForRename(pkgName string) error {
	indexes, err := s.allCompilingIndexes()
	if err != nil {
		return err
	}
	foundAny := false
	for _, idx := range indexes {
		for _, pd := range idx.pkgDecls[pkgName] {
			foundAny = true
			if !s.isOwnedAcrossWorkspace(pd.uri) || pd.isWKT {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("cannot rename package %q declared in read-only external dependency or well-known type", pkgName))
			}
		}
		for _, cr := range idx.allComps {
			if cr.target != nil && cr.target.pkg == pkgName && !s.isOwnedAcrossWorkspace(cr.uri) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("cannot rename package %q referenced by read-only external dependency %s", pkgName, cr.uri))
			}
		}
	}
	if !foundAny {
		return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("package %q has no editable declarations", pkgName))
	}
	return nil
}

func (s *Server) renameSymbol(snap *Snapshot, primaryIdx *semanticIndex, decl *declSymbol, newName string) (*protocol.WorkspaceEdit, error) {
	if !isValidProtoIdent(newName) {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("invalid Protobuf identifier %q", newName))
	}
	if protoScalarTypes[newName] {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("identifier %q collides with a built-in scalar type", newName))
	}
	if (decl.kind == declMessage || decl.kind == declEnum || decl.kind == declService) && protoReservedTypeNames[newName] {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("identifier %q collides with a Protobuf keyword", newName))
	}
	if !s.isOwnedAcrossWorkspace(decl.uri) || decl.isWKT {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, "cannot rename symbol declared in read-only external dependency or well-known type")
	}
	if newName == decl.name {
		return &protocol.WorkspaceEdit{Changes: map[uri.URI][]protocol.TextEdit{}}, nil
	}

	indexes, err := s.allCompilingIndexes()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(indexes, primaryIdx) {
		indexes = append([]*semanticIndex{primaryIdx}, indexes...)
	}

	// Check for declaration collisions across all active indexes (`REQ-editor-refactoring-and-actions`).
	_, _, _, isGroup := isProto2GroupDecl(decl)
	lowerName := strings.ToLower(newName)
	newFullName := newName
	lowerFullName := lowerName
	if dot := strings.LastIndexByte(decl.fullName, '.'); dot >= 0 {
		newFullName = decl.fullName[:dot+1] + newName
		lowerFullName = decl.fullName[:dot+1] + lowerName
	}
	if err := checkSymbolRenameCollision(indexes, decl, newName, newFullName); err != nil {
		return nil, err
	}

	type editKey struct {
		u  uri.URI
		sb int
		eb int
	}
	seen := make(map[editKey]bool)
	changes := make(map[uri.URI][]protocol.TextEdit)

	for _, idx := range indexes {
		candDecl := idx.decls[decl.key]
		if candDecl == nil || candDecl.uri != decl.uri {
			continue
		}
		for _, occ := range idx.refs[decl.key] {
			if !s.isOwnedAcrossWorkspace(occ.uri) || occ.isWKT {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("cannot rename symbol %q because read-only dependency %s references it", decl.fullName, occ.uri))
			}
			ek := editKey{occ.uri, occ.startByte, occ.endByte}
			if seen[ek] {
				continue
			}
			seen[ek] = true

			editRng := occ.rng
			repText := newName
			repFullName := newFullName
			if isGroup && !occ.isDecl {
				if f := idx.byURI[occ.uri]; f != nil && occ.startByte >= 0 && occ.endByte <= len(f.text) {
					if string(f.text[occ.startByte:occ.endByte]) == strings.ToLower(decl.name) {
						repText = lowerName
						repFullName = lowerFullName
					}
				}
			}

			// If this is an unqualified type reference that would become shadowed by an enclosing nested declaration
			// named `repText`, qualify the reference automatically so semantics are preserved.
			if !occ.isDecl && occ.compound != nil && !occ.compound.hasLeadingDot && !strings.Contains(occ.compound.rawText, ".") {
				if wouldShadowUnqualifiedRef(idx, occ.compound.enclosingScope, occ.compound.filePkg, repText, repFullName) {
					editRng = occ.compound.rng
					repText = "." + repFullName
				}
			}

			changes[occ.uri] = append(changes[occ.uri], protocol.TextEdit{
				Range:   editRng,
				NewText: repText,
			})
		}
	}

	if err := validateWorkspaceEdits(snap, changes); err != nil {
		return nil, err
	}
	return &protocol.WorkspaceEdit{Changes: changes}, nil
}

func isProto2GroupDecl(decl *declSymbol) (protoreflect.MessageDescriptor, protoreflect.FileDescriptor, bool, bool) {
	if decl == nil || decl.desc == nil {
		return nil, nil, false, false
	}
	if xd, ok := decl.desc.(protoreflect.ExtensionDescriptor); ok && xd.Kind() == protoreflect.GroupKind {
		switch p := xd.Parent().(type) {
		case protoreflect.MessageDescriptor:
			return p, nil, true, true
		case protoreflect.FileDescriptor:
			return nil, p, true, true
		default:
			return nil, nil, true, true
		}
	}
	md, ok := decl.desc.(protoreflect.MessageDescriptor)
	if !ok {
		return nil, nil, false, false
	}
	switch p := md.Parent().(type) {
	case protoreflect.MessageDescriptor:
		for i := 0; i < p.Fields().Len(); i++ {
			fld := p.Fields().Get(i)
			if fld.Kind() == protoreflect.GroupKind && fld.Message() != nil && fld.Message().FullName() == md.FullName() {
				return p, nil, false, true
			}
		}
		for i := 0; i < p.Extensions().Len(); i++ {
			xd := p.Extensions().Get(i)
			if xd.Kind() == protoreflect.GroupKind && xd.Message() != nil && xd.Message().FullName() == md.FullName() {
				return p, nil, true, true
			}
		}
	case protoreflect.FileDescriptor:
		for i := 0; i < p.Extensions().Len(); i++ {
			xd := p.Extensions().Get(i)
			if xd.Kind() == protoreflect.GroupKind && xd.Message() != nil && xd.Message().FullName() == md.FullName() {
				return nil, p, true, true
			}
		}
	}
	return nil, nil, false, false
}

func checkSymbolRenameCollision(indexes []*semanticIndex, decl *declSymbol, newName, newFullName string) error {
	if parentMD, parentFD, isExtGroup, isGroup := isProto2GroupDecl(decl); isGroup {
		if len(newName) == 0 || newName[0] < 'A' || newName[0] > 'Z' {
			return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("proto2 group name %q must start with an uppercase ASCII letter", newName))
		}
		lowerField := strings.ToLower(newName)
		oldLower := strings.ToLower(decl.name)
		lowerFullName := lowerField
		if dot := strings.LastIndexByte(decl.fullName, '.'); dot >= 0 {
			lowerFullName = decl.fullName[:dot+1] + lowerField
		}
		if parentMD != nil {
			if !isExtGroup && parentMD.ReservedNames().Has(protoreflect.Name(lowerField)) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("group field name %q is reserved in %s", lowerField, parentMD.FullName()))
			}
			if existingFld := parentMD.Fields().ByName(protoreflect.Name(lowerField)); existingFld != nil && (isExtGroup || string(existingFld.Name()) != oldLower) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("group field name %q collides with field %s", lowerField, existingFld.FullName()))
			}
			if existingExt := parentMD.Extensions().ByName(protoreflect.Name(lowerField)); existingExt != nil && (!isExtGroup || string(existingExt.Name()) != oldLower) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("group extension name %q collides with extension %s", lowerField, existingExt.FullName()))
			}
			for i := 0; i < parentMD.Enums().Len(); i++ {
				if ev := parentMD.Enums().Get(i).Values().ByName(protoreflect.Name(lowerField)); ev != nil {
					return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("group field name %q collides with enum value %s", lowerField, ev.FullName()))
				}
			}
		}
		for _, idx := range indexes {
			if existing := idx.lookupOccupiedSymbol("sym:" + lowerFullName); existing != nil && existing.key != decl.key {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("group field name %q collides with %s in %s", lowerFullName, existing.fullName, existing.importPath))
			}
			if parentFD != nil {
				for _, f := range idx.byImport {
					if f.fd.Package() == parentFD.Package() {
						if existingExt := f.fd.Extensions().ByName(protoreflect.Name(lowerField)); existingExt != nil && string(existingExt.Name()) != oldLower {
							return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("group extension name %q collides with extension %s", lowerField, existingExt.FullName()))
						}
						for i := 0; i < f.fd.Enums().Len(); i++ {
							if ev := f.fd.Enums().Get(i).Values().ByName(protoreflect.Name(lowerField)); ev != nil {
								return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("group extension name %q collides with package-scoped enum value %s", lowerField, ev.FullName()))
							}
						}
					}
				}
			}
		}
	}

	// Check reserved names on parent message/enum when applicable.
	if decl.desc != nil {
		switch p := decl.desc.Parent().(type) {
		case protoreflect.MessageDescriptor:
			if p.ReservedNames().Has(protoreflect.Name(newName)) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("name %q is reserved in message %s", newName, p.FullName()))
			}
		case protoreflect.EnumDescriptor:
			if p.ReservedNames().Has(protoreflect.Name(newName)) {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("name %q is reserved in enum %s", newName, p.FullName()))
			}
			// Enum values use C++ scoping: their name lives in the enum's parent scope (`p.Parent()`)!
			if p.Values().ByName(protoreflect.Name(newName)) != nil {
				return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("enum value %q already exists in %s", newName, p.FullName()))
			}
			siblingFull := newName
			if p.Parent() != nil && p.Parent().FullName() != "" {
				siblingFull = string(p.Parent().FullName()) + "." + newName
			}
			for _, idx := range indexes {
				if existing := idx.lookupOccupiedSymbol("sym:" + siblingFull); existing != nil && existing.key != decl.key {
					return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("enum value %q collides with %s in enclosing scope", newName, existing.fullName))
				}
			}
		}
	}

	for _, idx := range indexes {
		if existing := idx.lookupOccupiedSymbol("sym:" + newFullName); existing != nil && existing.key != decl.key {
			return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("declaration collision: %q already exists in %s", newFullName, existing.importPath))
		}
		// Also check if renaming an enum/message/field collides with a sibling enum value in C++ scope!
		if decl.desc != nil {
			switch p := decl.desc.Parent().(type) {
			case protoreflect.MessageDescriptor:
				for i := 0; i < p.Enums().Len(); i++ {
					if ev := p.Enums().Get(i).Values().ByName(protoreflect.Name(newName)); ev != nil {
						return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("identifier %q collides with enum value %s in %s", newName, ev.FullName(), p.FullName()))
					}
				}
			case protoreflect.FileDescriptor:
				for _, f := range idx.byImport {
					if f.fd.Package() == p.Package() {
						for i := 0; i < f.fd.Enums().Len(); i++ {
							if ev := f.fd.Enums().Get(i).Values().ByName(protoreflect.Name(newName)); ev != nil {
								return jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("identifier %q collides with package-scoped enum value %s", newName, ev.FullName()))
							}
						}
					}
				}
			}
		}
	}
	return nil
}

func wouldShadowUnqualifiedRef(idx *semanticIndex, enclosingScope, filePkg, newName, wantFullName string) bool {
	cur := enclosingScope
	for cur != "" && cur != filePkg {
		cand := cur + "." + newName
		if existing := idx.lookupOccupiedSymbol("sym:" + cand); existing != nil && existing.fullName != wantFullName &&
			(existing.kind == declMessage || existing.kind == declEnum) {
			return true
		}
		if dot := strings.LastIndexByte(cur, '.'); dot >= 0 {
			cur = cur[:dot]
		} else {
			cur = ""
		}
	}
	return false
}

func (s *Server) renamePackage(snap *Snapshot, oldPkg, newPkg string) (*protocol.WorkspaceEdit, error) {
	if !isValidProtoPackage(newPkg) {
		return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("invalid Protobuf package name %q", newPkg))
	}
	if err := s.verifyPackageOwnedForRename(oldPkg); err != nil {
		return nil, err
	}
	if oldPkg == newPkg {
		return &protocol.WorkspaceEdit{Changes: map[uri.URI][]protocol.TextEdit{}}, nil
	}

	indexes, err := s.allCompilingIndexes()
	if err != nil {
		return nil, err
	}

	// Check for symbol collisions when moving declarations from `oldPkg` into `newPkg`.
	for _, idx := range indexes {
		for _, d := range idx.decls {
			if d.kind == declFile || d.kind == declPackage || d.pkg != oldPkg {
				continue
			}
			rel := d.fullName
			if oldPkg != "" {
				rel = strings.TrimPrefix(d.fullName, oldPkg+".")
			}
			movedFull := rel
			if newPkg != "" {
				movedFull = newPkg + "." + rel
			}
			if existing := idx.lookupOccupiedSymbol("sym:" + movedFull); existing != nil {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams,
					fmt.Sprintf("package rename collision: %q already exists in %s", movedFull, existing.importPath))
			}
			if _, _, _, isGrp := isProto2GroupDecl(d); isGrp {
				lowerRel := strings.ToLower(d.name)
				if dot := strings.LastIndexByte(rel, '.'); dot >= 0 {
					lowerRel = rel[:dot+1] + lowerRel
				}
				movedLower := lowerRel
				if newPkg != "" {
					movedLower = newPkg + "." + lowerRel
				}
				if existing := idx.lookupOccupiedSymbol("sym:" + movedLower); existing != nil {
					return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams,
						fmt.Sprintf("package rename collision: %q already exists in %s", movedLower, existing.importPath))
				}
			}
		}
	}

	type editKey struct {
		u  uri.URI
		sb int
		eb int
	}
	seen := make(map[editKey]bool)
	changes := make(map[uri.URI][]protocol.TextEdit)

	addEdit := func(u uri.URI, sb, eb int, rng protocol.Range, newText string) {
		ek := editKey{u, sb, eb}
		if seen[ek] {
			return
		}
		seen[ek] = true
		changes[u] = append(changes[u], protocol.TextEdit{
			Range:   rng,
			NewText: newText,
		})
	}

	for _, idx := range indexes {
		// 1. Update all `package <oldPkg>;` declarations.
		for _, pd := range idx.pkgDecls[oldPkg] {
			addEdit(pd.uri, pd.nameStartByte, pd.nameEndByte, pd.nameRange, newPkg)
		}

		// 2. Update qualified/unqualified type & extension references affected by `oldPkg -> newPkg`.
		for _, cr := range idx.allComps {
			if cr.target == nil {
				continue
			}
			comp := cr.compound
			targetInMovedPkg := cr.target.pkg == oldPkg
			fileInMovedPkg := !comp.isAnyURL && comp.filePkg == oldPkg

			if !targetInMovedPkg && !fileInMovedPkg {
				continue
			}
			if !s.isOwnedAcrossWorkspace(cr.uri) || cr.isWKT {
				return nil, jsonrpc2.NewError(jsonrpc2.InvalidParams, fmt.Sprintf("cannot rename package %q referenced by read-only file %s", oldPkg, cr.uri))
			}

			targetFull := cr.target.fullName
			rawLeaf := strings.TrimPrefix(comp.rawText, ".")
			if dot := strings.LastIndexByte(rawLeaf, '.'); dot >= 0 {
				rawLeaf = rawLeaf[dot+1:]
			}
			if rawLeaf == strings.ToLower(cr.target.name) && cr.target.name != rawLeaf {
				if dot := strings.LastIndexByte(targetFull, '.'); dot >= 0 {
					targetFull = targetFull[:dot+1] + rawLeaf
				} else {
					targetFull = rawLeaf
				}
			}

			relToTargetPkg := targetFull
			if cr.target.pkg != "" {
				relToTargetPkg = strings.TrimPrefix(targetFull, cr.target.pkg+".")
			}

			if comp.isAnyURL {
				if targetInMovedPkg {
					raw := comp.rawText
					switch {
					case strings.HasPrefix(raw, "."+oldPkg+"."):
						suffix := strings.TrimPrefix(raw, "."+oldPkg+".")
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, "."+newPkg+"."+suffix)
					case strings.HasPrefix(raw, oldPkg+"."):
						suffix := strings.TrimPrefix(raw, oldPkg+".")
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, newPkg+"."+suffix)
					}
				}
				continue
			}

			if targetInMovedPkg {
				movedFull := targetFull
				if oldPkg != "" {
					movedFull = newPkg + "." + strings.TrimPrefix(targetFull, oldPkg+".")
				}
				topIdent := relToTargetPkg
				if dot := strings.IndexByte(topIdent, '.'); dot >= 0 {
					topIdent = topIdent[:dot]
				}
				raw := comp.rawText
				switch {
				case strings.HasPrefix(raw, "."+oldPkg+"."):
					suffix := strings.TrimPrefix(raw, "."+oldPkg+".")
					addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, "."+newPkg+"."+suffix)
				case strings.HasPrefix(raw, oldPkg+"."):
					suffix := strings.TrimPrefix(raw, oldPkg+".")
					if !fileInMovedPkg && comp.filePkg == newPkg {
						suffixTop := suffix
						if dot := strings.IndexByte(suffixTop, '.'); dot >= 0 {
							suffixTop = suffixTop[:dot]
						}
						if wouldShadowUnqualifiedRef(idx, comp.enclosingScope, newPkg, suffixTop, movedFull) {
							addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, "."+newPkg+"."+suffix)
						} else {
							addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, suffix)
						}
					} else {
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, newPkg+"."+suffix)
					}
				case fileInMovedPkg && !comp.hasLeadingDot && raw != relToTargetPkg && !strings.HasSuffix(relToTargetPkg, "."+raw):
					// Intra-package reference using a partial package suffix (e.g. `v1.Account` inside `package acme.v1;`).
					if wouldShadowUnqualifiedRef(idx, comp.enclosingScope, newPkg, topIdent, movedFull) {
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, "."+newPkg+"."+relToTargetPkg)
					} else {
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, relToTargetPkg)
					}
				case !fileInMovedPkg:
					// Reference from another package that used partial parent-package suffix (e.g. `v1.Foo` inside `acme.v2` referencing `acme.v1.Foo`).
					if comp.filePkg == newPkg {
						if wouldShadowUnqualifiedRef(idx, comp.enclosingScope, newPkg, topIdent, movedFull) {
							addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, "."+newPkg+"."+relToTargetPkg)
						} else {
							addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, relToTargetPkg)
						}
					} else {
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, newPkg+"."+relToTargetPkg)
					}
				}
			} else if fileInMovedPkg && !comp.hasLeadingDot {
				// File moved from `oldPkg` to `newPkg`, referencing an external symbol in `cr.target.pkg`.
				// If it relied on a shared package prefix with `oldPkg` (e.g. `v2.Bar` from `acme.v1` -> `acme.v2.Bar`), qualify it fully if `newPkg` breaks that prefix!
				if !strings.HasPrefix(comp.rawText, cr.target.pkg+".") && cr.target.pkg != "" {
					if cr.target.pkg == newPkg {
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, relToTargetPkg)
					} else {
						addEdit(cr.uri, comp.startByte, comp.endByte, comp.rng, targetFull)
					}
				}
			}
		}
	}

	if err := validateWorkspaceEdits(snap, changes); err != nil {
		return nil, err
	}
	return &protocol.WorkspaceEdit{Changes: changes}, nil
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
	_, f := s.resolveFileIndex(snap, cu)
	if f == nil || f.tree == nil || len(f.unusedImports) == 0 || !s.isUnmodifiedInSnapshot(snap, f) {
		return nil, nil
	}

	var allDeletes []protocol.TextEdit
	var perImport []unusedImportEdit
	for impDecl := range f.tree.View().Imports() {
		impPath, ok := impDecl.UnquotedPath()
		if !ok || !f.unusedImports[impPath] {
			continue
		}
		sp := impDecl.Node().Span()
		if sp.End <= sp.Start {
			continue
		}
		sB, eB := fullLineDeleteBounds(raw, sp.Start, sp.End)
		delEdit := protocol.TextEdit{
			Range:   mapper.OffsetRange(sB, eB),
			NewText: "",
		}
		stmtRng := mapper.OffsetRange(sp.Start, sp.End)
		allDeletes = append(allDeletes, delEdit)
		perImport = append(perImport, unusedImportEdit{
			importPath: impPath,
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
