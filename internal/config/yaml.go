// Package config implements strict deterministic YAML parsing, validation,
// external dependency projection, canonical emission, upward project discovery,
// and layered machine configuration for pb (docs/specs/config.md).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/lexer"
	"github.com/goccy/go-yaml/parser"
	"github.com/goccy/go-yaml/token"
)

// Sentinel errors classifying configuration failures.
var (
	ErrForbiddenYAML = errors.New("forbidden YAML construct")
	ErrInvalidSchema = errors.New("invalid configuration schema")
	ErrDiscovery     = errors.New("project discovery failed")
)

// Doc parses data as UTF-8 YAML containing at most one mapping document and
// rejects NUL bytes, anchors, aliases, merge keys, explicit tags, non-string
// mapping keys, duplicate mapping keys, invalid quoted hex escapes, literal
// tabs inside double-quoted content, under-indented quoted continuation lines,
// and unquoted YAML null tokens.
func Doc(data []byte) (*ast.MappingNode, error) {
	return DocWithOptions(data, false)
}

// DocWithOptions parses data as UTF-8 YAML containing at most one mapping document,
// rejecting NUL bytes, anchors, aliases, merge keys, explicit tags, non-string
// mapping keys, duplicate mapping keys, invalid quoted hex escapes, literal tabs
// inside double-quoted content, under-indented quoted continuation lines, and
// unquoted null keys. When allowNullValues is false, unquoted YAML null values
// and empty mapping/sequence values are also rejected.
func DocWithOptions(data []byte, allowNullValues bool) (*ast.MappingNode, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: input is not valid UTF-8", ErrForbiddenYAML)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("%w: input contains NUL byte", ErrForbiddenYAML)
	}
	data = stripUTF8BOM(data)
	norm := string(normalizeYAMLNewlines(data))
	tokens := lexer.Tokenize(norm)
	file, err := parser.Parse(tokens, 0, parser.AllowDuplicateMapKey())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSchema, err)
	}
	if len(file.Docs) > 1 {
		return nil, fmt.Errorf("%w: expected a single YAML document, found %d", ErrForbiddenYAML, len(file.Docs))
	}
	quotedMinIndent, err := scanQuotedTokens(norm, tokens)
	if err != nil {
		return nil, err
	}
	if len(file.Docs) == 0 {
		return nil, nil
	}
	body := file.Docs[0].Body
	if body == nil {
		return nil, nil
	}
	if allowNullValues && IsUnquotedNullNode(body) {
		return nil, nil
	}
	if err := checkNode(body, allowNullValues, 0, false, quotedMinIndent); err != nil {
		return nil, err
	}
	m, ok := body.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: top-level YAML node must be a mapping", ErrInvalidSchema)
	}
	return m, nil
}

// stripUTF8BOM strips a single leading UTF-8 BOM (EF BB BF) when present.
func stripUTF8BOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
}

// normalizeYAMLNewlines converts CRLF and bare CR line breaks to LF per YAML 1.2.2 §5.4.
func normalizeYAMLNewlines(data []byte) []byte {
	if bytes.IndexByte(data, '\r') < 0 {
		return data
	}
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] == '\r' {
			if i+1 < len(data) && data[i+1] == '\n' {
				i++
			}
			out = append(out, '\n')
			continue
		}
		out = append(out, data[i])
	}
	return out
}

// checkNode recursively rejects anchors, aliases, merge keys, explicit tags,
// non-string mapping keys, duplicate mapping keys, decoded NUL bytes,
// under-indented quoted continuation lines, and (when !allowNullValues)
// unquoted null tokens and empty values.
func checkNode(node ast.Node, allowNullValues bool, minIndent int, inFlow bool, quotedMinIndent map[*token.Token]int) error {
	switch n := node.(type) {
	case nil:
		return nil
	case *ast.MergeKeyNode:
		return fmt.Errorf("%w: merge keys (<<) are forbidden", ErrForbiddenYAML)
	case *ast.AnchorNode:
		return fmt.Errorf("%w: anchors (&) are forbidden", ErrForbiddenYAML)
	case *ast.AliasNode:
		return fmt.Errorf("%w: aliases (*) are forbidden", ErrForbiddenYAML)
	case *ast.TagNode:
		return fmt.Errorf("%w: explicit tags (!) are forbidden", ErrForbiddenYAML)
	case *ast.NullNode:
		if allowNullValues {
			return nil
		}
		return fmt.Errorf("%w: unquoted YAML null values are forbidden", ErrForbiddenYAML)
	case *ast.MappingNode:
		flow := inFlow || n.IsFlowStyle
		seen := make(map[string]struct{}, len(n.Values))
		for _, kv := range n.Values {
			entryMinIndent := minIndent
			if !flow {
				if kt := kv.Key.GetToken(); kt != nil && kt.Position != nil && kt.Position.Column > 0 {
					entryMinIndent = max(minIndent, kt.Position.Column)
				}
			}
			if err := checkNode(kv.Key, false, entryMinIndent, flow, quotedMinIndent); err != nil {
				return err
			}
			ks, ok := kv.Key.(*ast.StringNode)
			if !ok {
				return fmt.Errorf("%w: mapping keys must be strings, got %q", ErrForbiddenYAML, kv.Key.GetToken().Value)
			}
			if _, dup := seen[ks.Value]; dup {
				return fmt.Errorf("%w: duplicate mapping key %q", ErrForbiddenYAML, ks.Value)
			}
			seen[ks.Value] = struct{}{}
			if kv.Value == nil && !allowNullValues {
				return fmt.Errorf("%w: key %q has an empty/null value", ErrForbiddenYAML, ks.Value)
			}
			if err := checkNode(kv.Value, allowNullValues, entryMinIndent, flow, quotedMinIndent); err != nil {
				return err
			}
		}
	case *ast.SequenceNode:
		flow := inFlow || n.IsFlowStyle
		itemMinIndent := minIndent
		if !flow {
			if st := n.GetToken(); st != nil && st.Position != nil && st.Position.Column > 0 {
				itemMinIndent = max(minIndent, st.Position.Column)
			}
		}
		for _, item := range n.Values {
			if item == nil && !allowNullValues {
				return fmt.Errorf("%w: sequence contains an empty/null item", ErrForbiddenYAML)
			}
			if err := checkNode(item, allowNullValues, itemMinIndent, flow, quotedMinIndent); err != nil {
				return err
			}
		}
	case *ast.StringNode:
		if strings.IndexByte(n.Value, 0) >= 0 {
			return fmt.Errorf("%w: string scalar contains decoded NUL byte", ErrForbiddenYAML)
		}
		if tok := n.GetToken(); tok != nil {
			if tok.Type == token.DoubleQuoteType || tok.Type == token.SingleQuoteType {
				minCont, ok := quotedMinIndent[tok]
				if !ok {
					return fmt.Errorf("%w: could not align quoted scalar in source", ErrInvalidSchema)
				}
				if minCont < minIndent {
					return fmt.Errorf("%w: quoted scalar has non-indented continuation line", ErrInvalidSchema)
				}
			}
			if !allowNullValues && isUnquotedNullSpelling(tok) {
				return fmt.Errorf("%w: unquoted YAML null spelling %q is forbidden", ErrForbiddenYAML, tok.Value)
			}
		}
	case *ast.LiteralNode:
		if n.Value != nil && strings.IndexByte(n.Value.Value, 0) >= 0 {
			return fmt.Errorf("%w: block scalar contains decoded NUL byte", ErrForbiddenYAML)
		}
	}
	return nil
}

// scanQuotedTokens walks goccy/go-yaml's actual token stream in lockstep with
// the LF-normalized source, matching every non-quoted token's verbatim origin
// bytes and re-scanning every quoted scalar directly from src. Anchoring to
// the real token stream prevents decoy quotes inside plain scalars from ever
// misaligning validation, rejects unconsumed source tails if the lexer skips
// tokens, and returns the minimum continuation-line space indent for each
// quoted *token.Token (math.MaxInt when single-line or blank-only).
func scanQuotedTokens(src string, tokens token.Tokens) (map[*token.Token]int, error) {
	var (
		minIndents map[*token.Token]int
		seenHeader bool
		seenEnd    bool
	)
	pos := 0
	for _, tk := range tokens {
		if tk == nil {
			continue
		}
		if tk.Type != token.CommentType && tk.Type != token.SpaceType {
			if seenEnd {
				return nil, fmt.Errorf("%w: expected a single YAML document", ErrForbiddenYAML)
			}
			switch tk.Type {
			case token.DocumentHeaderType:
				if seenHeader {
					return nil, fmt.Errorf("%w: expected a single YAML document", ErrForbiddenYAML)
				}
				seenHeader = true
			case token.DocumentEndType:
				seenEnd = true
			}
		}
		if tk.Type == token.DoubleQuoteType || tk.Type == token.SingleQuoteType {
			for pos < len(src) && isYAMLWS(src[pos]) {
				pos++
			}
			quote := byte('"')
			if tk.Type == token.SingleQuoteType {
				quote = '\''
			}
			if pos >= len(src) || src[pos] != quote {
				return nil, fmt.Errorf("%w: could not align quoted scalar in source", ErrInvalidSchema)
			}
			end, minCont, err := scanRawQuotedScalar(src, pos, quote)
			if err != nil {
				return nil, err
			}
			if minIndents == nil {
				minIndents = make(map[*token.Token]int)
			}
			minIndents[tk] = minCont
			pos = end
			continue
		}
		nextPos, ok := matchTokenOrigin(src, pos, tk.Origin)
		if !ok {
			return nil, fmt.Errorf("%w: could not align YAML token stream in source", ErrInvalidSchema)
		}
		pos = nextPos
	}
	for pos < len(src) {
		if !isYAMLWS(src[pos]) {
			return nil, fmt.Errorf("%w: unconsumed YAML content after token stream", ErrInvalidSchema)
		}
		pos++
	}
	return minIndents, nil
}

// matchTokenOrigin verifies that every non-whitespace byte of orig appears in
// order in src starting at pos, skipping only ASCII whitespace/LF runs that
// goccy/go-yaml may trim between tokens.
func matchTokenOrigin(src string, pos int, orig string) (int, bool) {
	for oi := 0; oi < len(orig); oi++ {
		if isYAMLWS(orig[oi]) {
			continue
		}
		for pos < len(src) && isYAMLWS(src[pos]) {
			pos++
		}
		if pos >= len(src) || src[pos] != orig[oi] {
			return pos, false
		}
		pos++
	}
	return pos, true
}

func isYAMLWS(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n'
}

func isYAMLDocumentMarker(rest string) bool {
	if len(rest) < 3 {
		return false
	}
	if !((rest[0] == '-' && rest[1] == '-' && rest[2] == '-') ||
		(rest[0] == '.' && rest[1] == '.' && rest[2] == '.')) {
		return false
	}
	return len(rest) == 3 || rest[3] == ' ' || rest[3] == '\t' || rest[3] == '\n'
}

// scanRawQuotedScalar scans a single- or double-quoted scalar directly from
// LF-normalized src starting at start (where src[start] == quote), rejecting
// literal tabs in double-quoted content, invalid \x/\u/\U hex escapes, and
// YAML 1.2.2 c-forbidden document markers on continuation lines, while
// computing the minimum leading ASCII-space indent of non-blank continuation
// lines.
func scanRawQuotedScalar(src string, start int, quote byte) (end int, minContIndent int, err error) {
	i := start + 1
	minContIndent = math.MaxInt
	leadingContWS := false

	for i < len(src) {
		ch := src[i]
		if quote == '\'' {
			if ch == '\'' {
				if i+1 < len(src) && src[i+1] == '\'' {
					i += 2
					continue
				}
				return i + 1, minContIndent, nil
			}
			if ch != '\n' {
				i++
				continue
			}
		} else {
			if leadingContWS {
				if ch == ' ' || ch == '\t' {
					i++
					continue
				}
				leadingContWS = false
			}
			if ch == '"' {
				return i + 1, minContIndent, nil
			}
			if ch == '\t' {
				return 0, 0, fmt.Errorf("%w: literal tab inside double-quoted scalar is forbidden (use \\t escape)", ErrForbiddenYAML)
			}
			if ch == '\\' {
				if i+1 >= len(src) {
					return 0, 0, fmt.Errorf("%w: unterminated quoted scalar", ErrInvalidSchema)
				}
				esc := src[i+1]
				if esc == '\t' {
					return 0, 0, fmt.Errorf("%w: literal tab inside double-quoted scalar is forbidden (use \\t escape)", ErrForbiddenYAML)
				}
				if esc == '\n' {
					// Escaped line break: fall through to continuation-line checks.
					i++
				} else {
					var hexLen int
					switch esc {
					case 'x':
						hexLen = 2
					case 'u':
						hexLen = 4
					case 'U':
						hexLen = 8
					}
					if hexLen > 0 {
						if i+1+hexLen >= len(src) {
							return 0, 0, fmt.Errorf("%w: invalid \\%c escape in double-quoted scalar", ErrInvalidSchema, esc)
						}
						for k := 0; k < hexLen; k++ {
							if !isASCIIHex(src[i+2+k]) {
								return 0, 0, fmt.Errorf("%w: invalid \\%c escape in double-quoted scalar", ErrInvalidSchema, esc)
							}
						}
						i += 2 + hexLen
						continue
					}
					i += 2
					continue
				}
			} else if ch != '\n' {
				i++
				continue
			}
		}

		// Continuation onto the next line (src[i] == '\n'): enforce YAML 1.2.2
		// c-forbidden document markers and record leading ASCII-space indent.
		i++
		if i >= len(src) {
			return 0, 0, fmt.Errorf("%w: unterminated quoted scalar", ErrInvalidSchema)
		}
		if isYAMLDocumentMarker(src[i:]) {
			return 0, 0, fmt.Errorf("%w: document separator marker inside quoted scalar", ErrInvalidSchema)
		}
		spaces := 0
		for i+spaces < len(src) && src[i+spaces] == ' ' {
			spaces++
		}
		if i+spaces >= len(src) {
			return 0, 0, fmt.Errorf("%w: unterminated quoted scalar", ErrInvalidSchema)
		}
		if src[i+spaces] == '\n' {
			// Blank line (empty or spaces-only); keep scanning from the trailing LF.
			i += spaces
			leadingContWS = true
			continue
		}
		if spaces < minContIndent {
			minContIndent = spaces
		}
		i += spaces
		leadingContWS = true
	}
	return 0, 0, fmt.Errorf("%w: unterminated quoted scalar", ErrInvalidSchema)
}

func isASCIIHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// IsUnquotedNullNode reports whether n is nil, an *ast.NullNode, or an unquoted
// YAML null scalar (`null`, `Null`, `NULL`, `~`).
func IsUnquotedNullNode(n ast.Node) bool {
	if n == nil {
		return true
	}
	if _, ok := n.(*ast.NullNode); ok {
		return true
	}
	if sn, ok := n.(*ast.StringNode); ok && sn.GetToken() != nil && isUnquotedNullSpelling(sn.GetToken()) {
		return true
	}
	return false
}

func isUnquotedNullSpelling(tok *token.Token) bool {
	if tok.Type == token.DoubleQuoteType || tok.Type == token.SingleQuoteType {
		return false
	}
	switch tok.Value {
	case "null", "Null", "NULL", "~":
		return true
	}
	return false
}

var (
	canonicalUintRE       = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	canonicalIntRE        = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	canonicalFloatRE      = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+([eE][+-]?[0-9]+)?|[eE][+-]?[0-9]+)$`)
	unquotedNumericLikeRE = regexp.MustCompile(`(?i)^([+-]?[0-9][0-9_]*|[+-]?0x[0-9a-f_]+|[+-]?0o[0-7_]+|[+-]?0b[01_]+|[+-]?(([0-9][0-9_]*\.[0-9_]*|\.[0-9][0-9_]*)([eE][+-]?[0-9_]+)?|[0-9][0-9_]*[eE][+-]?[0-9_]+)|[+-]?\.(inf|nan))$`)
)

func parseCanonicalFloat(tok string) (float64, bool) {
	if !canonicalFloatRE.MatchString(tok) {
		return 0, false
	}
	fv, err := strconv.ParseFloat(tok, 64)
	if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) {
		return 0, false
	}
	return fv, true
}

// StrictUint parses an unquoted canonical non-negative decimal integer token
// (rejecting quoted strings, floats like 1.0, leading zeros like 01, or signs).
func StrictUint(n ast.Node, where string) (uint64, error) {
	in, ok := n.(*ast.IntegerNode)
	if !ok {
		return 0, fmt.Errorf("%w: %s must be an unquoted decimal integer", ErrInvalidSchema, where)
	}
	tok := in.GetToken().Value
	if !canonicalUintRE.MatchString(tok) {
		return 0, fmt.Errorf("%w: %s must be a canonical decimal integer without sign or leading zeros, got %q", ErrInvalidSchema, where, tok)
	}
	v, err := strconv.ParseUint(tok, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
	}
	return v, nil
}

// StrictBool parses an unquoted canonical YAML boolean token (true or false).
func StrictBool(n ast.Node, where string) (bool, error) {
	bn, ok := n.(*ast.BoolNode)
	if !ok {
		return false, fmt.Errorf("%w: %s must be an unquoted boolean (true or false)", ErrInvalidSchema, where)
	}
	switch bn.GetToken().Value {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("%w: %s must be spelled true or false, got %q", ErrInvalidSchema, where, bn.GetToken().Value)
	}
}

// ScalarKind classifies a YAML scalar for canonical emission on fields that
// accept string, boolean, or numeric values (`generate.overrides[].value` and
// `generate.plugins[].opt`). Zero value (`ScalarString`) formats as a string.
type ScalarKind uint8

// Supported ScalarKind values.
const (
	ScalarString ScalarKind = iota
	ScalarBool
	ScalarInt
	ScalarUint
	ScalarFloat
)

// TypedTextScalar extracts a canonical string representation together with the
// authored YAML scalar kind, enforcing strict lowercase booleans (`true`/`false`),
// canonical base-10 integers within int64/uint64 range, and finite floats.
// Unquoted YAML null nodes, non-canonical bools/ints, and non-finite floats
// return `"", ScalarString, false`.
func TypedTextScalar(n ast.Node) (string, ScalarKind, bool) {
	if IsUnquotedNullNode(n) {
		return "", ScalarString, false
	}
	switch v := n.(type) {
	case *ast.StringNode:
		if tok := v.GetToken(); tok != nil && tok.Type == token.StringType {
			if fv, ok := parseCanonicalFloat(tok.Value); ok {
				return FormatFloat(fv), ScalarFloat, true
			}
			if unquotedNumericLikeRE.MatchString(tok.Value) {
				// Reject overflowing or non-canonical numeric/inf/nan tokens lexed as plain strings.
				return "", ScalarString, false
			}
		}
		return v.Value, ScalarString, true
	case *ast.LiteralNode:
		if v.Value == nil {
			return "", ScalarString, false
		}
		return v.Value.Value, ScalarString, true
	case *ast.BoolNode:
		if v.GetToken() == nil {
			return "", ScalarString, false
		}
		switch v.GetToken().Value {
		case "true":
			return "true", ScalarBool, true
		case "false":
			return "false", ScalarBool, true
		default:
			return "", ScalarString, false
		}
	case *ast.IntegerNode:
		if v.GetToken() == nil {
			return "", ScalarString, false
		}
		tok := v.GetToken().Value
		if !canonicalIntRE.MatchString(tok) {
			return "", ScalarString, false
		}
		if strings.HasPrefix(tok, "-") {
			iv, err := strconv.ParseInt(tok, 10, 64)
			if err != nil {
				return "", ScalarString, false
			}
			return strconv.FormatInt(iv, 10), ScalarInt, true
		}
		if iv, err := strconv.ParseInt(tok, 10, 64); err == nil {
			return strconv.FormatInt(iv, 10), ScalarInt, true
		}
		if uv, err := strconv.ParseUint(tok, 10, 64); err == nil {
			return strconv.FormatUint(uv, 10), ScalarUint, true
		}
		return "", ScalarString, false
	case *ast.FloatNode:
		if v.GetToken() == nil {
			return "", ScalarString, false
		}
		fv, ok := parseCanonicalFloat(v.GetToken().Value)
		if !ok {
			return "", ScalarString, false
		}
		return FormatFloat(fv), ScalarFloat, true
	}
	return "", ScalarString, false
}

// spellTypedScalar formats `val` preserving native unquoted boolean/numeric
// scalars when `kind` is non-string and `val` matches that literal syntax.
func spellTypedScalar(val string, kind ScalarKind) string {
	switch kind {
	case ScalarBool:
		if val == "true" || val == "false" {
			return val
		}
	case ScalarInt:
		if n, err := strconv.ParseInt(val, 10, 64); err == nil {
			return strconv.FormatInt(n, 10)
		}
	case ScalarUint:
		if u, err := strconv.ParseUint(val, 10, 64); err == nil {
			return strconv.FormatUint(u, 10)
		}
	case ScalarFloat:
		if f, err := strconv.ParseFloat(val, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return FormatFloat(f)
		}
	}
	return Spell(val)
}

// TextScalar extracts a string value from a plain, quoted, or block string node,
// or the raw source text of a scalar token when the schema accepts general text.
// Unquoted YAML null nodes (`null`, `~`, or nil) return `"", false`.
func TextScalar(n ast.Node, allowNumericBoolPlain bool) (string, bool) {
	if IsUnquotedNullNode(n) {
		return "", false
	}
	switch v := n.(type) {
	case *ast.StringNode:
		return v.Value, true
	case *ast.LiteralNode:
		if v.Value == nil {
			return "", false
		}
		return v.Value.Value, true
	case *ast.IntegerNode, *ast.FloatNode, *ast.BoolNode, *ast.InfinityNode, *ast.NanNode:
		if allowNumericBoolPlain {
			return n.GetToken().Value, true
		}
	}
	return "", false
}

// SingleLine reads a non-empty single-line string scalar (rejecting CR/LF and control bytes).
func SingleLine(n ast.Node, where string) (string, error) {
	s, ok := TextScalar(n, false)
	if !ok {
		return "", fmt.Errorf("%w: %s must be a string scalar", ErrInvalidSchema, where)
	}
	if s == "" {
		return "", fmt.Errorf("%w: %s must not be empty", ErrInvalidSchema, where)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: %s must be a single line without control characters", ErrInvalidSchema, where)
		}
	}
	return s, nil
}

// SingleLineList reads a YAML sequence of non-empty single-line string scalars.
func SingleLineList(n ast.Node, where string, allowEmpty bool) ([]string, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list", ErrInvalidSchema, where)
	}
	if !allowEmpty && len(seq.Values) == 0 {
		return nil, fmt.Errorf("%w: %s must not be empty", ErrInvalidSchema, where)
	}
	out := make([]string, 0, len(seq.Values))
	for i, item := range seq.Values {
		s, err := SingleLine(item, fmt.Sprintf("%s[%d]", where, i))
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// ParamKind classifies a typed rule parameter value in *.rules.yaml or pb.yaml.
type ParamKind uint8

// Supported ParamKind values.
const (
	ParamBool ParamKind = iota + 1
	ParamInt
	ParamUint
	ParamDouble
	ParamString
	ParamList
	ParamMap
)

// ParamValue holds an unambiguous typed value for CEL rule parameters.
type ParamValue struct {
	Kind   ParamKind
	Bool   bool
	Int    int64
	Uint   uint64
	Double float64
	Str    string
	List   []ParamValue
	Map    map[string]ParamValue
}

// Equal reports whether two ParamValues are structurally and numerically identical.
func (p ParamValue) Equal(o ParamValue) bool {
	if p.Kind != o.Kind {
		return false
	}
	switch p.Kind {
	case ParamBool:
		return p.Bool == o.Bool
	case ParamInt:
		return p.Int == o.Int
	case ParamUint:
		return p.Uint == o.Uint
	case ParamDouble:
		return math.Float64bits(p.Double) == math.Float64bits(o.Double)
	case ParamString:
		return p.Str == o.Str
	case ParamList:
		if len(p.List) != len(o.List) {
			return false
		}
		for i := range p.List {
			if !p.List[i].Equal(o.List[i]) {
				return false
			}
		}
		return true
	case ParamMap:
		if len(p.Map) != len(o.Map) {
			return false
		}
		for k, v := range p.Map {
			ov, ok := o.Map[k]
			if !ok || !v.Equal(ov) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// ParseParamValue parses an AST node into a ParamValue.
func ParseParamValue(n ast.Node, where string) (ParamValue, error) {
	switch v := n.(type) {
	case *ast.BoolNode:
		b, err := StrictBool(v, where)
		if err != nil {
			return ParamValue{}, err
		}
		return ParamValue{Kind: ParamBool, Bool: b}, nil
	case *ast.IntegerNode:
		tok := v.GetToken().Value
		if !canonicalIntRE.MatchString(tok) {
			return ParamValue{}, fmt.Errorf("%w: %s: integer parameter %q must be canonical base-10 without '+' or leading zeros", ErrInvalidSchema, where, tok)
		}
		if strings.HasPrefix(tok, "-") {
			iv, err := strconv.ParseInt(tok, 10, 64)
			if err != nil {
				return ParamValue{}, fmt.Errorf("%w: %s: invalid integer %q", ErrInvalidSchema, where, tok)
			}
			return ParamValue{Kind: ParamInt, Int: iv}, nil
		}
		if iv, err := strconv.ParseInt(tok, 10, 64); err == nil {
			return ParamValue{Kind: ParamInt, Int: iv}, nil
		}
		uv, err := strconv.ParseUint(tok, 10, 64)
		if err != nil {
			return ParamValue{}, fmt.Errorf("%w: %s: invalid integer %q", ErrInvalidSchema, where, tok)
		}
		return ParamValue{Kind: ParamUint, Uint: uv}, nil
	case *ast.FloatNode:
		tok := v.GetToken().Value
		fv, ok := parseCanonicalFloat(tok)
		if !ok {
			return ParamValue{}, fmt.Errorf("%w: %s: invalid float %q", ErrInvalidSchema, where, tok)
		}
		return ParamValue{Kind: ParamDouble, Double: fv}, nil
	case *ast.StringNode:
		if tok := v.GetToken(); tok != nil && tok.Type == token.StringType {
			if fv, ok := parseCanonicalFloat(tok.Value); ok {
				return ParamValue{Kind: ParamDouble, Double: fv}, nil
			}
			if unquotedNumericLikeRE.MatchString(tok.Value) {
				return ParamValue{}, fmt.Errorf("%w: %s: non-canonical or out-of-range numeric literal %q (quote as string if text was intended)", ErrInvalidSchema, where, tok.Value)
			}
		}
		return ParamValue{Kind: ParamString, Str: v.Value}, nil
	case *ast.LiteralNode:
		return ParamValue{Kind: ParamString, Str: v.Value.Value}, nil
	case *ast.SequenceNode:
		items := make([]ParamValue, 0, len(v.Values))
		for i, elem := range v.Values {
			pv, err := ParseParamValue(elem, fmt.Sprintf("%s[%d]", where, i))
			if err != nil {
				return ParamValue{}, err
			}
			items = append(items, pv)
		}
		return ParamValue{Kind: ParamList, List: items}, nil
	case *ast.MappingNode:
		m := make(map[string]ParamValue, len(v.Values))
		for _, kv := range v.Values {
			key := kv.Key.(*ast.StringNode).Value
			pv, err := ParseParamValue(kv.Value, where+"."+key)
			if err != nil {
				return ParamValue{}, err
			}
			m[key] = pv
		}
		return ParamValue{Kind: ParamMap, Map: m}, nil
	default:
		return ParamValue{}, fmt.Errorf("%w: %s has unsupported parameter value kind", ErrInvalidSchema, where)
	}
}

// Field defines one allowed mapping key for schema walkers.
type Field struct {
	Name     string
	Required bool
	Read     func(ast.Node) error
}

// WalkMapping validates a mapping against fields, rejecting unknown keys unless
// onUnknown is provided (used solely when projecting external pb.yaml files).
func WalkMapping(n ast.Node, where string, onUnknown func(key string, val ast.Node), fields ...Field) error {
	m, ok := n.(*ast.MappingNode)
	if !ok || m == nil {
		return fmt.Errorf("%w: %s must be a mapping", ErrInvalidSchema, nonEmptyWhere(where))
	}
	idx := make(map[string]int, len(fields))
	for i, f := range fields {
		idx[f.Name] = i
	}
	seen := make([]bool, len(fields))
	for _, kv := range m.Values {
		key := kv.Key.(*ast.StringNode).Value
		i, ok := idx[key]
		if !ok {
			if onUnknown != nil {
				onUnknown(key, kv.Value)
				continue
			}
			allowed := make([]string, len(fields))
			for j, f := range fields {
				allowed[j] = f.Name
			}
			return fmt.Errorf("%w: %s: unknown key %q (allowed: %s)", ErrInvalidSchema, nonEmptyWhere(where), key, strings.Join(allowed, ", "))
		}
		seen[i] = true
		if fields[i].Read != nil {
			if err := fields[i].Read(kv.Value); err != nil {
				return err
			}
		}
	}
	var missing []string
	for i, f := range fields {
		if f.Required && !seen[i] {
			missing = append(missing, f.Name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s: missing required key(s): %s", ErrInvalidSchema, nonEmptyWhere(where), strings.Join(missing, ", "))
	}
	return nil
}

func nonEmptyWhere(where string) string {
	if where == "" {
		return "document"
	}
	return where
}

var yamlLikeRE = regexp.MustCompile(`(?i)^([-+]?(\.?[0-9]|\.(inf|nan)$)|(y|yes|n|no|on|off|true|false|null|~|<<|=)$)`)

// isSafePlainASCII reports whether non-empty v (with no leading/trailing space)
// uses only unambiguous plain-scalar ASCII characters that cannot start or
// contain any YAML 1.1/1.2 indicator, comment, mapping separator, or number.
func isSafePlainASCII(v string) bool {
	c0 := v[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z') || c0 == '_' || c0 == '/') {
		return false
	}
	for i := 1; i < len(v); i++ {
		c := v[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '/' || c == '+' || c == '-' || c == ' ') {
			return false
		}
	}
	return true
}

func isYAMLWordFold(v string) bool {
	if len(v) > 5 {
		return false
	}
	switch {
	case strings.EqualFold(v, "y"), strings.EqualFold(v, "yes"),
		strings.EqualFold(v, "n"), strings.EqualFold(v, "no"),
		strings.EqualFold(v, "on"), strings.EqualFold(v, "off"),
		strings.EqualFold(v, "true"), strings.EqualFold(v, "false"),
		strings.EqualFold(v, "null"):
		return true
	}
	return false
}

// Spell formats a YAML string scalar as plain text when every YAML 1.1/1.2
// schema reads it back identically as a string, single-quoted ('...') when it
// is printable single-line containing `"` or `\` without `'`, and double-quoted
// otherwise (`REQ-cfg-canonical-emission`).
func Spell(v string) string {
	if v == "" || v[0] == ' ' || v[len(v)-1] == ' ' {
		return quoteYAMLScalar(v)
	}
	if isSafePlainASCII(v) {
		if isYAMLWordFold(v) {
			return quoteYAMLScalar(v)
		}
		return v
	}
	return spellViaParser(v)
}

func quoteYAMLScalar(v string) string {
	if shouldSingleQuoteYAML(v) {
		return "'" + v + "'"
	}
	return strconv.Quote(v)
}

// isYAMLNonPrintable reports whether r is forbidden as raw unescaped text in
// YAML 1.2.2 plain, single-quoted, or block-literal scalars (C0 controls, DEL,
// C1 controls U+0080..U+009F including NEL, Unicode line/paragraph separators,
// and BOM).
func isYAMLNonPrintable(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 || r == '\ufeff'
}

func shouldSingleQuoteYAML(v string) bool {
	if v == "" || !strings.ContainsAny(v, "\"\\") || strings.ContainsRune(v, '\'') {
		return false
	}
	for _, r := range v {
		if isYAMLNonPrintable(r) {
			return false
		}
	}
	return true
}

func spellViaParser(v string) string {
	for _, r := range v {
		if isYAMLNonPrintable(r) {
			return strconv.Quote(v)
		}
	}
	if v == "" || v[0] == ' ' || v[len(v)-1] == ' ' || yamlLikeRE.MatchString(v) {
		return quoteYAMLScalar(v)
	}
	doc, err := parser.ParseBytes([]byte("- "+v+"\n"), 0)
	if err != nil || len(doc.Docs) != 1 {
		return quoteYAMLScalar(v)
	}
	seq, ok := doc.Docs[0].Body.(*ast.SequenceNode)
	if !ok || len(seq.Values) != 1 {
		return quoteYAMLScalar(v)
	}
	if s, ok := seq.Values[0].(*ast.StringNode); ok && s.Value == v && (s.GetToken() == nil || !isUnquotedNullSpelling(s.GetToken())) {
		return v
	}
	return quoteYAMLScalar(v)
}

// validateParamValue rejects uninitialized ParamKind values and NaN/Inf floats.
func validateParamValue(p ParamValue, where string) error {
	switch p.Kind {
	case ParamBool, ParamInt, ParamUint:
		return nil
	case ParamDouble:
		if math.IsNaN(p.Double) || math.IsInf(p.Double, 0) {
			return fmt.Errorf("%w: %s: float parameter must be finite, got %v", ErrInvalidSchema, where, p.Double)
		}
		return nil
	case ParamString:
		if strings.IndexByte(p.Str, 0) >= 0 {
			return fmt.Errorf("%w: %s: string parameter contains NUL byte", ErrForbiddenYAML, where)
		}
		return nil
	case ParamList:
		for i, elem := range p.List {
			if err := validateParamValue(elem, fmt.Sprintf("%s[%d]", where, i)); err != nil {
				return err
			}
		}
		return nil
	case ParamMap:
		for k, v := range p.Map {
			if strings.IndexByte(k, 0) >= 0 {
				return fmt.Errorf("%w: %s: parameter map key contains NUL byte", ErrForbiddenYAML, where)
			}
			if err := validateParamValue(v, where+"."+k); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: %s: invalid ParamKind %d", ErrInvalidSchema, where, p.Kind)
	}
}

// FormatFloat formats a finite float64 into its canonical YAML decimal/scientific
// literal spelling (`REQ-cfg-canonical-emission`).
func FormatFloat(f float64) string {
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsRune(s, '.') {
		if idx := strings.IndexAny(s, "eE"); idx >= 0 {
			return s[:idx] + ".0" + s[idx:]
		}
		return s + ".0"
	}
	return s
}
