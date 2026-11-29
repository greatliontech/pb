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
	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"github.com/greatliontech/protoc-go/wkt"
	"github.com/greatliontech/protoc-go/workspace"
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
	isAnyURL       bool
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

// indexedFile holds the immutable CST, descriptor, mapper, and semantic spans of one `.proto` file.
type indexedFile struct {
	importPath    string
	absPath       string
	uri           uri.URI
	text          []byte
	sha256        [32]byte
	owned         bool
	isWKT         bool
	mapper        *protocol.Mapper
	tree          *syntax.Tree
	fd            protoreflect.FileDescriptor
	unusedImports map[string]bool
	docSymbols    []protocol.DocumentSymbol
	spans         []spanBinding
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
	enc             protocol.PositionEncodingKind
	wsSnap          *workspace.Snapshot
	byURI           map[uri.URI]*indexedFile
	byImport        map[string]*indexedFile
	decls           map[string]*declSymbol     // canonical key -> primary declaration
	groupLowerDecls map[string]*declSymbol     // `sym:<scope>.<lower_group_name>` -> canonical group declaration
	pkgDecls        map[string][]*declSymbol   // pkgName -> all `package <pkg>;` declarations across files
	refs            map[string][]refOccurrence // canonical key -> all occurrences (including decls)
	allComps        []compoundRefUpdate        // all qualified/unqualified type & extension references for package rename
	extsByMsg       map[protoreflect.FullName][]protoreflect.ExtensionDescriptor
}

func (idx *semanticIndex) lookupOccupiedSymbol(symKey string) *declSymbol {
	if d := idx.decls[symKey]; d != nil {
		return d
	}
	return idx.groupLowerDecls[symKey]
}

type compoundRefUpdate struct {
	uri      uri.URI
	owned    bool
	isWKT    bool
	target   *declSymbol
	compound compoundRefInfo
}

type identSegment struct {
	text string
	span span.Span
}

func buildSemanticIndex(
	world *schema.World,
	wsSnap *workspace.Snapshot,
	compRes *workspace.CompileResult,
	wktB *wktBundle,
	enc protocol.PositionEncodingKind,
) *semanticIndex {
	var set *descriptor.Set
	var syms *compile.SymbolTable
	if compRes != nil {
		set = compRes.Set()
		syms = compRes.Symbols()
	}
	return buildSemanticIndexFromSet(world, wsSnap, set, syms, wktB, enc)
}

func buildSemanticIndexFromSet(
	world *schema.World,
	wsSnap *workspace.Snapshot,
	set *descriptor.Set,
	syms *compile.SymbolTable,
	wktB *wktBundle,
	enc protocol.PositionEncodingKind,
) *semanticIndex {
	idx := &semanticIndex{
		enc:             enc,
		wsSnap:          wsSnap,
		byURI:           make(map[uri.URI]*indexedFile),
		byImport:        make(map[string]*indexedFile),
		decls:           make(map[string]*declSymbol),
		groupLowerDecls: make(map[string]*declSymbol),
		pkgDecls:        make(map[string][]*declSymbol),
		refs:            make(map[string][]refOccurrence),
		extsByMsg:       make(map[protoreflect.FullName][]protoreflect.ExtensionDescriptor),
	}

	var providers map[string]int
	if world != nil {
		providers, _ = world.Providers()
	}

	// Collect all linked files in the transitive import and `option_dependency` closure (including WKTs and cached deps).
	var allFDs []protoreflect.FileDescriptor
	seenPath := make(map[string]bool)
	var collectFD func(fd protoreflect.FileDescriptor)
	collectFD = func(fd protoreflect.FileDescriptor) {
		if fd == nil || fd.IsPlaceholder() || seenPath[fd.Path()] {
			return
		}
		seenPath[fd.Path()] = true
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			collectFD(imps.Get(i).FileDescriptor)
		}
		if hasOpt, ok := fd.(interface {
			OptionImports() protoreflect.FileImports
		}); ok {
			oimps := hasOpt.OptionImports()
			for i := 0; i < oimps.Len(); i++ {
				odep := oimps.Get(i).FileDescriptor
				if odep != nil && odep.IsPlaceholder() && set != nil {
					if resolved, err := set.FindFileByPath(odep.Path()); err == nil {
						odep = resolved
					}
				}
				collectFD(odep)
			}
		}
		allFDs = append(allFDs, fd)
	}
	if set != nil {
		for _, f := range set.Files() {
			collectFD(f)
		}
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
		if schema.IsWellKnownImport(impPath) && wktB != nil {
			isWKT = true
			fileURI = wktB.uriByIm[impPath]
			absPath, _ = uriToFilePath(fileURI)
			rawText = wktB.byPath[impPath]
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

		var tree *syntax.Tree
		if wsSnap != nil {
			tree, _ = wsSnap.Tree(impPath)
		}
		if tree == nil {
			if isWKT {
				tree, _, _ = compile.CanonicalWKT(impPath)
			}
			if tree == nil {
				tree = parseProtoLenient(impPath, rawText)
			}
		}
		if tree == nil {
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
			tree:       tree,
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

	// Compute unused imports per owned file from `protoc-go/compile`'s `SymbolTable.IsFileUsed`.
	if syms != nil {
		for _, ixFile := range idx.byImport {
			if !ixFile.owned || ixFile.isWKT || ixFile.tree == nil {
				continue
			}
			for impDecl := range ixFile.tree.View().Imports() {
				if impDecl.Modifier() == syntax.ImportPublic {
					continue
				}
				depPath, ok := impDecl.UnquotedPath()
				if !ok {
					continue
				}
				if depIX := idx.byImport[depPath]; depIX != nil && hasPublicImport(depIX.fd) {
					continue
				}
				if !syms.IsFileUsed(ixFile.importPath, depPath) {
					if ixFile.unusedImports == nil {
						ixFile.unusedImports = make(map[string]bool)
					}
					ixFile.unusedImports[depPath] = true
				}
			}
		}
	}

	// Pass 2: index all declarations in deterministic file order.
	for _, impPath := range slices.Sorted(maps.Keys(idx.byImport)) {
		ixFile := idx.byImport[impPath]
		idx.indexFileDeclarations(ixFile)
		ixFile.docSymbols = buildCSTDocumentSymbols(ixFile.tree, ixFile.mapper)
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

func hasPublicImport(fd protoreflect.FileDescriptor) bool {
	if fd == nil {
		return false
	}
	imps := fd.Imports()
	for i := 0; i < imps.Len(); i++ {
		if imps.Get(i).IsPublic {
			return true
		}
	}
	return false
}

func parseProtoLenient(name string, src []byte) *syntax.Tree {
	return syntax.Parse(src, syntax.Options{File: name})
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

func spanRange(m *protocol.Mapper, sp span.Span) (int, int, protocol.Range, bool) {
	if m == nil || sp.Start < 0 || sp.End < sp.Start {
		return 0, 0, protocol.Range{}, false
	}
	return sp.Start, sp.End, m.OffsetRange(sp.Start, sp.End), true
}

func firstTokenOfNode(n cst.Node) (cst.Token, bool) {
	if n.IsZero() {
		return cst.Token{}, false
	}
	for tok := range n.Tokens() {
		return tok, true
	}
	return cst.Token{}, false
}

func extractLeadingComment(n cst.Node) string {
	firstTok, ok := firstTokenOfNode(n)
	if !ok {
		return ""
	}
	trivia := firstTok.LeadingSlice()
	if len(trivia) == 0 {
		return ""
	}

	// Keep the contiguous comment block immediately preceding `firstTok` (discarding earlier detached blocks separated by blank lines).
	var comments []string
	newlinesSinceComment := 0
	for _, tr := range trivia {
		switch tr.Kind() {
		case token.TriviaWhitespace:
		case token.TriviaNewline:
			if len(comments) > 0 {
				newlinesSinceComment++
			}
		case token.TriviaLineComment, token.TriviaBlockComment:
			if len(comments) > 0 && newlinesSinceComment >= 2 {
				comments = comments[:0]
			}
			comments = append(comments, stripProtoCommentText(tr.Text())...)
			raw := tr.Text()
			if strings.HasSuffix(raw, "\n") || strings.HasSuffix(raw, "\r") {
				newlinesSinceComment = 1
			} else {
				newlinesSinceComment = 0
			}
		}
	}
	if len(comments) == 0 || newlinesSinceComment >= 2 {
		return ""
	}
	return strings.TrimSpace(strings.Join(comments, "\n"))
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
	t := ixFile.tree
	m := ixFile.mapper
	fd := ixFile.fd
	if t == nil || m == nil || fd == nil {
		return
	}
	pkg := string(fd.Package())

	registerSym := func(desc protoreflect.Descriptor, kind declKind, sk protocol.SymbolKind, declNode cst.Node, nameSpan span.Span) *declSymbol {
		if desc == nil || nameSpan.End <= nameSpan.Start {
			return nil
		}
		ns, ne, nRng, ok := spanRange(m, nameSpan)
		if !ok {
			return nil
		}
		_, _, fRng, okF := spanRange(m, declNode.Span())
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
			leadingComment: extractLeadingComment(declNode),
			deprecated:     isDescriptorDeprecated(desc),
		}
		idx.addDecl(ixFile, sym, true)
		return sym
	}

	registerGroupSym := func(subMD protoreflect.MessageDescriptor, declNode cst.Node, nameSpan span.Span) {
		sym := registerSym(subMD, declMessage, protocol.SymbolKindStruct, declNode, nameSpan)
		if sym == nil {
			return
		}
		lowerName := strings.ToLower(sym.name)
		lowerFull := lowerName
		if dot := strings.LastIndexByte(sym.fullName, '.'); dot >= 0 {
			lowerFull = sym.fullName[:dot+1] + lowerName
		}
		lowerKey := "sym:" + lowerFull
		if idx.groupLowerDecls[lowerKey] == nil {
			idx.groupLowerDecls[lowerKey] = sym
		}
	}

	var walkMsgBody func(md protoreflect.MessageDescriptor, body cst.Node)
	walkMsgBody = func(md protoreflect.MessageDescriptor, body cst.Node) {
		if md == nil {
			return
		}
		for ch := range body.ChildNodes() {
			switch ch.Kind() {
			case cst.KindFieldDecl:
				fldView, _ := syntax.CastFieldDecl(ch)
				if nm, ok := fldView.NameToken(); ok {
					fld := md.Fields().ByName(protoreflect.Name(nm.Text()))
					registerSym(fld, declField, protocol.SymbolKindField, ch, nm.Span())
				}
			case cst.KindGroupDecl:
				grpView, _ := syntax.CastGroupDecl(ch)
				if nm, ok := grpView.NameToken(); ok {
					// Group declares both a lowercase field and the group MessageDescriptor;
					// bind the identifier to the MessageDescriptor and reserve the lowercase key.
					subMD := md.Messages().ByName(protoreflect.Name(nm.Text()))
					registerGroupSym(subMD, ch, nm.Span())
					walkMsgBody(subMD, ch)
				}
			case cst.KindOneofDecl:
				ooView, _ := syntax.CastOneofDecl(ch)
				if nm, ok := ooView.NameToken(); ok {
					od := md.Oneofs().ByName(protoreflect.Name(nm.Text()))
					registerSym(od, declOneof, protocol.SymbolKindStruct, ch, nm.Span())
				}
				for och := range ch.ChildNodes() {
					switch och.Kind() {
					case cst.KindFieldDecl:
						ofView, _ := syntax.CastFieldDecl(och)
						if nm, ok := ofView.NameToken(); ok {
							fld := md.Fields().ByName(protoreflect.Name(nm.Text()))
							registerSym(fld, declField, protocol.SymbolKindField, och, nm.Span())
						}
					case cst.KindGroupDecl:
						ogView, _ := syntax.CastGroupDecl(och)
						if nm, ok := ogView.NameToken(); ok {
							subMD := md.Messages().ByName(protoreflect.Name(nm.Text()))
							registerGroupSym(subMD, och, nm.Span())
							walkMsgBody(subMD, och)
						}
					}
				}
			case cst.KindMessageDecl:
				msgView, _ := syntax.CastMessageDecl(ch)
				if nm, ok := msgView.NameToken(); ok {
					subMD := md.Messages().ByName(protoreflect.Name(nm.Text()))
					registerSym(subMD, declMessage, protocol.SymbolKindClass, ch, nm.Span())
					walkMsgBody(subMD, ch)
				}
			case cst.KindEnumDecl:
				enumView, _ := syntax.CastEnumDecl(ch)
				if nm, ok := enumView.NameToken(); ok {
					ed := md.Enums().ByName(protoreflect.Name(nm.Text()))
					registerSym(ed, declEnum, protocol.SymbolKindEnum, ch, nm.Span())
					walkEnumBody(ed, enumView, registerSym)
				}
			case cst.KindExtendDecl:
				extView, _ := syntax.CastExtendDecl(ch)
				walkExtendDecls(md.Extensions(), md.Messages(), extView, registerSym, registerGroupSym, walkMsgBody)
			}
		}
	}

	for ch := range t.Root().ChildNodes() {
		switch ch.Kind() {
		case cst.KindPackageDecl:
			pkgView, _ := syntax.CastPackageDecl(ch)
			if qName, ok := pkgView.Name(); ok && qName.Text() != "" {
				pkgName := qName.Text()
				ns, ne, nRng, okR := spanRange(m, qName.Node().Span())
				if okR {
					_, _, fRng, okF := spanRange(m, ch.Span())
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
						leadingComment: extractLeadingComment(ch),
					}
					idx.addDecl(ixFile, sym, true)
				}
			}
		case cst.KindMessageDecl:
			msgView, _ := syntax.CastMessageDecl(ch)
			if nm, ok := msgView.NameToken(); ok {
				md := fd.Messages().ByName(protoreflect.Name(nm.Text()))
				registerSym(md, declMessage, protocol.SymbolKindClass, ch, nm.Span())
				walkMsgBody(md, ch)
			}
		case cst.KindEnumDecl:
			enumView, _ := syntax.CastEnumDecl(ch)
			if nm, ok := enumView.NameToken(); ok {
				ed := fd.Enums().ByName(protoreflect.Name(nm.Text()))
				registerSym(ed, declEnum, protocol.SymbolKindEnum, ch, nm.Span())
				walkEnumBody(ed, enumView, registerSym)
			}
		case cst.KindExtendDecl:
			extView, _ := syntax.CastExtendDecl(ch)
			walkExtendDecls(fd.Extensions(), fd.Messages(), extView, registerSym, registerGroupSym, walkMsgBody)
		case cst.KindServiceDecl:
			svcView, _ := syntax.CastServiceDecl(ch)
			if nm, ok := svcView.NameToken(); ok {
				sd := fd.Services().ByName(protoreflect.Name(nm.Text()))
				registerSym(sd, declService, protocol.SymbolKindInterface, ch, nm.Span())
				if sd != nil {
					for mtdView := range svcView.Methods() {
						if mnm, mOK := mtdView.NameToken(); mOK {
							mtd := sd.Methods().ByName(protoreflect.Name(mnm.Text()))
							registerSym(mtd, declMethod, protocol.SymbolKindMethod, mtdView.Node(), mnm.Span())
						}
					}
				}
			}
		}
	}
}

func walkEnumBody(
	ed protoreflect.EnumDescriptor,
	enumView syntax.EnumDecl,
	registerSym func(protoreflect.Descriptor, declKind, protocol.SymbolKind, cst.Node, span.Span) *declSymbol,
) {
	if ed == nil {
		return
	}
	for ev := range enumView.Values() {
		if nm, ok := ev.NameToken(); ok {
			evd := ed.Values().ByName(protoreflect.Name(nm.Text()))
			registerSym(evd, declEnumValue, protocol.SymbolKindEnumMember, ev.Node(), nm.Span())
		}
	}
}

func walkExtendDecls(
	exts protoreflect.ExtensionDescriptors,
	msgs protoreflect.MessageDescriptors,
	extView syntax.ExtendDecl,
	registerSym func(protoreflect.Descriptor, declKind, protocol.SymbolKind, cst.Node, span.Span) *declSymbol,
	registerGroupSym func(protoreflect.MessageDescriptor, cst.Node, span.Span),
	walkMsgBody func(protoreflect.MessageDescriptor, cst.Node),
) {
	for ch := range extView.Node().ChildNodes() {
		switch ch.Kind() {
		case cst.KindFieldDecl:
			fd, _ := syntax.CastFieldDecl(ch)
			if nm, ok := fd.NameToken(); ok {
				xd := exts.ByName(protoreflect.Name(nm.Text()))
				registerSym(xd, declExtension, protocol.SymbolKindField, ch, nm.Span())
			}
		case cst.KindGroupDecl:
			gd, _ := syntax.CastGroupDecl(ch)
			if nm, ok := gd.NameToken(); ok {
				subMD := msgs.ByName(protoreflect.Name(nm.Text()))
				registerGroupSym(subMD, ch, nm.Span())
				walkMsgBody(subMD, ch)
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

func extractTypeRefSegments(tr syntax.TypeRef) (span.Span, string, bool, []identSegment, bool) {
	if tr.IsZero() {
		return span.Span{}, "", false, nil, false
	}
	if q, ok := tr.Qualified(); ok {
		var segs []identSegment
		for tok := range q.Segments() {
			segs = append(segs, identSegment{text: tok.Text(), span: tok.Span()})
		}
		if len(segs) == 0 {
			return span.Span{}, "", false, nil, false
		}
		return q.Node().Span(), q.Text(), q.IsRootQualified(), segs, true
	}
	tok, ok := tr.SingleToken()
	if !ok || protoScalarTypes[tok.Text()] {
		return span.Span{}, "", false, nil, false
	}
	return tok.Span(), tok.Text(), false, []identSegment{{text: tok.Text(), span: tok.Span()}}, true
}

func extractOptionPartSegments(part syntax.OptionNamePart) (span.Span, string, bool, []identSegment, bool) {
	if !part.IsExtension() {
		return span.Span{}, "", false, nil, false
	}
	if q, ok := part.Qualified(); ok {
		var segs []identSegment
		for tok := range q.Segments() {
			segs = append(segs, identSegment{text: tok.Text(), span: tok.Span()})
		}
		if len(segs) == 0 {
			return span.Span{}, "", false, nil, false
		}
		return q.Node().Span(), q.Text(), q.IsRootQualified(), segs, true
	}
	tok, ok := part.Node().FirstChildToken(token.KindIdent)
	if !ok {
		return span.Span{}, "", false, nil, false
	}
	return tok.Span(), tok.Text(), false, []identSegment{{text: tok.Text(), span: tok.Span()}}, true
}

func extractBracketedFieldSegments(mfName syntax.MessageFieldName) (isAnyURL bool, fullSpan span.Span, rawText string, hasDot bool, segs []identSegment, ok bool) {
	if !mfName.IsBracketed() {
		return false, span.Span{}, "", false, nil, false
	}
	type byteAt struct {
		b   byte
		off int
	}
	var chars []byteAt
	for tok := range mfName.Node().ChildTokens() {
		if tok.Kind() != token.KindURLChars {
			continue
		}
		base := tok.Span().Start
		txt := tok.Text()
		for i := range len(txt) {
			chars = append(chars, byteAt{b: txt[i], off: base + i})
		}
	}
	if len(chars) == 0 {
		return false, span.Span{}, "", false, nil, false
	}
	typeStart := 0
	for i := len(chars) - 1; i >= 0; i-- {
		if chars[i].b == '/' {
			isAnyURL = true
			typeStart = i + 1
			break
		}
	}
	if typeStart >= len(chars) {
		return isAnyURL, span.Span{}, "", false, nil, false
	}
	rawSpanStart := chars[typeStart].off
	idx := typeStart
	if chars[idx].b == '.' {
		hasDot = true
		idx++
	}
	var rawParts []string
	for idx < len(chars) {
		if chars[idx].b == '.' {
			idx++
			continue
		}
		runStart := idx
		var sb strings.Builder
		for idx < len(chars) && chars[idx].b != '.' {
			sb.WriteByte(chars[idx].b)
			idx++
		}
		txt := sb.String()
		rawParts = append(rawParts, txt)
		segs = append(segs, identSegment{
			text: txt,
			span: span.Span{Start: chars[runStart].off, End: chars[idx-1].off + 1},
		})
	}
	if len(segs) == 0 {
		return isAnyURL, span.Span{}, "", false, nil, false
	}
	rawText = strings.Join(rawParts, ".")
	if hasDot {
		rawText = "." + rawText
	}
	fullSpan = span.Span{Start: rawSpanStart, End: chars[len(chars)-1].off + 1}
	return isAnyURL, fullSpan, rawText, hasDot, segs, true
}

func canonicalFieldDeclKey(fld protoreflect.FieldDescriptor) string {
	if fld == nil {
		return ""
	}
	if fld.Kind() == protoreflect.GroupKind && fld.Message() != nil {
		return "sym:" + string(fld.Message().FullName())
	}
	return "sym:" + string(fld.FullName())
}

func (idx *semanticIndex) bindSegmentedReference(
	ixFile *indexedFile,
	refSpan span.Span,
	rawText string,
	hasLeadingDot bool,
	segs []identSegment,
	target protoreflect.Descriptor,
	enclosingScope string,
) {
	idx.bindSegmentedReferenceWithContext(
		ixFile,
		refSpan,
		rawText,
		hasLeadingDot,
		segs,
		target,
		enclosingScope,
		string(ixFile.fd.Package()),
		false,
	)
}

func (idx *semanticIndex) bindSegmentedReferenceWithContext(
	ixFile *indexedFile,
	refSpan span.Span,
	rawText string,
	hasLeadingDot bool,
	segs []identSegment,
	target protoreflect.Descriptor,
	enclosingScope string,
	filePkg string,
	isAnyURL bool,
) {
	if target == nil || len(segs) == 0 {
		return
	}
	if fld, ok := target.(protoreflect.FieldDescriptor); ok && fld.Kind() == protoreflect.GroupKind && fld.Message() != nil {
		target = fld.Message()
	}
	targetKey := "sym:" + string(target.FullName())
	targetSym := idx.decls[targetKey]
	if targetSym == nil {
		return
	}
	cs, ce, cRng, ok := spanRange(ixFile.mapper, refSpan)
	if !ok {
		return
	}
	comp := &compoundRefInfo{
		startByte:      cs,
		endByte:        ce,
		rng:            cRng,
		rawText:        rawText,
		hasLeadingDot:  hasLeadingDot,
		isAnyURL:       isAnyURL,
		targetKey:      targetKey,
		filePkg:        filePkg,
		enclosingScope: enclosingScope,
	}
	idx.allComps = append(idx.allComps, compoundRefUpdate{
		uri:      ixFile.uri,
		owned:    ixFile.owned,
		isWKT:    ixFile.isWKT,
		target:   targetSym,
		compound: *comp,
	})

	if len(segs) == 1 && !hasLeadingDot {
		if protoScalarTypes[segs[0].text] {
			return
		}
		idx.addRef(ixFile, cs, ce, targetKey, comp)
		return
	}

	// Walk right-to-left: last component -> target, parent components -> enclosing messages,
	// remaining prefix components -> target file's package (`pkg:<pkg>`).
	curDesc := target
	i := len(segs) - 1
	for ; i >= 0 && curDesc != nil; i-- {
		seg := segs[i]
		nameMatch := string(curDesc.Name()) == seg.text ||
			(curDesc == target && strings.ToLower(string(curDesc.Name())) == seg.text)
		if !nameMatch {
			break
		}
		k := "sym:" + string(curDesc.FullName())
		if idx.decls[k] != nil && seg.span.End > seg.span.Start {
			if curDesc == target {
				idx.addRef(ixFile, seg.span.Start, seg.span.End, k, comp)
			} else {
				idx.addRef(ixFile, seg.span.Start, seg.span.End, k, nil)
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
		var parts []string
		for j := 0; j <= i; j++ {
			parts = append(parts, segs[j].text)
		}
		pkgPrefix := strings.Join(parts, ".")
		pkgKey := "pkg:" + pkgPrefix
		if len(idx.pkgDecls[pkgPrefix]) > 0 {
			pStart := segs[0].span.Start
			pEnd := segs[i].span.End
			if pEnd > pStart {
				idx.addRef(ixFile, pStart, pEnd, pkgKey, comp)
			}
		}
	}
}

func (idx *semanticIndex) indexFileReferences(ixFile *indexedFile) {
	t := ixFile.tree
	fd := ixFile.fd
	if t == nil || fd == nil {
		return
	}
	filePkg := string(fd.Package())

	visibleFiles := collectVisibleFiles(fd)
	optionFiles := collectOptionVisibleFiles(fd, idx.byImport)

	resolveTypeInScope := func(raw string, scope string) protoreflect.Descriptor {
		if raw == "" || protoScalarTypes[raw] {
			return nil
		}
		if strings.HasPrefix(raw, ".") {
			return findVisibleDescriptor(visibleFiles, protoreflect.FullName(strings.TrimPrefix(raw, ".")))
		}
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

	resolveExtInScope := func(raw string, extendee protoreflect.FullName, scope string) protoreflect.ExtensionDescriptor {
		if raw == "" {
			return nil
		}
		checkCand := func(cand string) protoreflect.ExtensionDescriptor {
			return findVisibleExtension(optionFiles, protoreflect.FullName(cand), extendee)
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

	var walkValue func(val cst.Element, fieldDesc protoreflect.FieldDescriptor, scope string)
	walkValue = func(val cst.Element, fieldDesc protoreflect.FieldDescriptor, scope string) {
		if fieldDesc == nil {
			return
		}
		if tok, ok := val.AsToken(); ok {
			if tok.Kind() == token.KindIdent && fieldDesc.Kind() == protoreflect.EnumKind && fieldDesc.Enum() != nil {
				if evd := fieldDesc.Enum().Values().ByName(protoreflect.Name(tok.Text())); evd != nil {
					sp := tok.Span()
					if sp.End > sp.Start {
						idx.addRef(ixFile, sp.Start, sp.End, "sym:"+string(evd.FullName()), nil)
					}
				}
			}
			return
		}
		nd, ok := val.AsNode()
		if !ok {
			return
		}
		switch nd.Kind() {
		case cst.KindArrayLiteral:
			arr, _ := syntax.CastArrayLiteral(nd)
			for elem := range arr.Elements() {
				walkValue(elem, fieldDesc, scope)
			}
		case cst.KindMessageLiteral:
			if (fieldDesc.Kind() != protoreflect.MessageKind && fieldDesc.Kind() != protoreflect.GroupKind) || fieldDesc.Message() == nil {
				return
			}
			var walkMsgLit func(lit syntax.MessageLiteral, msgDesc protoreflect.MessageDescriptor)
			walkMsgLit = func(lit syntax.MessageLiteral, msgDesc protoreflect.MessageDescriptor) {
				if lit.IsZero() || msgDesc == nil {
					return
				}
				litScope := ""
				if p := msgDesc.Parent(); p != nil {
					litScope = string(p.FullName())
				}
				litPkg := ""
				if pf := msgDesc.ParentFile(); pf != nil {
					litPkg = string(pf.Package())
				}
				for mf := range lit.Fields() {
					mfName, hasName := mf.Name()
					if !hasName {
						continue
					}
					if mfName.IsBracketed() {
						isAnyURL, fullSp, rawTxt, hasDot, segs, okSeg := extractBracketedFieldSegments(mfName)
						if !okSeg {
							continue
						}
						if isAnyURL {
							cleanType := strings.TrimPrefix(rawTxt, ".")
							if anyMsg := findVisibleDescriptor(optionFiles, protoreflect.FullName(cleanType)); anyMsg != nil {
								idx.bindSegmentedReferenceWithContext(ixFile, fullSp, rawTxt, hasDot, segs, anyMsg, litScope, litPkg, true)
								if subMD, okM := anyMsg.(protoreflect.MessageDescriptor); okM {
									if valEl, okV := mf.ValueElement(); okV {
										if subNode, okN := valEl.AsNode(); okN && subNode.Kind() == cst.KindMessageLiteral {
											subLit, _ := syntax.CastMessageLiteral(subNode)
											walkMsgLit(subLit, subMD)
										}
									}
								}
							}
							continue
						}
						xd := resolveExtInScope(rawTxt, msgDesc.FullName(), litScope)
						if xd != nil {
							idx.bindSegmentedReferenceWithContext(ixFile, fullSp, rawTxt, hasDot, segs, xd, litScope, litPkg, false)
							if valEl, okV := mf.ValueElement(); okV {
								walkValue(valEl, xd, scope)
							}
							continue
						}
						if descriptor.IsMessageSetDescriptor(msgDesc) {
							if extMD, okM := resolveTypeInScope(rawTxt, litScope).(protoreflect.MessageDescriptor); okM {
								var msetXD protoreflect.ExtensionDescriptor
								for i := 0; i < extMD.Extensions().Len(); i++ {
									candXD := extMD.Extensions().Get(i)
									if candXD.ContainingMessage() != nil &&
										candXD.ContainingMessage().FullName() == msgDesc.FullName() &&
										candXD.Kind() == protoreflect.MessageKind &&
										candXD.Cardinality() == protoreflect.Optional &&
										candXD.Message() != nil &&
										candXD.Message().FullName() == extMD.FullName() {
										msetXD = candXD
										break
									}
								}
								if msetXD != nil {
									idx.bindSegmentedReferenceWithContext(ixFile, fullSp, rawTxt, hasDot, segs, extMD, litScope, litPkg, false)
									if valEl, okV := mf.ValueElement(); okV {
										walkValue(valEl, msetXD, scope)
									}
								}
							}
						}
						continue
					}
					if ident, okI := mfName.IdentToken(); okI {
						subF := msgDesc.Fields().ByName(protoreflect.Name(ident.Text()))
						if subF == nil {
							// Group fields in textproto literals may use the capitalized message name.
							for i := 0; i < msgDesc.Fields().Len(); i++ {
								cand := msgDesc.Fields().Get(i)
								if cand.Kind() == protoreflect.GroupKind && cand.Message() != nil && string(cand.Message().Name()) == ident.Text() {
									subF = cand
									break
								}
							}
						}
						if subF != nil {
							sp := ident.Span()
							fKey := canonicalFieldDeclKey(subF)
							if sp.End > sp.Start && fKey != "" && idx.decls[fKey] != nil {
								idx.addRef(ixFile, sp.Start, sp.End, fKey, nil)
							}
							if valEl, okV := mf.ValueElement(); okV {
								walkValue(valEl, subF, scope)
							}
						}
					}
				}
			}
			litView, _ := syntax.CastMessageLiteral(nd)
			walkMsgLit(litView, fieldDesc.Message())
		}
	}

	walkOptionPartsAndVal := func(optName syntax.OptionName, valEl cst.Element, hasVal bool, optionsMsgName protoreflect.FullName, scope string) {
		if optName.IsZero() {
			return
		}
		var parts []syntax.OptionNamePart
		for p := range optName.Parts() {
			parts = append(parts, p)
		}
		if len(parts) == 0 {
			return
		}
		curMsg, _ := findOptionsMessage(optionFiles, optionsMsgName)
		var lastField protoreflect.FieldDescriptor
		for i, part := range parts {
			if curMsg == nil {
				lastField = nil
				break
			}
			if part.IsExtension() {
				pSpan, rawTxt, hasDot, segs, okS := extractOptionPartSegments(part)
				if !okS {
					lastField = nil
					break
				}
				xd := resolveExtInScope(rawTxt, curMsg.FullName(), scope)
				if xd == nil {
					lastField = nil
					break
				}
				idx.bindSegmentedReference(ixFile, pSpan, rawTxt, hasDot, segs, xd, scope)
				lastField = xd
			} else if ident, okI := part.Node().FirstChildToken(token.KindIdent); okI {
				fld := curMsg.Fields().ByName(protoreflect.Name(ident.Text()))
				if fld == nil {
					lastField = nil
					break
				}
				sp := ident.Span()
				fKey := canonicalFieldDeclKey(fld)
				if sp.End > sp.Start && fKey != "" && idx.decls[fKey] != nil {
					idx.addRef(ixFile, sp.Start, sp.End, fKey, nil)
				}
				lastField = fld
			} else {
				lastField = nil
				break
			}
			if i+1 < len(parts) {
				if lastField != nil && (lastField.Kind() == protoreflect.MessageKind || lastField.Kind() == protoreflect.GroupKind) {
					curMsg = lastField.Message()
				} else {
					curMsg = nil
				}
			}
		}
		if lastField != nil && hasVal {
			walkValue(valEl, lastField, scope)
		}
	}

	walkOptionDecl := func(opt syntax.OptionDecl, optionsMsgName protoreflect.FullName, scope string) {
		nm, ok := opt.Name()
		if !ok {
			return
		}
		valEl, hasVal := opt.ValueElement()
		walkOptionPartsAndVal(nm, valEl, hasVal, optionsMsgName, scope)
	}

	walkCompactOptions := func(co syntax.CompactOptions, hasCO bool, optionsMsgName protoreflect.FullName, ownerField protoreflect.FieldDescriptor, scope string) {
		if !hasCO {
			return
		}
		for oa := range co.Entries() {
			nm, okN := oa.Name()
			if !okN {
				continue
			}
			valEl, hasVal := oa.ValueElement()
			if ownerField != nil && nm.Canonical() == "default" {
				if hasVal {
					walkValue(valEl, ownerField, scope)
				}
				continue
			}
			walkOptionPartsAndVal(nm, valEl, hasVal, optionsMsgName, scope)
		}
	}

	bindFieldDescType := func(tr syntax.TypeRef, hasTR bool, fld protoreflect.FieldDescriptor, scope string) {
		if !hasTR || fld == nil {
			return
		}
		refSp, rawTxt, hasDot, segs, okS := extractTypeRefSegments(tr)
		if !okS {
			return
		}
		switch fld.Kind() {
		case protoreflect.MessageKind, protoreflect.GroupKind:
			if fld.Message() != nil && !fld.IsMap() {
				idx.bindSegmentedReference(ixFile, refSp, rawTxt, hasDot, segs, fld.Message(), scope)
			}
		case protoreflect.EnumKind:
			if fld.Enum() != nil {
				idx.bindSegmentedReference(ixFile, refSp, rawTxt, hasDot, segs, fld.Enum(), scope)
			}
		}
	}

	var walkMsgRefs func(md protoreflect.MessageDescriptor, body cst.Node)
	var walkExtendRefs func(exts protoreflect.ExtensionDescriptors, msgs protoreflect.MessageDescriptors, extView syntax.ExtendDecl, scope string)
	walkExtendRefs = func(exts protoreflect.ExtensionDescriptors, msgs protoreflect.MessageDescriptors, extView syntax.ExtendDecl, scope string) {
		var extendeeMD protoreflect.MessageDescriptor
		for fldView := range extView.Fields() {
			if nm, ok := fldView.NameToken(); ok {
				if xd := exts.ByName(protoreflect.Name(nm.Text())); xd != nil {
					extendeeMD = xd.ContainingMessage()
					break
				}
			}
		}
		if extendeeMD == nil {
			for grpView := range extView.Groups() {
				if nm, ok := grpView.NameToken(); ok {
					if xd := exts.ByName(protoreflect.Name(strings.ToLower(nm.Text()))); xd != nil {
						extendeeMD = xd.ContainingMessage()
						break
					}
				}
			}
		}
		if extTR, hasTR := extView.Extendee(); hasTR {
			refSp, rawTxt, hasDot, segs, okS := extractTypeRefSegments(extTR)
			if extendeeMD == nil && okS {
				if resolved, okM := resolveTypeInScope(rawTxt, scope).(protoreflect.MessageDescriptor); okM {
					extendeeMD = resolved
				}
			}
			if extendeeMD != nil && okS {
				idx.bindSegmentedReference(ixFile, refSp, rawTxt, hasDot, segs, extendeeMD, scope)
			}
		}
		for ch := range extView.Node().ChildNodes() {
			switch ch.Kind() {
			case cst.KindFieldDecl:
				fn, _ := syntax.CastFieldDecl(ch)
				if nm, ok := fn.NameToken(); ok {
					xd := exts.ByName(protoreflect.Name(nm.Text()))
					tr, hasTR := fn.TypeRef()
					bindFieldDescType(tr, hasTR, xd, scope)
					co, hasCO := fn.Options()
					walkCompactOptions(co, hasCO, "google.protobuf.FieldOptions", xd, scope)
				}
			case cst.KindGroupDecl:
				gn, _ := syntax.CastGroupDecl(ch)
				var xd protoreflect.ExtensionDescriptor
				var subMD protoreflect.MessageDescriptor
				if nm, ok := gn.NameToken(); ok {
					xd = exts.ByName(protoreflect.Name(strings.ToLower(nm.Text())))
					subMD = msgs.ByName(protoreflect.Name(nm.Text()))
				}
				co, hasCO := gn.Options()
				walkCompactOptions(co, hasCO, "google.protobuf.FieldOptions", xd, scope)
				walkMsgRefs(subMD, ch)
			}
		}
	}

	walkMsgRefs = func(md protoreflect.MessageDescriptor, body cst.Node) {
		if md == nil {
			return
		}
		scope := string(md.FullName())
		for ch := range body.ChildNodes() {
			switch ch.Kind() {
			case cst.KindOptionDecl:
				opt, _ := syntax.CastOptionDecl(ch)
				walkOptionDecl(opt, "google.protobuf.MessageOptions", scope)
			case cst.KindFieldDecl:
				d, _ := syntax.CastFieldDecl(ch)
				var fld protoreflect.FieldDescriptor
				if nm, ok := d.NameToken(); ok {
					fld = md.Fields().ByName(protoreflect.Name(nm.Text()))
					if mt, isMap := d.MapType(); isMap {
						if fld != nil && fld.IsMap() && fld.MapValue() != nil {
							vt, hasVT := mt.ValueType()
							bindFieldDescType(vt, hasVT, fld.MapValue(), scope)
						}
					} else {
						tr, hasTR := d.TypeRef()
						bindFieldDescType(tr, hasTR, fld, scope)
					}
				}
				co, hasCO := d.Options()
				walkCompactOptions(co, hasCO, "google.protobuf.FieldOptions", fld, scope)
			case cst.KindGroupDecl:
				d, _ := syntax.CastGroupDecl(ch)
				var fld protoreflect.FieldDescriptor
				var subMD protoreflect.MessageDescriptor
				if nm, ok := d.NameToken(); ok {
					fld = md.Fields().ByName(protoreflect.Name(strings.ToLower(nm.Text())))
					subMD = md.Messages().ByName(protoreflect.Name(nm.Text()))
				}
				co, hasCO := d.Options()
				walkCompactOptions(co, hasCO, "google.protobuf.FieldOptions", fld, scope)
				walkMsgRefs(subMD, ch)
			case cst.KindOneofDecl:
				for och := range ch.ChildNodes() {
					switch och.Kind() {
					case cst.KindOptionDecl:
						opt, _ := syntax.CastOptionDecl(och)
						walkOptionDecl(opt, "google.protobuf.OneofOptions", scope)
					case cst.KindFieldDecl:
						of, _ := syntax.CastFieldDecl(och)
						var fld protoreflect.FieldDescriptor
						if nm, ok := of.NameToken(); ok {
							fld = md.Fields().ByName(protoreflect.Name(nm.Text()))
							tr, hasTR := of.TypeRef()
							bindFieldDescType(tr, hasTR, fld, scope)
						}
						co, hasCO := of.Options()
						walkCompactOptions(co, hasCO, "google.protobuf.FieldOptions", fld, scope)
					case cst.KindGroupDecl:
						og, _ := syntax.CastGroupDecl(och)
						var fld protoreflect.FieldDescriptor
						var subMD protoreflect.MessageDescriptor
						if nm, ok := og.NameToken(); ok {
							fld = md.Fields().ByName(protoreflect.Name(strings.ToLower(nm.Text())))
							subMD = md.Messages().ByName(protoreflect.Name(nm.Text()))
						}
						co, hasCO := og.Options()
						walkCompactOptions(co, hasCO, "google.protobuf.FieldOptions", fld, scope)
						walkMsgRefs(subMD, och)
					}
				}
			case cst.KindExtensionsDecl:
				ed, _ := syntax.CastExtensionsDecl(ch)
				co, hasCO := ed.Options()
				walkCompactOptions(co, hasCO, "google.protobuf.ExtensionRangeOptions", nil, scope)
			case cst.KindMessageDecl:
				d, _ := syntax.CastMessageDecl(ch)
				if nm, ok := d.NameToken(); ok {
					subMD := md.Messages().ByName(protoreflect.Name(nm.Text()))
					walkMsgRefs(subMD, ch)
				}
			case cst.KindEnumDecl:
				d, _ := syntax.CastEnumDecl(ch)
				for opt := range d.Options() {
					walkOptionDecl(opt, "google.protobuf.EnumOptions", scope)
				}
				for ev := range d.Values() {
					co, hasCO := ev.Options()
					walkCompactOptions(co, hasCO, "google.protobuf.EnumValueOptions", nil, scope)
				}
			case cst.KindExtendDecl:
				d, _ := syntax.CastExtendDecl(ch)
				walkExtendRefs(md.Extensions(), md.Messages(), d, scope)
			}
		}
	}

	for ch := range t.Root().ChildNodes() {
		switch ch.Kind() {
		case cst.KindImportDecl:
			impView, _ := syntax.CastImportDecl(ch)
			if pathLit, okP := impView.Path(); okP {
				if impStr, okU := impView.UnquotedPath(); okU && idx.decls["file:"+impStr] != nil {
					sp := pathLit.Node().Span()
					if sp.End > sp.Start {
						idx.addRef(ixFile, sp.Start, sp.End, "file:"+impStr, nil)
					}
				}
			}
		case cst.KindOptionDecl:
			opt, _ := syntax.CastOptionDecl(ch)
			walkOptionDecl(opt, "google.protobuf.FileOptions", filePkg)
		case cst.KindMessageDecl:
			d, _ := syntax.CastMessageDecl(ch)
			if nm, ok := d.NameToken(); ok {
				md := fd.Messages().ByName(protoreflect.Name(nm.Text()))
				walkMsgRefs(md, ch)
			}
		case cst.KindEnumDecl:
			d, _ := syntax.CastEnumDecl(ch)
			for opt := range d.Options() {
				walkOptionDecl(opt, "google.protobuf.EnumOptions", filePkg)
			}
			for ev := range d.Values() {
				co, hasCO := ev.Options()
				walkCompactOptions(co, hasCO, "google.protobuf.EnumValueOptions", nil, filePkg)
			}
		case cst.KindExtendDecl:
			d, _ := syntax.CastExtendDecl(ch)
			walkExtendRefs(fd.Extensions(), fd.Messages(), d, filePkg)
		case cst.KindServiceDecl:
			d, _ := syntax.CastServiceDecl(ch)
			var sd protoreflect.ServiceDescriptor
			if nm, ok := d.NameToken(); ok {
				sd = fd.Services().ByName(protoreflect.Name(nm.Text()))
			}
			for opt := range d.Options() {
				walkOptionDecl(opt, "google.protobuf.ServiceOptions", filePkg)
			}
			for mtdView := range d.Methods() {
				var mtd protoreflect.MethodDescriptor
				if sd != nil {
					if nm, ok := mtdView.NameToken(); ok {
						mtd = sd.Methods().ByName(protoreflect.Name(nm.Text()))
					}
				}
				if mtd != nil {
					if inType, hasIn := mtdView.Input(); hasIn && mtd.Input() != nil {
						if tr, hasTR := inType.TypeRef(); hasTR {
							if refSp, rawTxt, hasDot, segs, okS := extractTypeRefSegments(tr); okS {
								idx.bindSegmentedReference(ixFile, refSp, rawTxt, hasDot, segs, mtd.Input(), filePkg)
							}
						}
					}
					if outType, hasOut := mtdView.Output(); hasOut && mtd.Output() != nil {
						if tr, hasTR := outType.TypeRef(); hasTR {
							if refSp, rawTxt, hasDot, segs, okS := extractTypeRefSegments(tr); okS {
								idx.bindSegmentedReference(ixFile, refSp, rawTxt, hasDot, segs, mtd.Output(), filePkg)
							}
						}
					}
				}
				for ro := range mtdView.Options() {
					walkOptionDecl(ro, "google.protobuf.MethodOptions", filePkg)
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
		if impFD == nil || impFD.IsPlaceholder() {
			return
		}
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
		if fi.FileDescriptor != nil && !fi.FileDescriptor.IsPlaceholder() && !seen[fi.Path()] {
			seen[fi.Path()] = true
			out = append(out, fi.FileDescriptor)
			walkPublic(fi.FileDescriptor)
		}
	}
	return out
}

func collectOptionVisibleFiles(fd protoreflect.FileDescriptor, byImport map[string]*indexedFile) []protoreflect.FileDescriptor {
	out := collectVisibleFiles(fd)
	if fd == nil {
		return out
	}
	seen := make(map[string]bool, len(out)+2)
	for _, f := range out {
		seen[f.Path()] = true
	}
	if hasOpt, ok := fd.(interface {
		OptionImports() protoreflect.FileImports
	}); ok {
		oimps := hasOpt.OptionImports()
		for i := 0; i < oimps.Len(); i++ {
			odep := oimps.Get(i).FileDescriptor
			if (odep == nil || odep.IsPlaceholder()) && byImport != nil {
				if ix := byImport[oimps.Get(i).Path()]; ix != nil {
					odep = ix.fd
				}
			}
			if odep != nil && !odep.IsPlaceholder() && !seen[odep.Path()] {
				seen[odep.Path()] = true
				out = append(out, odep)
				for _, pub := range collectVisibleFiles(odep) {
					if !seen[pub.Path()] {
						seen[pub.Path()] = true
						out = append(out, pub)
					}
				}
			}
		}
	}
	return out
}

func findVisibleDescriptor(files []protoreflect.FileDescriptor, fqn protoreflect.FullName) protoreflect.Descriptor {
	for _, fd := range files {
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
	// Options messages live in `google/protobuf/descriptor.proto`; resolve via `wkt` / `descriptorpb` if not explicitly imported.
	if wktDesc, ok := wkt.Lookup("google/protobuf/descriptor.proto"); ok {
		if md, okM := findInFileDescriptor(wktDesc, fqn).(protoreflect.MessageDescriptor); okM {
			return md, true
		}
	}
	if d := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName(fqn.Name()); d != nil {
		return d, true
	}
	return nil, false
}

func findInFileDescriptor(fd protoreflect.FileDescriptor, fqn protoreflect.FullName) protoreflect.Descriptor {
	if fd == nil || fd.IsPlaceholder() {
		return nil
	}
	pkg := fd.Package()
	if pkg != "" && !strings.HasPrefix(string(fqn), string(pkg)+".") {
		return nil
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

func buildCSTDocumentSymbols(tree *syntax.Tree, m *protocol.Mapper) []protocol.DocumentSymbol {
	if tree == nil || m == nil {
		return nil
	}
	makeSym := func(name, detail string, kind protocol.SymbolKind, fullSp, selSp span.Span, children []protocol.DocumentSymbol) (protocol.DocumentSymbol, bool) {
		if name == "" || selSp.End <= selSp.Start {
			return protocol.DocumentSymbol{}, false
		}
		clamped := span.Span{
			Start: max(selSp.Start, fullSp.Start),
			End:   min(max(selSp.End, fullSp.Start), fullSp.End),
		}
		if clamped.End <= clamped.Start {
			clamped = selSp
		}
		_, _, selRng, okSel := spanRange(m, clamped)
		if !okSel {
			return protocol.DocumentSymbol{}, false
		}
		_, _, fullRng, okFull := spanRange(m, fullSp)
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

	fieldDetail := func(fd syntax.FieldDecl) string {
		if mt, ok := fd.MapType(); ok {
			var ks, vs string
			if kt, kOK := mt.KeyType(); kOK {
				ks = kt.Text()
			}
			if vt, vOK := mt.ValueType(); vOK {
				vs = vt.Text()
			}
			return fmt.Sprintf("map<%s, %s>", ks, vs)
		}
		if tr, ok := fd.TypeRef(); ok {
			return tr.Text()
		}
		return ""
	}

	walkEnum := func(ed syntax.EnumDecl) []protocol.DocumentSymbol {
		var kids []protocol.DocumentSymbol
		for ev := range ed.Values() {
			if nm, ok := ev.NameToken(); ok {
				det := ""
				if numEl, nOK := ev.NumberElement(); nOK {
					var b strings.Builder
					if tok, tOK := numEl.AsToken(); tOK {
						b.WriteString(tok.Text())
					} else if nd, dOK := numEl.AsNode(); dOK {
						for tok := range nd.Tokens() {
							b.WriteString(tok.Text())
						}
					}
					det = strings.TrimSpace(b.String())
				}
				if ds, okS := makeSym(nm.Text(), det, protocol.SymbolKindEnumMember, ev.Node().Span(), nm.Span(), nil); okS {
					kids = append(kids, ds)
				}
			}
		}
		return kids
	}

	var walkMsg func(body cst.Node) []protocol.DocumentSymbol
	var walkExtend func(xd syntax.ExtendDecl) []protocol.DocumentSymbol
	walkExtend = func(xd syntax.ExtendDecl) []protocol.DocumentSymbol {
		var out []protocol.DocumentSymbol
		extName := ""
		if tr, ok := xd.Extendee(); ok && tr.Text() != "" {
			extName = "extend " + tr.Text()
		}
		for ch := range xd.Node().ChildNodes() {
			switch ch.Kind() {
			case cst.KindFieldDecl:
				fn, _ := syntax.CastFieldDecl(ch)
				if nm, ok := fn.NameToken(); ok {
					if ds, okS := makeSym(nm.Text(), extName, protocol.SymbolKindField, ch.Span(), nm.Span(), nil); okS {
						out = append(out, ds)
					}
				}
			case cst.KindGroupDecl:
				gd, _ := syntax.CastGroupDecl(ch)
				if nm, ok := gd.NameToken(); ok {
					det := "group"
					if extName != "" {
						det = extName + " group"
					}
					if ds, okS := makeSym(nm.Text(), det, protocol.SymbolKindStruct, ch.Span(), nm.Span(), walkMsg(ch)); okS {
						out = append(out, ds)
					}
				}
			}
		}
		return out
	}

	walkMsg = func(body cst.Node) []protocol.DocumentSymbol {
		var out []protocol.DocumentSymbol
		for ch := range body.ChildNodes() {
			switch ch.Kind() {
			case cst.KindFieldDecl:
				fd, _ := syntax.CastFieldDecl(ch)
				if nm, ok := fd.NameToken(); ok {
					if ds, okS := makeSym(nm.Text(), fieldDetail(fd), protocol.SymbolKindField, ch.Span(), nm.Span(), nil); okS {
						out = append(out, ds)
					}
				}
			case cst.KindGroupDecl:
				gd, _ := syntax.CastGroupDecl(ch)
				if nm, ok := gd.NameToken(); ok {
					if ds, okS := makeSym(nm.Text(), "group", protocol.SymbolKindStruct, ch.Span(), nm.Span(), walkMsg(ch)); okS {
						out = append(out, ds)
					}
				}
			case cst.KindOneofDecl:
				od, _ := syntax.CastOneofDecl(ch)
				if nm, ok := od.NameToken(); ok {
					var kids []protocol.DocumentSymbol
					for och := range ch.ChildNodes() {
						switch och.Kind() {
						case cst.KindFieldDecl:
							of, _ := syntax.CastFieldDecl(och)
							if fnm, fOK := of.NameToken(); fOK {
								if ds, okS := makeSym(fnm.Text(), fieldDetail(of), protocol.SymbolKindField, och.Span(), fnm.Span(), nil); okS {
									kids = append(kids, ds)
								}
							}
						case cst.KindGroupDecl:
							og, _ := syntax.CastGroupDecl(och)
							if gnm, gOK := og.NameToken(); gOK {
								if ds, okS := makeSym(gnm.Text(), "group", protocol.SymbolKindStruct, och.Span(), gnm.Span(), walkMsg(och)); okS {
									kids = append(kids, ds)
								}
							}
						}
					}
					if ds, okS := makeSym(nm.Text(), "oneof", protocol.SymbolKindStruct, ch.Span(), nm.Span(), kids); okS {
						out = append(out, ds)
					}
				}
			case cst.KindMessageDecl:
				md, _ := syntax.CastMessageDecl(ch)
				if nm, ok := md.NameToken(); ok {
					if ds, okS := makeSym(nm.Text(), "message", protocol.SymbolKindClass, ch.Span(), nm.Span(), walkMsg(ch)); okS {
						out = append(out, ds)
					}
				}
			case cst.KindEnumDecl:
				ed, _ := syntax.CastEnumDecl(ch)
				if nm, ok := ed.NameToken(); ok {
					if ds, okS := makeSym(nm.Text(), "enum", protocol.SymbolKindEnum, ch.Span(), nm.Span(), walkEnum(ed)); okS {
						out = append(out, ds)
					}
				}
			case cst.KindExtendDecl:
				xd, _ := syntax.CastExtendDecl(ch)
				out = append(out, walkExtend(xd)...)
			}
		}
		return out
	}

	var topSyms []protocol.DocumentSymbol
	for ch := range tree.Root().ChildNodes() {
		switch ch.Kind() {
		case cst.KindPackageDecl:
			pd, _ := syntax.CastPackageDecl(ch)
			if q, ok := pd.Name(); ok && q.Text() != "" {
				if ds, okS := makeSym(q.Text(), "package", protocol.SymbolKindNamespace, ch.Span(), q.Node().Span(), nil); okS {
					topSyms = append(topSyms, ds)
				}
			}
		case cst.KindMessageDecl:
			md, _ := syntax.CastMessageDecl(ch)
			if nm, ok := md.NameToken(); ok {
				if ds, okS := makeSym(nm.Text(), "message", protocol.SymbolKindClass, ch.Span(), nm.Span(), walkMsg(ch)); okS {
					topSyms = append(topSyms, ds)
				}
			}
		case cst.KindEnumDecl:
			ed, _ := syntax.CastEnumDecl(ch)
			if nm, ok := ed.NameToken(); ok {
				if ds, okS := makeSym(nm.Text(), "enum", protocol.SymbolKindEnum, ch.Span(), nm.Span(), walkEnum(ed)); okS {
					topSyms = append(topSyms, ds)
				}
			}
		case cst.KindExtendDecl:
			xd, _ := syntax.CastExtendDecl(ch)
			topSyms = append(topSyms, walkExtend(xd)...)
		case cst.KindServiceDecl:
			sd, _ := syntax.CastServiceDecl(ch)
			if nm, ok := sd.NameToken(); ok {
				var kids []protocol.DocumentSymbol
				for rpc := range sd.Methods() {
					if mnm, mOK := rpc.NameToken(); mOK {
						det := ""
						inType, hasIn := rpc.Input()
						outType, hasOut := rpc.Output()
						if hasIn && hasOut {
							inTR, okI := inType.TypeRef()
							outTR, okO := outType.TypeRef()
							if okI && okO {
								det = fmt.Sprintf("(%s) returns (%s)", inTR.Text(), outTR.Text())
							}
						}
						if ds, okS := makeSym(mnm.Text(), det, protocol.SymbolKindMethod, rpc.Node().Span(), mnm.Span(), nil); okS {
							kids = append(kids, ds)
						}
					}
				}
				if ds, okS := makeSym(nm.Text(), "service", protocol.SymbolKindInterface, ch.Span(), nm.Span(), kids); okS {
					topSyms = append(topSyms, ds)
				}
			}
		}
	}
	return topSyms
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

	// If `cu` is one of the 20 embedded WKTs opened directly before any workspace file imported it,
	// index `protoc-go/wkt`'s canonical descriptor set on demand so navigation and hover work inside WKT files too.
	if s.wkt != nil {
		if _, isWKT := s.wkt.imByURI[cu]; isWKT {
			wktIdx := buildSemanticIndexFromSet(nil, nil, wkt.DescriptorSet(), nil, s.wkt, snap.enc)
			if f := wktIdx.byURI[cu]; f != nil {
				return wktIdx, f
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
	if _, f := s.resolveFileIndex(snap, cu); f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		return protocol.DocumentSymbolSlice(slices.Clone(f.docSymbols)), nil
	}
	// Uncompiled `.proto` buffer fallback: parse error-recovering CST directly so outline symbols remain live.
	if strings.HasSuffix(string(cu), ".proto") {
		if raw, ok := s.currentBytesForURI(snap, cu); ok {
			if tree := parseProtoLenient(string(cu), raw); tree != nil {
				m := protocol.NewMapper(raw, snap.enc)
				return protocol.DocumentSymbolSlice(buildCSTDocumentSymbols(tree, m)), nil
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
