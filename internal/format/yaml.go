package format

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/lexer"
	yamltoken "github.com/goccy/go-yaml/token"

	"github.com/greatliontech/pb/internal/config"
)

// FileKind classifies a file supported by `pb fmt`.
type FileKind uint8

const (
	KindUnsupported FileKind = iota
	KindProto
	KindManifest // pb.yaml
	KindWork     // pb.work
	KindRuleFile // *.rules.yaml
)

// ClassifyFile identifies whether `name` is a `.proto`, `pb.yaml`, `pb.work`, or `*.rules.yaml` file.
func ClassifyFile(name string) FileKind {
	base := filepath.Base(filepath.ToSlash(name))
	switch {
	case base == config.ManifestFileName:
		return KindManifest
	case base == config.WorkFileName:
		return KindWork
	case strings.HasSuffix(base, ".rules.yaml") && len(base) > len(".rules.yaml"):
		return KindRuleFile
	case strings.HasSuffix(base, ".proto") && len(base) > len(".proto"):
		return KindProto
	default:
		return KindUnsupported
	}
}

// IsSupportedFile reports whether `name` is formatted by `pb fmt`.
func IsSupportedFile(name string) bool {
	return ClassifyFile(name) != KindUnsupported
}

// FormatFile formats a `.proto`, `pb.yaml`, `pb.work`, or `*.rules.yaml` source buffer
// into its zero-configuration canonical comment-preserving form (`REQ-fmt-verb`).
func FormatFile(name string, src []byte) ([]byte, error) {
	switch ClassifyFile(name) {
	case KindProto:
		return Format(name, src)
	case KindManifest:
		return formatManifestYAML(name, src)
	case KindWork:
		return formatWorkYAML(name, src)
	case KindRuleFile:
		return formatRuleFileYAML(name, src)
	default:
		return nil, fmt.Errorf("%w: %s: unsupported file type (expected .proto, pb.yaml, pb.work, or *.rules.yaml)", ErrParse, name)
	}
}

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
	head        []yamlComment
	inline      string        // trailing `# ...` on the header/scalar line
	foot        []yamlComment // trailing comments inside/after a flow `{...}` or `[...]` collection, emitted after the node
	blankBefore bool          // blank line immediately before the node itself (after its last head comment)
}

type yamlCommentTable struct {
	blankBefore []bool          // 1-indexed by source line number: whether line L-1 was blank
	endLineByTk map[yamlPos]int // exact ending line in `src` for each non-comment token
	comments    []yamlComment
	cursor      int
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

func newYAMLCommentTable(src []byte) *yamlCommentTable {
	norm := strings.ReplaceAll(string(src), "\r\n", "\n")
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

	tokens := lexer.Tokenize(string(src))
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
	return &yamlCommentTable{
		blankBefore: blankBefore,
		endLineByTk: endLineByTk,
		comments:    comments,
	}
}

func (ct *yamlCommentTable) hasBlankBeforeLine(line int) bool {
	if line <= 1 || line >= len(ct.blankBefore) {
		return false
	}
	return ct.blankBefore[line]
}

// claimBefore consumes all unconsumed comments strictly before `limit`.
// If headerLine > 0, an inline comment on `headerLine` is separated out as `headerInline`.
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

// claimInlineOnLine consumes an unconsumed inline comment on `line` provided it precedes `nextLimit` (when valid).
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

// nodeBounds returns the earliest token start position and the latest token line in `n`.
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
	kv        map[*ast.MappingValueNode]nodeComments
	seqItem   map[ast.Node]nodeComments
	docHead   []yamlComment
	docInline string
	eof       []yamlComment
}

func annotateYAMLDoc(doc *ast.MappingNode, ct *yamlCommentTable) *yamlAnn {
	ann := &yamlAnn{
		kv:      make(map[*ast.MappingValueNode]nodeComments),
		seqItem: make(map[ast.Node]nodeComments),
	}
	if doc != nil {
		var docFoot []yamlComment
		ann.docInline, ann.docHead, docFoot = ann.walkMapping(doc, ct, 0, yamlPos{})
		ann.eof = append(ann.eof, docFoot...)
	}
	ann.eof = append(ann.eof, ct.remaining()...)
	return ann
}

func (a *yamlAnn) walkMapping(m *ast.MappingNode, ct *yamlCommentTable, headerLine int, outerLimit yamlPos) (headerInline string, emptyHead []yamlComment, foot []yamlComment) {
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
		if idx == 0 && headerLine > 0 {
			var hi string
			head, hi = ct.claimBefore(kStart, headerLine)
			headerInline = hi
		} else {
			head, _ = ct.claimBefore(kStart, 0)
		}
		nc := nodeComments{
			head:        head,
			blankBefore: ct.hasBlankBeforeLine(kStart.line),
		}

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
				// Claim any inline comment on the `|` / `>` block indicator line (`key: | # comment`).
				moreHead, indicatorInline := ct.claimBefore(yamlPos{line: vStart.line + 1, col: 1}, vStart.line)
				nc.head = append(nc.head, moreHead...)
				if indicatorInline != "" {
					if keyInline == "" {
						keyInline = indicatorInline
					} else {
						nc.head = append(nc.head, yamlComment{text: indicatorInline})
					}
				}
				// Claim any comments strictly inside/before vLastLine.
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
		nc := nodeComments{
			head:        head,
			blankBefore: ct.hasBlankBeforeLine(entryStart.line),
		}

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

// yamlEmitter writes canonical 2-space block YAML with comments preserved.
type yamlEmitter struct {
	b           strings.Builder
	depth       int
	item        bool // pending `- ` sequence marker
	atStart     bool // nothing written yet
	afterHeader bool // immediately after `key:\n` or `- ` opening a mapping item
	carried     []yamlComment
}

func newYAMLEmitter() *yamlEmitter {
	return &yamlEmitter{atStart: true}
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

// mapItem emits a sequence mapping item's leading comments, marks `afterHeader = true`
// so the first key written on the `- ` line never emits a duplicate blank line, runs `body`,
// and flushes any trailing flow-collection comments (`nc.foot`) afterward.
func (e *yamlEmitter) mapItem(nc nodeComments, body func()) {
	if nc.inline != "" {
		nc.head = append(nc.head, yamlComment{text: nc.inline})
		nc.inline = ""
	}
	e.item = true
	e.emitHead(nc)
	e.afterHeader = true
	body()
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
	if !tight && nc.blankBefore {
		e.b.WriteByte('\n')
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
	e.b.WriteString(e.linePrefix() + config.Spell(key) + ": " + config.Spell(val) + suffixComment(nc.inline) + "\n")
	e.atStart = false
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) literal(key, raw string, nc nodeComments) {
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + config.Spell(key) + ": " + raw + suffixComment(nc.inline) + "\n")
	e.atStart = false
	e.afterHeader = false
	e.emitFoot(nc)
}

func (e *yamlEmitter) mapping(key string, nc nodeComments, body func()) {
	e.emitHead(nc)
	e.b.WriteString(e.linePrefix() + config.Spell(key) + ":" + suffixComment(nc.inline) + "\n")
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
	e.b.WriteString(e.linePrefix() + config.Spell(key) + ":" + suffixComment(nc.inline) + "\n")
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
		e.emitHead(nodeComments{head: ann.docHead})
		e.b.WriteString("{}" + suffixComment(ann.docInline) + "\n")
		e.atStart = false
	}
	all := append(e.carried, ann.eof...)
	e.carried = nil
	for _, c := range all {
		if c.blankBefore {
			e.b.WriteByte('\n')
		}
		e.b.WriteString(c.text + "\n")
	}
	return []byte(e.b.String())
}

func indexMapping(m *ast.MappingNode) map[string]*ast.MappingValueNode {
	if m == nil {
		return nil
	}
	out := make(map[string]*ast.MappingValueNode, len(m.Values))
	for _, kv := range m.Values {
		out[kv.Key.(*ast.StringNode).Value] = kv
	}
	return out
}

func sortedStringItems(seq *ast.SequenceNode, ann *yamlAnn) []struct {
	val string
	nc  nodeComments
} {
	type entry struct {
		val string
		nc  nodeComments
	}
	if seq == nil {
		return nil
	}
	items := make([]entry, 0, len(seq.Values))
	for _, n := range seq.Values {
		s, _ := config.TextScalar(n, false)
		items = append(items, entry{val: s, nc: ann.seqItem[n]})
	}
	slices.SortStableFunc(items, func(a, b entry) int { return strings.Compare(a.val, b.val) })
	out := make([]struct {
		val string
		nc  nodeComments
	}, len(items))
	for i, it := range items {
		out[i].val = it.val
		out[i].nc = it.nc
	}
	return out
}

func emitSortedStringList(e *yamlEmitter, key string, kv *ast.MappingValueNode, ann *yamlAnn, keepEmpty bool) {
	if kv == nil {
		return
	}
	nc := ann.kv[kv]
	seq, _ := kv.Value.(*ast.SequenceNode)
	if seq == nil || len(seq.Values) == 0 {
		if keepEmpty {
			e.literal(key, "[]", nc)
		} else {
			e.carry(nc)
		}
		return
	}
	items := sortedStringItems(seq, ann)
	e.sequenceHeader(key, nc, func() {
		for _, it := range items {
			e.scalarItem(config.Spell(it.val), it.nc)
		}
	})
}

func emitOrderedStringList(e *yamlEmitter, key string, kv *ast.MappingValueNode, ann *yamlAnn) {
	if kv == nil {
		return
	}
	nc := ann.kv[kv]
	seq, ok := kv.Value.(*ast.SequenceNode)
	if !ok {
		return
	}
	if len(seq.Values) == 0 {
		e.carry(nc)
		return
	}
	e.sequenceHeader(key, nc, func() {
		for _, n := range seq.Values {
			s, _ := config.TextScalar(n, false)
			e.scalarItem(config.Spell(s), ann.seqItem[n])
		}
	})
}

func emitParamNode(e *yamlEmitter, key string, kv *ast.MappingValueNode, valNode ast.Node, pv config.ParamValue, ann *yamlAnn) {
	nc := ann.kv[kv]
	switch pv.Kind {
	case config.ParamBool:
		if pv.Bool {
			e.literal(key, "true", nc)
		} else {
			e.literal(key, "false", nc)
		}
	case config.ParamInt:
		e.literal(key, strconv.FormatInt(pv.Int, 10), nc)
	case config.ParamUint:
		e.literal(key, strconv.FormatUint(pv.Uint, 10), nc)
	case config.ParamDouble:
		e.literal(key, config.FormatFloat(pv.Double), nc)
	case config.ParamString:
		e.scalar(key, pv.Str, nc)
	case config.ParamList:
		seq, _ := valNode.(*ast.SequenceNode)
		if len(pv.List) == 0 {
			e.literal(key, "[]", nc)
			return
		}
		e.sequenceHeader(key, nc, func() {
			for i, elem := range pv.List {
				var subNode ast.Node
				if seq != nil && i < len(seq.Values) {
					subNode = seq.Values[i]
				}
				emitParamSeqItem(e, subNode, elem, ann)
			}
		})
	case config.ParamMap:
		mp, _ := valNode.(*ast.MappingNode)
		if len(pv.Map) == 0 {
			e.literal(key, "{}", nc)
			return
		}
		subIdx := indexMapping(mp)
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
				emitParamNode(e, k, subKV, subVal, pv.Map[k], ann)
			}
		})
	}
}

func emitParamSeqItem(e *yamlEmitter, itemNode ast.Node, pv config.ParamValue, ann *yamlAnn) {
	nc := ann.seqItem[itemNode]
	switch pv.Kind {
	case config.ParamBool:
		if pv.Bool {
			e.scalarItem("true", nc)
		} else {
			e.scalarItem("false", nc)
		}
	case config.ParamInt:
		e.scalarItem(strconv.FormatInt(pv.Int, 10), nc)
	case config.ParamUint:
		e.scalarItem(strconv.FormatUint(pv.Uint, 10), nc)
	case config.ParamDouble:
		e.scalarItem(config.FormatFloat(pv.Double), nc)
	case config.ParamString:
		e.scalarItem(config.Spell(pv.Str), nc)
	case config.ParamMap:
		if len(pv.Map) == 0 {
			e.scalarItem("{}", nc)
			return
		}
		mp, _ := itemNode.(*ast.MappingNode)
		subIdx := indexMapping(mp)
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
				emitParamNode(e, k, subKV, subVal, pv.Map[k], ann)
			}
		})
	case config.ParamList:
		if len(pv.List) == 0 {
			e.scalarItem("[]", nc)
			return
		}
		seq, _ := itemNode.(*ast.SequenceNode)
		e.item = true
		e.emitHead(nc)
		e.item = false
		e.b.WriteString(strings.Repeat("  ", e.depth-1) + "-" + suffixComment(nc.inline) + "\n")
		e.atStart = false
		e.afterHeader = true
		e.depth++
		for i, sub := range pv.List {
			var subNode ast.Node
			if seq != nil && i < len(seq.Values) {
				subNode = seq.Values[i]
			}
			emitParamSeqItem(e, subNode, sub, ann)
		}
		e.depth--
		e.afterHeader = false
		e.emitFoot(nc)
	}
}

func formatWorkYAML(name string, src []byte) ([]byte, error) {
	wf, err := config.ParseWork(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
	}
	doc, err := config.Doc(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
	}
	ct := newYAMLCommentTable(src)
	if len(ct.comments) == 0 {
		return config.FormatWork(wf)
	}
	ann := annotateYAMLDoc(doc, ct)
	idx := indexMapping(doc)
	e := newYAMLEmitter()

	emitSortedStringList(e, "use", idx["use"], ann, true)
	emitReplaceMapYAML(e, idx["replace"], wf.Replace, ann)
	emitTrustYAML(e, idx["trust"], wf.Trust, ann)

	out := e.finish(ann)
	if _, err := config.ParseWork(out); err != nil {
		return nil, fmt.Errorf("%w: %s: formatted output invalid: %w", ErrParse, name, err)
	}
	return out, nil
}

func formatManifestYAML(name string, src []byte) ([]byte, error) {
	m, err := config.ParseManifest(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
	}
	doc, err := config.Doc(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
	}
	ct := newYAMLCommentTable(src)
	if len(ct.comments) == 0 {
		return config.FormatManifest(m)
	}
	ann := annotateYAMLDoc(doc, ct)
	idx := indexMapping(doc)
	e := newYAMLEmitter()

	if kv := idx["module"]; kv != nil {
		e.scalar("module", m.Module, ann.kv[kv])
	}
	if kv := idx["root"]; kv != nil {
		if m.Root != "" && m.Root != "." {
			e.scalar("root", m.Root, ann.kv[kv])
		} else {
			e.carry(ann.kv[kv])
		}
	}
	if kv := idx["deps"]; kv != nil {
		if len(m.Deps) == 0 {
			e.carry(ann.kv[kv])
		} else {
			mp, _ := kv.Value.(*ast.MappingNode)
			sub := indexMapping(mp)
			keys := make([]string, 0, len(m.Deps))
			for k := range m.Deps {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			e.mapping("deps", ann.kv[kv], func() {
				for _, k := range keys {
					e.scalar(k, m.Deps[k], ann.kv[sub[k]])
				}
			})
		}
	}
	emitReplaceMapYAML(e, idx["replace"], m.Replace, ann)
	emitLintYAML(e, idx["lint"], m.Lint, ann)
	emitBreakingYAML(e, idx["breaking"], m.Breaking, ann)
	emitGenerateYAML(e, idx["generate"], m.Generate, ann)
	emitTrustYAML(e, idx["trust"], m.Trust, ann)

	out := e.finish(ann)
	if _, err := config.ParseManifest(out); err != nil {
		return nil, fmt.Errorf("%w: %s: formatted output invalid: %w", ErrParse, name, err)
	}
	return out, nil
}

func emitReplaceMapYAML(e *yamlEmitter, kv *ast.MappingValueNode, rep map[string]config.ReplaceTarget, ann *yamlAnn) {
	if kv == nil {
		return
	}
	if len(rep) == 0 {
		e.carry(ann.kv[kv])
		return
	}
	mp, _ := kv.Value.(*ast.MappingNode)
	sub := indexMapping(mp)
	keys := make([]string, 0, len(rep))
	for k := range rep {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	e.mapping("replace", ann.kv[kv], func() {
		for _, k := range keys {
			e.scalar(k, rep[k].String(), ann.kv[sub[k]])
		}
	})
}

func emitInputSpecsYAML(e *yamlEmitter, kv *ast.MappingValueNode, inputs []config.InputSpec, ann *yamlAnn) {
	if kv == nil {
		return
	}
	if len(inputs) == 0 {
		e.carry(ann.kv[kv])
		return
	}
	seq, _ := kv.Value.(*ast.SequenceNode)
	e.sequenceHeader("inputs", ann.kv[kv], func() {
		for i, in := range inputs {
			var itemNode *ast.MappingNode
			var itemNC nodeComments
			if seq != nil && i < len(seq.Values) {
				itemNC = ann.seqItem[seq.Values[i]]
				itemNode, _ = seq.Values[i].(*ast.MappingNode)
			}
			sub := indexMapping(itemNode)
			e.mapItem(itemNC, func() {
				if in.Module != "" {
					e.scalar("module", in.Module, ann.kv[sub["module"]])
				}
				if in.Path != "" {
					e.scalar("path", in.Path, ann.kv[sub["path"]])
				}
				if in.DescriptorSet != "" {
					e.scalar("descriptor_set", in.DescriptorSet, ann.kv[sub["descriptor_set"]])
				}
				emitOrderedStringList(e, "files", sub["files"], ann)
			})
		}
	})
}

func emitRulesetImportsYAML(e *yamlEmitter, key string, kv *ast.MappingValueNode, rs []config.RulesetImport, ann *yamlAnn) {
	if kv == nil {
		return
	}
	if len(rs) == 0 {
		e.carry(ann.kv[kv])
		return
	}
	seq, _ := kv.Value.(*ast.SequenceNode)
	e.sequenceHeader(key, ann.kv[kv], func() {
		for i, imp := range rs {
			var itemNode *ast.MappingNode
			var itemNC nodeComments
			if seq != nil && i < len(seq.Values) {
				itemNC = ann.seqItem[seq.Values[i]]
				itemNode, _ = seq.Values[i].(*ast.MappingNode)
			}
			sub := indexMapping(itemNode)
			e.mapItem(itemNC, func() {
				e.scalar("path", imp.Path, ann.kv[sub["path"]])
				if imp.Version != "" {
					e.scalar("version", imp.Version, ann.kv[sub["version"]])
				}
				e.scalar("alias", imp.Alias, ann.kv[sub["alias"]])
			})
		}
	})
}

func emitCheckBodyYAML(
	e *yamlEmitter,
	sub map[string]*ast.MappingValueNode,
	inputs []config.InputSpec,
	rs []config.RulesetImport,
	hasEnable bool,
	sev map[string]string,
	params map[string]map[string]config.ParamValue,
	ignore []config.IgnoreEntry,
	ignoreOnly map[string][]string,
	ann *yamlAnn,
) {
	emitInputSpecsYAML(e, sub["inputs"], inputs, ann)
	emitRulesetImportsYAML(e, "rulesets", sub["rulesets"], rs, ann)
	if hasEnable {
		emitSortedStringList(e, "enable", sub["enable"], ann, true)
	}
	emitSortedStringList(e, "exclude", sub["exclude"], ann, false)
	if kv := sub["severity"]; kv != nil {
		if len(sev) == 0 {
			e.carry(ann.kv[kv])
		} else {
			mp, _ := kv.Value.(*ast.MappingNode)
			sidx := indexMapping(mp)
			keys := make([]string, 0, len(sev))
			for k := range sev {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			e.mapping("severity", ann.kv[kv], func() {
				for _, k := range keys {
					e.scalar(k, sev[k], ann.kv[sidx[k]])
				}
			})
		}
	}
	if kv := sub["params"]; kv != nil {
		if len(params) == 0 {
			e.carry(ann.kv[kv])
		} else {
			mp, _ := kv.Value.(*ast.MappingNode)
			sidx := indexMapping(mp)
			keys := make([]string, 0, len(params))
			for k := range params {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			e.mapping("params", ann.kv[kv], func() {
				for _, sel := range keys {
					selKV := sidx[sel]
					var innerMap *ast.MappingNode
					if selKV != nil {
						innerMap, _ = selKV.Value.(*ast.MappingNode)
					}
					pidx := indexMapping(innerMap)
					pkeys := make([]string, 0, len(params[sel]))
					for pk := range params[sel] {
						pkeys = append(pkeys, pk)
					}
					slices.Sort(pkeys)
					var selNC nodeComments
					if selKV != nil {
						selNC = ann.kv[selKV]
					}
					e.mapping(sel, selNC, func() {
						for _, pk := range pkeys {
							pkv := pidx[pk]
							var pval ast.Node
							if pkv != nil {
								pval = pkv.Value
							}
							emitParamNode(e, pk, pkv, pval, params[sel][pk], ann)
						}
					})
				}
			})
		}
	}
	if kv := sub["ignore"]; kv != nil {
		if len(ignore) == 0 {
			e.carry(ann.kv[kv])
		} else {
			seq, _ := kv.Value.(*ast.SequenceNode)
			e.sequenceHeader("ignore", ann.kv[kv], func() {
				for i, ig := range ignore {
					var rawItem ast.Node
					var itemNC nodeComments
					if seq != nil && i < len(seq.Values) {
						rawItem = seq.Values[i]
						itemNC = ann.seqItem[rawItem]
					}
					if itemMap, isMap := rawItem.(*ast.MappingNode); isMap {
						iidx := indexMapping(itemMap)
						e.mapItem(itemNC, func() {
							emitSortedStringList(e, "paths", iidx["paths"], ann, false)
							if len(ig.Rules) > 0 {
								emitSortedStringList(e, "rules", iidx["rules"], ann, false)
							} else if rkv := iidx["rules"]; rkv != nil {
								e.carry(ann.kv[rkv])
							}
						})
					} else {
						elemNC := nodeComments{inline: itemNC.inline}
						itemNC.inline = ""
						e.mapItem(itemNC, func() {
							e.sequenceHeader("paths", nodeComments{}, func() {
								e.scalarItem(config.Spell(ig.Paths[0]), elemNC)
							})
						})
					}
				}
			})
		}
	}
	if kv := sub["ignore_only"]; kv != nil {
		if len(ignoreOnly) == 0 {
			e.carry(ann.kv[kv])
		} else {
			mp, _ := kv.Value.(*ast.MappingNode)
			iidx := indexMapping(mp)
			keys := make([]string, 0, len(ignoreOnly))
			for k := range ignoreOnly {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			e.mapping("ignore_only", ann.kv[kv], func() {
				for _, k := range keys {
					emitSortedStringList(e, k, iidx[k], ann, false)
				}
			})
		}
	}
}

func emitLintYAML(e *yamlEmitter, kv *ast.MappingValueNode, lc *config.LintConfig, ann *yamlAnn) {
	if kv == nil || lc == nil {
		return
	}
	isEmpty := len(lc.Inputs) == 0 && len(lc.Rulesets) == 0 && !lc.HasEnable &&
		len(lc.Exclude) == 0 && len(lc.Severity) == 0 && len(lc.Params) == 0 &&
		len(lc.Ignore) == 0 && len(lc.IgnoreOnly) == 0 && !lc.DisallowCommentIgnores
	mp, _ := kv.Value.(*ast.MappingNode)
	sub := indexMapping(mp)
	if isEmpty {
		nc := ann.kv[kv]
		for _, childKV := range mp.Values {
			mergeCollapsedChild(&nc, ann.kv[childKV])
		}
		e.literal("lint", "{}", nc)
		return
	}
	e.mapping("lint", ann.kv[kv], func() {
		emitCheckBodyYAML(e, sub, lc.Inputs, lc.Rulesets, lc.HasEnable, lc.Severity, lc.Params, lc.Ignore, lc.IgnoreOnly, ann)
		if dkv := sub["disallow_comment_ignores"]; dkv != nil {
			if lc.DisallowCommentIgnores {
				e.literal("disallow_comment_ignores", "true", ann.kv[dkv])
			} else {
				e.carry(ann.kv[dkv])
			}
		}
	})
}

func emitBreakingYAML(e *yamlEmitter, kv *ast.MappingValueNode, bc *config.BreakingConfig, ann *yamlAnn) {
	if kv == nil || bc == nil {
		return
	}
	isEmpty := bc.Against == "" && len(bc.Inputs) == 0 && len(bc.Rulesets) == 0 && !bc.HasEnable &&
		len(bc.Exclude) == 0 && len(bc.Severity) == 0 && len(bc.Params) == 0 &&
		len(bc.Ignore) == 0 && len(bc.IgnoreOnly) == 0
	mp, _ := kv.Value.(*ast.MappingNode)
	sub := indexMapping(mp)
	if isEmpty {
		nc := ann.kv[kv]
		for _, childKV := range mp.Values {
			mergeCollapsedChild(&nc, ann.kv[childKV])
		}
		e.literal("breaking", "{}", nc)
		return
	}
	e.mapping("breaking", ann.kv[kv], func() {
		if akv := sub["against"]; akv != nil {
			e.scalar("against", bc.Against, ann.kv[akv])
		}
		emitCheckBodyYAML(e, sub, bc.Inputs, bc.Rulesets, bc.HasEnable, bc.Severity, bc.Params, bc.Ignore, bc.IgnoreOnly, ann)
	})
}

func emitGenerateJobBodyYAML(e *yamlEmitter, sub map[string]*ast.MappingValueNode, job *config.GenerateJob, ann *yamlAnn) {
	emitInputSpecsYAML(e, sub["inputs"], job.Inputs, ann)
	if ckv := sub["clean"]; ckv != nil {
		if job.Clean {
			e.literal("clean", "true", ann.kv[ckv])
		} else {
			e.carry(ann.kv[ckv])
		}
	}
	if pkv := sub["plugins"]; pkv != nil {
		if len(job.Plugins) == 0 {
			e.carry(ann.kv[pkv])
		} else {
			seq, _ := pkv.Value.(*ast.SequenceNode)
			e.sequenceHeader("plugins", ann.kv[pkv], func() {
				for i, p := range job.Plugins {
					var itemMap *ast.MappingNode
					var itemNC nodeComments
					if seq != nil && i < len(seq.Values) {
						itemNC = ann.seqItem[seq.Values[i]]
						itemMap, _ = seq.Values[i].(*ast.MappingNode)
					}
					psub := indexMapping(itemMap)
					e.mapItem(itemNC, func() {
						if p.Ref != "" {
							e.scalar("ref", p.Ref, ann.kv[psub["ref"]])
						}
						if lkv := psub["local"]; lkv != nil {
							lnc := ann.kv[lkv]
							if len(p.Local) == 1 {
								if lseq, isSeq := lkv.Value.(*ast.SequenceNode); isSeq && len(lseq.Values) == 1 {
									elemNC := ann.seqItem[lseq.Values[0]]
									if lnc.inline == "" && len(elemNC.head) == 0 && len(elemNC.foot) == 0 {
										lnc.inline = elemNC.inline
									} else {
										mergeCollapsedChild(&lnc, elemNC)
									}
								}
								e.scalar("local", p.Local[0], lnc)
							} else if len(p.Local) > 1 {
								emitOrderedStringList(e, "local", lkv, ann)
							}
						}
						e.scalar("out", p.Out, ann.kv[psub["out"]])
						if okv := psub["opt"]; okv != nil {
							if p.Opt != "" {
								e.scalar("opt", p.Opt, ann.kv[okv])
							} else {
								e.carry(ann.kv[okv])
							}
						}
						emitOrderedStringList(e, "files", psub["files"], ann)
						if ikv := psub["include_imports"]; ikv != nil {
							if p.IncludeImports {
								e.literal("include_imports", "true", ann.kv[ikv])
							} else {
								e.carry(ann.kv[ikv])
							}
						}
						if wkv := psub["include_wkt"]; wkv != nil {
							if p.IncludeWKT {
								e.literal("include_wkt", "true", ann.kv[wkv])
							} else {
								e.carry(ann.kv[wkv])
							}
						}
						if ckv := psub["clean"]; ckv != nil {
							if p.Clean {
								e.literal("clean", "true", ann.kv[ckv])
							} else {
								e.carry(ann.kv[ckv])
							}
						}
					})
				}
			})
		}
	}
	if okv := sub["overrides"]; okv != nil {
		if len(job.Overrides) == 0 {
			e.carry(ann.kv[okv])
		} else {
			seq, _ := okv.Value.(*ast.SequenceNode)
			e.sequenceHeader("overrides", ann.kv[okv], func() {
				for i, ov := range job.Overrides {
					var itemMap *ast.MappingNode
					var itemNC nodeComments
					if seq != nil && i < len(seq.Values) {
						itemNC = ann.seqItem[seq.Values[i]]
						itemMap, _ = seq.Values[i].(*ast.MappingNode)
					}
					osub := indexMapping(itemMap)
					e.mapItem(itemNC, func() {
						e.scalar("files", ov.Files, ann.kv[osub["files"]])
						if ov.Module != "" {
							e.scalar("module", ov.Module, ann.kv[osub["module"]])
						}
						emitOrderedStringList(e, "except", osub["except"], ann)
						e.scalar("option", ov.Option, ann.kv[osub["option"]])
						if pkv := osub["preserve"]; pkv != nil {
							if ov.Preserve {
								e.literal("preserve", "true", ann.kv[pkv])
							} else {
								e.carry(ann.kv[pkv])
							}
						}
						if ov.HasValue {
							e.scalar("value", ov.Value, ann.kv[osub["value"]])
						}
						if ov.Prefix != "" {
							e.scalar("prefix", ov.Prefix, ann.kv[osub["prefix"]])
						}
						if ov.Suffix != "" {
							e.scalar("suffix", ov.Suffix, ann.kv[osub["suffix"]])
						}
					})
				}
			})
		}
	}
}

func isEmptyGenerateJob(job *config.GenerateJob) bool {
	return len(job.Inputs) == 0 && !job.Clean && len(job.Plugins) == 0 && len(job.Overrides) == 0
}

func emitGenerateYAML(e *yamlEmitter, kv *ast.MappingValueNode, gc *config.GenerateConfig, ann *yamlAnn) {
	if kv == nil || gc == nil {
		return
	}
	mp, _ := kv.Value.(*ast.MappingNode)
	sub := indexMapping(mp)
	if isEmptyGenerateJob(&gc.GenerateJob) && len(gc.Jobs) == 0 {
		nc := ann.kv[kv]
		for _, childKV := range mp.Values {
			mergeCollapsedChild(&nc, ann.kv[childKV])
		}
		e.literal("generate", "{}", nc)
		return
	}
	e.mapping("generate", ann.kv[kv], func() {
		emitGenerateJobBodyYAML(e, sub, &gc.GenerateJob, ann)
		if jkv := sub["jobs"]; jkv != nil && len(gc.Jobs) > 0 {
			jmp, _ := jkv.Value.(*ast.MappingNode)
			jidx := indexMapping(jmp)
			names := make([]string, 0, len(gc.Jobs))
			for name := range gc.Jobs {
				names = append(names, name)
			}
			slices.Sort(names)
			e.mapping("jobs", ann.kv[jkv], func() {
				for _, name := range names {
					job := gc.Jobs[name]
					nkv := jidx[name]
					var nmp *ast.MappingNode
					var nnc nodeComments
					if nkv != nil {
						nnc = ann.kv[nkv]
						nmp, _ = nkv.Value.(*ast.MappingNode)
					}
					nsub := indexMapping(nmp)
					if isEmptyGenerateJob(&job) {
						if nmp != nil {
							for _, childKV := range nmp.Values {
								mergeCollapsedChild(&nnc, ann.kv[childKV])
							}
						}
						e.literal(name, "{}", nnc)
						continue
					}
					e.mapping(name, nnc, func() {
						emitGenerateJobBodyYAML(e, nsub, &job, ann)
					})
				}
			})
		}
	})
}

func emitTrustYAML(e *yamlEmitter, kv *ast.MappingValueNode, tc *config.TrustConfig, ann *yamlAnn) {
	if kv == nil || tc == nil {
		return
	}
	mp, _ := kv.Value.(*ast.MappingNode)
	sub := indexMapping(mp)
	e.mapping("trust", ann.kv[kv], func() {
		posture := tc.Posture
		if posture == "" {
			posture = config.PostureAllowUnsigned
		}
		var pnc nodeComments
		if pkv := sub["posture"]; pkv != nil {
			pnc = ann.kv[pkv]
		}
		e.scalar("posture", string(posture), pnc)
		if akv := sub["allow_local"]; akv != nil {
			if tc.AllowLocal {
				e.literal("allow_local", "true", ann.kv[akv])
			} else {
				e.carry(ann.kv[akv])
			}
		}
		if mkv := sub["min_tier"]; mkv != nil && tc.MinTier != "" {
			e.scalar("min_tier", tc.MinTier, ann.kv[mkv])
		}
		emitTrustRulesYAML(e, "modules", sub["modules"], tc.Modules, ann)
		emitTrustRulesYAML(e, "plugins", sub["plugins"], tc.Plugins, ann)
	})
}

func emitTrustRulesYAML(e *yamlEmitter, key string, kv *ast.MappingValueNode, rules []config.TrustRule, ann *yamlAnn) {
	if kv == nil {
		return
	}
	if len(rules) == 0 {
		e.carry(ann.kv[kv])
		return
	}
	seq, _ := kv.Value.(*ast.SequenceNode)
	e.sequenceHeader(key, ann.kv[kv], func() {
		for i, r := range rules {
			var itemMap *ast.MappingNode
			var itemNC nodeComments
			if seq != nil && i < len(seq.Values) {
				itemNC = ann.seqItem[seq.Values[i]]
				itemMap, _ = seq.Values[i].(*ast.MappingNode)
			}
			rsub := indexMapping(itemMap)
			e.mapItem(itemNC, func() {
				e.scalar("prefix", r.Prefix, ann.kv[rsub["prefix"]])
				p := r.Posture
				if p == "" {
					p = config.PostureRequireProvenance
				}
				var pnc nodeComments
				if pkv := rsub["posture"]; pkv != nil {
					pnc = ann.kv[pkv]
				}
				e.scalar("posture", string(p), pnc)
				if r.Issuer != "" {
					e.scalar("issuer", r.Issuer, ann.kv[rsub["issuer"]])
				}
				if r.SAN != "" {
					e.scalar("san", r.SAN, ann.kv[rsub["san"]])
				}
				emitOrderedStringList(e, "keys", rsub["keys"], ann)
			})
		}
	})
}

func formatRuleFileYAML(name string, src []byte) ([]byte, error) {
	rf, err := config.ParseRuleFile(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
	}
	doc, err := config.Doc(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
	}
	ct := newYAMLCommentTable(src)
	if len(ct.comments) == 0 {
		return config.FormatRuleFile(rf)
	}
	ann := annotateYAMLDoc(doc, ct)
	idx := indexMapping(doc)
	e := newYAMLEmitter()

	e.literal("celEnv", "1", ann.kv[idx["celEnv"]])
	emitRulesetImportsYAML(e, "imports", idx["imports"], rf.Imports, ann)

	if fkv := idx["functions"]; fkv != nil {
		if len(rf.Functions) == 0 {
			e.carry(ann.kv[fkv])
		} else {
			seq, _ := fkv.Value.(*ast.SequenceNode)
			e.sequenceHeader("functions", ann.kv[fkv], func() {
				for i, fn := range rf.Functions {
					var itemMap *ast.MappingNode
					var itemNC nodeComments
					if seq != nil && i < len(seq.Values) {
						itemNC = ann.seqItem[seq.Values[i]]
						itemMap, _ = seq.Values[i].(*ast.MappingNode)
					}
					fsub := indexMapping(itemMap)
					e.mapItem(itemNC, func() {
						e.scalar("name", fn.Name, ann.kv[fsub["name"]])
						if pkv := fsub["params"]; pkv != nil {
							if len(fn.Params) == 0 {
								e.carry(ann.kv[pkv])
							} else {
								pseq, _ := pkv.Value.(*ast.SequenceNode)
								e.sequenceHeader("params", ann.kv[pkv], func() {
									for j, fp := range fn.Params {
										var pMap *ast.MappingNode
										var pNC nodeComments
										if pseq != nil && j < len(pseq.Values) {
											pNC = ann.seqItem[pseq.Values[j]]
											pMap, _ = pseq.Values[j].(*ast.MappingNode)
										}
										psub := indexMapping(pMap)
										e.mapItem(pNC, func() {
											e.scalar("name", fp.Name, ann.kv[psub["name"]])
											e.scalar("type", fp.Type, ann.kv[psub["type"]])
										})
									}
								})
							}
						}
						e.scalar("returns", fn.Returns, ann.kv[fsub["returns"]])
						e.scalar("cel", fn.CEL, ann.kv[fsub["cel"]])
					})
				}
			})
		}
	}

	if rkv := idx["rules"]; rkv != nil {
		seq, _ := rkv.Value.(*ast.SequenceNode)
		if len(rf.Rules) == 0 {
			e.literal("rules", "[]", ann.kv[rkv])
		} else {
			e.sequenceHeader("rules", ann.kv[rkv], func() {
				for i, r := range rf.Rules {
					var itemMap *ast.MappingNode
					var itemNC nodeComments
					if seq != nil && i < len(seq.Values) {
						itemNC = ann.seqItem[seq.Values[i]]
						itemMap, _ = seq.Values[i].(*ast.MappingNode)
					}
					rsub := indexMapping(itemMap)
					e.mapItem(itemNC, func() {
						e.scalar("id", r.ID, ann.kv[rsub["id"]])
						e.scalar("kind", r.Kind, ann.kv[rsub["kind"]])
						e.scalar("target", r.Target, ann.kv[rsub["target"]])
						e.scalar("severity", r.Severity, ann.kv[rsub["severity"]])
						emitOrderedStringList(e, "tags", rsub["tags"], ann)
						if pkv := rsub["params"]; pkv != nil {
							if len(r.Params) == 0 {
								e.carry(ann.kv[pkv])
							} else {
								pseq, _ := pkv.Value.(*ast.SequenceNode)
								e.sequenceHeader("params", ann.kv[pkv], func() {
									for j, rp := range r.Params {
										var pMap *ast.MappingNode
										var pNC nodeComments
										if pseq != nil && j < len(pseq.Values) {
											pNC = ann.seqItem[pseq.Values[j]]
											pMap, _ = pseq.Values[j].(*ast.MappingNode)
										}
										psub := indexMapping(pMap)
										e.mapItem(pNC, func() {
											e.scalar("name", rp.Name, ann.kv[psub["name"]])
											e.scalar("type", rp.Type, ann.kv[psub["type"]])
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
						}
						e.scalar("cel", r.CEL, ann.kv[rsub["cel"]])
						if mkv := rsub["message"]; mkv != nil {
							if r.Message.CEL != "" {
								mMap, _ := mkv.Value.(*ast.MappingNode)
								msub := indexMapping(mMap)
								e.mapping("message", ann.kv[mkv], func() {
									e.scalar("cel", r.Message.CEL, ann.kv[msub["cel"]])
								})
							} else {
								e.scalar("message", r.Message.Text, ann.kv[mkv])
							}
						}
						if fkv := rsub["fix"]; fkv != nil && r.Fix != nil {
							fMap, _ := fkv.Value.(*ast.MappingNode)
							fsub := indexMapping(fMap)
							e.mapping("fix", ann.kv[fkv], func() {
								e.scalar("replacement_cel", r.Fix.ReplacementCEL, ann.kv[fsub["replacement_cel"]])
							})
						}
					})
				}
			})
		}
	}

	out := e.finish(ann)
	if bytes.Equal(out, src) {
		return out, nil
	}
	if _, err := config.ParseRuleFile(out); err != nil {
		return nil, fmt.Errorf("%w: %s: formatted output invalid: %w", ErrParse, name, err)
	}
	return out, nil
}
