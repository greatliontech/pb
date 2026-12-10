package config

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/lexer"
	yamltoken "github.com/goccy/go-yaml/token"
)

type yamlPos struct {
	line int
	col  int
}

func (p yamlPos) valid() bool { return p.line > 0 }

func (p yamlPos) less(o yamlPos) bool {
	if p.line != o.line {
		return p.line < o.line
	}
	return p.col < o.col
}

type yamlComment struct {
	pos         yamlPos
	inline      bool
	blankBefore bool
	text        string
}

type nodeComments struct {
	head   []yamlComment
	inline string        // trailing `# ...` on the header/scalar line
	foot   []yamlComment // trailing comments inside/after a flow `{...}` or `[...]` collection, emitted after the node
}

type yamlCommentTable struct {
	endLineByTk map[yamlPos]int
	blankBefore []bool
	comments    []yamlComment
	cursor      int
}

func (ct *yamlCommentTable) hasBlankBefore(line int) bool {
	return line >= 2 && line < len(ct.blankBefore) && ct.blankBefore[line]
}

// hasBlankBetween reports whether any line strictly between `prevLine` and
// `nextLine` (inclusive of `nextLine`'s preceding line) was blank, capturing
// blank-line separators even when a `---` document start marker sits between
// a top-of-file header comment and the first mapping key.
func (ct *yamlCommentTable) hasBlankBetween(prevLine, nextLine int) bool {
	for l := prevLine + 2; l <= nextLine; l++ {
		if ct.hasBlankBefore(l) {
			return true
		}
	}
	return false
}

func tokenPos(tk *yamltoken.Token) yamlPos {
	if tk == nil || tk.Position == nil {
		return yamlPos{}
	}
	return yamlPos{line: tk.Position.Line, col: tk.Position.Column}
}

func runeColByteIndex(s string, col int) int {
	if col <= 1 {
		return 0
	}
	curCol := 1
	for byteIdx := range s {
		if curCol >= col {
			return byteIdx
		}
		curCol++
	}
	return len(s)
}

// buildYAMLAnnotations extracts all `#` comments from `src` and binds them to
// AST nodes in `doc`. Returns nil when `src` contains zero YAML comments.
func buildYAMLAnnotations(src []byte, doc *ast.MappingNode) *yamlAnn {
	if bytes.IndexByte(src, '#') < 0 {
		return nil
	}
	ct := newYAMLCommentTable(src)
	if len(ct.comments) == 0 {
		return nil
	}
	return annotateYAMLDoc(doc, ct)
}

func newYAMLCommentTable(src []byte) *yamlCommentTable {
	norm := string(normalizeYAMLNewlines(stripUTF8BOM(src)))
	rawLines := strings.Split(norm, "\n")
	blankBefore := make([]bool, len(rawLines)+2)
	lineByteStart := make([]int, len(rawLines)+2)
	for line := 1; line <= len(rawLines); line++ {
		if line >= 2 {
			blankBefore[line] = strings.TrimSpace(rawLines[line-2]) == ""
		}
		lineByteStart[line+1] = min(len(norm), lineByteStart[line]+len(rawLines[line-1])+1)
	}

	posByteOffset := func(p yamlPos) int {
		if p.line < 1 {
			return 0
		}
		if p.line > len(rawLines) {
			return len(norm)
		}
		return lineByteStart[p.line] + runeColByteIndex(rawLines[p.line-1], p.col)
	}

	tokens := lexer.Tokenize(norm)
	var comments []yamlComment
	for _, tk := range tokens {
		if tk == nil || tk.Position == nil || tk.Type != yamltoken.CommentType {
			continue
		}
		pos := tokenPos(tk)
		var isInline bool
		if pos.line >= 1 && pos.line <= len(rawLines) {
			lineStr := rawLines[pos.line-1]
			prefix := lineStr[:runeColByteIndex(lineStr, pos.col)]
			isInline = strings.Trim(prefix, " \t\r\ufeff") != ""
		}
		trimmed := strings.TrimRight(tk.Value, " \t\r\n")
		text := "#" + trimmed
		var bb bool
		if !isInline && pos.line < len(blankBefore) {
			bb = blankBefore[pos.line]
		}
		comments = append(comments, yamlComment{
			pos:         pos,
			inline:      isInline,
			blankBefore: bb,
			text:        text,
		})
	}
	if len(comments) == 0 {
		return &yamlCommentTable{}
	}

	endLineByTk := make(map[yamlPos]int, len(tokens))
	for i, tk := range tokens {
		if tk == nil || tk.Position == nil || tk.Type == yamltoken.CommentType {
			continue
		}
		pos := tokenPos(tk)
		startOff := posByteOffset(pos)
		endOff := len(norm)
		if i+1 < len(tokens) && tokens[i+1] != nil && tokens[i+1].Position != nil {
			endOff = max(startOff, posByteOffset(tokenPos(tokens[i+1])))
		}
		span := strings.TrimRight(norm[startOff:endOff], " \t\r\n")
		el := pos.line + strings.Count(span, "\n")
		if prev, exists := endLineByTk[pos]; !exists || el > prev {
			endLineByTk[pos] = el
		}
	}

	return &yamlCommentTable{
		endLineByTk: endLineByTk,
		blankBefore: blankBefore,
		comments:    comments,
	}
}

func (ct *yamlCommentTable) claimBefore(limit yamlPos, headerLine int) (head []yamlComment, headerInline string) {
	if !limit.valid() {
		return nil, ""
	}
	for ct.cursor < len(ct.comments) && ct.comments[ct.cursor].pos.less(limit) {
		c := ct.comments[ct.cursor]
		ct.cursor++
		if headerLine > 0 && c.inline && c.pos.line == headerLine && headerInline == "" {
			headerInline = c.text
			continue
		}
		head = append(head, c)
	}
	return head, headerInline
}

func (ct *yamlCommentTable) claimInlineOnLine(line int, nextLimit yamlPos) string {
	if line <= 0 || ct.cursor >= len(ct.comments) {
		return ""
	}
	c := ct.comments[ct.cursor]
	if c.inline && c.pos.line == line && (!nextLimit.valid() || c.pos.less(nextLimit)) {
		ct.cursor++
		return c.text
	}
	return ""
}

func (ct *yamlCommentTable) remaining() []yamlComment {
	if ct.cursor >= len(ct.comments) {
		return nil
	}
	out := ct.comments[ct.cursor:]
	ct.cursor = len(ct.comments)
	return out
}

func (ct *yamlCommentTable) nodeBounds(n ast.Node) (startPos yamlPos, lastLine int) {
	if n == nil {
		return yamlPos{}, 0
	}
	update := func(tk *yamltoken.Token) {
		p := tokenPos(tk)
		if !p.valid() {
			return
		}
		if !startPos.valid() || p.less(startPos) {
			startPos = p
		}
		el := ct.endLineByTk[p]
		if el == 0 {
			el = p.line + strings.Count(tk.Value, "\n")
		}
		if el > lastLine {
			lastLine = el
		}
	}
	var walk func(ast.Node)
	walk = func(cur ast.Node) {
		if cur == nil {
			return
		}
		update(cur.GetToken())
		switch v := cur.(type) {
		case *ast.MappingNode:
			update(v.Start)
			for _, kv := range v.Values {
				walk(kv)
			}
			update(v.End)
		case *ast.MappingValueNode:
			update(v.Start)
			walk(v.Key)
			walk(v.Value)
			update(v.CollectEntry)
		case *ast.SequenceNode:
			update(v.Start)
			for _, e := range v.Entries {
				if e != nil {
					update(e.Start)
				}
			}
			for _, item := range v.Values {
				walk(item)
			}
			update(v.End)
		case *ast.LiteralNode:
			update(v.Start)
			if v.Value != nil {
				update(v.Value.GetToken())
			}
		}
	}
	walk(n)
	return startPos, lastLine
}

// yamlAnn stores pre-extracted comments per AST node in source order so schema-driven
// reordering and map/list sorting carry every node's own comments with it.
type yamlAnn struct {
	kv                map[*ast.MappingValueNode]nodeComments
	seqItem           map[ast.Node]nodeComments
	docHead           []yamlComment
	docHeadBlankAfter bool
	docInline         string
	eof               []yamlComment
}

func (a *yamlAnn) kvOf(kv *ast.MappingValueNode) nodeComments {
	if a == nil || kv == nil {
		return nodeComments{}
	}
	return a.kv[kv]
}

func (a *yamlAnn) seqOf(n ast.Node) nodeComments {
	if a == nil || n == nil {
		return nodeComments{}
	}
	return a.seqItem[n]
}

func (a *yamlAnn) seqElemAt(seq *ast.SequenceNode, i int) nodeComments {
	if a == nil || seq == nil || i < 0 || i >= len(seq.Values) {
		return nodeComments{}
	}
	return a.seqItem[seq.Values[i]]
}

func isYAMLDirectiveComment(text string) bool {
	body := strings.TrimSpace(strings.TrimPrefix(text, "#"))
	return strings.HasPrefix(strings.ToLower(body), "yaml-language-server:")
}

func extractDocPreamble(leading []yamlComment, blankAfterLast bool) (docHead []yamlComment, blankAfter bool, keyHead []yamlComment) {
	if len(leading) == 0 {
		return nil, false, nil
	}
	if blankAfterLast {
		return leading, true, nil
	}
	lastDir := -1
	for i := range leading {
		if isYAMLDirectiveComment(leading[i].text) {
			lastDir = i
		}
	}
	lastBlankSplit := -1
	for i := 1; i < len(leading); i++ {
		if leading[i].blankBefore {
			lastBlankSplit = i
		}
	}
	if lastDir >= 0 {
		if lastBlankSplit > lastDir {
			kh := slices.Clone(leading[lastBlankSplit:])
			kh[0].blankBefore = false
			return leading[:lastBlankSplit], true, kh
		}
		return leading[:lastDir+1], false, leading[lastDir+1:]
	}
	if lastBlankSplit > 0 {
		kh := slices.Clone(leading[lastBlankSplit:])
		kh[0].blankBefore = false
		return leading[:lastBlankSplit], true, kh
	}
	return nil, false, leading
}

func propagateBlankGaps(ct *yamlCommentTable, cs []yamlComment) []yamlComment {
	if len(cs) < 2 {
		return cs
	}
	out := slices.Clone(cs)
	for i := 1; i < len(out); i++ {
		if !out[i].blankBefore && ct.hasBlankBetween(out[i-1].pos.line, out[i].pos.line) {
			out[i].blankBefore = true
		}
	}
	return out
}

func annotateYAMLDoc(doc *ast.MappingNode, ct *yamlCommentTable) *yamlAnn {
	ann := &yamlAnn{
		kv:      make(map[*ast.MappingValueNode]nodeComments),
		seqItem: make(map[ast.Node]nodeComments),
	}
	if doc != nil {
		var firstKeyHead []yamlComment
		if len(doc.Values) > 0 {
			firstKeyPos, _ := ct.nodeBounds(doc.Values[0].Key)
			leading, _ := ct.claimBefore(firstKeyPos, 0)
			leading = propagateBlankGaps(ct, leading)
			blankAfter := false
			if len(leading) > 0 {
				blankAfter = ct.hasBlankBetween(leading[len(leading)-1].pos.line, firstKeyPos.line)
			}
			ann.docHead, ann.docHeadBlankAfter, firstKeyHead = extractDocPreamble(leading, blankAfter)
		}
		var emptyHead, docFoot []yamlComment
		ann.docInline, emptyHead, docFoot = ann.walkMappingWithFirstHead(doc, ct, 0, yamlPos{}, firstKeyHead)
		if len(doc.Values) == 0 && len(emptyHead) > 0 {
			ann.docHead = propagateBlankGaps(ct, emptyHead)
			if doc.Start != nil {
				ann.docHeadBlankAfter = ct.hasBlankBetween(emptyHead[len(emptyHead)-1].pos.line, tokenPos(doc.Start).line)
			}
		}
		ann.eof = append(ann.eof, docFoot...)
		ann.eof = append(ann.eof, ct.remaining()...)
	} else {
		ann.docHead = propagateBlankGaps(ct, ct.remaining())
	}
	return ann
}

func (a *yamlAnn) walkMapping(m *ast.MappingNode, ct *yamlCommentTable, headerLine int, outerLimit yamlPos) (headerInline string, emptyHead []yamlComment, foot []yamlComment) {
	return a.walkMappingWithFirstHead(m, ct, headerLine, outerLimit, nil)
}

func (a *yamlAnn) walkMappingWithFirstHead(m *ast.MappingNode, ct *yamlCommentTable, headerLine int, outerLimit yamlPos, preclaimedFirst []yamlComment) (headerInline string, emptyHead []yamlComment, foot []yamlComment) {
	if m == nil {
		return "", nil, nil
	}
	if len(m.Values) == 0 {
		if m.End != nil {
			endPos := tokenPos(m.End)
			beforeEnd, hi := ct.claimBefore(endPos, headerLine)
			inl := ct.claimInlineOnLine(endPos.line, outerLimit)
			if headerLine == 0 {
				return inl, beforeEnd, nil
			}
			if hi == "" && len(beforeEnd) == 0 {
				return inl, nil, nil
			}
			foot = append(foot, beforeEnd...)
			if inl != "" {
				foot = append(foot, yamlComment{text: inl})
			}
			return hi, nil, foot
		}
		return "", nil, nil
	}

	for idx, kv := range m.Values {
		kStart, _ := ct.nodeBounds(kv.Key)
		var head []yamlComment
		if idx == 0 && len(preclaimedFirst) > 0 {
			head = append(head, preclaimedFirst...)
		}
		if idx == 0 && headerLine > 0 {
			var hi string
			claimed, hiVal := ct.claimBefore(kStart, headerLine)
			head = append(head, claimed...)
			hi = hiVal
			headerInline = hi
		} else {
			claimed, _ := ct.claimBefore(kStart, 0)
			head = append(head, claimed...)
		}
		nc := nodeComments{head: head}

		nextLimit := outerLimit
		if idx+1 < len(m.Values) {
			nextLimit, _ = ct.nodeBounds(m.Values[idx+1].Key)
		} else if m.End != nil {
			nextLimit = tokenPos(m.End)
		}

		switch val := kv.Value.(type) {
		case *ast.MappingNode:
			hi, _, subFoot := a.walkMapping(val, ct, kStart.line, nextLimit)
			nc.inline = hi
			nc.foot = append(nc.foot, subFoot...)
		case *ast.SequenceNode:
			hi, _, subFoot := a.walkSequence(val, ct, kStart.line, nextLimit)
			nc.inline = hi
			nc.foot = append(nc.foot, subFoot...)
		default:
			vStart, vLastLine := ct.nodeBounds(kv.Value)
			between, keyInline := ct.claimBefore(vStart, kStart.line)
			nc.head = append(nc.head, between...)
			if vLastLine > vStart.line {
				moreHead, indicatorInline := ct.claimBefore(yamlPos{line: vStart.line + 1, col: 1}, vStart.line)
				nc.head = append(nc.head, moreHead...)
				if indicatorInline != "" {
					if keyInline == "" {
						keyInline = indicatorInline
					} else {
						nc.head = append(nc.head, yamlComment{text: indicatorInline})
					}
				}
				inner, _ := ct.claimBefore(yamlPos{line: vLastLine, col: 1}, 0)
				nc.head = append(nc.head, inner...)
			}
			valInline := ct.claimInlineOnLine(vLastLine, nextLimit)
			if valInline != "" {
				nc.inline = valInline
				if keyInline != "" {
					nc.head = append(nc.head, yamlComment{text: keyInline})
				}
			} else {
				nc.inline = keyInline
			}
		}
		if prev, exists := a.kv[kv]; exists {
			nc.head = append(prev.head, nc.head...)
			nc.foot = append(nc.foot, prev.foot...)
		}
		a.kv[kv] = nc
	}
	if m.End != nil {
		endPos := tokenPos(m.End)
		trailing, _ := ct.claimBefore(endPos, 0)
		foot = append(foot, trailing...)
		if inl := ct.claimInlineOnLine(endPos.line, outerLimit); inl != "" {
			foot = append(foot, yamlComment{text: inl})
		}
	}
	return headerInline, nil, foot
}

func (a *yamlAnn) walkSequence(s *ast.SequenceNode, ct *yamlCommentTable, headerLine int, outerLimit yamlPos) (headerInline string, emptyHead []yamlComment, foot []yamlComment) {
	if s == nil {
		return "", nil, nil
	}
	if len(s.Values) == 0 {
		if s.End != nil {
			endPos := tokenPos(s.End)
			beforeEnd, hi := ct.claimBefore(endPos, headerLine)
			inl := ct.claimInlineOnLine(endPos.line, outerLimit)
			if hi == "" && len(beforeEnd) == 0 {
				return inl, nil, nil
			}
			foot = append(foot, beforeEnd...)
			if inl != "" {
				foot = append(foot, yamlComment{text: inl})
			}
			return hi, nil, foot
		}
		return "", nil, nil
	}

	for idx, item := range s.Values {
		itemStart, itemLastLine := ct.nodeBounds(item)
		entryStart := itemStart
		dashLine := 0
		if idx < len(s.Entries) && s.Entries[idx] != nil && s.Entries[idx].Start != nil {
			dp := tokenPos(s.Entries[idx].Start)
			if dp.valid() {
				dashLine = dp.line
				if dp.less(entryStart) {
					entryStart = dp
				}
			}
		}

		var head []yamlComment
		if idx == 0 && headerLine > 0 {
			var hi string
			head, hi = ct.claimBefore(entryStart, headerLine)
			headerInline = hi
		} else {
			head, _ = ct.claimBefore(entryStart, 0)
		}
		nc := nodeComments{head: head}

		nextLimit := outerLimit
		if idx+1 < len(s.Values) {
			nextLimit, _ = ct.nodeBounds(s.Values[idx+1])
			if idx+1 < len(s.Entries) && s.Entries[idx+1] != nil && s.Entries[idx+1].Start != nil {
				if dp := tokenPos(s.Entries[idx+1].Start); dp.valid() && dp.less(nextLimit) {
					nextLimit = dp
				}
			}
		} else if s.End != nil {
			nextLimit = tokenPos(s.End)
		}

		switch sub := item.(type) {
		case *ast.MappingNode:
			if len(sub.Values) > 0 {
				firstKeyPos, _ := ct.nodeBounds(sub.Values[0].Key)
				between, dashInl := ct.claimBefore(firstKeyPos, dashLine)
				if dashInl != "" {
					nc.head = append(nc.head, yamlComment{text: dashInl})
				}
				nc.head = append(nc.head, between...)
			}
			hi, _, subFoot := a.walkMapping(sub, ct, dashLine, nextLimit)
			if len(sub.Values) == 0 {
				nc.inline = hi
			} else if hi != "" {
				nc.head = append(nc.head, yamlComment{text: hi})
			}
			nc.foot = append(nc.foot, subFoot...)
		case *ast.SequenceNode:
			hi, _, subFoot := a.walkSequence(sub, ct, dashLine, nextLimit)
			nc.inline = hi
			nc.foot = append(nc.foot, subFoot...)
		default:
			between, dashInl := ct.claimBefore(itemStart, dashLine)
			nc.head = append(nc.head, between...)
			if itemLastLine > itemStart.line {
				moreHead, indicatorInline := ct.claimBefore(yamlPos{line: itemStart.line + 1, col: 1}, itemStart.line)
				nc.head = append(nc.head, moreHead...)
				if indicatorInline != "" {
					if dashInl == "" {
						dashInl = indicatorInline
					} else {
						nc.head = append(nc.head, yamlComment{text: indicatorInline})
					}
				}
				inner, _ := ct.claimBefore(yamlPos{line: itemLastLine, col: 1}, 0)
				nc.head = append(nc.head, inner...)
			}
			valInl := ct.claimInlineOnLine(itemLastLine, nextLimit)
			if valInl != "" {
				nc.inline = valInl
				if dashInl != "" {
					nc.head = append(nc.head, yamlComment{text: dashInl})
				}
			} else {
				nc.inline = dashInl
			}
		}
		a.seqItem[item] = nc
	}
	if s.End != nil {
		endPos := tokenPos(s.End)
		trailing, _ := ct.claimBefore(endPos, 0)
		foot = append(foot, trailing...)
		if inl := ct.claimInlineOnLine(endPos.line, outerLimit); inl != "" {
			foot = append(foot, yamlComment{text: inl})
		}
	}
	return headerInline, nil, foot
}

// yamlEmitter writes canonical two-space LF block YAML with optional comment preservation.
type yamlEmitter struct {
	b                 strings.Builder
	depth             int
	item              bool
	atStart           bool
	afterHeader       bool
	blankAfterDocHead bool
	docHeadEmitted    bool
	carried           []yamlComment
}

func newYAMLEmitter() *yamlEmitter {
	return &yamlEmitter{atStart: true}
}

func (e *yamlEmitter) emitDocHead(ann *yamlAnn) {
	if ann == nil || len(ann.docHead) == 0 || e.docHeadEmitted {
		return
	}
	e.docHeadEmitted = true
	for i, c := range ann.docHead {
		if i > 0 && c.blankBefore {
			e.b.WriteByte('\n')
		}
		e.b.WriteString(c.text + "\n")
	}
	e.blankAfterDocHead = ann.docHeadBlankAfter
}

func (e *yamlEmitter) flushDocHeadBlank() {
	if e.blankAfterDocHead {
		e.b.WriteByte('\n')
		e.blankAfterDocHead = false
	}
}

func (e *yamlEmitter) carry(nc nodeComments) {
	e.carried = append(e.carried, nc.head...)
	if nc.inline != "" {
		e.carried = append(e.carried, yamlComment{text: nc.inline})
	}
	e.carried = append(e.carried, nc.foot...)
}

func (e *yamlEmitter) emitFoot(nc nodeComments) {
	if len(nc.foot) > 0 {
		e.carried = append(e.carried, nc.foot...)
	}
}

func mergeCollapsedChild(dst *nodeComments, child nodeComments) {
	dst.foot = append(dst.foot, child.head...)
	if child.inline != "" {
		dst.foot = append(dst.foot, yamlComment{text: child.inline})
	}
	dst.foot = append(dst.foot, child.foot...)
}

func (e *yamlEmitter) mapItem(nc nodeComments, body func()) {
	if nc.inline != "" {
		nc.head = append(nc.head, yamlComment{text: nc.inline})
		nc.inline = ""
	}
	e.item = true
	e.emitHead(nc)
	e.afterHeader = true
	body()
	if e.item {
		e.b.WriteString(e.linePrefix() + "{}\n")
		e.atStart = false
	}
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) commentIndent() string {
	if e.item {
		return strings.Repeat("  ", e.depth-1)
	}
	return strings.Repeat("  ", e.depth)
}

func (e *yamlEmitter) linePrefix() string {
	if e.item {
		e.item = false
		return strings.Repeat("  ", e.depth-1) + "- "
	}
	return strings.Repeat("  ", e.depth)
}

func (e *yamlEmitter) emitHead(nc nodeComments) {
	e.flushDocHeadBlank()
	if len(e.carried) == 0 && len(nc.head) == 0 {
		return
	}
	var all []yamlComment
	if len(e.carried) > 0 {
		all = append(all, e.carried...)
		e.carried = nil
	}
	all = append(all, nc.head...)

	indent := e.commentIndent()
	tight := e.atStart || e.afterHeader
	for _, c := range all {
		if !tight && c.blankBefore {
			e.b.WriteByte('\n')
		}
		e.b.WriteString(indent + c.text + "\n")
		e.atStart = false
		e.afterHeader = false
		tight = false
	}
}

func suffixComment(inline string) string {
	if inline == "" {
		return ""
	}
	return " " + inline
}

func (e *yamlEmitter) scalar(key, val string, nc nodeComments) {
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + Spell(key) + ": " + Spell(val) + suffixComment(nc.inline) + "\n")
	e.atStart = false
	e.afterHeader = false
	e.emitFoot(nc)
}

func blockLiteralSpec(val string) (indicator, body string, ok bool) {
	if val == "" || !strings.ContainsRune(val, '\n') || strings.Trim(val, "\n") == "" {
		return "", "", false
	}
	if strings.HasSuffix(val, "\n\n") {
		return "", "", false
	}
	for _, r := range val {
		if r == '\n' {
			continue
		}
		if isYAMLNonPrintable(r) {
			return "", "", false
		}
	}
	needsExplicitIndent := false
	sawNonEmpty := false
	for line := range strings.SplitSeq(val, "\n") {
		if strings.HasSuffix(line, " ") {
			return "", "", false
		}
		if !sawNonEmpty && line != "" {
			sawNonEmpty = true
			if line[0] == ' ' {
				needsExplicitIndent = true
			}
		}
	}
	indentInd := ""
	if needsExplicitIndent {
		indentInd = "2"
	}
	if strings.HasSuffix(val, "\n") {
		return "|" + indentInd, strings.TrimSuffix(val, "\n"), true
	}
	return "|" + indentInd + "-", val, true
}

func (e *yamlEmitter) multilineOrScalar(key, val string, nc nodeComments) {
	indicator, body, ok := blockLiteralSpec(val)
	if !ok {
		e.scalar(key, val, nc)
		return
	}
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + Spell(key) + ": " + indicator + suffixComment(nc.inline) + "\n")
	indent := strings.Repeat("  ", e.depth+1)
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			e.b.WriteByte('\n')
		} else {
			e.b.WriteString(indent + line + "\n")
		}
	}
	e.atStart = false
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) multilineOrScalarItem(val string, nc nodeComments) {
	indicator, body, ok := blockLiteralSpec(val)
	if !ok {
		e.scalarItem(Spell(val), nc)
		return
	}
	e.item = true
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + indicator + suffixComment(nc.inline) + "\n")
	indent := strings.Repeat("  ", e.depth)
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			e.b.WriteByte('\n')
		} else {
			e.b.WriteString(indent + line + "\n")
		}
	}
	e.atStart = false
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) literal(key, raw string, nc nodeComments) {
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + Spell(key) + ": " + raw + suffixComment(nc.inline) + "\n")
	e.atStart = false
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) mapping(key string, nc nodeComments, body func()) {
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + Spell(key) + ":" + suffixComment(nc.inline) + "\n")
	e.atStart = false
	e.afterHeader = true
	e.depth++
	body()
	e.depth--
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) scalarItem(spelled string, nc nodeComments) {
	e.item = true
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + spelled + suffixComment(nc.inline) + "\n")
	e.atStart = false
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) sequenceHeader(key string, nc nodeComments, body func()) {
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + Spell(key) + ":" + suffixComment(nc.inline) + "\n")
	e.atStart = false
	e.afterHeader = true
	e.depth += 2
	body()
	e.depth -= 2
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) finish(ann *yamlAnn) []byte {
	if e.atStart {
		if ann != nil {
			e.emitDocHead(ann)
			e.flushDocHeadBlank()
			e.b.WriteString("{}" + suffixComment(ann.docInline) + "\n")
		} else {
			e.b.WriteString("{}\n")
		}
		e.atStart = false
	}
	var all []yamlComment
	if len(e.carried) > 0 {
		all = append(all, e.carried...)
		e.carried = nil
	}
	if ann != nil {
		all = append(all, ann.eof...)
	}
	for _, c := range all {
		if c.blankBefore {
			e.b.WriteByte('\n')
		}
		e.b.WriteString(c.text + "\n")
	}
	return []byte(e.b.String())
}

func indexMapping(m *ast.MappingNode) map[string]*ast.MappingValueNode {
	if m == nil || len(m.Values) == 0 {
		return nil
	}
	out := make(map[string]*ast.MappingValueNode, len(m.Values))
	for _, kv := range m.Values {
		out[kv.Key.(*ast.StringNode).Value] = kv
	}
	return out
}

func kvMapping(kv *ast.MappingValueNode) *ast.MappingNode {
	if kv == nil {
		return nil
	}
	mp, _ := kv.Value.(*ast.MappingNode)
	return mp
}

func kvSequence(kv *ast.MappingValueNode) *ast.SequenceNode {
	if kv == nil {
		return nil
	}
	seq, _ := kv.Value.(*ast.SequenceNode)
	return seq
}

func seqMappingAt(seq *ast.SequenceNode, i int) *ast.MappingNode {
	if seq == nil || i < 0 || i >= len(seq.Values) {
		return nil
	}
	mp, _ := seq.Values[i].(*ast.MappingNode)
	return mp
}

func emitSortedStrings(e *yamlEmitter, key string, vals []string, kv *ast.MappingValueNode, ann *yamlAnn, keepEmpty bool) {
	emitMatchedSortedStrings(e, key, vals, vals, kv, ann, keepEmpty)
}

func emitMatchedSortedStrings(e *yamlEmitter, key string, vals, prevVals []string, kv *ast.MappingValueNode, ann *yamlAnn, keepEmpty bool) {
	nc := ann.kvOf(kv)
	if len(vals) == 0 {
		if keepEmpty {
			e.literal(key, "[]", nc)
		} else {
			e.carry(nc)
		}
		return
	}
	type entry struct {
		val string
		nc  nodeComments
	}
	seq := kvSequence(kv)
	used := make([]bool, len(prevVals))
	items := make([]entry, len(vals))
	for i, v := range vals {
		var elemNC nodeComments
		if seq != nil {
			for j, pv := range prevVals {
				if j < len(seq.Values) && !used[j] && pv == v {
					used[j] = true
					elemNC = ann.seqElemAt(seq, j)
					break
				}
			}
		}
		items[i] = entry{val: v, nc: elemNC}
	}
	slices.SortStableFunc(items, func(a, b entry) int { return strings.Compare(a.val, b.val) })
	e.sequenceHeader(key, nc, func() {
		for _, it := range items {
			e.scalarItem(Spell(it.val), it.nc)
		}
	})
}

func emitOrderedStrings(e *yamlEmitter, key string, vals []string, kv *ast.MappingValueNode, ann *yamlAnn) {
	emitMatchedOrderedStrings(e, key, vals, vals, kv, ann)
}

func emitMatchedOrderedStrings(e *yamlEmitter, key string, vals, prevVals []string, kv *ast.MappingValueNode, ann *yamlAnn) {
	if len(vals) == 0 {
		e.carry(ann.kvOf(kv))
		return
	}
	seq := kvSequence(kv)
	used := make([]bool, len(prevVals))
	e.sequenceHeader(key, ann.kvOf(kv), func() {
		for _, v := range vals {
			var nc nodeComments
			if seq != nil {
				for j, pv := range prevVals {
					if j < len(seq.Values) && !used[j] && pv == v {
						used[j] = true
						nc = ann.seqElemAt(seq, j)
						break
					}
				}
			}
			e.scalarItem(Spell(v), nc)
		}
	})
}

func emitMatchedOrderedMultilineStrings(e *yamlEmitter, key string, vals, prevVals []string, kv *ast.MappingValueNode, ann *yamlAnn) {
	if len(vals) == 0 {
		e.carry(ann.kvOf(kv))
		return
	}
	seq := kvSequence(kv)
	used := make([]bool, len(prevVals))
	e.sequenceHeader(key, ann.kvOf(kv), func() {
		for _, v := range vals {
			var nc nodeComments
			if seq != nil {
				for j, pv := range prevVals {
					if j < len(seq.Values) && !used[j] && pv == v {
						used[j] = true
						nc = ann.seqElemAt(seq, j)
						break
					}
				}
			}
			e.multilineOrScalarItem(v, nc)
		}
	})
}

func scalarKindAt(kinds []ScalarKind, i int) ScalarKind {
	if i >= 0 && i < len(kinds) {
		return kinds[i]
	}
	return ScalarString
}

func emitMatchedScalarOrTypedStrings(e *yamlEmitter, key string, vals []string, kinds []ScalarKind, prevVals []string, prevKinds []ScalarKind, kv *ast.MappingValueNode, ann *yamlAnn) {
	switch len(vals) {
	case 0:
		e.carry(ann.kvOf(kv))
	case 1:
		nc := ann.kvOf(kv)
		if seq := kvSequence(kv); seq != nil {
			wantKind := scalarKindAt(kinds, 0)
			for j, pv := range prevVals {
				if j < len(seq.Values) && pv == vals[0] && scalarKindAt(prevKinds, j) == wantKind {
					elemNC := ann.seqElemAt(seq, j)
					if nc.inline == "" && len(elemNC.head) == 0 && len(elemNC.foot) == 0 {
						nc.inline = elemNC.inline
					} else {
						mergeCollapsedChild(&nc, elemNC)
					}
					break
				}
			}
		}
		e.literal(key, spellTypedScalar(vals[0], scalarKindAt(kinds, 0)), nc)
	default:
		seq := kvSequence(kv)
		used := make([]bool, len(prevVals))
		e.sequenceHeader(key, ann.kvOf(kv), func() {
			for i, v := range vals {
				var nc nodeComments
				wantKind := scalarKindAt(kinds, i)
				if seq != nil {
					for j, pv := range prevVals {
						if j < len(seq.Values) && !used[j] && pv == v && scalarKindAt(prevKinds, j) == wantKind {
							used[j] = true
							nc = ann.seqElemAt(seq, j)
							break
						}
					}
				}
				e.scalarItem(spellTypedScalar(v, wantKind), nc)
			}
		})
	}
}

func emitMatchedScalarOrStrings(e *yamlEmitter, key string, vals, prevVals []string, kv *ast.MappingValueNode, ann *yamlAnn) {
	switch len(vals) {
	case 0:
		e.carry(ann.kvOf(kv))
	case 1:
		nc := ann.kvOf(kv)
		if seq := kvSequence(kv); seq != nil {
			for j, pv := range prevVals {
				if j < len(seq.Values) && pv == vals[0] {
					elemNC := ann.seqElemAt(seq, j)
					if nc.inline == "" && len(elemNC.head) == 0 && len(elemNC.foot) == 0 {
						nc.inline = elemNC.inline
					} else {
						mergeCollapsedChild(&nc, elemNC)
					}
					break
				}
			}
		}
		e.scalar(key, vals[0], nc)
	default:
		emitMatchedOrderedStrings(e, key, vals, prevVals, kv, ann)
	}
}

func emitParamNode(e *yamlEmitter, key string, kv *ast.MappingValueNode, valNode ast.Node, pv ParamValue, ann *yamlAnn) {
	emitParamNodeWithPrev(e, key, kv, valNode, pv, &pv, ann)
}

func emitParamNodeWithPrev(e *yamlEmitter, key string, kv *ast.MappingValueNode, valNode ast.Node, pv ParamValue, prevPV *ParamValue, ann *yamlAnn) {
	nc := ann.kvOf(kv)
	switch pv.Kind {
	case ParamBool:
		if pv.Bool {
			e.literal(key, "true", nc)
		} else {
			e.literal(key, "false", nc)
		}
	case ParamInt:
		e.literal(key, strconv.FormatInt(pv.Int, 10), nc)
	case ParamUint:
		e.literal(key, strconv.FormatUint(pv.Uint, 10), nc)
	case ParamDouble:
		e.literal(key, FormatFloat(pv.Double), nc)
	case ParamString:
		e.multilineOrScalar(key, pv.Str, nc)
	case ParamList:
		if len(pv.List) == 0 {
			e.literal(key, "[]", nc)
			return
		}
		seq, _ := valNode.(*ast.SequenceNode)
		var prevList []ParamValue
		if prevPV != nil && prevPV.Kind == ParamList {
			prevList = prevPV.List
		}
		used := make([]bool, len(prevList))
		e.sequenceHeader(key, nc, func() {
			for _, elem := range pv.List {
				var subNode ast.Node
				var prevElem *ParamValue
				if seq != nil {
					for j, pe := range prevList {
						if j < len(seq.Values) && !used[j] && elem.Equal(pe) {
							used[j] = true
							subNode = seq.Values[j]
							prevElem = &prevList[j]
							break
						}
					}
				}
				emitParamSeqItemWithPrev(e, subNode, elem, prevElem, ann)
			}
		})
	case ParamMap:
		if len(pv.Map) == 0 {
			e.literal(key, "{}", nc)
			return
		}
		mp, _ := valNode.(*ast.MappingNode)
		subIdx := indexMapping(mp)
		var prevMap map[string]ParamValue
		if prevPV != nil && prevPV.Kind == ParamMap {
			prevMap = prevPV.Map
		}
		keys := make([]string, 0, len(pv.Map))
		for k := range pv.Map {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		e.mapping(key, nc, func() {
			for _, k := range keys {
				subKV := subIdx[k]
				var subVal ast.Node
				if subKV != nil {
					subVal = subKV.Value
				}
				var prevSub *ParamValue
				if pvPrev, ok := prevMap[k]; ok {
					prevSub = &pvPrev
				}
				emitParamNodeWithPrev(e, k, subKV, subVal, pv.Map[k], prevSub, ann)
			}
		})
	}
}

func emitParamSeqItemWithPrev(e *yamlEmitter, itemNode ast.Node, pv ParamValue, prevPV *ParamValue, ann *yamlAnn) {
	nc := ann.seqOf(itemNode)
	switch pv.Kind {
	case ParamBool:
		if pv.Bool {
			e.scalarItem("true", nc)
		} else {
			e.scalarItem("false", nc)
		}
	case ParamInt:
		e.scalarItem(strconv.FormatInt(pv.Int, 10), nc)
	case ParamUint:
		e.scalarItem(strconv.FormatUint(pv.Uint, 10), nc)
	case ParamDouble:
		e.scalarItem(FormatFloat(pv.Double), nc)
	case ParamString:
		e.multilineOrScalarItem(pv.Str, nc)
	case ParamMap:
		if len(pv.Map) == 0 {
			e.scalarItem("{}", nc)
			return
		}
		mp, _ := itemNode.(*ast.MappingNode)
		subIdx := indexMapping(mp)
		var prevMap map[string]ParamValue
		if prevPV != nil && prevPV.Kind == ParamMap {
			prevMap = prevPV.Map
		}
		keys := make([]string, 0, len(pv.Map))
		for k := range pv.Map {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		e.mapItem(nc, func() {
			for _, k := range keys {
				subKV := subIdx[k]
				var subVal ast.Node
				if subKV != nil {
					subVal = subKV.Value
				}
				var prevSub *ParamValue
				if pvPrev, ok := prevMap[k]; ok {
					prevSub = &pvPrev
				}
				emitParamNodeWithPrev(e, k, subKV, subVal, pv.Map[k], prevSub, ann)
			}
		})
	case ParamList:
		if len(pv.List) == 0 {
			e.scalarItem("[]", nc)
			return
		}
		seq, _ := itemNode.(*ast.SequenceNode)
		var prevList []ParamValue
		if prevPV != nil && prevPV.Kind == ParamList {
			prevList = prevPV.List
		}
		used := make([]bool, len(prevList))
		e.item = true
		e.emitHead(nc)
		e.item = false
		e.b.WriteString(strings.Repeat("  ", e.depth-1) + "-" + suffixComment(nc.inline) + "\n")
		e.atStart = false
		e.afterHeader = true
		e.depth++
		for _, sub := range pv.List {
			var subNode ast.Node
			var prevSub *ParamValue
			if seq != nil {
				for j, pe := range prevList {
					if j < len(seq.Values) && !used[j] && sub.Equal(pe) {
						used[j] = true
						subNode = seq.Values[j]
						prevSub = &prevList[j]
						break
					}
				}
			}
			emitParamSeqItemWithPrev(e, subNode, sub, prevSub, ann)
		}
		e.depth--
		e.afterHeader = false
		e.emitFoot(nc)
	}
}

// FormatWorkSource parses `src` once as `pb.work` and formats it canonically while
// preserving all YAML `#` comments.
func FormatWorkSource(src []byte) ([]byte, error) {
	wf, doc, err := ParseWorkWithDoc(src)
	if err != nil {
		return nil, err
	}
	ann := buildYAMLAnnotations(src, doc)
	out := emitWork(wf, doc, ann)
	if bytes.Equal(out, src) {
		return out, nil
	}
	wf2, doc2, err := ParseWorkWithDoc(out)
	if err != nil {
		return nil, fmt.Errorf("formatted output invalid: %w", err)
	}
	if out2 := emitWork(wf2, doc2, buildYAMLAnnotations(out, doc2)); !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: workspace emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func emitWork(wf *WorkFile, doc *ast.MappingNode, ann *yamlAnn) []byte {
	idx := indexMapping(doc)
	e := newYAMLEmitter()
	e.emitDocHead(ann)
	emitSortedStrings(e, "use", wf.Use, idx["use"], ann, true)
	emitReplaceMap(e, idx["replace"], wf.Replace, ann)
	emitTrust(e, idx["trust"], wf.Trust, ann)
	return e.finish(ann)
}

// FormatManifestSource parses `src` once as `pb.yaml` and formats it canonically while
// preserving all YAML `#` comments.
func FormatManifestSource(src []byte) ([]byte, error) {
	m, doc, err := ParseManifestWithDoc(src)
	if err != nil {
		return nil, err
	}
	ann := buildYAMLAnnotations(src, doc)
	out := emitManifest(m, doc, ann)
	if bytes.Equal(out, src) {
		return out, nil
	}
	m2, doc2, err := ParseManifestWithDoc(out)
	if err != nil {
		return nil, fmt.Errorf("formatted output invalid: %w", err)
	}
	if out2 := emitManifest(m2, doc2, buildYAMLAnnotations(out, doc2)); !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: manifest emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

// FormatManifestWithSource formats `m` canonically while preserving YAML `#`
// comments from `prevSrc` on surviving keys and entries. When `prevSrc` is empty
// or contains no `#` comment byte, it delegates directly to `FormatManifest`
// without reparsing `prevSrc`.
func FormatManifestWithSource(m *Manifest, prevSrc []byte) ([]byte, error) {
	if len(prevSrc) == 0 || bytes.IndexByte(prevSrc, '#') < 0 {
		return FormatManifest(m)
	}
	if m == nil {
		return nil, fmt.Errorf("%w: nil manifest", ErrInvalidSchema)
	}
	if err := validateManifestParams(m); err != nil {
		return nil, err
	}
	prevM, doc, err := ParseManifestWithDoc(prevSrc)
	if err != nil {
		return nil, err
	}
	norm := *m
	if norm.Root == "" {
		norm.Root = "."
	}
	ann := buildYAMLAnnotations(prevSrc, doc)
	out := emitManifestWithPrev(&norm, prevM, doc, ann)
	out2, err := FormatManifestSource(out)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: manifest emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func manifestHasEmittedKeys(m *Manifest) bool {
	return m.Module != "" ||
		(m.Root != "" && m.Root != ".") ||
		len(m.Deps) > 0 ||
		len(m.Replace) > 0 ||
		len(m.Rulesets) > 0 ||
		m.Lint != nil ||
		m.Breaking != nil ||
		m.Generate != nil ||
		m.Trust != nil
}

func emitManifest(m *Manifest, doc *ast.MappingNode, ann *yamlAnn) []byte {
	return emitManifestWithPrev(m, m, doc, ann)
}

func emitManifestWithPrev(m, prev *Manifest, doc *ast.MappingNode, ann *yamlAnn) []byte {
	idx := indexMapping(doc)
	e := newYAMLEmitter()
	e.emitDocHead(ann)

	// When an empty `{}` `prevSrc` had an inline comment and gains top-level
	// keys, carry the inline comment onto the first emitted key.
	if ann != nil && (doc == nil || len(doc.Values) == 0) && ann.docInline != "" && manifestHasEmittedKeys(m) {
		e.carry(nodeComments{inline: ann.docInline})
	}

	if m.Module != "" {
		e.scalar("module", m.Module, ann.kvOf(idx["module"]))
	} else {
		e.carry(ann.kvOf(idx["module"]))
	}
	if m.Root != "" && m.Root != "." {
		e.scalar("root", m.Root, ann.kvOf(idx["root"]))
	} else {
		e.carry(ann.kvOf(idx["root"]))
	}
	if len(m.Deps) == 0 {
		e.carry(ann.kvOf(idx["deps"]))
	} else {
		kv := idx["deps"]
		sub := indexMapping(kvMapping(kv))
		keys := make([]string, 0, len(m.Deps))
		for k := range m.Deps {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		e.mapping("deps", ann.kvOf(kv), func() {
			for _, k := range keys {
				e.scalar(k, m.Deps[k], ann.kvOf(sub[k]))
			}
		})
	}
	emitReplaceMap(e, idx["replace"], m.Replace, ann)
	emitRulesetsMap(e, idx["rulesets"], m.Rulesets, ann)
	var prevLint *LintConfig
	var prevBreaking *BreakingConfig
	var prevGen *GenerateConfig
	var prevTrust *TrustConfig
	if prev != nil {
		prevLint = prev.Lint
		prevBreaking = prev.Breaking
		prevGen = prev.Generate
		prevTrust = prev.Trust
	}
	emitLint(e, idx["lint"], m.Lint, prevLint, ann)
	emitBreaking(e, idx["breaking"], m.Breaking, prevBreaking, ann)
	emitGenerate(e, idx["generate"], m.Generate, prevGen, ann)
	emitTrustWithPrev(e, idx["trust"], m.Trust, prevTrust, ann)

	return e.finish(ann)
}

func emitReplaceMap(e *yamlEmitter, kv *ast.MappingValueNode, rep map[string]ReplaceTarget, ann *yamlAnn) {
	if len(rep) == 0 {
		e.carry(ann.kvOf(kv))
		return
	}
	sub := indexMapping(kvMapping(kv))
	keys := make([]string, 0, len(rep))
	for k := range rep {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	e.mapping("replace", ann.kvOf(kv), func() {
		for _, k := range keys {
			e.scalar(k, rep[k].String(), ann.kvOf(sub[k]))
		}
	})
}

func emitRulesetsMap(e *yamlEmitter, kv *ast.MappingValueNode, rs map[string]RulesetTarget, ann *yamlAnn) {
	if len(rs) == 0 {
		e.carry(ann.kvOf(kv))
		return
	}
	sub := indexMapping(kvMapping(kv))
	keys := make([]string, 0, len(rs))
	for k := range rs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	e.mapping("rulesets", ann.kvOf(kv), func() {
		for _, k := range keys {
			e.scalar(k, rs[k].String(), ann.kvOf(sub[k]))
		}
	})
}

func matchInputIndices(cur, prev []InputSpec, seqLen int) []int {
	idx := make([]int, len(cur))
	for i := range idx {
		idx[i] = -1
	}
	used := make([]bool, len(prev))
	for i, in := range cur {
		for j, pin := range prev {
			if j < seqLen && !used[j] && in.Module == pin.Module && in.Path == pin.Path && in.DescriptorSet == pin.DescriptorSet && slices.Equal(in.Files, pin.Files) {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	for i, in := range cur {
		if idx[i] >= 0 {
			continue
		}
		for j, pin := range prev {
			if j < seqLen && !used[j] && in.Module == pin.Module && in.Path == pin.Path && in.DescriptorSet == pin.DescriptorSet {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	return idx
}

func emitInputSpecs(e *yamlEmitter, kv *ast.MappingValueNode, inputs, prevInputs []InputSpec, ann *yamlAnn) {
	if len(inputs) == 0 {
		e.carry(ann.kvOf(kv))
		return
	}
	seq := kvSequence(kv)
	seqLen := 0
	if seq != nil {
		seqLen = len(seq.Values)
	}
	inIdx := matchInputIndices(inputs, prevInputs, seqLen)
	e.sequenceHeader("inputs", ann.kvOf(kv), func() {
		for i, in := range inputs {
			srcIdx := inIdx[i]
			var sub map[string]*ast.MappingValueNode
			var elemNC nodeComments
			var prevFiles []string
			if srcIdx >= 0 {
				sub = indexMapping(seqMappingAt(seq, srcIdx))
				elemNC = ann.seqElemAt(seq, srcIdx)
				if srcIdx < len(prevInputs) {
					prevFiles = prevInputs[srcIdx].Files
				}
			}
			e.mapItem(elemNC, func() {
				if in.Module != "" {
					e.scalar("module", in.Module, ann.kvOf(sub["module"]))
				}
				if in.Path != "" {
					e.scalar("path", in.Path, ann.kvOf(sub["path"]))
				}
				if in.DescriptorSet != "" {
					e.scalar("descriptor_set", in.DescriptorSet, ann.kvOf(sub["descriptor_set"]))
				}
				emitMatchedOrderedStrings(e, "files", in.Files, prevFiles, sub["files"], ann)
			})
		}
	})
}

func emitRulesetImports(e *yamlEmitter, key string, kv *ast.MappingValueNode, rs []RulesetImport, ann *yamlAnn) {
	if len(rs) == 0 {
		e.carry(ann.kvOf(kv))
		return
	}
	seq := kvSequence(kv)
	e.sequenceHeader(key, ann.kvOf(kv), func() {
		for i, imp := range rs {
			sub := indexMapping(seqMappingAt(seq, i))
			e.mapItem(ann.seqElemAt(seq, i), func() {
				e.scalar("path", imp.Path, ann.kvOf(sub["path"]))
				if imp.Version != "" {
					e.scalar("version", imp.Version, ann.kvOf(sub["version"]))
				} else {
					e.carry(ann.kvOf(sub["version"]))
				}
				e.scalar("alias", imp.Alias, ann.kvOf(sub["alias"]))
			})
		}
	})
}

func matchIgnoreIndices(cur, prev []IgnoreEntry, seqLen int) []int {
	idx := make([]int, len(cur))
	for i := range idx {
		idx[i] = -1
	}
	used := make([]bool, len(prev))
	for i, ig := range cur {
		for j, pig := range prev {
			if j < seqLen && !used[j] && slices.Equal(ig.Paths, pig.Paths) && slices.Equal(ig.Rules, pig.Rules) {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	for i, ig := range cur {
		if idx[i] >= 0 {
			continue
		}
		for j, pig := range prev {
			if j < seqLen && !used[j] && slices.Equal(ig.Paths, pig.Paths) {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	for i, ig := range cur {
		if idx[i] >= 0 {
			continue
		}
		for j, pig := range prev {
			if j < seqLen && !used[j] && slices.ContainsFunc(pig.Paths, func(p string) bool { return slices.Contains(ig.Paths, p) }) {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	return idx
}

type checkBodyFields struct {
	inputs  []InputSpec
	enable  []string
	exclude []string
	params  map[string]map[string]ParamValue
	ignore  []IgnoreEntry
}

func emitCheckBody(
	e *yamlEmitter,
	sub map[string]*ast.MappingValueNode,
	inputs []InputSpec,
	enable []string,
	hasEnable bool,
	exclude []string,
	sev map[string]string,
	params map[string]map[string]ParamValue,
	ignore []IgnoreEntry,
	prev *checkBodyFields,
	ann *yamlAnn,
) {
	var prevInputs []InputSpec
	var prevEnable, prevExclude []string
	var prevParams map[string]map[string]ParamValue
	var prevIgnore []IgnoreEntry
	if prev != nil {
		prevInputs = prev.inputs
		prevEnable = prev.enable
		prevExclude = prev.exclude
		prevParams = prev.params
		prevIgnore = prev.ignore
	}
	emitInputSpecs(e, sub["inputs"], inputs, prevInputs, ann)
	if hasEnable {
		emitMatchedSortedStrings(e, "enable", enable, prevEnable, sub["enable"], ann, true)
	} else {
		e.carry(ann.kvOf(sub["enable"]))
	}
	emitMatchedSortedStrings(e, "exclude", exclude, prevExclude, sub["exclude"], ann, false)
	if len(sev) == 0 {
		e.carry(ann.kvOf(sub["severity"]))
	} else {
		kv := sub["severity"]
		sidx := indexMapping(kvMapping(kv))
		keys := make([]string, 0, len(sev))
		for k := range sev {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		e.mapping("severity", ann.kvOf(kv), func() {
			for _, k := range keys {
				e.scalar(k, sev[k], ann.kvOf(sidx[k]))
			}
		})
	}
	if len(params) == 0 {
		e.carry(ann.kvOf(sub["params"]))
	} else {
		kv := sub["params"]
		sidx := indexMapping(kvMapping(kv))
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		e.mapping("params", ann.kvOf(kv), func() {
			for _, sel := range keys {
				selKV := sidx[sel]
				pidx := indexMapping(kvMapping(selKV))
				prevSel := prevParams[sel]
				pkeys := make([]string, 0, len(params[sel]))
				for pk := range params[sel] {
					pkeys = append(pkeys, pk)
				}
				slices.Sort(pkeys)
				e.mapping(sel, ann.kvOf(selKV), func() {
					for _, pk := range pkeys {
						pkv := pidx[pk]
						var pval ast.Node
						if pkv != nil {
							pval = pkv.Value
						}
						var prevPV *ParamValue
						if pvPrev, ok := prevSel[pk]; ok {
							prevPV = &pvPrev
						}
						emitParamNodeWithPrev(e, pk, pkv, pval, params[sel][pk], prevPV, ann)
					}
				})
			}
		})
	}
	if len(ignore) == 0 {
		e.carry(ann.kvOf(sub["ignore"]))
	} else {
		kv := sub["ignore"]
		seq := kvSequence(kv)
		seqLen := 0
		if seq != nil {
			seqLen = len(seq.Values)
		}
		igIdx := matchIgnoreIndices(ignore, prevIgnore, seqLen)
		e.sequenceHeader("ignore", ann.kvOf(kv), func() {
			for i, ig := range ignore {
				srcIdx := igIdx[i]
				var rawItem ast.Node
				var itemNC nodeComments
				var prevPaths, prevRules []string
				if srcIdx >= 0 {
					rawItem = seq.Values[srcIdx]
					itemNC = ann.seqElemAt(seq, srcIdx)
					if srcIdx < len(prevIgnore) {
						prevPaths = prevIgnore[srcIdx].Paths
						prevRules = prevIgnore[srcIdx].Rules
					}
				}
				if itemMap, isMap := rawItem.(*ast.MappingNode); isMap {
					iidx := indexMapping(itemMap)
					e.mapItem(itemNC, func() {
						emitMatchedSortedStrings(e, "paths", ig.Paths, prevPaths, iidx["paths"], ann, false)
						emitMatchedSortedStrings(e, "rules", ig.Rules, prevRules, iidx["rules"], ann, false)
					})
				} else if rawItem != nil && len(ig.Paths) == 1 && len(ig.Rules) == 0 {
					elemNC := nodeComments{inline: itemNC.inline}
					itemNC.inline = ""
					e.mapItem(itemNC, func() {
						e.sequenceHeader("paths", nodeComments{}, func() {
							e.scalarItem(Spell(ig.Paths[0]), elemNC)
						})
					})
				} else {
					e.mapItem(itemNC, func() {
						emitMatchedSortedStrings(e, "paths", ig.Paths, prevPaths, nil, ann, false)
						emitMatchedSortedStrings(e, "rules", ig.Rules, prevRules, nil, ann, false)
					})
				}
			}
		})
	}
}

func emitLint(e *yamlEmitter, kv *ast.MappingValueNode, lc, prevLC *LintConfig, ann *yamlAnn) {
	if lc == nil {
		e.carry(ann.kvOf(kv))
		return
	}
	mp := kvMapping(kv)
	if isEmptyLintConfig(lc) {
		nc := ann.kvOf(kv)
		if mp != nil {
			for _, childKV := range mp.Values {
				mergeCollapsedChild(&nc, ann.kvOf(childKV))
			}
		}
		e.literal("lint", "{}", nc)
		return
	}
	sub := indexMapping(mp)
	var prevBody *checkBodyFields
	if prevLC != nil {
		prevBody = &checkBodyFields{
			inputs:  prevLC.Inputs,
			enable:  prevLC.Enable,
			exclude: prevLC.Exclude,
			params:  prevLC.Params,
			ignore:  prevLC.Ignore,
		}
	}
	e.mapping("lint", ann.kvOf(kv), func() {
		emitCheckBody(e, sub, lc.Inputs, lc.Enable, lc.HasEnable, lc.Exclude, lc.Severity, lc.Params, lc.Ignore, prevBody, ann)
		if lc.DisallowCommentIgnores {
			e.literal("disallow_comment_ignores", "true", ann.kvOf(sub["disallow_comment_ignores"]))
		} else {
			e.carry(ann.kvOf(sub["disallow_comment_ignores"]))
		}
	})
}

func emitBreaking(e *yamlEmitter, kv *ast.MappingValueNode, bc, prevBC *BreakingConfig, ann *yamlAnn) {
	if bc == nil {
		e.carry(ann.kvOf(kv))
		return
	}
	mp := kvMapping(kv)
	if isEmptyBreakingConfig(bc) {
		nc := ann.kvOf(kv)
		if mp != nil {
			for _, childKV := range mp.Values {
				mergeCollapsedChild(&nc, ann.kvOf(childKV))
			}
		}
		e.literal("breaking", "{}", nc)
		return
	}
	sub := indexMapping(mp)
	var prevBody *checkBodyFields
	if prevBC != nil {
		prevBody = &checkBodyFields{
			inputs:  prevBC.Inputs,
			enable:  prevBC.Enable,
			exclude: prevBC.Exclude,
			params:  prevBC.Params,
			ignore:  prevBC.Ignore,
		}
	}
	e.mapping("breaking", ann.kvOf(kv), func() {
		if bc.Against != "" {
			e.scalar("against", bc.Against, ann.kvOf(sub["against"]))
		} else {
			e.carry(ann.kvOf(sub["against"]))
		}
		emitCheckBody(e, sub, bc.Inputs, bc.Enable, bc.HasEnable, bc.Exclude, bc.Severity, bc.Params, bc.Ignore, prevBody, ann)
		if bc.DisallowCommentIgnores {
			e.literal("disallow_comment_ignores", "true", ann.kvOf(sub["disallow_comment_ignores"]))
		} else {
			e.carry(ann.kvOf(sub["disallow_comment_ignores"]))
		}
	})
}

func isEmptyGenerateJob(job *GenerateJob) bool {
	return len(job.Inputs) == 0 && !job.Clean && len(job.Plugins) == 0 && len(job.Overrides) == 0
}

func overrideSpecEqual(a, b OverrideSpec) bool {
	return overrideSpecEqualExceptIgnored(a, b) && slices.Equal(a.Except, b.Except)
}

func overrideSpecEqualExceptIgnored(a, b OverrideSpec) bool {
	return a.Module == b.Module &&
		a.Option == b.Option &&
		a.Preserve == b.Preserve &&
		a.HasValue == b.HasValue &&
		a.Value == b.Value &&
		a.ValueKind == b.ValueKind &&
		a.CEL == b.CEL &&
		slices.Equal(a.Files, b.Files)
}

func isOrderedSubsequence(sub, full []string) bool {
	if len(sub) > len(full) {
		return false
	}
	j := 0
	for _, s := range sub {
		for j < len(full) && full[j] != s {
			j++
		}
		if j >= len(full) {
			return false
		}
		j++
	}
	return true
}

func matchOverrideIndices(cur, prev []OverrideSpec, seqLen int) []int {
	idx := make([]int, len(cur))
	for i := range idx {
		idx[i] = -1
	}
	used := make([]bool, len(prev))
	for i, ov := range cur {
		for j, pov := range prev {
			if j < seqLen && !used[j] && overrideSpecEqual(ov, pov) {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	for i, ov := range cur {
		if idx[i] >= 0 {
			continue
		}
		for j, pov := range prev {
			if j < seqLen && !used[j] && overrideSpecEqualExceptIgnored(ov, pov) && isOrderedSubsequence(ov.Except, pov.Except) {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	return idx
}

func pluginSpecEqual(a, b PluginSpec) bool {
	if a.Ref != b.Ref ||
		!slices.Equal(a.Local, b.Local) ||
		a.Out != b.Out ||
		!slices.Equal(a.Opt, b.Opt) ||
		!slices.Equal(a.Files, b.Files) ||
		a.IncludeImports != b.IncludeImports ||
		a.IncludeWKT != b.IncludeWKT ||
		a.Clean != b.Clean {
		return false
	}
	for i := range a.Opt {
		if scalarKindAt(a.OptKinds, i) != scalarKindAt(b.OptKinds, i) {
			return false
		}
	}
	return true
}

func matchPluginIndices(cur, prev []PluginSpec, seqLen int) []int {
	idx := make([]int, len(cur))
	for i := range idx {
		idx[i] = -1
	}
	used := make([]bool, len(prev))
	for i, p := range cur {
		for j, pp := range prev {
			if j < seqLen && !used[j] && pluginSpecEqual(p, pp) {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	for i, p := range cur {
		if idx[i] >= 0 {
			continue
		}
		for j, pp := range prev {
			if j < seqLen && !used[j] && p.Ref == pp.Ref && slices.Equal(p.Local, pp.Local) && p.Out == pp.Out {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	for i, p := range cur {
		if idx[i] >= 0 {
			continue
		}
		for j, pp := range prev {
			if j < seqLen && !used[j] && p.Out == pp.Out && len(p.Local) > 0 && len(pp.Local) > 0 && p.Local[0] == pp.Local[0] {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	return idx
}

func emitGenerateJobBody(e *yamlEmitter, sub map[string]*ast.MappingValueNode, job, prevJob *GenerateJob, ann *yamlAnn) {
	var prevInputs []InputSpec
	var prevPlugins []PluginSpec
	var prevOverrides []OverrideSpec
	if prevJob != nil {
		prevInputs = prevJob.Inputs
		prevPlugins = prevJob.Plugins
		prevOverrides = prevJob.Overrides
	}
	emitInputSpecs(e, sub["inputs"], job.Inputs, prevInputs, ann)
	if job.Clean {
		e.literal("clean", "true", ann.kvOf(sub["clean"]))
	} else {
		e.carry(ann.kvOf(sub["clean"]))
	}
	if len(job.Plugins) == 0 {
		e.carry(ann.kvOf(sub["plugins"]))
	} else {
		pkv := sub["plugins"]
		seq := kvSequence(pkv)
		seqLen := 0
		if seq != nil {
			seqLen = len(seq.Values)
		}
		plIdx := matchPluginIndices(job.Plugins, prevPlugins, seqLen)
		e.sequenceHeader("plugins", ann.kvOf(pkv), func() {
			for i, p := range job.Plugins {
				srcIdx := plIdx[i]
				var psub map[string]*ast.MappingValueNode
				var elemNC nodeComments
				var prevLocal, prevOpt, prevFiles []string
				var prevOptKinds []ScalarKind
				if srcIdx >= 0 {
					psub = indexMapping(seqMappingAt(seq, srcIdx))
					elemNC = ann.seqElemAt(seq, srcIdx)
					if srcIdx < len(prevPlugins) {
						prevLocal = prevPlugins[srcIdx].Local
						prevOpt = prevPlugins[srcIdx].Opt
						prevOptKinds = prevPlugins[srcIdx].OptKinds
						prevFiles = prevPlugins[srcIdx].Files
					}
				}
				e.mapItem(elemNC, func() {
					if p.Ref != "" {
						e.scalar("ref", p.Ref, ann.kvOf(psub["ref"]))
					}
					emitMatchedScalarOrStrings(e, "local", p.Local, prevLocal, psub["local"], ann)
					e.scalar("out", p.Out, ann.kvOf(psub["out"]))
					emitMatchedScalarOrTypedStrings(e, "opt", p.Opt, p.OptKinds, prevOpt, prevOptKinds, psub["opt"], ann)
					emitMatchedOrderedStrings(e, "files", p.Files, prevFiles, psub["files"], ann)
					if p.IncludeImports {
						e.literal("include_imports", "true", ann.kvOf(psub["include_imports"]))
					} else {
						e.carry(ann.kvOf(psub["include_imports"]))
					}
					if p.IncludeWKT {
						e.literal("include_wkt", "true", ann.kvOf(psub["include_wkt"]))
					} else {
						e.carry(ann.kvOf(psub["include_wkt"]))
					}
					if p.Clean {
						e.literal("clean", "true", ann.kvOf(psub["clean"]))
					} else {
						e.carry(ann.kvOf(psub["clean"]))
					}
				})
			}
		})
	}
	if len(job.Overrides) == 0 {
		e.carry(ann.kvOf(sub["overrides"]))
	} else {
		okv := sub["overrides"]
		seq := kvSequence(okv)
		seqLen := 0
		if seq != nil {
			seqLen = len(seq.Values)
		}
		ovIdx := matchOverrideIndices(job.Overrides, prevOverrides, seqLen)
		e.sequenceHeader("overrides", ann.kvOf(okv), func() {
			for i, ov := range job.Overrides {
				srcIdx := ovIdx[i]
				var osub map[string]*ast.MappingValueNode
				var elemNC nodeComments
				var prevFiles, prevExcept []string
				if srcIdx >= 0 {
					osub = indexMapping(seqMappingAt(seq, srcIdx))
					elemNC = ann.seqElemAt(seq, srcIdx)
					if srcIdx < len(prevOverrides) {
						prevFiles = prevOverrides[srcIdx].Files
						prevExcept = prevOverrides[srcIdx].Except
					}
				}
				e.mapItem(elemNC, func() {
					emitMatchedOrderedStrings(e, "files", ov.Files, prevFiles, osub["files"], ann)
					if ov.Module != "" {
						e.scalar("module", ov.Module, ann.kvOf(osub["module"]))
					}
					emitMatchedOrderedStrings(e, "except", ov.Except, prevExcept, osub["except"], ann)
					e.scalar("option", ov.Option, ann.kvOf(osub["option"]))
					if ov.Preserve {
						e.literal("preserve", "true", ann.kvOf(osub["preserve"]))
					}
					if ov.HasValue {
						e.literal("value", spellTypedScalar(ov.Value, ov.ValueKind), ann.kvOf(osub["value"]))
					}
					if ov.CEL != "" {
						e.multilineOrScalar("cel", ov.CEL, ann.kvOf(osub["cel"]))
					}
				})
			}
		})
	}
}

func emitGenerate(e *yamlEmitter, kv *ast.MappingValueNode, gc, prevGC *GenerateConfig, ann *yamlAnn) {
	if gc == nil {
		e.carry(ann.kvOf(kv))
		return
	}
	mp := kvMapping(kv)
	if isEmptyGenerateJob(&gc.GenerateJob) && len(gc.Jobs) == 0 {
		nc := ann.kvOf(kv)
		if mp != nil {
			for _, childKV := range mp.Values {
				mergeCollapsedChild(&nc, ann.kvOf(childKV))
			}
		}
		e.literal("generate", "{}", nc)
		return
	}
	sub := indexMapping(mp)
	var prevDefaultJob *GenerateJob
	if prevGC != nil {
		prevDefaultJob = &prevGC.GenerateJob
	}
	e.mapping("generate", ann.kvOf(kv), func() {
		emitGenerateJobBody(e, sub, &gc.GenerateJob, prevDefaultJob, ann)
		if len(gc.Jobs) == 0 {
			e.carry(ann.kvOf(sub["jobs"]))
			return
		}
		jkv := sub["jobs"]
		jidx := indexMapping(kvMapping(jkv))
		names := make([]string, 0, len(gc.Jobs))
		for name := range gc.Jobs {
			names = append(names, name)
		}
		slices.Sort(names)
		e.mapping("jobs", ann.kvOf(jkv), func() {
			for _, name := range names {
				job := gc.Jobs[name]
				nkv := jidx[name]
				nmp := kvMapping(nkv)
				nnc := ann.kvOf(nkv)
				if isEmptyGenerateJob(&job) {
					if nmp != nil {
						for _, childKV := range nmp.Values {
							mergeCollapsedChild(&nnc, ann.kvOf(childKV))
						}
					}
					e.literal(name, "{}", nnc)
					continue
				}
				nsub := indexMapping(nmp)
				var prevNamedJob *GenerateJob
				if prevGC != nil {
					if pj, ok := prevGC.Jobs[name]; ok {
						prevNamedJob = &pj
					}
				}
				e.mapping(name, nnc, func() {
					emitGenerateJobBody(e, nsub, &job, prevNamedJob, ann)
				})
			}
		})
	})
}

func emitTrust(e *yamlEmitter, kv *ast.MappingValueNode, tc *TrustConfig, ann *yamlAnn) {
	emitTrustWithPrev(e, kv, tc, tc, ann)
}

func emitTrustWithPrev(e *yamlEmitter, kv *ast.MappingValueNode, tc, prevTC *TrustConfig, ann *yamlAnn) {
	if tc == nil {
		e.carry(ann.kvOf(kv))
		return
	}
	var prevMods, prevPlugs []TrustRule
	if prevTC != nil {
		prevMods = prevTC.Modules
		prevPlugs = prevTC.Plugins
	}
	sub := indexMapping(kvMapping(kv))
	e.mapping("trust", ann.kvOf(kv), func() {
		posture := tc.Posture
		if posture == "" {
			posture = PostureAllowUnsigned
		}
		e.scalar("posture", string(posture), ann.kvOf(sub["posture"]))
		if tc.AllowLocal {
			e.literal("allow_local", "true", ann.kvOf(sub["allow_local"]))
		} else {
			e.carry(ann.kvOf(sub["allow_local"]))
		}
		if tc.MinTier != "" {
			e.scalar("min_tier", tc.MinTier, ann.kvOf(sub["min_tier"]))
		} else {
			e.carry(ann.kvOf(sub["min_tier"]))
		}
		emitTrustRules(e, "modules", sub["modules"], tc.Modules, prevMods, ann)
		emitTrustRules(e, "plugins", sub["plugins"], tc.Plugins, prevPlugs, ann)
	})
}

func matchTrustRuleIndices(cur, prev []TrustRule, seqLen int) []int {
	idx := make([]int, len(cur))
	for i := range idx {
		idx[i] = -1
	}
	used := make([]bool, len(prev))
	for i, r := range cur {
		for j, pr := range prev {
			if j < seqLen && !used[j] && r.Prefix == pr.Prefix {
				used[j] = true
				idx[i] = j
				break
			}
		}
	}
	return idx
}

func emitTrustRules(e *yamlEmitter, key string, kv *ast.MappingValueNode, rules, prevRules []TrustRule, ann *yamlAnn) {
	if len(rules) == 0 {
		e.carry(ann.kvOf(kv))
		return
	}
	seq := kvSequence(kv)
	seqLen := 0
	if seq != nil {
		seqLen = len(seq.Values)
	}
	rIdx := matchTrustRuleIndices(rules, prevRules, seqLen)
	e.sequenceHeader(key, ann.kvOf(kv), func() {
		for i, r := range rules {
			srcIdx := rIdx[i]
			var rsub map[string]*ast.MappingValueNode
			var elemNC nodeComments
			var prevKeys []string
			if srcIdx >= 0 {
				rsub = indexMapping(seqMappingAt(seq, srcIdx))
				elemNC = ann.seqElemAt(seq, srcIdx)
				if srcIdx < len(prevRules) {
					prevKeys = prevRules[srcIdx].Keys
				}
			}
			e.mapItem(elemNC, func() {
				e.scalar("prefix", r.Prefix, ann.kvOf(rsub["prefix"]))
				p := r.Posture
				if p == "" {
					p = PostureRequireProvenance
				}
				e.scalar("posture", string(p), ann.kvOf(rsub["posture"]))
				if r.Issuer != "" {
					e.scalar("issuer", r.Issuer, ann.kvOf(rsub["issuer"]))
				} else {
					e.carry(ann.kvOf(rsub["issuer"]))
				}
				if r.SAN != "" {
					e.scalar("san", r.SAN, ann.kvOf(rsub["san"]))
				} else {
					e.carry(ann.kvOf(rsub["san"]))
				}
				emitMatchedOrderedMultilineStrings(e, "keys", r.Keys, prevKeys, rsub["keys"], ann)
			})
		}
	})
}

// FormatRuleFileSource parses `src` once as `*.rules.yaml` and formats it canonically while
// preserving all YAML `#` comments.
func FormatRuleFileSource(src []byte) ([]byte, error) {
	rf, doc, err := ParseRuleFileWithDoc(src)
	if err != nil {
		return nil, err
	}
	ann := buildYAMLAnnotations(src, doc)
	out := emitRuleFile(rf, doc, ann)
	if bytes.Equal(out, src) {
		return out, nil
	}
	rf2, doc2, err := ParseRuleFileWithDoc(out)
	if err != nil {
		return nil, fmt.Errorf("formatted output invalid: %w", err)
	}
	if out2 := emitRuleFile(rf2, doc2, buildYAMLAnnotations(out, doc2)); !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: rule file emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func emitRuleFile(rf *RuleFile, doc *ast.MappingNode, ann *yamlAnn) []byte {
	idx := indexMapping(doc)
	e := newYAMLEmitter()
	e.emitDocHead(ann)

	e.literal("celEnv", "1", ann.kvOf(idx["celEnv"]))
	emitRulesetImports(e, "imports", idx["imports"], rf.Imports, ann)

	if len(rf.Functions) == 0 {
		e.carry(ann.kvOf(idx["functions"]))
	} else {
		fkv := idx["functions"]
		seq := kvSequence(fkv)
		e.sequenceHeader("functions", ann.kvOf(fkv), func() {
			for i, fn := range rf.Functions {
				fsub := indexMapping(seqMappingAt(seq, i))
				e.mapItem(ann.seqElemAt(seq, i), func() {
					e.scalar("name", fn.Name, ann.kvOf(fsub["name"]))
					if len(fn.Params) == 0 {
						e.carry(ann.kvOf(fsub["params"]))
					} else {
						pkv := fsub["params"]
						pseq := kvSequence(pkv)
						e.sequenceHeader("params", ann.kvOf(pkv), func() {
							for j, fp := range fn.Params {
								psub := indexMapping(seqMappingAt(pseq, j))
								e.mapItem(ann.seqElemAt(pseq, j), func() {
									e.scalar("name", fp.Name, ann.kvOf(psub["name"]))
									e.scalar("type", fp.Type, ann.kvOf(psub["type"]))
								})
							}
						})
					}
					e.scalar("returns", fn.Returns, ann.kvOf(fsub["returns"]))
					e.multilineOrScalar("cel", fn.CEL, ann.kvOf(fsub["cel"]))
				})
			}
		})
	}

	rkv := idx["rules"]
	if len(rf.Rules) == 0 {
		e.literal("rules", "[]", ann.kvOf(rkv))
	} else {
		seq := kvSequence(rkv)
		e.sequenceHeader("rules", ann.kvOf(rkv), func() {
			for i, r := range rf.Rules {
				rsub := indexMapping(seqMappingAt(seq, i))
				e.mapItem(ann.seqElemAt(seq, i), func() {
					e.scalar("id", r.ID, ann.kvOf(rsub["id"]))
					e.scalar("kind", r.Kind, ann.kvOf(rsub["kind"]))
					e.scalar("target", r.Target, ann.kvOf(rsub["target"]))
					e.scalar("severity", r.Severity, ann.kvOf(rsub["severity"]))
					emitOrderedStrings(e, "tags", r.Tags, rsub["tags"], ann)
					if len(r.Params) == 0 {
						e.carry(ann.kvOf(rsub["params"]))
					} else {
						pkv := rsub["params"]
						pseq := kvSequence(pkv)
						e.sequenceHeader("params", ann.kvOf(pkv), func() {
							for j, rp := range r.Params {
								psub := indexMapping(seqMappingAt(pseq, j))
								e.mapItem(ann.seqElemAt(pseq, j), func() {
									e.scalar("name", rp.Name, ann.kvOf(psub["name"]))
									e.scalar("type", rp.Type, ann.kvOf(psub["type"]))
									dkv := psub["default"]
									var dval ast.Node
									if dkv != nil {
										dval = dkv.Value
									}
									emitParamNode(e, "default", dkv, dval, rp.Default, ann)
								})
							}
						})
					}
					e.multilineOrScalar("cel", r.CEL, ann.kvOf(rsub["cel"]))
					mkv := rsub["message"]
					if r.Message.CEL != "" {
						msub := indexMapping(kvMapping(mkv))
						e.mapping("message", ann.kvOf(mkv), func() {
							e.multilineOrScalar("cel", r.Message.CEL, ann.kvOf(msub["cel"]))
						})
					} else {
						e.scalar("message", r.Message.Text, ann.kvOf(mkv))
					}
					if r.Fix != nil {
						fkv := rsub["fix"]
						fsub := indexMapping(kvMapping(fkv))
						e.mapping("fix", ann.kvOf(fkv), func() {
							if r.Fix.Span != "" {
								e.scalar("span", r.Fix.Span, ann.kvOf(fsub["span"]))
							} else {
								e.carry(ann.kvOf(fsub["span"]))
							}
							e.multilineOrScalar("replacement_cel", r.Fix.ReplacementCEL, ann.kvOf(fsub["replacement_cel"]))
						})
					} else {
						e.carry(ann.kvOf(rsub["fix"]))
					}
				})
			}
		})
	}

	return e.finish(ann)
}

// FormatMachineConfigSource parses `src` once as `pb/config.yaml` and formats it canonically while
// preserving all YAML `#` comments.
func FormatMachineConfigSource(src []byte) ([]byte, error) {
	vals, doc, err := ParseMachineConfigWithDoc(src, "machine config")
	if err != nil {
		return nil, err
	}
	ann := buildYAMLAnnotations(src, doc)
	out := emitMachineConfig(vals, doc, ann)
	if bytes.Equal(out, src) {
		return out, nil
	}
	vals2, doc2, err := ParseMachineConfigWithDoc(out, "machine config")
	if err != nil {
		return nil, fmt.Errorf("formatted output invalid: %w", err)
	}
	if out2 := emitMachineConfig(vals2, doc2, buildYAMLAnnotations(out, doc2)); !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: machine config emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func emitMachineConfig(vals map[MachineSettingKey]string, doc *ast.MappingNode, ann *yamlAnn) []byte {
	idx := indexMapping(doc)
	e := newYAMLEmitter()
	e.emitDocHead(ann)
	for _, key := range canonicalMachineSettingOrder {
		if val, ok := vals[key]; ok {
			e.scalar(string(key), val, ann.kvOf(idx[string(key)]))
		} else {
			e.carry(ann.kvOf(idx[string(key)]))
		}
	}
	return e.finish(ann)
}

// FormatTestSuiteSource parses `src` once as `*.test.yaml` and formats it canonically while
// preserving all YAML `#` comments and clean block-literal `.proto` fixtures.
func FormatTestSuiteSource(src []byte) ([]byte, error) {
	ts, doc, err := ParseTestSuiteWithDoc(src, "test suite")
	if err != nil {
		return nil, err
	}
	ann := buildYAMLAnnotations(src, doc)
	out := emitTestSuite(ts, doc, ann)
	if bytes.Equal(out, src) {
		return out, nil
	}
	ts2, doc2, err := ParseTestSuiteWithDoc(out, "test suite")
	if err != nil {
		return nil, fmt.Errorf("formatted output invalid: %w", err)
	}
	if out2 := emitTestSuite(ts2, doc2, buildYAMLAnnotations(out, doc2)); !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: test suite emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func emitTestProtoFileMap(e *yamlEmitter, key string, fm map[string]string, kv *ast.MappingValueNode, ann *yamlAnn, keepEmpty bool) {
	nc := ann.kvOf(kv)
	if len(fm) == 0 {
		if keepEmpty && fm != nil {
			mp := kvMapping(kv)
			if mp != nil {
				for _, childKV := range mp.Values {
					mergeCollapsedChild(&nc, ann.kvOf(childKV))
				}
			}
			e.literal(key, "{}", nc)
		} else {
			e.carry(nc)
		}
		return
	}
	sub := indexMapping(kvMapping(kv))
	keys := make([]string, 0, len(fm))
	for k := range fm {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	e.mapping(key, nc, func() {
		for _, k := range keys {
			e.multilineOrScalar(k, fm[k], ann.kvOf(sub[k]))
		}
	})
}

func emitTestSuite(ts *TestSuite, doc *ast.MappingNode, ann *yamlAnn) []byte {
	idx := indexMapping(doc)
	e := newYAMLEmitter()
	e.emitDocHead(ann)

	emitOrderedStrings(e, "rules", ts.Rules, idx["rules"], ann)

	ckv := idx["cases"]
	seq := kvSequence(ckv)
	e.sequenceHeader("cases", ann.kvOf(ckv), func() {
		for i, tc := range ts.Cases {
			csub := indexMapping(seqMappingAt(seq, i))
			e.mapItem(ann.seqElemAt(seq, i), func() {
				e.scalar("name", tc.Name, ann.kvOf(csub["name"]))
				emitOrderedStrings(e, "rules", tc.Rules, csub["rules"], ann)
				if len(tc.Severity) == 0 {
					e.carry(ann.kvOf(csub["severity"]))
				} else {
					skv := csub["severity"]
					sidx := indexMapping(kvMapping(skv))
					skeys := make([]string, 0, len(tc.Severity))
					for k := range tc.Severity {
						skeys = append(skeys, k)
					}
					slices.Sort(skeys)
					e.mapping("severity", ann.kvOf(skv), func() {
						for _, k := range skeys {
							e.scalar(k, tc.Severity[k], ann.kvOf(sidx[k]))
						}
					})
				}
				if !tc.HasParams || len(tc.Params.Map) == 0 {
					e.carry(ann.kvOf(csub["params"]))
				} else {
					pkv := csub["params"]
					var pval ast.Node
					if pkv != nil {
						pval = pkv.Value
					}
					emitParamNode(e, "params", pkv, pval, tc.Params, ann)
				}
				emitTestProtoFileMap(e, "files", tc.Files, csub["files"], ann, false)
				emitTestProtoFileMap(e, "deps_files", tc.DepsFiles, csub["deps_files"], ann, false)
				emitTestProtoFileMap(e, "old_files", tc.OldFiles, csub["old_files"], ann, true)
				emitTestProtoFileMap(e, "old_deps_files", tc.OldDepsFiles, csub["old_deps_files"], ann, false)
				emitTestProtoFileMap(e, "new_files", tc.NewFiles, csub["new_files"], ann, true)
				emitTestProtoFileMap(e, "new_deps_files", tc.NewDepsFiles, csub["new_deps_files"], ann, false)
				if len(tc.Want) == 0 {
					e.carry(ann.kvOf(csub["want"]))
				} else {
					wkv := csub["want"]
					wseq := kvSequence(wkv)
					e.sequenceHeader("want", ann.kvOf(wkv), func() {
						for j, wd := range tc.Want {
							wsub := indexMapping(seqMappingAt(wseq, j))
							e.mapItem(ann.seqElemAt(wseq, j), func() {
								e.scalar("rule", wd.Rule, ann.kvOf(wsub["rule"]))
								if wd.Severity != "" {
									e.scalar("severity", wd.Severity, ann.kvOf(wsub["severity"]))
								} else {
									e.carry(ann.kvOf(wsub["severity"]))
								}
								if wd.Path != "" {
									e.scalar("path", wd.Path, ann.kvOf(wsub["path"]))
								} else {
									e.carry(ann.kvOf(wsub["path"]))
								}
								if wd.HasLine {
									e.literal("line", strconv.Itoa(wd.Line), ann.kvOf(wsub["line"]))
								} else {
									e.carry(ann.kvOf(wsub["line"]))
								}
								if wd.HasColumn {
									e.literal("column", strconv.Itoa(wd.Column), ann.kvOf(wsub["column"]))
								} else {
									e.carry(ann.kvOf(wsub["column"]))
								}
								if wd.HasEndLine {
									e.literal("end_line", strconv.Itoa(wd.EndLine), ann.kvOf(wsub["end_line"]))
								} else {
									e.carry(ann.kvOf(wsub["end_line"]))
								}
								if wd.HasEndColumn {
									e.literal("end_column", strconv.Itoa(wd.EndColumn), ann.kvOf(wsub["end_column"]))
								} else {
									e.carry(ann.kvOf(wsub["end_column"]))
								}
								e.scalar("message", wd.Message, ann.kvOf(wsub["message"]))
								if wd.Base {
									e.literal("base", "true", ann.kvOf(wsub["base"]))
								} else {
									e.carry(ann.kvOf(wsub["base"]))
								}
							})
						}
					})
				}
				emitTestProtoFileMap(e, "want_fixed", tc.WantFixed, csub["want_fixed"], ann, false)
			})
		}
	})

	return e.finish(ann)
}
