package lsp

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/workspace"

	"github.com/greatliontech/pb/internal/config"
)

type yamlScaffoldSpec struct {
	label  string
	detail string
	lines  []string
}

var (
	rulesYAMLRuleScaffolds = []yamlScaffoldSpec{
		{
			label:  "rule (lint)",
			detail: "Scaffold a celEnv: 1 lint rule item",
			lines: []string{
				"id: ${1:RULE_ID}",
				"kind: lint",
				"target: ${2|message,field,file,package,enum,enum-value,oneof,service,method,extension,set|}",
				"severity: ${3|error,warning|}",
				"cel: |",
				"  ${4:true}",
				"message: ${5:Violation message}$0",
			},
		},
		{
			label:  "rule (breaking)",
			detail: "Scaffold a celEnv: 1 breaking-change rule item",
			lines: []string{
				"id: ${1:RULE_ID}",
				"kind: breaking",
				"target: ${2|field,message,file,package,enum,enum-value,oneof,service,method,extension,set|}",
				"severity: ${3|error,warning|}",
				"cel: |",
				"  ${4:true}",
				"message: ${5:Breaking change detected}$0",
			},
		},
	}

	rulesYAMLFunctionScaffolds = []yamlScaffoldSpec{
		{
			label:  "function",
			detail: "Scaffold a reusable celEnv: 1 helper function item",
			lines: []string{
				"name: ${1:helperName}",
				"params:",
				"  - name: ${2:x}",
				"    type: ${3|string,bool,int,google.protobuf.FileDescriptorProto,google.protobuf.DescriptorProto,google.protobuf.FieldDescriptorProto|}",
				"returns: ${4|bool,string,int,list(string)|}",
				"cel: |",
				"  ${5:true}$0",
			},
		},
	}

	testYAMLCaseScaffolds = []yamlScaffoldSpec{
		{
			label:  "case (lint)",
			detail: "Scaffold a declarative lint test case",
			lines: []string{
				"name: ${1:case_name}",
				"files:",
				"  ${2:a/v1/a.proto}: |",
				"    edition = \"2024\";",
				"    package ${3:acme.v1};",
				"    $4",
				"want:",
				"  - rule: ${5:RULE_ID}",
				"    path: ${2}",
				"    line: ${6:1}",
				"    message: ${7:Violation message}$0",
			},
		},
		{
			label:  "case (breaking)",
			detail: "Scaffold a declarative breaking-change test case",
			lines: []string{
				"name: ${1:case_name}",
				"old_files:",
				"  ${2:a/v1/a.proto}: |",
				"    edition = \"2024\";",
				"    package ${3:acme.v1};",
				"    $4",
				"new_files:",
				"  ${2}: |",
				"    edition = \"2024\";",
				"    package ${3};",
				"    $5",
				"want:",
				"  - rule: ${6:RULE_ID}",
				"    path: ${2}",
				"    line: ${7:1}",
				"    message: ${8:Breaking change detected}$0",
			},
		},
	}

	manifestPluginScaffolds = []yamlScaffoldSpec{
		{
			label:  "plugin (OCI)",
			detail: "Scaffold an OCI plugin entry",
			lines: []string{
				"ref: ${1:ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12}",
				"out: ${2:gen/go}",
				"opt: ${3:paths=source_relative}$0",
			},
		},
		{
			label:  "plugin (local)",
			detail: "Scaffold a local host plugin entry (requires trust.allow_local: true)",
			lines: []string{
				"local: ${1:protoc-gen-go}",
				"out: ${2:gen/go}",
				"opt: ${3:paths=source_relative}$0",
			},
		},
	}

	manifestOverrideScaffolds = []yamlScaffoldSpec{
		{
			label:  "override (value)",
			detail: "Scaffold a literal FileOptions override entry",
			lines: []string{
				"files:",
				"  - \"${1:**/*.proto}\"",
				"option: ${2:go_package}",
				"value: ${3:github.com/acme/project/gen/go}$0",
			},
		},
		{
			label:  "override (cel)",
			detail: "Scaffold a CEL FileOptions override entry",
			lines: []string{
				"files:",
				"  - \"${1:**/*.proto}\"",
				"option: ${2:go_package}",
				"cel: |",
				"  \"${3:github.com/acme/project/gen/go}/\" + dir(file)$0",
			},
		},
		{
			label:  "override (preserve)",
			detail: "Scaffold a preserve: true FileOptions override entry",
			lines: []string{
				"files:",
				"  - \"${1:**/*.proto}\"",
				"option: ${2:go_package}",
				"preserve: true$0",
			},
		},
	}

	manifestIgnoreScaffolds = []yamlScaffoldSpec{
		{
			label:  "ignore",
			detail: "Scaffold a path/rule ignore entry",
			lines: []string{
				"paths:",
				"  - ${1:legacy/**/*.proto}",
				"rules:",
				"  - ${2:pb:RULE_ID}$0",
			},
		},
	}
)

func finalizeSnippetItem(
	snap *Snapshot,
	it *protocol.CompletionItem,
	lineLeadingWS string,
	snippet string,
	repRange *protocol.Range,
) {
	it.InsertTextFormat = protocol.InsertTextFormatSnippet
	if strings.Contains(snippet, "\n") {
		if snap != nil && snap.snippetAsIsOnly {
			if lineLeadingWS != "" {
				snippet = indentMultilineSnippetAsIs(snippet, lineLeadingWS)
			}
			if snap.snippetSupportsAsIs {
				it.InsertTextMode = protocol.InsertTextModeAsIs
			}
		} else if snap != nil && snap.snippetAdjustIndent {
			it.InsertTextMode = protocol.InsertTextModeAdjustIndentation
		}
	}
	if repRange != nil {
		it.InsertText = protocol.Optional[string]{}
		it.TextEdit = &protocol.TextEdit{
			Range:   *repRange,
			NewText: snippet,
		}
	} else {
		it.InsertText = protocol.NewOptional(snippet)
	}
}

func indentMultilineSnippetAsIs(snippet, lineLeadingWS string) string {
	lines := strings.Split(snippet, "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "" {
			lines[i] = lineLeadingWS + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func escapeSnippetPlaceholder(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '$', '}':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// isOffsetInProtoCommentOrString scans `raw` up to `offset` lexically so `.proto`
// snippets never trigger inside `//` comments, `/* ... */` comments, or string literals
// (including unclosed ones on incomplete buffers).
func isOffsetInProtoCommentOrString(raw []byte, offset int) bool {
	offset = min(max(0, offset), len(raw))
	for i := 0; i < offset; {
		if raw[i] == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			nl := bytes.IndexByte(raw[i+2:], '\n')
			end := len(raw)
			if nl >= 0 {
				end = i + 2 + nl
			}
			if offset >= i+2 && offset <= end {
				return true
			}
			if nl < 0 {
				return false
			}
			i = end + 1
			continue
		}
		if raw[i] == '/' && i+1 < len(raw) && raw[i+1] == '*' {
			closeRel := bytes.Index(raw[i+2:], []byte("*/"))
			if closeRel < 0 {
				return offset >= i+2
			}
			closeEnd := i + 2 + closeRel + 2
			if offset >= i+2 && offset < closeEnd {
				return true
			}
			i = closeEnd
			continue
		}
		if raw[i] == '"' || raw[i] == '\'' {
			q := raw[i]
			j := i + 1
			closed := false
			for j < len(raw) {
				if raw[j] == '\\' && j+1 < len(raw) && raw[j+1] != '\n' && raw[j+1] != '\r' {
					j += 2
					continue
				}
				if raw[j] == '\n' || raw[j] == '\r' {
					break
				}
				if raw[j] == q {
					closed = true
					break
				}
				j++
			}
			if closed {
				if offset >= i+1 && offset <= j {
					return true
				}
				i = j + 1
			} else {
				if offset >= i+1 && offset <= j {
					return true
				}
				i = j
				if i < len(raw) && raw[i] == '\r' {
					i++
				}
				if i < len(raw) && raw[i] == '\n' {
					i++
				}
			}
			continue
		}
		i++
	}
	return false
}

// nextProtoFieldNumberAt computes the next available Protobuf field tag inside the
// enclosing message body at `[repStart, repEnd]` by reusing `protoc-go`'s canonical
// `SuggestFieldNumberInSource` engine (handling existing fields, oneof fields, groups,
// `reserved` numbers/ranges, `extensions` ranges, and `[19000, 19999]`).
func nextProtoFieldNumberAt(file string, raw []byte, repStart, repEnd int) (int32, bool) {
	repStart = min(max(0, repStart), len(raw))
	repEnd = min(max(repStart, repEnd), len(raw))
	const probe = ";\nstring __pb_probe;\n"
	probed := make([]byte, 0, len(raw)-(repEnd-repStart)+len(probe))
	probed = append(probed, raw[:repStart]...)
	probed = append(probed, probe...)
	probed = append(probed, raw[repEnd:]...)
	probeOffset := repStart + len(";\nstring __pb_probe")
	sug, ok := workspace.SuggestFieldNumberInSource(file, probed, probeOffset)
	if !ok {
		return 0, false
	}
	return sug.Number, true
}

type protoSnippetContext struct {
	enabled             bool
	snap                *Snapshot
	impPath             string
	raw                 []byte
	lineEnd             int
	lineLeadingWS       string
	allowsOptionImports bool
	hasPackage          bool
	nextNumDone         bool
	nextNum             int32
	nextNumOK           bool
}

func scanProtoHeaderFlags(tree *syntax.Tree) (allowsOptionImports, hasPackage bool) {
	if tree == nil {
		return false, false
	}
	allowsOptionImports = tree.Mode().AtLeastEdition2024()
	for range tree.View().Packages() {
		hasPackage = true
		break
	}
	return allowsOptionImports, hasPackage
}

func newProtoSnippetContext(snap *Snapshot, impPath string, raw []byte, offset, lineStart, lineEnd int, linePrefix string) protoSnippetContext {
	if snap == nil || !snap.snippetSupport || isOffsetInProtoCommentOrString(raw, offset) {
		return protoSnippetContext{}
	}
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	tree := syntax.Parse(raw, syntax.Options{File: impPath})
	allowsOptImp, hasPackage := scanProtoHeaderFlags(tree)
	// When the current line contains an incomplete token (such as `ed|`), error recovery
	// can swallow a following `package` or `edition` declaration; also inspect with the
	// current line blanked so header flags remain accurate while typing.
	if (!allowsOptImp || !hasPackage) && lineStart >= 0 && lineEnd <= len(raw) && lineStart < lineEnd {
		blanked := slices.Clone(raw)
		for i := lineStart; i < lineEnd; i++ {
			blanked[i] = ' '
		}
		bOptImp, bPkg := scanProtoHeaderFlags(syntax.Parse(blanked, syntax.Options{File: impPath}))
		allowsOptImp = allowsOptImp || bOptImp
		hasPackage = hasPackage || bPkg
	}
	return protoSnippetContext{
		enabled:             true,
		snap:                snap,
		impPath:             impPath,
		raw:                 raw,
		lineEnd:             lineEnd,
		lineLeadingWS:       linePrefix[:indent],
		allowsOptionImports: allowsOptImp,
		hasPackage:          hasPackage,
	}
}

func (c *protoSnippetContext) trailingEmpty(repEnd int) bool {
	if repEnd < 0 || repEnd > c.lineEnd || c.lineEnd > len(c.raw) {
		return false
	}
	return strings.TrimSpace(string(c.raw[repEnd:c.lineEnd])) == ""
}

func (c *protoSnippetContext) fieldNumber(repStart, repEnd int) (int32, bool) {
	if !c.nextNumDone {
		c.nextNum, c.nextNumOK = nextProtoFieldNumberAt(c.impPath, c.raw, repStart, repEnd)
		c.nextNumDone = true
	}
	return c.nextNum, c.nextNumOK
}

// applyProtoKeywordSnippet upgrades a `workspace.CompletionKeyword` item into a
// context-aware LSP snippet when the client supports snippets and returns any
// companion snippet items (such as `import option` alongside `import`).
func (c *protoSnippetContext) applyProtoKeywordSnippet(
	wi workspace.CompletionItem,
	item *protocol.CompletionItem,
	repStart, repEnd int,
	mainRngPtr *protocol.Range,
) []protocol.CompletionItem {
	if !c.enabled || wi.Kind != workspace.CompletionKeyword || !c.trailingEmpty(repEnd) {
		return nil
	}
	switch wi.Label {
	case "edition":
		if wi.Detail != "keyword" {
			return nil
		}
		snip := "edition = \"${1|2024,2023,2026|}\";$0"
		if !c.hasPackage {
			snip = "edition = \"${1|2024,2023,2026|}\";\n\npackage ${2:pkg.v1};\n\n$0"
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional("edition header snippet")
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, snip, mainRngPtr)
	case "message":
		if wi.Detail != "keyword" && wi.Detail != "declaration" && wi.Detail != "visibility-annotated declaration" {
			return nil
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional("message declaration snippet")
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, "message ${1:Name} {\n  $0\n}", mainRngPtr)
	case "enum":
		if wi.Detail != "keyword" && wi.Detail != "declaration" && wi.Detail != "visibility-annotated declaration" {
			return nil
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional("enum declaration snippet")
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, "enum ${1:Name} {\n  ${2:NAME_UNSPECIFIED} = 0;\n  $0\n}", mainRngPtr)
	case "service":
		if wi.Detail != "keyword" {
			return nil
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional("service declaration snippet")
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, "service ${1:Name}Service {\n  rpc ${2:Method}(${2}Request) returns (${2}Response);\n  $0\n}", mainRngPtr)
	case "rpc":
		if wi.Detail != "service keyword" {
			return nil
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional("RPC method snippet")
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, "rpc ${1:Method}(${1}Request) returns (${1}Response);$0", mainRngPtr)
	case "map":
		if wi.Detail != "keyword" {
			return nil
		}
		tag := int32(1)
		detail := "map field snippet"
		if n, ok := c.fieldNumber(repStart, repEnd); ok {
			tag = n
			detail = fmt.Sprintf("map field snippet (tag %d)", n)
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional(detail)
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, fmt.Sprintf("map<${1:string}, ${2:string}> ${3:name} = ${4:%d};$0", tag), mainRngPtr)
	case "oneof":
		if wi.Detail != "keyword" {
			return nil
		}
		tag := int32(1)
		detail := "oneof declaration snippet"
		if n, ok := c.fieldNumber(repStart, repEnd); ok {
			tag = n
			detail = fmt.Sprintf("oneof declaration snippet (tag %d)", n)
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional(detail)
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, fmt.Sprintf("oneof ${1:name} {\n  ${2:string} ${3:field} = ${4:%d};\n  $0\n}", tag), mainRngPtr)
	case "import":
		if wi.Detail != "keyword" || !c.allowsOptionImports {
			return nil
		}
		comp := protocol.CompletionItem{
			Label:    "import option",
			Kind:     protocol.CompletionItemKindSnippet,
			Detail:   protocol.NewOptional("Edition 2024+ option-only import snippet"),
			SortText: protocol.NewOptional("0_import option_"),
		}
		finalizeSnippetItem(c.snap, &comp, c.lineLeadingWS, "import option \"$1\";$0", mainRngPtr)
		return []protocol.CompletionItem{comp}
	case "option":
		if wi.Detail != "import modifier" || !c.allowsOptionImports {
			return nil
		}
		item.Kind = protocol.CompletionItemKindSnippet
		item.Detail = protocol.NewOptional("Edition 2024+ option-only import snippet")
		finalizeSnippetItem(c.snap, item, c.lineLeadingWS, "option \"$1\";$0", mainRngPtr)
	}
	return nil
}

func isASCIIIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// celHasFollowingOpenParen reports whether the identifier being completed at `offset`
// is already immediately followed by `(` on the same line, so call-snippet expansion
// does not insert duplicate parentheses.
func celHasFollowingOpenParen(raw []byte, offset int) bool {
	offset = min(max(0, offset), len(raw))
	_, lineEnd := lineBoundsAtOffset(raw, offset)
	i := offset
	for i < lineEnd && isASCIIIdentByte(raw[i]) {
		i++
	}
	for i < lineEnd && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	return i < lineEnd && raw[i] == '('
}

func isCELRawStringPrefix(s string, quoteIdx int) bool {
	if quoteIdx >= 1 {
		c1 := s[quoteIdx-1]
		if c1 == 'r' || c1 == 'R' {
			if quoteIdx == 1 || !isASCIIIdentByte(s[quoteIdx-2]) {
				return true
			}
		}
	}
	if quoteIdx >= 2 {
		c1, c2 := s[quoteIdx-2], s[quoteIdx-1]
		rb := (c1 == 'r' || c1 == 'R') && (c2 == 'b' || c2 == 'B')
		br := (c1 == 'b' || c1 == 'B') && (c2 == 'r' || c2 == 'R')
		if (rb || br) && (quoteIdx == 2 || !isASCIIIdentByte(s[quoteIdx-3])) {
			return true
		}
	}
	return false
}

// decodeInlineYAMLCELPrefix decodes the prefix of an inline `cel:` or `replacement_cel:`
// YAML scalar up to the cursor, returning the decoded CEL prefix, the enclosing YAML
// scalar quote delimiter (`'"'`, `'\''`, or `0` for plain scalars), and `blocked=true`
// when the cursor lies past a closed quoted YAML scalar, immediately after an unfinished
// double-quoted `\` escape, or inside an unquoted inline YAML `#` comment.
func decodeInlineYAMLCELPrefix(afterColon string) (celText string, inlineQuote byte, blocked bool) {
	s := strings.TrimLeft(afterColon, " \t")
	if s == "" {
		return "", 0, false
	}
	switch s[0] {
	case '"':
		var b strings.Builder
		b.Grow(len(s))
		for i := 1; i < len(s); {
			if s[i] == '\\' {
				if i+1 >= len(s) {
					return "", '"', true
				}
				switch s[i+1] {
				case '"', '\\', '/':
					b.WriteByte(s[i+1])
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(s[i+1])
				}
				i += 2
				continue
			}
			if s[i] == '"' {
				// Cursor lies after the closing quote of the YAML scalar.
				return "", '"', true
			}
			b.WriteByte(s[i])
			i++
		}
		return b.String(), '"', false
	case '\'':
		var b strings.Builder
		b.Grow(len(s))
		for i := 1; i < len(s); {
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				// Cursor lies after the closing quote of the YAML scalar.
				return "", '\'', true
			}
			b.WriteByte(s[i])
			i++
		}
		return b.String(), '\'', false
	default:
		for i := 0; i < len(s); i++ {
			if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return "", 0, true
			}
		}
		return s, 0, false
	}
}

// celContextAtOffset is the single canonical YAML CEL-block and inline-header scanner.
// It reports whether `offset` lies inside a `cel:` / `replacement_cel:` expression,
// along with the decoded CEL prefix up to `offset`, any inline YAML quote delimiter,
// and whether snippet expansion is blocked at the YAML layer.
func celContextAtOffset(raw []byte, offset int, linePrefix string) (inCEL bool, celText string, inlineQuote byte, blocked bool) {
	curLineInd, _, curRest := yamlLineKeyColumnAndText(linePrefix)
	prefix := string(raw[:min(len(raw), max(0, offset))])
	lines := strings.Split(strings.ReplaceAll(prefix, "\r\n", "\n"), "\n")
	inBlock := false
	blockKeyIndent := 0
	blockStart := -1
	for i := 0; i < len(lines)-1; i++ {
		l := lines[i]
		if strings.TrimSpace(l) == "" {
			continue
		}
		lineInd, keyCol, rest := yamlLineKeyColumnAndText(l)
		if inBlock && lineInd <= blockKeyIndent {
			inBlock = false
			blockStart = -1
		}
		if !inBlock {
			if isHdr, isBlk := isCELYAMLHeader(rest); isHdr && isBlk {
				inBlock = true
				blockKeyIndent = keyCol
				blockStart = i + 1
			}
		}
	}
	if inBlock && curLineInd > blockKeyIndent {
		if blockStart < 0 || blockStart >= len(lines) {
			return true, linePrefix, 0, false
		}
		return true, strings.Join(lines[blockStart:], "\n"), 0, false
	}
	if isHdr, isBlk := isCELYAMLHeader(curRest); isHdr {
		if isBlk {
			return false, "", 0, true
		}
		if idx := strings.IndexByte(curRest, ':'); idx >= 0 {
			txt, q, blk := decodeInlineYAMLCELPrefix(curRest[idx+1:])
			return true, txt, q, blk
		}
		return true, "", 0, false
	}
	return false, "", 0, false
}

// isCELTextInCommentOrString lexes `celText` up to its end and reports whether the cursor
// lies inside a CEL `//` comment, single/triple-quoted string, or raw string.
func isCELTextInCommentOrString(celText string) bool {
	for i := 0; i < len(celText); {
		if celText[i] == '/' && i+1 < len(celText) && celText[i+1] == '/' {
			nl := strings.IndexByte(celText[i+2:], '\n')
			if nl < 0 {
				return true
			}
			i = i + 2 + nl + 1
			continue
		}
		if celText[i] == '"' || celText[i] == '\'' {
			q := celText[i]
			isRaw := isCELRawStringPrefix(celText, i)
			isTriple := i+2 < len(celText) && celText[i+1] == q && celText[i+2] == q
			if isTriple {
				j := i + 3
				closed := false
				for j < len(celText) {
					if !isRaw && celText[j] == '\\' && j+1 < len(celText) {
						j += 2
						continue
					}
					if j+2 < len(celText) && celText[j] == q && celText[j+1] == q && celText[j+2] == q {
						closed = true
						i = j + 3
						break
					}
					j++
				}
				if !closed {
					return true
				}
				continue
			}
			j := i + 1
			closed := false
			endedByNewline := false
			for j < len(celText) {
				if !isRaw && celText[j] == '\\' && j+1 < len(celText) && celText[j+1] != '\n' && celText[j+1] != '\r' {
					j += 2
					continue
				}
				if celText[j] == '\n' || celText[j] == '\r' {
					endedByNewline = true
					i = j + 1
					break
				}
				if celText[j] == q {
					closed = true
					i = j + 1
					break
				}
				j++
			}
			if !closed && !endedByNewline {
				return true
			}
			continue
		}
		i++
	}
	return false
}

func isValidRuleIdentifier(s string) bool {
	if s == "" || !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// extractRuleFunctionsFromYAML extracts declared `functions:` metadata from the YAML
// AST even while `rules:` or draft keys (empty `cel:`, empty `message:`, or broken
// syntax on the cursor line) are incomplete so live CEL completion always offers local
// ruleset helpers while authoring.
func extractRuleFunctionsFromYAML(raw []byte, offset int) []config.FunctionSpec {
	doc, err := config.DocWithOptions(raw, true)
	if err != nil || doc == nil {
		lineStart, lineEnd := lineBoundsAtOffset(raw, offset)
		if lineStart >= 0 && lineEnd <= len(raw) && lineStart < lineEnd {
			blanked := slices.Clone(raw)
			for i := lineStart; i < lineEnd; i++ {
				blanked[i] = ' '
			}
			doc, err = config.DocWithOptions(blanked, true)
		}
		if err != nil || doc == nil {
			return nil
		}
	}
	var out []config.FunctionSpec
	seen := make(map[string]bool)
	for _, top := range doc.Values {
		k, ok := config.TextScalar(top.Key, false)
		if !ok || k != "functions" {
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
			var fn config.FunctionSpec
			for _, ev := range mp.Values {
				ek, ok := config.TextScalar(ev.Key, false)
				if !ok {
					continue
				}
				switch ek {
				case "name":
					if v, ok := config.TextScalar(ev.Value, false); ok {
						fn.Name = strings.TrimSpace(v)
					}
				case "returns":
					if v, ok := config.TextScalar(ev.Value, false); ok {
						fn.Returns = strings.TrimSpace(v)
					}
				case "params":
					pseq, ok := ev.Value.(*ast.SequenceNode)
					if !ok {
						continue
					}
					for _, pitem := range pseq.Values {
						pmp, ok := pitem.(*ast.MappingNode)
						if !ok {
							continue
						}
						var fp config.FuncParam
						for _, pev := range pmp.Values {
							pk, ok := config.TextScalar(pev.Key, false)
							if !ok {
								continue
							}
							switch pk {
							case "name":
								if v, ok := config.TextScalar(pev.Value, false); ok {
									fp.Name = strings.TrimSpace(v)
								}
							case "type":
								if v, ok := config.TextScalar(pev.Value, false); ok {
									fp.Type = strings.TrimSpace(v)
								}
							}
						}
						if isValidRuleIdentifier(fp.Name) {
							fn.Params = append(fn.Params, fp)
						}
					}
				}
			}
			if isValidRuleIdentifier(fn.Name) && !seen[fn.Name] {
				seen[fn.Name] = true
				out = append(out, fn)
			}
		}
	}
	return out
}

// makeCELFunctionItems builds completion items for `celEnv: 1` built-in functions
// and optional ruleset-local `functions:` declarations, emitting snippet call templates
// when the client advertises `snippetSupport` and the cursor is not already before `(`.
func makeCELFunctionItems(snap *Snapshot, raw []byte, offset int, linePrefix string, extra []config.FunctionSpec) []protocol.CompletionItem {
	inCEL, celText, inlineQuote, blocked := celContextAtOffset(raw, offset, linePrefix)
	useSnippet := snap != nil && snap.snippetSupport &&
		inCEL && !blocked &&
		!celHasFollowingOpenParen(raw, offset) &&
		!isCELTextInCommentOrString(celText)

	out := make([]protocol.CompletionItem, 0, len(celEnv1BuiltinFunctions)+len(extra))
	for _, fn := range celEnv1BuiltinFunctions {
		it := protocol.CompletionItem{
			Label:  fn.name,
			Kind:   protocol.CompletionItemKindFunction,
			Detail: protocol.NewOptional(fn.sig),
		}
		if useSnippet && fn.snippet != "" {
			snip := fn.snippet
			// Inside YAML double-quoted inline `cel: "..."`, emit single-quoted CEL
			// string literals so accepting `matches(...)` or `case(...)` does not
			// prematurely terminate the enclosing YAML scalar.
			if inlineQuote == '"' {
				snip = strings.ReplaceAll(snip, `"`, `'`)
			}
			finalizeSnippetItem(snap, &it, "", snip, nil)
		}
		out = append(out, it)
	}
	for _, fn := range extra {
		it := protocol.CompletionItem{
			Label:  fn.Name,
			Kind:   protocol.CompletionItemKindFunction,
			Detail: protocol.NewOptional(fmt.Sprintf("ruleset function %s(...) -> %s", fn.Name, fn.Returns)),
		}
		if useSnippet {
			var b strings.Builder
			b.WriteString(escapeSnippetPlaceholder(fn.Name))
			b.WriteByte('(')
			for i, p := range fn.Params {
				if i > 0 {
					b.WriteString(", ")
				}
				fmt.Fprintf(&b, "${%d:%s}", i+1, escapeSnippetPlaceholder(p.Name))
			}
			b.WriteString(")$0")
			finalizeSnippetItem(snap, &it, "", b.String(), nil)
		}
		out = append(out, it)
	}
	return out
}

func isYAMLScaffoldPrefix(curRest string) bool {
	for i := 0; i < len(curRest); i++ {
		c := curRest[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// yamlDashSequenceOwnerIndent walks upward from a `-` sequence line at `dashIdx`
// (column `dashIndent`), skipping blank/comment lines, deeper lines, and contiguous
// sibling `-` lines at `dashIndent`, returning the owning empty mapping key's indent
// when the sequence is validly anchored under a mapping key.
func yamlDashSequenceOwnerIndent(lines []string, dashIdx, dashIndent int) (int, bool) {
	seenDeeperAbove := false
	for j := dashIdx - 1; j >= 0; j-- {
		ol := lines[j]
		otrim := strings.TrimSpace(ol)
		if otrim == "" || strings.HasPrefix(otrim, "#") {
			continue
		}
		oInd, _, oRest := yamlLineKeyColumnAndText(ol)
		if oInd > dashIndent {
			seenDeeperAbove = true
			continue
		}
		if oInd == dashIndent && isRawDashItem(ol) {
			seenDeeperAbove = false
			continue
		}
		if seenDeeperAbove || isRawDashItem(ol) || !yamlMappingValueIsEmpty(oRest) {
			return 0, false
		}
		return oInd, true
	}
	return 0, false
}

func yamlSequenceItemSnippetState(
	raw []byte,
	offset int,
	linePrefix string,
	indent int,
	keyCol int,
	rawDashItem bool,
) (canEmit bool, includeDash bool, bodyRelIndent string) {
	if indent > len(linePrefix) || keyCol > len(linePrefix) || strings.ContainsRune(linePrefix[:keyCol], '\t') {
		return false, false, ""
	}
	_, lineEnd := lineBoundsAtOffset(raw, offset)
	if offset < 0 || offset > lineEnd || lineEnd > len(raw) {
		return false, false, ""
	}
	if strings.TrimSpace(string(raw[offset:lineEnd])) != "" {
		return false, false, ""
	}
	_, _, curRest := yamlLineKeyColumnAndText(linePrefix)
	if !isYAMLScaffoldPrefix(curRest) {
		return false, false, ""
	}

	prefix := string(raw[:offset])
	lines := strings.Split(strings.ReplaceAll(prefix, "\r\n", "\n"), "\n")
	seenDeeper := false
	for i := len(lines) - 2; i >= 0; i-- {
		l := lines[i]
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		prevInd, _, prevRest := yamlLineKeyColumnAndText(l)
		prevIsDash := isRawDashItem(l)
		if prevInd > indent {
			seenDeeper = true
			continue
		}
		if prevInd == indent {
			if prevIsDash {
				ownerInd, ok := yamlDashSequenceOwnerIndent(lines, i, indent)
				if !ok {
					return false, false, ""
				}
				if rawDashItem {
					return true, false, strings.Repeat(" ", max(2, keyCol-indent))
				}
				// On `!rawDashItem`, `ownerInd == indent` means those `-` lines belong
				// to an indentless child sequence of a same-indent mapping key
				// (e.g. `tags:\n- STYLE`), NOT siblings of the outer sequence.
				if ownerInd < indent {
					return true, true, "  "
				}
				return false, false, ""
			}
			if !seenDeeper && rawDashItem && yamlMappingValueIsEmpty(prevRest) {
				return true, false, strings.Repeat(" ", max(2, keyCol-indent))
			}
			return false, false, ""
		}
		if seenDeeper {
			return false, false, ""
		}
		if rawDashItem {
			if !prevIsDash && yamlMappingValueIsEmpty(prevRest) {
				return true, false, strings.Repeat(" ", max(2, keyCol-indent))
			}
			return false, false, ""
		}
		if !prevIsDash && yamlMappingValueIsEmpty(prevRest) {
			return true, true, "  "
		}
		if prevIsDash {
			restTrim := strings.TrimSpace(prevRest)
			if restTrim == "" || strings.HasPrefix(restTrim, "#") {
				if _, ok := yamlDashSequenceOwnerIndent(lines, i, prevInd); ok {
					return true, false, ""
				}
			}
		}
		return false, false, ""
	}
	return false, false, ""
}

func formatYAMLSequenceSnippet(bodyLines []string, includeDash bool, bodyRelIndent string) string {
	if len(bodyLines) == 0 {
		return ""
	}
	out := make([]string, len(bodyLines))
	if includeDash {
		out[0] = "- " + bodyLines[0]
	} else {
		out[0] = bodyLines[0]
	}
	for i := 1; i < len(bodyLines); i++ {
		if bodyLines[i] == "" {
			out[i] = ""
		} else {
			out[i] = bodyRelIndent + bodyLines[i]
		}
	}
	return strings.Join(out, "\n")
}

func makeYAMLSequenceScaffoldItems(
	snap *Snapshot,
	raw []byte,
	mapper *protocol.Mapper,
	offset int,
	linePrefix string,
	indent int,
	keyCol int,
	rawDashItem bool,
	scaffolds []yamlScaffoldSpec,
) []protocol.CompletionItem {
	if snap == nil || !snap.snippetSupport || len(scaffolds) == 0 {
		return nil
	}
	canEmit, includeDash, bodyRelIndent := yamlSequenceItemSnippetState(raw, offset, linePrefix, indent, keyCol, rawDashItem)
	if !canEmit {
		return nil
	}
	_, _, curRest := yamlLineKeyColumnAndText(linePrefix)
	var repRange *protocol.Range
	if mapper != nil {
		rng := mapper.OffsetRange(offset-len(curRest), offset)
		repRange = &rng
	}
	lineLeadingWS := linePrefix[:indent]
	out := make([]protocol.CompletionItem, 0, len(scaffolds))
	for _, sc := range scaffolds {
		snip := formatYAMLSequenceSnippet(sc.lines, includeDash, bodyRelIndent)
		it := protocol.CompletionItem{
			Label:      sc.label,
			Kind:       protocol.CompletionItemKindSnippet,
			Detail:     protocol.NewOptional(sc.detail),
			FilterText: protocol.NewOptional(sc.label),
			SortText:   protocol.NewOptional("0_" + sc.label),
		}
		finalizeSnippetItem(snap, &it, lineLeadingWS, snip, repRange)
		out = append(out, it)
	}
	return out
}
