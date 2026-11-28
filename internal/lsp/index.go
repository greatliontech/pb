package lsp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bufbuild/protocompile/ast"
	"github.com/bufbuild/protocompile/linker"
	"github.com/bufbuild/protocompile/parser"
	"github.com/bufbuild/protocompile/reporter"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/schema"
)

type declKind uint8

const (
	declPackage declKind = iota + 1
	declFile
	declMessage
	declField
	declOneof
	declEnum
	declEnumValue
	declExtension
	declService
	declMethod
)

// declSymbol describes a canonical symbol declaration in a `semanticIndex`.
type declSymbol struct {
	key            string
	kind           declKind
	symKind        protocol.SymbolKind
	name           string
	fullName       string
	pkg            string
	uri            uri.URI
	importPath     string
	owned          bool
	isWKT          bool
	nameStartByte  int
	nameEndByte    int
	nameRange      protocol.Range
	fullRange      protocol.Range
	desc           protoreflect.Descriptor
	leadingComment string
	deprecated     bool
}

// compoundRefInfo records the enclosing qualified/unqualified identifier expression
// around a reference so cross-file symbol and package renames can rewrite qualifiers cleanly.
type compoundRefInfo struct {
	startByte      int
	endByte        int
	rng            protocol.Range
	rawText        string
	hasLeadingDot  bool
	targetKey      string // leaf symbol key (`sym:...`) or `pkg:...` for package statement
	filePkg        string
	enclosingScope string // innermost message scope fullName (or filePkg when at file scope)
}

// spanBinding maps a half-open byte span `[startByte, endByte)` in an `indexedFile`
// to a canonical `declSymbol` key (`sym:...`, `pkg:...`, or `file:...`).
type spanBinding struct {
	startByte int
	endByte   int
	rng       protocol.Range
	targetKey string
	isDecl    bool
	compound  *compoundRefInfo
}

// indexedFile holds the immutable AST, descriptor, mapper, and semantic spans of one `.proto` file.
type indexedFile struct {
	importPath string
	absPath    string
	uri        uri.URI
	text       []byte
	sha256     [32]byte
	owned      bool
	isWKT      bool
	mapper     *protocol.Mapper
	astFile    *ast.FileNode
	linkRes    linker.Result
	fd         protoreflect.FileDescriptor
	docSymbols []protocol.DocumentSymbol
	spans      []spanBinding
}

// refOccurrence records one declaration or reference location for `textDocument/references` and `rename`.
type refOccurrence struct {
	uri       uri.URI
	owned     bool
	isWKT     bool
	startByte int
	endByte   int
	rng       protocol.Range
	isDecl    bool
	compound  *compoundRefInfo
}

// semanticIndex holds all linked files, symbol declarations, and cross-file references
// for one compiled schema context (`REQ-editor-navigation`).
type semanticIndex struct {
	enc       protocol.PositionEncodingKind
	byURI     map[uri.URI]*indexedFile
	byImport  map[string]*indexedFile
	decls     map[string]*declSymbol     // canonical key -> primary declaration
	pkgDecls  map[string][]*declSymbol   // pkgName -> all `package <pkg>;` declarations across files
	refs      map[string][]refOccurrence // canonical key -> all occurrences (including decls)
	allComps  []compoundRefUpdate        // all qualified/unqualified type & extension references for package rename
	extsByMsg map[protoreflect.FullName][]protoreflect.ExtensionDescriptor
}

type compoundRefUpdate struct {
	uri      uri.URI
	owned    bool
	isWKT    bool
	target   *declSymbol
	compound compoundRefInfo
}

func buildSemanticIndex(
	world *schema.World,
	files linker.Files,
	wkt *wktBundle,
	enc protocol.PositionEncodingKind,
) *semanticIndex {
	idx := &semanticIndex{
		enc:       enc,
		byURI:     make(map[uri.URI]*indexedFile),
		byImport:  make(map[string]*indexedFile),
		decls:     make(map[string]*declSymbol),
		pkgDecls:  make(map[string][]*declSymbol),
		refs:      make(map[string][]refOccurrence),
		extsByMsg: make(map[protoreflect.FullName][]protoreflect.ExtensionDescriptor),
	}

	var providers map[string]int
	if world != nil {
		providers, _ = world.Providers()
	}

	// Collect all linked files in the transitive import closure (including WKTs and cached deps).
	var allFDs []protoreflect.FileDescriptor
	seenPath := make(map[string]bool)
	var collectFD func(fd protoreflect.FileDescriptor)
	collectFD = func(fd protoreflect.FileDescriptor) {
		if fd == nil || seenPath[fd.Path()] {
			return
		}
		seenPath[fd.Path()] = true
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			collectFD(imps.Get(i).FileDescriptor)
		}
		allFDs = append(allFDs, fd)
	}
	for _, f := range files {
		collectFD(f)
	}
	slices.SortFunc(allFDs, func(a, b protoreflect.FileDescriptor) int {
		return strings.Compare(a.Path(), b.Path())
	})

	// Pass 1: materialize `indexedFile` records and collect all extension descriptors across closure.
	for _, fd := range allFDs {
		impPath := fd.Path()
		var (
			fileURI uri.URI
			absPath string
			rawText []byte
			owned   bool
			isWKT   bool
		)
		if schema.IsWellKnownImport(impPath) && wkt != nil {
			isWKT = true
			fileURI = wkt.uriByIm[impPath]
			absPath, _ = uriToFilePath(fileURI)
			rawText = wkt.byPath[impPath]
		} else if providers != nil {
			if srcIdx, ok := providers[impPath]; ok {
				src := world.Sources[srcIdx]
				hp := src.ProtoHostPath[impPath]
				if hp == "" {
					continue
				}
				absPath, _ = canonicalFilePath(hp)
				fileURI = filePathToURI(absPath)
				rawText = src.ProtoFiles[impPath]
				owned = src.IsOwned()
			}
		}
		if fileURI == "" {
			continue
		}

		var astFile *ast.FileNode
		var linkRes linker.Result
		if lr, ok := fd.(linker.Result); ok {
			linkRes = lr
			astFile = lr.AST()
		}
		if astFile == nil && len(rawText) > 0 {
			astFile = parseProtoLenient(impPath, rawText)
		}
		if astFile == nil {
			continue
		}

		mapper := protocol.NewMapper(rawText, enc)
		ixFile := &indexedFile{
			importPath: impPath,
			absPath:    absPath,
			uri:        fileURI,
			text:       rawText,
			sha256:     sha256.Sum256(rawText),
			owned:      owned,
			isWKT:      isWKT,
			mapper:     mapper,
			astFile:    astFile,
			linkRes:    linkRes,
			fd:         fd,
		}
		idx.byURI[fileURI] = ixFile
		idx.byImport[impPath] = ixFile

		// Register file-level declaration for Go-to-Definition on `import "..."`.
		fileKey := "file:" + impPath
		zeroRange := protocol.Range{}
		idx.decls[fileKey] = &declSymbol{
			key:        fileKey,
			kind:       declFile,
			symKind:    protocol.SymbolKindFile,
			name:       impPath,
			fullName:   impPath,
			pkg:        string(fd.Package()),
			uri:        fileURI,
			importPath: impPath,
			owned:      owned,
			isWKT:      isWKT,
			nameRange:  zeroRange,
			fullRange:  zeroRange,
			desc:       fd,
		}

		collectFileExtensions(fd, idx.extsByMsg)
	}

	// Pass 2: index all declarations in deterministic file order.
	for _, impPath := range slices.Sorted(maps.Keys(idx.byImport)) {
		ixFile := idx.byImport[impPath]
		idx.indexFileDeclarations(ixFile)
		ixFile.docSymbols = buildASTDocumentSymbols(ixFile.astFile, ixFile.mapper)
	}

	// Pass 3: index all type, import, package, and option references across every file.
	for _, impPath := range slices.Sorted(maps.Keys(idx.byImport)) {
		ixFile := idx.byImport[impPath]
		idx.indexFileReferences(ixFile)
		slices.SortFunc(ixFile.spans, func(a, b spanBinding) int {
			return cmp.Or(
				cmp.Compare(a.startByte, b.startByte),
				cmp.Compare(a.endByte, b.endByte),
			)
		})
	}

	return idx
}

func parseProtoLenient(name string, src []byte) *ast.FileNode {
	handler := reporter.NewHandler(reporter.NewReporter(
		func(reporter.ErrorWithPos) error { return nil },
		func(reporter.ErrorWithPos) {},
	))
	f, _ := parser.Parse(name, bytes.NewReader(src), handler)
	return f
}

func collectFileExtensions(fd protoreflect.FileDescriptor, dst map[protoreflect.FullName][]protoreflect.ExtensionDescriptor) {
	addExts := func(exts protoreflect.ExtensionDescriptors) {
		for i := 0; i < exts.Len(); i++ {
			xd := exts.Get(i)
			extee := xd.ContainingMessage().FullName()
			dst[extee] = append(dst[extee], xd)
		}
	}
	addExts(fd.Extensions())
	var walkMsgs func(ms protoreflect.MessageDescriptors)
	walkMsgs = func(ms protoreflect.MessageDescriptors) {
		for i := 0; i < ms.Len(); i++ {
			md := ms.Get(i)
			addExts(md.Extensions())
			walkMsgs(md.Messages())
		}
	}
	walkMsgs(fd.Messages())
}

func nodeOffsets(f *ast.FileNode, n ast.Node) (int, int, bool) {
	if f == nil || n == nil {
		return 0, 0, false
	}
	info := f.NodeInfo(n)
	if !info.IsValid() {
		return 0, 0, false
	}
	// Note: `protocompile` `NodeInfo.End().Offset` points to the last byte of the token (`offset + length - 1`),
	// whereas `Start().Offset + len(RawText())` is the exact half-open exclusive byte offset `endTok.offset + endTok.length`.
	start := info.Start().Offset
	return start, start + len(info.RawText()), true
}

func nodeRange(f *ast.FileNode, m *protocol.Mapper, n ast.Node) (int, int, protocol.Range, bool) {
	s, e, ok := nodeOffsets(f, n)
	if !ok {
		return 0, 0, protocol.Range{}, false
	}
	return s, e, m.OffsetRange(s, e), true
}

func extractLeadingComment(f *ast.FileNode, n ast.Node) string {
	if f == nil || n == nil {
		return ""
	}
	info := f.NodeInfo(n)
	if !info.IsValid() {
		return ""
	}
	cs := info.LeadingComments()
	if cs.Len() == 0 {
		return ""
	}
	// Take the contiguous comment block immediately preceding `n` (without an intervening blank line after an earlier detached header).
	startIdx := 0
	for i := 0; i < cs.Len(); i++ {
		if i > 0 && countNewlines(cs.Index(i).LeadingWhitespace()) > 1 {
			startIdx = i
		}
	}
	// If there is a blank line between the last comment and the declaration itself, it is detached.
	if countNewlines(info.LeadingWhitespace()) > 1 {
		return ""
	}
	var lines []string
	for i := startIdx; i < cs.Len(); i++ {
		raw := cs.Index(i).RawText()
		lines = append(lines, stripProtoCommentText(raw)...)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func countNewlines(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			n++
		case '\r':
			n++
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
		}
	}
	return n
}

func stripProtoCommentText(raw string) []string {
	if after, ok := strings.CutPrefix(raw, "//"); ok {
		line := strings.TrimRight(after, "\r\n")
		line = strings.TrimPrefix(line, " ")
		return []string{line}
	}
	if strings.HasPrefix(raw, "/*") && strings.HasSuffix(raw, "*/") {
		inner := raw[2 : len(raw)-2]
		rawLines := strings.Split(strings.ReplaceAll(inner, "\r\n", "\n"), "\n")
		out := make([]string, 0, len(rawLines))
		for _, l := range rawLines {
			trimmed := strings.TrimSpace(l)
			if after, ok := strings.CutPrefix(trimmed, "*"); ok {
				trimmed = strings.TrimPrefix(after, " ")
			}
			out = append(out, trimmed)
		}
		return out
	}
	return nil
}

func isDescriptorDeprecated(d protoreflect.Descriptor) bool {
	if d == nil {
		return false
	}
	switch opts := d.Options().(type) {
	case *descriptorpb.FileOptions:
		return opts.GetDeprecated()
	case *descriptorpb.MessageOptions:
		return opts.GetDeprecated()
	case *descriptorpb.FieldOptions:
		return opts.GetDeprecated()
	case *descriptorpb.EnumOptions:
		return opts.GetDeprecated()
	case *descriptorpb.EnumValueOptions:
		return opts.GetDeprecated()
	case *descriptorpb.ServiceOptions:
		return opts.GetDeprecated()
	case *descriptorpb.MethodOptions:
		return opts.GetDeprecated()
	}
	return false
}

func (idx *semanticIndex) addDecl(ixFile *indexedFile, sym *declSymbol, bindSpan bool) {
	if _, exists := idx.decls[sym.key]; !exists {
		idx.decls[sym.key] = sym
	}
	if sym.kind == declPackage {
		idx.pkgDecls[sym.fullName] = append(idx.pkgDecls[sym.fullName], sym)
	}
	if bindSpan {
		var comp *compoundRefInfo
		if sym.kind == declPackage {
			comp = &compoundRefInfo{
				startByte: sym.nameStartByte,
				endByte:   sym.nameEndByte,
				rng:       sym.nameRange,
				rawText:   sym.fullName,
				targetKey: sym.key,
				filePkg:   sym.fullName,
			}
		}
		ixFile.spans = append(ixFile.spans, spanBinding{
			startByte: sym.nameStartByte,
			endByte:   sym.nameEndByte,
			rng:       sym.nameRange,
			targetKey: sym.key,
			isDecl:    true,
			compound:  comp,
		})
		idx.refs[sym.key] = append(idx.refs[sym.key], refOccurrence{
			uri:       ixFile.uri,
			owned:     ixFile.owned,
			isWKT:     ixFile.isWKT,
			startByte: sym.nameStartByte,
			endByte:   sym.nameEndByte,
			rng:       sym.nameRange,
			isDecl:    true,
			compound:  comp,
		})
	}
}

func (idx *semanticIndex) addRef(ixFile *indexedFile, startB, endB int, targetKey string, comp *compoundRefInfo) {
	rng := ixFile.mapper.OffsetRange(startB, endB)
	ixFile.spans = append(ixFile.spans, spanBinding{
		startByte: startB,
		endByte:   endB,
		rng:       rng,
		targetKey: targetKey,
		isDecl:    false,
		compound:  comp,
	})
	idx.refs[targetKey] = append(idx.refs[targetKey], refOccurrence{
		uri:       ixFile.uri,
		owned:     ixFile.owned,
		isWKT:     ixFile.isWKT,
		startByte: startB,
		endByte:   endB,
		rng:       rng,
		isDecl:    false,
		compound:  comp,
	})
}

func (idx *semanticIndex) indexFileDeclarations(ixFile *indexedFile) {
	f := ixFile.astFile
	m := ixFile.mapper
	fd := ixFile.fd
	pkg := string(fd.Package())

	registerSym := func(desc protoreflect.Descriptor, kind declKind, sk protocol.SymbolKind, declNode, nameNode ast.Node) {
		if desc == nil || nameNode == nil {
			return
		}
		ns, ne, nRng, ok := nodeRange(f, m, nameNode)
		if !ok {
			return
		}
		_, _, fRng, okF := nodeRange(f, m, declNode)
		if !okF {
			fRng = nRng
		}
		sym := &declSymbol{
			key:            "sym:" + string(desc.FullName()),
			kind:           kind,
			symKind:        sk,
			name:           string(desc.Name()),
			fullName:       string(desc.FullName()),
			pkg:            pkg,
			uri:            ixFile.uri,
			importPath:     ixFile.importPath,
			owned:          ixFile.owned,
			isWKT:          ixFile.isWKT,
			nameStartByte:  ns,
			nameEndByte:    ne,
			nameRange:      nRng,
			fullRange:      fRng,
			desc:           desc,
			leadingComment: extractLeadingComment(f, declNode),
			deprecated:     isDescriptorDeprecated(desc),
		}
		idx.addDecl(ixFile, sym, true)
	}

	var walkMsg func(md protoreflect.MessageDescriptor, decls []ast.MessageElement)
	walkMsg = func(md protoreflect.MessageDescriptor, decls []ast.MessageElement) {
		if md == nil {
			return
		}
		for _, elem := range decls {
			switch d := elem.(type) {
			case *ast.FieldNode:
				if d.Name != nil {
					fld := md.Fields().ByName(protoreflect.Name(d.Name.Val))
					registerSym(fld, declField, protocol.SymbolKindField, d, d.Name)
				}
			case *ast.MapFieldNode:
				if d.Name != nil {
					fld := md.Fields().ByName(protoreflect.Name(d.Name.Val))
					registerSym(fld, declField, protocol.SymbolKindField, d, d.Name)
				}
			case *ast.GroupNode:
				if d.Name != nil {
					// Group declares both a lowercase field and the group MessageDescriptor;
					// bind the identifier to the MessageDescriptor (carrying field number on parent field).
					subMD := md.Messages().ByName(protoreflect.Name(d.Name.Val))
					registerSym(subMD, declMessage, protocol.SymbolKindStruct, d, d.Name)
					walkMsg(subMD, d.Decls)
				}
			case *ast.OneofNode:
				if d.Name != nil {
					od := md.Oneofs().ByName(protoreflect.Name(d.Name.Val))
					registerSym(od, declOneof, protocol.SymbolKindStruct, d, d.Name)
				}
				for _, oe := range d.Decls {
					switch of := oe.(type) {
					case *ast.FieldNode:
						if of.Name != nil {
							fld := md.Fields().ByName(protoreflect.Name(of.Name.Val))
							registerSym(fld, declField, protocol.SymbolKindField, of, of.Name)
						}
					case *ast.GroupNode:
						if of.Name != nil {
							subMD := md.Messages().ByName(protoreflect.Name(of.Name.Val))
							registerSym(subMD, declMessage, protocol.SymbolKindStruct, of, of.Name)
							walkMsg(subMD, of.Decls)
						}
					}
				}
			case *ast.MessageNode:
				if d.Name != nil {
					subMD := md.Messages().ByName(protoreflect.Name(d.Name.Val))
					registerSym(subMD, declMessage, protocol.SymbolKindClass, d, d.Name)
					walkMsg(subMD, d.Decls)
				}
			case *ast.EnumNode:
				if d.Name != nil {
					ed := md.Enums().ByName(protoreflect.Name(d.Name.Val))
					registerSym(ed, declEnum, protocol.SymbolKindEnum, d, d.Name)
					walkEnum(ed, d.Decls, registerSym)
				}
			case *ast.ExtendNode:
				walkExtendDecls(md.Extensions(), d.Decls, registerSym)
			}
		}
	}

	for _, top := range f.Decls {
		switch d := top.(type) {
		case *ast.PackageNode:
			if d.Name != nil {
				pkgName := string(d.Name.AsIdentifier())
				ns, ne, nRng, ok := nodeRange(f, m, d.Name)
				if ok {
					_, _, fRng, okF := nodeRange(f, m, d)
					if !okF {
						fRng = nRng
					}
					sym := &declSymbol{
						key:            "pkg:" + pkgName,
						kind:           declPackage,
						symKind:        protocol.SymbolKindNamespace,
						name:           pkgName,
						fullName:       pkgName,
						pkg:            pkgName,
						uri:            ixFile.uri,
						importPath:     ixFile.importPath,
						owned:          ixFile.owned,
						isWKT:          ixFile.isWKT,
						nameStartByte:  ns,
						nameEndByte:    ne,
						nameRange:      nRng,
						fullRange:      fRng,
						desc:           fd,
						leadingComment: extractLeadingComment(f, d),
					}
					idx.addDecl(ixFile, sym, true)
				}
			}
		case *ast.MessageNode:
			if d.Name != nil {
				md := fd.Messages().ByName(protoreflect.Name(d.Name.Val))
				registerSym(md, declMessage, protocol.SymbolKindClass, d, d.Name)
				walkMsg(md, d.Decls)
			}
		case *ast.EnumNode:
			if d.Name != nil {
				ed := fd.Enums().ByName(protoreflect.Name(d.Name.Val))
				registerSym(ed, declEnum, protocol.SymbolKindEnum, d, d.Name)
				walkEnum(ed, d.Decls, registerSym)
			}
		case *ast.ExtendNode:
			walkExtendDecls(fd.Extensions(), d.Decls, registerSym)
		case *ast.ServiceNode:
			if d.Name != nil {
				sd := fd.Services().ByName(protoreflect.Name(d.Name.Val))
				registerSym(sd, declService, protocol.SymbolKindInterface, d, d.Name)
				if sd != nil {
					for _, se := range d.Decls {
						if rpc, ok := se.(*ast.RPCNode); ok && rpc.Name != nil {
							mtd := sd.Methods().ByName(protoreflect.Name(rpc.Name.Val))
							registerSym(mtd, declMethod, protocol.SymbolKindMethod, rpc, rpc.Name)
						}
					}
				}
			}
		}
	}
}

func walkEnum(
	ed protoreflect.EnumDescriptor,
	decls []ast.EnumElement,
	registerSym func(protoreflect.Descriptor, declKind, protocol.SymbolKind, ast.Node, ast.Node),
) {
	if ed == nil {
		return
	}
	for _, elem := range decls {
		if ev, ok := elem.(*ast.EnumValueNode); ok && ev.Name != nil {
			evd := ed.Values().ByName(protoreflect.Name(ev.Name.Val))
			registerSym(evd, declEnumValue, protocol.SymbolKindEnumMember, ev, ev.Name)
		}
	}
}

func walkExtendDecls(
	exts protoreflect.ExtensionDescriptors,
	decls []ast.ExtendElement,
	registerSym func(protoreflect.Descriptor, declKind, protocol.SymbolKind, ast.Node, ast.Node),
) {
	for _, elem := range decls {
		switch d := elem.(type) {
		case *ast.FieldNode:
			if d.Name != nil {
				xd := exts.ByName(protoreflect.Name(d.Name.Val))
				registerSym(xd, declExtension, protocol.SymbolKindField, d, d.Name)
			}
		case *ast.GroupNode:
			if d.Name != nil {
				xd := exts.ByName(protoreflect.Name(strings.ToLower(d.Name.Val)))
				if xd == nil {
					xd = exts.ByName(protoreflect.Name(d.Name.Val))
				}
				registerSym(xd, declExtension, protocol.SymbolKindField, d, d.Name)
			}
		}
	}
}

var protoScalarTypes = map[string]bool{
	"double": true, "float": true,
	"int32": true, "int64": true,
	"uint32": true, "uint64": true,
	"sint32": true, "sint64": true,
	"fixed32": true, "fixed64": true,
	"sfixed32": true, "sfixed64": true,
	"bool": true, "string": true, "bytes": true,
}

func (idx *semanticIndex) bindIdentValueNode(
	ixFile *indexedFile,
	node ast.IdentValueNode,
	target protoreflect.Descriptor,
	enclosingScope string,
) {
	if node == nil || target == nil {
		return
	}
	targetKey := "sym:" + string(target.FullName())
	targetSym := idx.decls[targetKey]
	if targetSym == nil {
		return
	}
	cs, ce, cRng, ok := nodeRange(ixFile.astFile, ixFile.mapper, node)
	if !ok {
		return
	}
	rawStr := string(node.AsIdentifier())
	hasDot := strings.HasPrefix(rawStr, ".")
	comp := &compoundRefInfo{
		startByte:      cs,
		endByte:        ce,
		rng:            cRng,
		rawText:        rawStr,
		hasLeadingDot:  hasDot,
		targetKey:      targetKey,
		filePkg:        string(ixFile.fd.Package()),
		enclosingScope: enclosingScope,
	}
	idx.allComps = append(idx.allComps, compoundRefUpdate{
		uri:      ixFile.uri,
		owned:    ixFile.owned,
		isWKT:    ixFile.isWKT,
		target:   targetSym,
		compound: *comp,
	})

	switch n := node.(type) {
	case *ast.IdentNode:
		if protoScalarTypes[n.Val] {
			return
		}
		idx.addRef(ixFile, cs, ce, targetKey, comp)
	case *ast.CompoundIdentNode:
		if len(n.Components) == 0 {
			return
		}
		// Walk right-to-left: last component -> target, parent components -> enclosing messages,
		// remaining prefix components -> target file's package (`pkg:<pkg>`).
		curDesc := target
		i := len(n.Components) - 1
		for ; i >= 0 && curDesc != nil; i-- {
			compIdent := n.Components[i]
			if string(curDesc.Name()) != compIdent.Val {
				break
			}
			k := "sym:" + string(curDesc.FullName())
			if idx.decls[k] != nil {
				sB, eB, okSpan := nodeOffsets(ixFile.astFile, compIdent)
				if okSpan {
					if curDesc == target {
						idx.addRef(ixFile, sB, eB, k, comp)
					} else {
						idx.addRef(ixFile, sB, eB, k, nil)
					}
				}
			}
			parent := curDesc.Parent()
			if _, isFile := parent.(protoreflect.FileDescriptor); isFile || parent == nil {
				i--
				break
			}
			curDesc = parent
		}
		if i >= 0 {
			// Remaining components `0..i` form a package qualifier prefix (e.g., `acme.v1`).
			var parts []string
			for j := 0; j <= i; j++ {
				parts = append(parts, n.Components[j].Val)
			}
			pkgPrefix := strings.Join(parts, ".")
			pkgKey := "pkg:" + pkgPrefix
			if len(idx.pkgDecls[pkgPrefix]) > 0 {
				pStart, _, okS := nodeOffsets(ixFile.astFile, n.Components[0])
				_, pEnd, okE := nodeOffsets(ixFile.astFile, n.Components[i])
				if okS && okE {
					idx.addRef(ixFile, pStart, pEnd, pkgKey, comp)
				}
			}
		}
	}
}

func (idx *semanticIndex) indexFileReferences(ixFile *indexedFile) {
	f := ixFile.astFile
	fd := ixFile.fd
	filePkg := string(fd.Package())

	// Map visible descriptors in `ixFile` (self + direct imports + transitive public imports) for extendees & options.
	visibleFiles := collectVisibleFiles(fd)

	resolveTypeInScope := func(id ast.IdentValueNode, scope string) protoreflect.Descriptor {
		if id == nil {
			return nil
		}
		raw := string(id.AsIdentifier())
		if protoScalarTypes[raw] {
			return nil
		}
		if strings.HasPrefix(raw, ".") {
			return findVisibleDescriptor(visibleFiles, protoreflect.FullName(strings.TrimPrefix(raw, ".")))
		}
		// Protobuf C++ lexical lookup: walk outward from `scope` to global.
		cur := scope
		for {
			cand := raw
			if cur != "" {
				cand = cur + "." + raw
			}
			if d := findVisibleDescriptor(visibleFiles, protoreflect.FullName(cand)); d != nil {
				return d
			}
			if cur == "" {
				break
			}
			if dot := strings.LastIndexByte(cur, '.'); dot >= 0 {
				cur = cur[:dot]
			} else {
				cur = ""
			}
		}
		return nil
	}

	resolveExtInScope := func(id ast.IdentValueNode, extendee protoreflect.FullName, scope string) protoreflect.ExtensionDescriptor {
		if id == nil {
			return nil
		}
		if ixFile.linkRes != nil {
			if fqn := ixFile.linkRes.ResolveMessageLiteralExtensionName(id); fqn != "" {
				if d := findVisibleExtension(visibleFiles, protoreflect.FullName(fqn), extendee); d != nil {
					return d
				}
			}
		}
		raw := string(id.AsIdentifier())
		checkCand := func(cand string) protoreflect.ExtensionDescriptor {
			return findVisibleExtension(visibleFiles, protoreflect.FullName(cand), extendee)
		}
		if strings.HasPrefix(raw, ".") {
			return checkCand(strings.TrimPrefix(raw, "."))
		}
		cur := scope
		for {
			cand := raw
			if cur != "" {
				cand = cur + "." + raw
			}
			if xd := checkCand(cand); xd != nil {
				return xd
			}
			if cur == "" {
				break
			}
			if dot := strings.LastIndexByte(cur, '.'); dot >= 0 {
				cur = cur[:dot]
			} else {
				cur = ""
			}
		}
		return nil
	}

	var walkValue func(val ast.ValueNode, fieldDesc protoreflect.FieldDescriptor, scope string)
	walkValue = func(val ast.ValueNode, fieldDesc protoreflect.FieldDescriptor, scope string) {
		if val == nil || fieldDesc == nil {
			return
		}
		switch v := val.(type) {
		case *ast.IdentNode:
			if fieldDesc.Kind() == protoreflect.EnumKind && fieldDesc.Enum() != nil {
				if evd := fieldDesc.Enum().Values().ByName(protoreflect.Name(v.Val)); evd != nil {
					if sB, eB, ok := nodeOffsets(f, v); ok {
						idx.addRef(ixFile, sB, eB, "sym:"+string(evd.FullName()), nil)
					}
				}
			}
		case *ast.ArrayLiteralNode:
			for _, elem := range v.Elements {
				walkValue(elem, fieldDesc, scope)
			}
		case *ast.MessageLiteralNode:
			if (fieldDesc.Kind() != protoreflect.MessageKind && fieldDesc.Kind() != protoreflect.GroupKind) || fieldDesc.Message() == nil {
				return
			}
			var walkMsgLit func(lit *ast.MessageLiteralNode, msgDesc protoreflect.MessageDescriptor)
			walkMsgLit = func(lit *ast.MessageLiteralNode, msgDesc protoreflect.MessageDescriptor) {
				if lit == nil || msgDesc == nil {
					return
				}
				for _, mf := range lit.Elements {
					if mf == nil || mf.Name == nil {
						continue
					}
					if mf.Name.IsAnyTypeReference() {
						if mf.Name.Name != nil {
							if anyMsg := findVisibleDescriptor(visibleFiles, protoreflect.FullName(string(mf.Name.Name.AsIdentifier()))); anyMsg != nil {
								idx.bindIdentValueNode(ixFile, mf.Name.Name, anyMsg, scope)
								if subMD, ok := anyMsg.(protoreflect.MessageDescriptor); ok {
									if subLit, ok := mf.Val.(*ast.MessageLiteralNode); ok {
										walkMsgLit(subLit, subMD)
									}
								}
							}
						}
						continue
					}
					if mf.Name.IsExtension() {
						xd := resolveExtInScope(mf.Name.Name, msgDesc.FullName(), scope)
						if xd != nil {
							idx.bindIdentValueNode(ixFile, mf.Name.Name, xd, scope)
							walkValue(mf.Val, xd, scope)
						}
						continue
					}
					if ident, ok := mf.Name.Name.(*ast.IdentNode); ok {
						subF := msgDesc.Fields().ByName(protoreflect.Name(ident.Val))
						if subF == nil {
							// Group fields in textproto literals may use the capitalized message name.
							for i := 0; i < msgDesc.Fields().Len(); i++ {
								cand := msgDesc.Fields().Get(i)
								if cand.Kind() == protoreflect.GroupKind && cand.Message() != nil && string(cand.Message().Name()) == ident.Val {
									subF = cand
									break
								}
							}
						}
						if subF != nil {
							if sB, eB, ok := nodeOffsets(f, ident); ok && idx.decls["sym:"+string(subF.FullName())] != nil {
								idx.addRef(ixFile, sB, eB, "sym:"+string(subF.FullName()), nil)
							}
							walkValue(mf.Val, subF, scope)
						}
					}
				}
			}
			walkMsgLit(v, fieldDesc.Message())
		}
	}

	walkOption := func(opt *ast.OptionNode, optionsMsgName protoreflect.FullName, scope string) {
		if opt == nil || opt.Name == nil || len(opt.Name.Parts) == 0 {
			return
		}
		curMsg, _ := findOptionsMessage(visibleFiles, optionsMsgName)
		var lastField protoreflect.FieldDescriptor
		for i, part := range opt.Name.Parts {
			if curMsg == nil || part == nil {
				lastField = nil
				break
			}
			if part.IsExtension() {
				xd := resolveExtInScope(part.Name, curMsg.FullName(), scope)
				if xd == nil {
					lastField = nil
					break
				}
				idx.bindIdentValueNode(ixFile, part.Name, xd, scope)
				lastField = xd
			} else if ident, ok := part.Name.(*ast.IdentNode); ok {
				fld := curMsg.Fields().ByName(protoreflect.Name(ident.Val))
				if fld == nil {
					lastField = nil
					break
				}
				if sB, eB, ok := nodeOffsets(f, ident); ok && idx.decls["sym:"+string(fld.FullName())] != nil {
					idx.addRef(ixFile, sB, eB, "sym:"+string(fld.FullName()), nil)
				}
				lastField = fld
			} else {
				lastField = nil
				break
			}
			if i+1 < len(opt.Name.Parts) {
				if lastField != nil && (lastField.Kind() == protoreflect.MessageKind || lastField.Kind() == protoreflect.GroupKind) {
					curMsg = lastField.Message()
				} else {
					curMsg = nil
				}
			}
		}
		if lastField != nil && opt.Val != nil {
			walkValue(opt.Val, lastField, scope)
		}
	}

	walkCompactOptions := func(co *ast.CompactOptionsNode, optionsMsgName protoreflect.FullName, ownerField protoreflect.FieldDescriptor, scope string) {
		if co == nil {
			return
		}
		for _, opt := range co.Options {
			if ownerField != nil && opt != nil && opt.Name != nil && len(opt.Name.Parts) == 1 && opt.Name.Parts[0] != nil && !opt.Name.Parts[0].IsExtension() {
				if ident, ok := opt.Name.Parts[0].Name.(*ast.IdentNode); ok && ident.Val == "default" {
					if opt.Val != nil {
						walkValue(opt.Val, ownerField, scope)
					}
					continue
				}
			}
			walkOption(opt, optionsMsgName, scope)
		}
	}

	bindFieldDescType := func(typeNode ast.IdentValueNode, fld protoreflect.FieldDescriptor, scope string) {
		if typeNode == nil || fld == nil {
			return
		}
		switch fld.Kind() {
		case protoreflect.MessageKind, protoreflect.GroupKind:
			if fld.Message() != nil && !fld.IsMap() {
				idx.bindIdentValueNode(ixFile, typeNode, fld.Message(), scope)
			}
		case protoreflect.EnumKind:
			if fld.Enum() != nil {
				idx.bindIdentValueNode(ixFile, typeNode, fld.Enum(), scope)
			}
		}
	}

	var walkExtendRefs func(exts protoreflect.ExtensionDescriptors, d *ast.ExtendNode, scope string)
	walkExtendRefs = func(exts protoreflect.ExtensionDescriptors, d *ast.ExtendNode, scope string) {
		if d == nil {
			return
		}
		var extendeeMD protoreflect.MessageDescriptor
		for _, elem := range d.Decls {
			if fn, ok := elem.(*ast.FieldNode); ok && fn.Name != nil {
				if xd := exts.ByName(protoreflect.Name(fn.Name.Val)); xd != nil {
					extendeeMD = xd.ContainingMessage()
					break
				}
			}
		}
		if extendeeMD == nil && d.Extendee != nil {
			if resolved, ok := resolveTypeInScope(d.Extendee, scope).(protoreflect.MessageDescriptor); ok {
				extendeeMD = resolved
			}
		}
		if extendeeMD != nil && d.Extendee != nil {
			idx.bindIdentValueNode(ixFile, d.Extendee, extendeeMD, scope)
		}
		for _, elem := range d.Decls {
			switch fn := elem.(type) {
			case *ast.FieldNode:
				if fn.Name != nil {
					xd := exts.ByName(protoreflect.Name(fn.Name.Val))
					bindFieldDescType(fn.FldType, xd, scope)
					walkCompactOptions(fn.Options, "google.protobuf.FieldOptions", xd, scope)
				}
			case *ast.GroupNode:
				walkCompactOptions(fn.Options, "google.protobuf.FieldOptions", nil, scope)
			}
		}
	}

	var walkMsgRefs func(md protoreflect.MessageDescriptor, decls []ast.MessageElement)
	walkMsgRefs = func(md protoreflect.MessageDescriptor, decls []ast.MessageElement) {
		if md == nil {
			return
		}
		scope := string(md.FullName())
		for _, elem := range decls {
			switch d := elem.(type) {
			case *ast.OptionNode:
				walkOption(d, "google.protobuf.MessageOptions", scope)
			case *ast.FieldNode:
				var fld protoreflect.FieldDescriptor
				if d.Name != nil {
					fld = md.Fields().ByName(protoreflect.Name(d.Name.Val))
					bindFieldDescType(d.FldType, fld, scope)
				}
				walkCompactOptions(d.Options, "google.protobuf.FieldOptions", fld, scope)
			case *ast.MapFieldNode:
				var fld protoreflect.FieldDescriptor
				if d.Name != nil && d.MapType != nil {
					fld = md.Fields().ByName(protoreflect.Name(d.Name.Val))
					if fld != nil && fld.IsMap() && fld.MapValue() != nil {
						bindFieldDescType(d.MapType.ValueType, fld.MapValue(), scope)
					}
				}
				walkCompactOptions(d.Options, "google.protobuf.FieldOptions", fld, scope)
			case *ast.GroupNode:
				walkCompactOptions(d.Options, "google.protobuf.FieldOptions", nil, scope)
				if d.Name != nil {
					subMD := md.Messages().ByName(protoreflect.Name(d.Name.Val))
					walkMsgRefs(subMD, d.Decls)
				}
			case *ast.OneofNode:
				for _, oe := range d.Decls {
					switch of := oe.(type) {
					case *ast.OptionNode:
						walkOption(of, "google.protobuf.OneofOptions", scope)
					case *ast.FieldNode:
						var fld protoreflect.FieldDescriptor
						if of.Name != nil {
							fld = md.Fields().ByName(protoreflect.Name(of.Name.Val))
							bindFieldDescType(of.FldType, fld, scope)
						}
						walkCompactOptions(of.Options, "google.protobuf.FieldOptions", fld, scope)
					case *ast.GroupNode:
						walkCompactOptions(of.Options, "google.protobuf.FieldOptions", nil, scope)
						if of.Name != nil {
							subMD := md.Messages().ByName(protoreflect.Name(of.Name.Val))
							walkMsgRefs(subMD, of.Decls)
						}
					}
				}
			case *ast.ExtensionRangeNode:
				walkCompactOptions(d.Options, "google.protobuf.ExtensionRangeOptions", nil, scope)
			case *ast.MessageNode:
				if d.Name != nil {
					subMD := md.Messages().ByName(protoreflect.Name(d.Name.Val))
					walkMsgRefs(subMD, d.Decls)
				}
			case *ast.EnumNode:
				for _, ee := range d.Decls {
					switch ev := ee.(type) {
					case *ast.OptionNode:
						walkOption(ev, "google.protobuf.EnumOptions", scope)
					case *ast.EnumValueNode:
						walkCompactOptions(ev.Options, "google.protobuf.EnumValueOptions", nil, scope)
					}
				}
			case *ast.ExtendNode:
				walkExtendRefs(md.Extensions(), d, scope)
			}
		}
	}

	for _, top := range f.Decls {
		switch d := top.(type) {
		case *ast.ImportNode:
			if d.Name != nil {
				impStr := d.Name.AsString()
				if idx.decls["file:"+impStr] != nil {
					if sB, eB, ok := nodeOffsets(f, d.Name); ok {
						idx.addRef(ixFile, sB, eB, "file:"+impStr, nil)
					}
				}
			}
		case *ast.OptionNode:
			walkOption(d, "google.protobuf.FileOptions", filePkg)
		case *ast.MessageNode:
			if d.Name != nil {
				md := fd.Messages().ByName(protoreflect.Name(d.Name.Val))
				walkMsgRefs(md, d.Decls)
			}
		case *ast.EnumNode:
			for _, ee := range d.Decls {
				switch ev := ee.(type) {
				case *ast.OptionNode:
					walkOption(ev, "google.protobuf.EnumOptions", filePkg)
				case *ast.EnumValueNode:
					walkCompactOptions(ev.Options, "google.protobuf.EnumValueOptions", nil, filePkg)
				}
			}
		case *ast.ExtendNode:
			walkExtendRefs(fd.Extensions(), d, filePkg)
		case *ast.ServiceNode:
			var sd protoreflect.ServiceDescriptor
			if d.Name != nil {
				sd = fd.Services().ByName(protoreflect.Name(d.Name.Val))
			}
			for _, se := range d.Decls {
				switch sub := se.(type) {
				case *ast.OptionNode:
					walkOption(sub, "google.protobuf.ServiceOptions", filePkg)
				case *ast.RPCNode:
					var mtd protoreflect.MethodDescriptor
					if sd != nil && sub.Name != nil {
						mtd = sd.Methods().ByName(protoreflect.Name(sub.Name.Val))
					}
					if mtd != nil {
						if sub.Input != nil && sub.Input.MessageType != nil && mtd.Input() != nil {
							idx.bindIdentValueNode(ixFile, sub.Input.MessageType, mtd.Input(), filePkg)
						}
						if sub.Output != nil && sub.Output.MessageType != nil && mtd.Output() != nil {
							idx.bindIdentValueNode(ixFile, sub.Output.MessageType, mtd.Output(), filePkg)
						}
					}
					for _, re := range sub.Decls {
						if ro, ok := re.(*ast.OptionNode); ok {
							walkOption(ro, "google.protobuf.MethodOptions", filePkg)
						}
					}
				}
			}
		}
	}
}

func collectVisibleFiles(fd protoreflect.FileDescriptor) []protoreflect.FileDescriptor {
	if fd == nil {
		return nil
	}
	seen := map[string]bool{fd.Path(): true}
	out := []protoreflect.FileDescriptor{fd}
	var walkPublic func(impFD protoreflect.FileDescriptor)
	walkPublic = func(impFD protoreflect.FileDescriptor) {
		imps := impFD.Imports()
		for i := 0; i < imps.Len(); i++ {
			fi := imps.Get(i)
			if fi.IsPublic && !seen[fi.Path()] {
				seen[fi.Path()] = true
				out = append(out, fi.FileDescriptor)
				walkPublic(fi.FileDescriptor)
			}
		}
	}
	imps := fd.Imports()
	for i := 0; i < imps.Len(); i++ {
		fi := imps.Get(i)
		if !seen[fi.Path()] {
			seen[fi.Path()] = true
			out = append(out, fi.FileDescriptor)
			walkPublic(fi.FileDescriptor)
		}
	}
	return out
}

func findVisibleDescriptor(files []protoreflect.FileDescriptor, fqn protoreflect.FullName) protoreflect.Descriptor {
	for _, fd := range files {
		if lf, ok := fd.(linker.File); ok {
			if d := lf.FindDescriptorByName(fqn); d != nil {
				return d
			}
			continue
		}
		if d := findInFileDescriptor(fd, fqn); d != nil {
			return d
		}
	}
	return nil
}

func findVisibleExtension(files []protoreflect.FileDescriptor, fqn, extendee protoreflect.FullName) protoreflect.ExtensionDescriptor {
	d := findVisibleDescriptor(files, fqn)
	if xd, ok := d.(protoreflect.ExtensionDescriptor); ok && xd.ContainingMessage().FullName() == extendee {
		return xd
	}
	return nil
}

func findOptionsMessage(files []protoreflect.FileDescriptor, fqn protoreflect.FullName) (protoreflect.MessageDescriptor, bool) {
	if md, ok := findVisibleDescriptor(files, fqn).(protoreflect.MessageDescriptor); ok {
		return md, true
	}
	// Options messages live in `google/protobuf/descriptor.proto`; resolve via descriptorpb if not explicitly imported.
	d, err := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName(fqn.Name()), error(nil)
	if d != nil && err == nil {
		return d, true
	}
	return nil, false
}

func findInFileDescriptor(fd protoreflect.FileDescriptor, fqn protoreflect.FullName) protoreflect.Descriptor {
	pkg := fd.Package()
	if pkg != "" {
		if !strings.HasPrefix(string(fqn), string(pkg)+".") {
			return nil
		}
	}
	var walkMsg func(md protoreflect.MessageDescriptor) protoreflect.Descriptor
	walkMsg = func(md protoreflect.MessageDescriptor) protoreflect.Descriptor {
		if md.FullName() == fqn {
			return md
		}
		if !strings.HasPrefix(string(fqn), string(md.FullName())+".") {
			return nil
		}
		for i := 0; i < md.Fields().Len(); i++ {
			if f := md.Fields().Get(i); f.FullName() == fqn {
				return f
			}
		}
		for i := 0; i < md.Oneofs().Len(); i++ {
			if o := md.Oneofs().Get(i); o.FullName() == fqn {
				return o
			}
		}
		for i := 0; i < md.Extensions().Len(); i++ {
			if x := md.Extensions().Get(i); x.FullName() == fqn {
				return x
			}
		}
		for i := 0; i < md.Enums().Len(); i++ {
			ed := md.Enums().Get(i)
			if ed.FullName() == fqn {
				return ed
			}
			for j := 0; j < ed.Values().Len(); j++ {
				if ev := ed.Values().Get(j); ev.FullName() == fqn {
					return ev
				}
			}
		}
		for i := 0; i < md.Messages().Len(); i++ {
			if sub := walkMsg(md.Messages().Get(i)); sub != nil {
				return sub
			}
		}
		return nil
	}
	for i := 0; i < fd.Messages().Len(); i++ {
		if d := walkMsg(fd.Messages().Get(i)); d != nil {
			return d
		}
	}
	for i := 0; i < fd.Enums().Len(); i++ {
		ed := fd.Enums().Get(i)
		if ed.FullName() == fqn {
			return ed
		}
		for j := 0; j < ed.Values().Len(); j++ {
			if ev := ed.Values().Get(j); ev.FullName() == fqn {
				return ev
			}
		}
	}
	for i := 0; i < fd.Extensions().Len(); i++ {
		if x := fd.Extensions().Get(i); x.FullName() == fqn {
			return x
		}
	}
	for i := 0; i < fd.Services().Len(); i++ {
		sd := fd.Services().Get(i)
		if sd.FullName() == fqn {
			return sd
		}
		for j := 0; j < sd.Methods().Len(); j++ {
			if m := sd.Methods().Get(j); m.FullName() == fqn {
				return m
			}
		}
	}
	return nil
}

// spanAtOffset finds the narrowest `spanBinding` covering `offset` (accepting `offset == endByte`
// at identifier end when no span strictly contains `offset`).
func (f *indexedFile) spanAtOffset(offset int) (spanBinding, bool) {
	var best spanBinding
	found := false
	bestWidth := 0
	for _, sb := range f.spans {
		if sb.startByte <= offset && offset < sb.endByte {
			w := sb.endByte - sb.startByte
			if !found || w < bestWidth {
				best = sb
				bestWidth = w
				found = true
			}
		}
	}
	if found {
		return best, true
	}
	for _, sb := range f.spans {
		if sb.endByte > sb.startByte && offset == sb.endByte {
			w := sb.endByte - sb.startByte
			if !found || w < bestWidth {
				best = sb
				bestWidth = w
				found = true
			}
		}
	}
	return best, found
}

func buildASTDocumentSymbols(f *ast.FileNode, m *protocol.Mapper) []protocol.DocumentSymbol {
	if f == nil || m == nil {
		return nil
	}
	makeSym := func(name, detail string, kind protocol.SymbolKind, fullNode, selNode ast.Node, children []protocol.DocumentSymbol) (protocol.DocumentSymbol, bool) {
		if name == "" || selNode == nil {
			return protocol.DocumentSymbol{}, false
		}
		_, _, selRng, okSel := nodeRange(f, m, selNode)
		if !okSel {
			return protocol.DocumentSymbol{}, false
		}
		_, _, fullRng, okFull := nodeRange(f, m, fullNode)
		if !okFull {
			fullRng = selRng
		}
		var detailPtr *string
		if detail != "" {
			d := detail
			detailPtr = &d
		}
		return protocol.DocumentSymbol{
			Name:           name,
			Detail:         detailPtr,
			Kind:           kind,
			Range:          fullRng,
			SelectionRange: selRng,
			Children:       children,
		}, true
	}

	var walkMsg func(decls []ast.MessageElement) []protocol.DocumentSymbol
	walkMsg = func(decls []ast.MessageElement) []protocol.DocumentSymbol {
		var out []protocol.DocumentSymbol
		for _, elem := range decls {
			switch d := elem.(type) {
			case *ast.FieldNode:
				if d.Name != nil {
					det := ""
					if d.FldType != nil {
						det = string(d.FldType.AsIdentifier())
					}
					if ds, ok := makeSym(d.Name.Val, det, protocol.SymbolKindField, d, d.Name, nil); ok {
						out = append(out, ds)
					}
				}
			case *ast.MapFieldNode:
				if d.Name != nil {
					det := ""
					if d.MapType != nil && d.MapType.KeyType != nil && d.MapType.ValueType != nil {
						det = fmt.Sprintf("map<%s, %s>", d.MapType.KeyType.Val, string(d.MapType.ValueType.AsIdentifier()))
					}
					if ds, ok := makeSym(d.Name.Val, det, protocol.SymbolKindField, d, d.Name, nil); ok {
						out = append(out, ds)
					}
				}
			case *ast.GroupNode:
				if d.Name != nil {
					if ds, ok := makeSym(d.Name.Val, "group", protocol.SymbolKindStruct, d, d.Name, walkMsg(d.Decls)); ok {
						out = append(out, ds)
					}
				}
			case *ast.OneofNode:
				if d.Name != nil {
					var kids []protocol.DocumentSymbol
					for _, oe := range d.Decls {
						if of, ok := oe.(*ast.FieldNode); ok && of.Name != nil {
							det := ""
							if of.FldType != nil {
								det = string(of.FldType.AsIdentifier())
							}
							if ds, ok := makeSym(of.Name.Val, det, protocol.SymbolKindField, of, of.Name, nil); ok {
								kids = append(kids, ds)
							}
						}
					}
					if ds, ok := makeSym(d.Name.Val, "oneof", protocol.SymbolKindStruct, d, d.Name, kids); ok {
						out = append(out, ds)
					}
				}
			case *ast.MessageNode:
				if d.Name != nil {
					if ds, ok := makeSym(d.Name.Val, "message", protocol.SymbolKindClass, d, d.Name, walkMsg(d.Decls)); ok {
						out = append(out, ds)
					}
				}
			case *ast.EnumNode:
				if d.Name != nil {
					if ds, ok := makeSym(d.Name.Val, "enum", protocol.SymbolKindEnum, d, d.Name, walkEnumDocSymbols(f, m, d.Decls, makeSym)); ok {
						out = append(out, ds)
					}
				}
			case *ast.ExtendNode:
				out = append(out, walkExtendDocSymbols(d, makeSym)...)
			}
		}
		return out
	}

	var topSyms []protocol.DocumentSymbol
	for _, top := range f.Decls {
		switch d := top.(type) {
		case *ast.PackageNode:
			if d.Name != nil {
				if ds, ok := makeSym(string(d.Name.AsIdentifier()), "package", protocol.SymbolKindNamespace, d, d.Name, nil); ok {
					topSyms = append(topSyms, ds)
				}
			}
		case *ast.MessageNode:
			if d.Name != nil {
				if ds, ok := makeSym(d.Name.Val, "message", protocol.SymbolKindClass, d, d.Name, walkMsg(d.Decls)); ok {
					topSyms = append(topSyms, ds)
				}
			}
		case *ast.EnumNode:
			if d.Name != nil {
				if ds, ok := makeSym(d.Name.Val, "enum", protocol.SymbolKindEnum, d, d.Name, walkEnumDocSymbols(f, m, d.Decls, makeSym)); ok {
					topSyms = append(topSyms, ds)
				}
			}
		case *ast.ExtendNode:
			topSyms = append(topSyms, walkExtendDocSymbols(d, makeSym)...)
		case *ast.ServiceNode:
			if d.Name != nil {
				var kids []protocol.DocumentSymbol
				for _, se := range d.Decls {
					if rpc, ok := se.(*ast.RPCNode); ok && rpc.Name != nil {
						det := ""
						if rpc.Input != nil && rpc.Input.MessageType != nil && rpc.Output != nil && rpc.Output.MessageType != nil {
							det = fmt.Sprintf("(%s) returns (%s)", string(rpc.Input.MessageType.AsIdentifier()), string(rpc.Output.MessageType.AsIdentifier()))
						}
						if ds, ok := makeSym(rpc.Name.Val, det, protocol.SymbolKindMethod, rpc, rpc.Name, nil); ok {
							kids = append(kids, ds)
						}
					}
				}
				if ds, ok := makeSym(d.Name.Val, "service", protocol.SymbolKindInterface, d, d.Name, kids); ok {
					topSyms = append(topSyms, ds)
				}
			}
		}
	}
	return topSyms
}

func walkEnumDocSymbols(
	_ *ast.FileNode,
	_ *protocol.Mapper,
	decls []ast.EnumElement,
	makeSym func(string, string, protocol.SymbolKind, ast.Node, ast.Node, []protocol.DocumentSymbol) (protocol.DocumentSymbol, bool),
) []protocol.DocumentSymbol {
	var kids []protocol.DocumentSymbol
	for _, ee := range decls {
		if ev, ok := ee.(*ast.EnumValueNode); ok && ev.Name != nil {
			det := ""
			if ev.Number != nil {
				det = fmt.Sprintf("%v", ev.Number.Value())
			}
			if ds, ok := makeSym(ev.Name.Val, det, protocol.SymbolKindEnumMember, ev, ev.Name, nil); ok {
				kids = append(kids, ds)
			}
		}
	}
	return kids
}

func walkExtendDocSymbols(
	d *ast.ExtendNode,
	makeSym func(string, string, protocol.SymbolKind, ast.Node, ast.Node, []protocol.DocumentSymbol) (protocol.DocumentSymbol, bool),
) []protocol.DocumentSymbol {
	var out []protocol.DocumentSymbol
	extName := ""
	if d.Extendee != nil {
		extName = "extend " + string(d.Extendee.AsIdentifier())
	}
	for _, ee := range d.Decls {
		if fn, ok := ee.(*ast.FieldNode); ok && fn.Name != nil {
			if ds, ok := makeSym(fn.Name.Val, extName, protocol.SymbolKindField, fn, fn.Name, nil); ok {
				out = append(out, ds)
			}
		}
	}
	return out
}

// resolveFileIndex locates the active `semanticIndex` and `indexedFile` for `docURI`,
// falling back to `lastCompiling` when an edit in ANOTHER file broke compilation while `docURI`'s
// SHA-256 remains identical to `lastCompiling` (`REQ-editor-navigation`).
func (s *Server) resolveFileIndex(snap *Snapshot, docURI uri.URI) (*semanticIndex, *indexedFile) {
	cu := uri.Canonicalize(string(docURI))

	s.mu.Lock()
	ctxStates := make([]*contextState, 0, len(s.contexts))
	for _, k := range slices.Sorted(maps.Keys(s.contexts)) {
		ctxStates = append(ctxStates, s.contexts[k])
	}
	s.mu.Unlock()

	// Prefer a context where `cu` is an owned file and `latest` compiled cleanly.
	for _, cs := range ctxStates {
		if cs.latest != nil {
			if f := cs.latest.byURI[cu]; f != nil && f.owned {
				return cs.latest, f
			}
		}
	}
	for _, cs := range ctxStates {
		if cs.latest != nil {
			if f := cs.latest.byURI[cu]; f != nil {
				return cs.latest, f
			}
		}
	}

	// Fallback to `lastCompiling` ONLY if `cu`'s current bytes match `f.sha256` (`REQ-editor-navigation`).
	curBytes, ok := s.currentBytesForURI(snap, cu)
	if ok {
		curHash := sha256.Sum256(curBytes)
		for _, cs := range ctxStates {
			if cs.lastCompiling != nil {
				if f := cs.lastCompiling.byURI[cu]; f != nil && f.sha256 == curHash {
					return cs.lastCompiling, f
				}
			}
		}
	}

	// If `cu` is one of the 14 embedded WKTs opened directly before any workspace file imported it,
	// compile the embedded WKTs on demand so navigation and hover work inside WKT files too.
	if s.wkt != nil {
		if _, isWKT := s.wkt.imByURI[cu]; isWKT {
			if wktFiles, err := schema.CompileEmbeddedWellKnownFiles(); err == nil {
				lf := make(linker.Files, 0, len(wktFiles))
				for _, p := range slices.Sorted(maps.Keys(wktFiles)) {
					if lFile, ok := wktFiles[p].(linker.File); ok {
						lf = append(lf, lFile)
					}
				}
				wktIdx := buildSemanticIndex(nil, lf, s.wkt, snap.enc)
				if f := wktIdx.byURI[cu]; f != nil {
					return wktIdx, f
				}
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

// allActiveIndexes returns one active `*semanticIndex` per discovered context (`latest` if compiling,
// otherwise `lastCompiling`) in deterministic key order.
func (s *Server) allActiveIndexes() []*semanticIndex {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*semanticIndex
	for _, k := range slices.Sorted(maps.Keys(s.contexts)) {
		cs := s.contexts[k]
		if cs.latest != nil {
			out = append(out, cs.latest)
		} else if cs.lastCompiling != nil {
			out = append(out, cs.lastCompiling)
		}
	}
	return out
}

func (s *Server) isUnmodifiedInSnapshot(snap *Snapshot, f *indexedFile) bool {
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
	idx, f := s.resolveFileIndex(snap, params.TextDocument.URI)
	if idx == nil || f == nil {
		return nil, nil
	}
	offset := f.mapper.PositionOffset(params.Position)
	sb, ok := f.spanAtOffset(offset)
	if !ok {
		return nil, nil
	}

	if strings.HasPrefix(sb.targetKey, "pkg:") {
		pkgName := strings.TrimPrefix(sb.targetKey, "pkg:")
		decls := idx.pkgDecls[pkgName]
		var locs protocol.LocationSlice
		seen := make(map[string]bool)
		for _, d := range decls {
			if df := idx.byURI[d.uri]; df != nil && !s.isUnmodifiedInSnapshot(snap, df) {
				continue
			}
			locKey := fmt.Sprintf("%s:%d:%d", d.uri, d.nameRange.Start.Line, d.nameRange.Start.Character)
			if !seen[locKey] {
				seen[locKey] = true
				locs = append(locs, protocol.Location{URI: d.uri, Range: d.nameRange})
			}
		}
		if len(locs) == 0 {
			return nil, nil
		}
		return locs, nil
	}

	decl := idx.decls[sb.targetKey]
	if decl == nil {
		return nil, nil
	}
	return &protocol.Location{
		URI:   decl.uri,
		Range: decl.nameRange,
	}, nil
}

// References resolves `textDocument/references` across all active contexts sharing the target declaration (`REQ-editor-navigation`).
func (s *Server) References(_ context.Context, params *protocol.ReferenceParams) ([]protocol.Location, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
	idx, f := s.resolveFileIndex(snap, params.TextDocument.URI)
	if idx == nil || f == nil {
		return nil, nil
	}
	offset := f.mapper.PositionOffset(params.Position)
	sb, ok := f.spanAtOffset(offset)
	if !ok {
		return nil, nil
	}
	decl := idx.decls[sb.targetKey]
	if decl == nil {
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

	for _, candIdx := range append([]*semanticIndex{idx}, s.allActiveIndexes()...) {
		if candIdx == nil {
			continue
		}
		candDecl := candIdx.decls[sb.targetKey]
		if candDecl == nil {
			continue
		}
		if !strings.HasPrefix(sb.targetKey, "pkg:") && candDecl.uri != decl.uri {
			continue
		}
		for _, occ := range candIdx.refs[sb.targetKey] {
			if occ.isDecl && !includeDecl {
				continue
			}
			if of := candIdx.byURI[occ.uri]; of != nil && !s.isUnmodifiedInSnapshot(snap, of) {
				continue
			}
			lk := locKey{occ.uri, occ.rng.Start.Line, occ.rng.Start.Character, occ.rng.End.Line, occ.rng.End.Character}
			if seen[lk] {
				continue
			}
			seen[lk] = true
			out = append(out, protocol.Location{URI: occ.uri, Range: occ.rng})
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

// DocumentSymbol serves hierarchical document symbols for `.proto` files (`REQ-editor-navigation`).
func (s *Server) DocumentSymbol(_ context.Context, params *protocol.DocumentSymbolParams) (protocol.DocumentSymbolResult, error) {
	if params == nil {
		return protocol.DocumentSymbolSlice{}, nil
	}
	snap := s.takeSnapshot()
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	if _, f := s.resolveFileIndex(snap, cu); f != nil {
		return protocol.DocumentSymbolSlice(slices.Clone(f.docSymbols)), nil
	}
	// Uncompiled `.proto` buffer fallback: parse syntax AST directly so outline symbols remain live.
	if strings.HasSuffix(string(cu), ".proto") {
		if raw, ok := s.currentBytesForURI(snap, cu); ok {
			if astFile := parseProtoLenient(string(cu), raw); astFile != nil {
				m := protocol.NewMapper(raw, snap.enc)
				return protocol.DocumentSymbolSlice(buildASTDocumentSymbols(astFile, m)), nil
			}
		}
	}
	return protocol.DocumentSymbolSlice{}, nil
}

// Symbols serves `workspace/symbol` queries across all discovered contexts (`REQ-editor-navigation`).
func (s *Server) Symbols(_ context.Context, params *protocol.WorkspaceSymbolParams) (protocol.WorkspaceSymbolResult, error) {
	snap := s.takeSnapshot()
	query := ""
	if params != nil {
		query = strings.ToLower(strings.TrimSpace(params.Query))
	}

	type wsKey struct {
		u    uri.URI
		name string
		line uint32
		char uint32
	}
	seen := make(map[wsKey]bool)
	var out protocol.WorkspaceSymbolSlice

	for _, idx := range s.allActiveIndexes() {
		for _, k := range slices.Sorted(maps.Keys(idx.decls)) {
			d := idx.decls[k]
			if d.kind == declFile || d.kind == declPackage {
				continue
			}
			if df := idx.byURI[d.uri]; df != nil && !s.isUnmodifiedInSnapshot(snap, df) {
				continue
			}
			if query != "" &&
				!strings.Contains(strings.ToLower(d.name), query) &&
				!strings.Contains(strings.ToLower(d.fullName), query) {
				continue
			}
			wk := wsKey{d.uri, d.fullName, d.nameRange.Start.Line, d.nameRange.Start.Character}
			if seen[wk] {
				continue
			}
			seen[wk] = true
			container := d.pkg
			if dot := strings.LastIndexByte(d.fullName, '.'); dot >= 0 {
				container = d.fullName[:dot]
			}
			var containerPtr *string
			if container != "" {
				c := container
				containerPtr = &c
			}
			out = append(out, protocol.WorkspaceSymbol{
				BaseSymbolInformation: protocol.BaseSymbolInformation{
					Name:          d.name,
					Kind:          d.symKind,
					ContainerName: containerPtr,
				},
				Location: &protocol.Location{
					URI:   d.uri,
					Range: d.nameRange,
				},
			})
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
