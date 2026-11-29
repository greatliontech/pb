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
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-yaml/ast"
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
// mapping keys, duplicate mapping keys, and unquoted YAML null tokens.
func Doc(data []byte) (*ast.MappingNode, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: input is not valid UTF-8", ErrForbiddenYAML)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("%w: input contains NUL byte", ErrForbiddenYAML)
	}
	file, err := parser.ParseBytes(data, 0, parser.AllowDuplicateMapKey())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSchema, err)
	}
	if len(file.Docs) == 0 {
		return nil, nil
	}
	if len(file.Docs) > 1 {
		return nil, fmt.Errorf("%w: expected a single YAML document, found %d", ErrForbiddenYAML, len(file.Docs))
	}
	body := file.Docs[0].Body
	if body == nil {
		return nil, nil
	}
	if err := checkNode(body); err != nil {
		return nil, err
	}
	m, ok := body.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: top-level YAML node must be a mapping", ErrInvalidSchema)
	}
	return m, nil
}

// checkNode recursively rejects anchors, aliases, merge keys, explicit tags,
// unquoted null tokens, non-string mapping keys, and duplicate mapping keys.
func checkNode(node ast.Node) error {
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
		return fmt.Errorf("%w: unquoted YAML null values are forbidden", ErrForbiddenYAML)
	case *ast.MappingNode:
		seen := make(map[string]struct{}, len(n.Values))
		for _, kv := range n.Values {
			if err := checkNode(kv.Key); err != nil {
				return err
			}
			if _, ok := kv.Key.(*ast.StringNode); !ok {
				return fmt.Errorf("%w: mapping keys must be strings, got %q", ErrForbiddenYAML, kv.Key.GetToken().Value)
			}
			ks := kv.Key.(*ast.StringNode)
			if strings.IndexByte(ks.Value, 0) >= 0 {
				return fmt.Errorf("%w: mapping key contains decoded NUL byte", ErrForbiddenYAML)
			}
			if ks.GetToken() != nil && isUnquotedNullSpelling(ks.GetToken()) {
				return fmt.Errorf("%w: unquoted YAML null key %q is forbidden", ErrForbiddenYAML, ks.Value)
			}
			if _, dup := seen[ks.Value]; dup {
				return fmt.Errorf("%w: duplicate mapping key %q", ErrForbiddenYAML, ks.Value)
			}
			seen[ks.Value] = struct{}{}
			if kv.Value == nil {
				return fmt.Errorf("%w: key %q has an empty/null value", ErrForbiddenYAML, ks.Value)
			}
			if err := checkNode(kv.Value); err != nil {
				return err
			}
		}
	case *ast.SequenceNode:
		for _, item := range n.Values {
			if item == nil {
				return fmt.Errorf("%w: sequence contains an empty/null item", ErrForbiddenYAML)
			}
			if err := checkNode(item); err != nil {
				return err
			}
		}
	case *ast.StringNode:
		if strings.IndexByte(n.Value, 0) >= 0 {
			return fmt.Errorf("%w: string scalar contains decoded NUL byte", ErrForbiddenYAML)
		}
		if tok := n.GetToken(); tok != nil && isUnquotedNullSpelling(tok) {
			return fmt.Errorf("%w: unquoted YAML null spelling %q is forbidden", ErrForbiddenYAML, tok.Value)
		}
	case *ast.LiteralNode:
		if n.Value != nil && strings.IndexByte(n.Value.Value, 0) >= 0 {
			return fmt.Errorf("%w: block scalar contains decoded NUL byte", ErrForbiddenYAML)
		}
	}
	return nil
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
	canonicalUintRE = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	canonicalIntRE  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
)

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

// TextScalar extracts a string value from a plain, quoted, or block string node,
// or the raw source text of a scalar token when the schema accepts general text.
func TextScalar(n ast.Node, allowNumericBoolPlain bool) (string, bool) {
	switch v := n.(type) {
	case *ast.StringNode:
		return v.Value, true
	case *ast.LiteralNode:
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
		fv, err := strconv.ParseFloat(v.GetToken().Value, 64)
		if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) {
			return ParamValue{}, fmt.Errorf("%w: %s: invalid float %q", ErrInvalidSchema, where, v.GetToken().Value)
		}
		return ParamValue{Kind: ParamDouble, Double: fv}, nil
	case *ast.StringNode:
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

// Spell formats a YAML string scalar as plain text when every YAML 1.1/1.2
// schema reads it back identically as a string, and double-quoted otherwise.
func Spell(v string) string {
	for _, r := range v {
		if r < 0x20 || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 {
			return strconv.Quote(v)
		}
	}
	if v == "" || v[0] == ' ' || v[len(v)-1] == ' ' || yamlLikeRE.MatchString(v) {
		return strconv.Quote(v)
	}
	doc, err := parser.ParseBytes([]byte("- "+v+"\n"), 0)
	if err != nil || len(doc.Docs) != 1 {
		return strconv.Quote(v)
	}
	seq, ok := doc.Docs[0].Body.(*ast.SequenceNode)
	if !ok || len(seq.Values) != 1 {
		return strconv.Quote(v)
	}
	if s, ok := seq.Values[0].(*ast.StringNode); ok && s.Value == v && (s.GetToken() == nil || !isUnquotedNullSpelling(s.GetToken())) {
		return v
	}
	return strconv.Quote(v)
}

// Writer emits canonical two-space LF block YAML.
type Writer struct {
	b     strings.Builder
	depth int
	item  bool
}

func (w *Writer) prefix() string {
	if w.item {
		w.item = false
		return strings.Repeat("  ", w.depth-1) + "- "
	}
	return strings.Repeat("  ", w.depth)
}

// Scalar emits `key: <spelled-string>\n`.
func (w *Writer) Scalar(key, val string) {
	w.b.WriteString(w.prefix() + Spell(key) + ": " + Spell(val) + "\n")
}

// Literal emits `key: <raw-literal>\n` for schema-typed integers/booleans.
func (w *Writer) Literal(key, raw string) {
	w.b.WriteString(w.prefix() + Spell(key) + ": " + raw + "\n")
}

// StringList emits a block list of strings, or `key: []\n` when empty.
func (w *Writer) StringList(key string, vals []string) {
	if len(vals) == 0 {
		w.b.WriteString(w.prefix() + Spell(key) + ": []\n")
		return
	}
	w.b.WriteString(w.prefix() + Spell(key) + ":\n")
	w.depth += 2
	for _, v := range vals {
		w.item = true
		w.b.WriteString(w.prefix() + Spell(v) + "\n")
	}
	w.depth -= 2
}

// Mapping emits `key:\n` followed by indented body.
func (w *Writer) Mapping(key string, body func()) {
	w.b.WriteString(w.prefix() + Spell(key) + ":\n")
	w.depth++
	body()
	w.depth--
}

// Sequence emits `key:\n` followed by n mapping items.
func (w *Writer) Sequence(key string, n int, body func(i int)) {
	if n == 0 {
		w.b.WriteString(w.prefix() + Spell(key) + ": []\n")
		return
	}
	w.b.WriteString(w.prefix() + Spell(key) + ":\n")
	w.depth += 2
	for i := 0; i < n; i++ {
		w.item = true
		body(i)
		if w.item {
			w.b.WriteString(w.prefix() + "{}\n")
		}
	}
	w.depth -= 2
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

// Param emits a typed ParamValue under key.
func (w *Writer) Param(key string, p ParamValue) {
	switch p.Kind {
	case ParamBool:
		if p.Bool {
			w.Literal(key, "true")
		} else {
			w.Literal(key, "false")
		}
	case ParamInt:
		w.Literal(key, strconv.FormatInt(p.Int, 10))
	case ParamUint:
		w.Literal(key, strconv.FormatUint(p.Uint, 10))
	case ParamDouble:
		w.Literal(key, FormatFloat(p.Double))
	case ParamString:
		w.Scalar(key, p.Str)
	case ParamList:
		if len(p.List) == 0 {
			w.Literal(key, "[]")
			return
		}
		w.b.WriteString(w.prefix() + Spell(key) + ":\n")
		w.depth += 2
		for _, elem := range p.List {
			w.paramItem(elem)
		}
		w.depth -= 2
	case ParamMap:
		if len(p.Map) == 0 {
			w.Literal(key, "{}")
			return
		}
		keys := make([]string, 0, len(p.Map))
		for k := range p.Map {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		w.Mapping(key, func() {
			for _, k := range keys {
				w.Param(k, p.Map[k])
			}
		})
	}
}

func (w *Writer) paramItem(p ParamValue) {
	switch p.Kind {
	case ParamBool:
		w.item = true
		if p.Bool {
			w.b.WriteString(w.prefix() + "true\n")
		} else {
			w.b.WriteString(w.prefix() + "false\n")
		}
	case ParamInt:
		w.item = true
		w.b.WriteString(w.prefix() + strconv.FormatInt(p.Int, 10) + "\n")
	case ParamUint:
		w.item = true
		w.b.WriteString(w.prefix() + strconv.FormatUint(p.Uint, 10) + "\n")
	case ParamDouble:
		w.item = true
		w.b.WriteString(w.prefix() + FormatFloat(p.Double) + "\n")
	case ParamString:
		w.item = true
		w.b.WriteString(w.prefix() + Spell(p.Str) + "\n")
	case ParamMap:
		if len(p.Map) == 0 {
			w.item = true
			w.b.WriteString(w.prefix() + "{}\n")
			return
		}
		keys := make([]string, 0, len(p.Map))
		for k := range p.Map {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		w.item = true
		for _, k := range keys {
			w.Param(k, p.Map[k])
		}
	case ParamList:
		if len(p.List) == 0 {
			w.item = true
			w.b.WriteString(w.prefix() + "[]\n")
			return
		}
		w.item = false
		w.b.WriteString(strings.Repeat("  ", w.depth-1) + "-\n")
		w.depth++
		for _, sub := range p.List {
			w.paramItem(sub)
		}
		w.depth--
	}
}

// Bytes returns the emitted YAML document (`{}\n` when empty).
func (w *Writer) Bytes() []byte {
	if w.b.Len() == 0 {
		return []byte("{}\n")
	}
	return []byte(w.b.String())
}
