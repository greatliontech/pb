// Package check implements pb's bounded-cost CEL checking engine (`celEnv: 1`),
// external and local ruleset loading, typed rule parameters, dynamic messages,
// deterministic quick-fixes, configuration and inline comment suppressions,
// in-process git-go breaking baselines, and the `pb test` rule fixture runner
// (docs/specs/checking.md).
package check

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/token"

	"github.com/greatliontech/pb/internal/config"
)

// Sentinel errors classifying check-engine failures (`docs/specs/checking.md`).
var (
	ErrRuleset         = errors.New("ruleset loading failed")
	ErrOfflineUnpinned = errors.New("unpinned or uncached dependency in offline mode")
	ErrConfig          = errors.New("invalid check configuration")
	ErrCompile         = errors.New("rule compilation failed")
	ErrEval            = errors.New("rule evaluation failed")
	ErrSuppression     = errors.New("invalid suppression directive")
	ErrBaseline        = errors.New("breaking baseline materialization failed")
	ErrFixConflict     = errors.New("overlapping quick-fix edits")
	ErrTestFailure     = errors.New("rule test suite failed")
)

// FunctionCompileError wraps a helper-function compilation failure with the
// owning ruleset scope identity, source file, and function name so callers can
// anchor diagnostics accurately without scraping error strings.
type FunctionCompileError struct {
	ScopeIdentity string
	File          string
	Name          string
	Err           error
}

// Error returns the wrapped compilation error message.
func (e *FunctionCompileError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap returns the underlying error so `errors.Is` / `errors.As` match
// `ErrCompile`, `ErrRuleset`, and inner causes.
func (e *FunctionCompileError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Version is the CEL environment version provided by `celEnv: 1` (`REQ-rule-env1-vocabulary`).
const Version = 1

// Kind classifies a rule as `lint` or `breaking`.
type Kind string

// Supported Kind values.
const (
	KindLint     Kind = "lint"
	KindBreaking Kind = "breaking"
)

// Severity classifies a diagnostic as `error` or `warning`.
type Severity string

// Supported Severity values.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Target names the schema entity bound for a rule evaluation (`REQ-rule-env1-vocabulary`).
type Target string

// Supported Target values.
const (
	TargetFile      Target = "file"
	TargetPackage   Target = "package"
	TargetMessage   Target = "message"
	TargetField     Target = "field"
	TargetOneof     Target = "oneof"
	TargetEnum      Target = "enum"
	TargetEnumValue Target = "enum-value"
	TargetService   Target = "service"
	TargetMethod    Target = "method"
	TargetExtension Target = "extension"
	TargetSet       Target = "set"
)

var (
	allTargets = [...]Target{
		TargetFile, TargetPackage, TargetMessage, TargetField, TargetOneof,
		TargetEnum, TargetEnumValue, TargetService, TargetMethod, TargetExtension, TargetSet,
	}
	allKinds      = [...]Kind{KindLint, KindBreaking}
	allSeverities = [...]Severity{SeverityError, SeverityWarning}
	environments  = [...]int{Version}
)

// Targets returns all valid rule targets in canonical order.
func Targets() []Target { return slices.Clone(allTargets[:]) }

func parseKind(s string) (Kind, bool)         { return parseClosed(s, allKinds[:]) }
func parseSeverity(s string) (Severity, bool) { return parseClosed(s, allSeverities[:]) }
func parseTarget(s string) (Target, bool)     { return parseClosed(s, allTargets[:]) }

func parseClosed[T ~string](s string, allowed []T) (T, bool) {
	for _, v := range allowed {
		if T(s) == v {
			return v, true
		}
	}
	return "", false
}

func providesEnvironment(v int) bool {
	return slices.Contains(environments[:], v)
}

func entityBinding(t Target) string {
	if t == TargetEnumValue {
		return "enumValue"
	}
	return string(t)
}

// CEL binding variable names (`REQ-rule-env1-vocabulary`).
const (
	BindFile            = "file"
	BindFiles           = "files"
	BindPackage         = "pkg"
	BindPackageFiles    = "packageFiles"
	BindOld             = "old"
	BindNew             = "new"
	BindOldFile         = "oldFile"
	BindNewFile         = "newFile"
	BindOldFiles        = "oldFiles"
	BindNewFiles        = "newFiles"
	BindOldPkg          = "oldPackage"
	BindNewPkg          = "newPackage"
	BindOldPackageFiles = "oldPackageFiles"
	BindNewPackageFiles = "newPackageFiles"
	BindParams          = "params"
)

// TextEdit describes a deterministic replacement span in an owned `.proto` file (`REQ-rule-params-and-fixes`).
type TextEdit struct {
	Path      string
	StartLine int // 1-based line
	StartCol  int // 1-based Unicode code-point column
	EndLine   int // 1-based line
	EndCol    int // 1-based Unicode code-point column (exclusive)
	StartByte int // 0-based byte offset in source
	EndByte   int // 0-based byte offset in source (exclusive)
	NewText   string
}

// Finding represents one unsuppressed false rule verdict (`REQ-rule-selection-and-inputs`).
type Finding struct {
	Rule            string
	Severity        Severity
	Message         string
	Path            string     // forward-slash import path; empty for `target: set`
	Line            int        // 1-based for located targets (including `target: package`); 0 for `target: set`
	Column          int        // 1-based Unicode code-point column; 0 when Line == 0
	EndLine         int        // 1-based end line when located
	EndColumn       int        // 1-based exclusive end column when located
	Base            bool       // true when deleted from `new` and located in `old` (`[base]`)
	Fix             *TextEdit  // primary quick-fix edit
	AdditionalFixes []TextEdit // secondary quick-fix edits (for multi-file `target: package` rules)
}

// AllFixes returns all deterministic quick-fix edits attached to `f` (`Fix` followed by `AdditionalFixes`).
func (f Finding) AllFixes() []TextEdit {
	if f.Fix == nil && len(f.AdditionalFixes) == 0 {
		return nil
	}
	out := make([]TextEdit, 0, 1+len(f.AdditionalFixes))
	if f.Fix != nil {
		out = append(out, *f.Fix)
	}
	out = append(out, f.AdditionalFixes...)
	return out
}

// String formats a finding in canonical single-line CLI form (`path:line:col: severity rule: message [base]`).
func (f Finding) String() string {
	var b strings.Builder
	if f.Path != "" {
		b.WriteString(f.Path)
		if f.Line > 0 {
			b.WriteString(":" + strconv.Itoa(f.Line) + ":" + strconv.Itoa(f.Column))
		}
		b.WriteString(": ")
	}
	b.WriteString(string(f.Severity) + " " + f.Rule + ": " + f.Message)
	if f.Base {
		b.WriteString(" [base]")
	}
	return b.String()
}

// Report summarizes a `lint`, `breaking`, or `check` run.
type Report struct {
	Findings     []Finding
	Rules        int      // total enabled rules evaluated
	FixedFiles   []string // sorted import paths modified when `--fix` is active
	ModifiedHost []string // sorted host paths modified on disk when `--fix` writes
}

// Sort orders findings deterministically by `(located, Path, Line, Column, Rule, Message)`.
func Sort(findings []Finding) {
	unlocated := func(f Finding) int {
		if f.Path == "" {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(findings, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(unlocated(a), unlocated(b)),
			strings.Compare(a.Path, b.Path),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			strings.Compare(a.Rule, b.Rule),
			strings.Compare(a.Message, b.Message),
		)
	})
}

// Failing reports whether any finding has `error` severity (`REQ-rule-selection-and-inputs`).
func Failing(findings []Finding) bool {
	for _, f := range findings {
		if f.Severity == SeverityError {
			return true
		}
	}
	return false
}

// CELType represents a parsed `celEnv: 1` parameter or function return type (`REQ-rule-env1-vocabulary`).
type CELType struct {
	Name string
	Args []CELType
}

func (t CELType) String() string {
	if len(t.Args) == 0 {
		return t.Name
	}
	parts := make([]string, len(t.Args))
	for i, a := range t.Args {
		parts[i] = a.String()
	}
	return t.Name + "(" + strings.Join(parts, ", ") + ")"
}

// ParseCELType parses a `celEnv: 1` type expression (`bool`, `int`, `uint`, `double`, `string`,
// `bytes`, `null`, `dyn`, `list(T)`, `map(K, V)`, or one of the 8 `google.protobuf.*DescriptorProto` types).
func ParseCELType(raw string) (CELType, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return CELType{}, errors.New("empty type name")
	}
	t, rest, err := parseCELTypeExpr(s)
	if err != nil {
		return CELType{}, err
	}
	if strings.TrimSpace(rest) != "" {
		return CELType{}, fmt.Errorf("unexpected trailing tokens %q in type %q", rest, raw)
	}
	if _, err := celTypeOf(t); err != nil {
		return CELType{}, err
	}
	return t, nil
}

func parseCELTypeExpr(s string) (CELType, string, error) {
	s = strings.TrimSpace(s)
	idx := strings.IndexAny(s, "(,)")
	if idx < 0 {
		return CELType{Name: s}, "", nil
	}
	if s[idx] != '(' {
		name := strings.TrimSpace(s[:idx])
		if name == "" {
			return CELType{}, "", fmt.Errorf("missing type name before %q", s[idx:])
		}
		return CELType{Name: name}, s[idx:], nil
	}
	name := strings.TrimSpace(s[:idx])
	if name != "list" && name != "map" {
		return CELType{}, "", fmt.Errorf("type %q does not take type arguments", name)
	}
	rest := s[idx+1:]
	var args []CELType
	for {
		arg, after, err := parseCELTypeExpr(rest)
		if err != nil {
			return CELType{}, "", err
		}
		args = append(args, arg)
		after = strings.TrimSpace(after)
		if after == "" {
			return CELType{}, "", fmt.Errorf("unclosed '(' in type %q", name)
		}
		if after[0] == ')' {
			rest = after[1:]
			break
		}
		if after[0] != ',' {
			return CELType{}, "", fmt.Errorf("expected ',' or ')' in type %q, got %q", name, after)
		}
		rest = after[1:]
	}
	wantArity := 1
	if name == "map" {
		wantArity = 2
	}
	if len(args) != wantArity {
		return CELType{}, "", fmt.Errorf("type %s expects %d type argument(s), got %d", name, wantArity, len(args))
	}
	return CELType{Name: name, Args: args}, rest, nil
}

func celTypeOf(t CELType) (*cel.Type, error) {
	switch t.Name {
	case "bool":
		return cel.BoolType, nil
	case "int":
		return cel.IntType, nil
	case "uint":
		return cel.UintType, nil
	case "double":
		return cel.DoubleType, nil
	case "string":
		return cel.StringType, nil
	case "bytes":
		return cel.BytesType, nil
	case "null":
		return cel.NullType, nil
	case "dyn":
		return cel.DynType, nil
	case "list":
		if len(t.Args) != 1 {
			return nil, fmt.Errorf("type list expects 1 argument")
		}
		elem, err := celTypeOf(t.Args[0])
		if err != nil {
			return nil, err
		}
		return cel.ListType(elem), nil
	case "map":
		if len(t.Args) != 2 {
			return nil, fmt.Errorf("type map expects 2 arguments")
		}
		key, err := celTypeOf(t.Args[0])
		if err != nil {
			return nil, err
		}
		switch key.Kind() {
		case cel.BoolKind, cel.IntKind, cel.UintKind, cel.StringKind, cel.DynKind:
		default:
			return nil, fmt.Errorf("type %s: map key must be bool, int, uint, string, or dyn, got %s", t, t.Args[0])
		}
		val, err := celTypeOf(t.Args[1])
		if err != nil {
			return nil, err
		}
		return cel.MapType(key, val), nil
	}
	for _, d := range descriptorCELTypes {
		if d.TypeName() == t.Name {
			return types.NewNullableType(d), nil
		}
	}
	return nil, fmt.Errorf("type %q is not in celEnv: 1's vocabulary", t.String())
}

// ParamValueToCEL validates `pv` against a rule parameter's declared `CELType` (`REQ-rule-params-and-fixes`)
// and converts it into the native Go value bound to `params.<name>` in CEL.
func ParamValueToCEL(t CELType, pv config.ParamValue) (any, error) {
	switch t.Name {
	case "bool":
		if pv.Kind != config.ParamBool {
			return nil, fmt.Errorf("expected bool, got %s", paramKindLabel(pv.Kind))
		}
		return pv.Bool, nil
	case "int":
		if pv.Kind != config.ParamInt {
			return nil, fmt.Errorf("expected int, got %s", paramKindLabel(pv.Kind))
		}
		return pv.Int, nil
	case "uint":
		switch pv.Kind {
		case config.ParamUint:
			return pv.Uint, nil
		case config.ParamInt:
			if pv.Int < 0 {
				return nil, fmt.Errorf("expected uint, got negative int %d", pv.Int)
			}
			return uint64(pv.Int), nil
		default:
			return nil, fmt.Errorf("expected uint, got %s", paramKindLabel(pv.Kind))
		}
	case "double":
		if pv.Kind != config.ParamDouble {
			return nil, fmt.Errorf("expected double, got %s", paramKindLabel(pv.Kind))
		}
		return pv.Double, nil
	case "string":
		if pv.Kind != config.ParamString {
			return nil, fmt.Errorf("expected string, got %s", paramKindLabel(pv.Kind))
		}
		return pv.Str, nil
	case "dyn":
		return paramValueToDyn(pv)
	case "list":
		if pv.Kind != config.ParamList {
			return nil, fmt.Errorf("expected %s, got %s", t, paramKindLabel(pv.Kind))
		}
		out := make([]any, len(pv.List))
		for i, item := range pv.List {
			val, err := ParamValueToCEL(t.Args[0], item)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = val
		}
		return out, nil
	case "map":
		if t.Args[0].Name != "string" && t.Args[0].Name != "dyn" {
			return nil, fmt.Errorf("rule parameter type %s is unsupported in YAML (map keys in YAML parameters must be string or dyn)", t)
		}
		if pv.Kind != config.ParamMap {
			return nil, fmt.Errorf("expected %s, got %s", t, paramKindLabel(pv.Kind))
		}
		out := make(map[string]any, len(pv.Map))
		keys := make([]string, 0, len(pv.Map))
		for k := range pv.Map {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			val, err := ParamValueToCEL(t.Args[1], pv.Map[k])
			if err != nil {
				return nil, fmt.Errorf(".%s: %w", k, err)
			}
			out[k] = val
		}
		return out, nil
	default:
		return nil, fmt.Errorf("type %s cannot be instantiated as a YAML rule parameter", t)
	}
}

func paramValueToDyn(pv config.ParamValue) (any, error) {
	switch pv.Kind {
	case config.ParamBool:
		return pv.Bool, nil
	case config.ParamInt:
		return pv.Int, nil
	case config.ParamUint:
		return pv.Uint, nil
	case config.ParamDouble:
		return pv.Double, nil
	case config.ParamString:
		return pv.Str, nil
	case config.ParamList:
		out := make([]any, len(pv.List))
		for i, item := range pv.List {
			v, err := paramValueToDyn(item)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	case config.ParamMap:
		out := make(map[string]any, len(pv.Map))
		for k, v := range pv.Map {
			cv, err := paramValueToDyn(v)
			if err != nil {
				return nil, err
			}
			out[k] = cv
		}
		return out, nil
	default:
		return nil, errors.New("uninitialized parameter value")
	}
}

func paramKindLabel(k config.ParamKind) string {
	switch k {
	case config.ParamBool:
		return "bool"
	case config.ParamInt:
		return "int"
	case config.ParamUint:
		return "uint"
	case config.ParamDouble:
		return "double"
	case config.ParamString:
		return "string"
	case config.ParamList:
		return "list"
	case config.ParamMap:
		return "map"
	default:
		return "invalid"
	}
}

// Naming styles supported by `case(name, style)` (`REQ-rule-env1-vocabulary`).
const (
	StylePascal     = "pascal"
	StyleCamel      = "camel"
	StyleSnake      = "snake"
	StyleUpperSnake = "upper-snake"
)

// Words splits an identifier into constituent words across underscores/delimiters
// and camel/Pascal/acronym case boundaries (`REQ-rule-env1-vocabulary`).
func Words(name string) []string {
	words := []string{}
	var run []rune
	flush := func() {
		words = append(words, splitWordRun(run)...)
		run = run[:0]
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			run = append(run, r)
		} else if len(run) > 0 {
			flush()
		}
	}
	if len(run) > 0 {
		flush()
	}
	return words
}

func splitWordRun(run []rune) []string {
	mixed := false
	for _, r := range run {
		if unicode.IsLower(r) {
			mixed = true
			break
		}
	}
	var out []string
	start := 0
	for i := 1; i < len(run); i++ {
		prev, cur := run[i-1], run[i]
		boundary := unicode.IsLower(prev) && unicode.IsUpper(cur) ||
			unicode.IsUpper(prev) && unicode.IsUpper(cur) && hasLowerAfterDigits(run, i+1) ||
			mixed && unicode.IsDigit(prev) && unicode.IsUpper(cur)
		if boundary {
			out = append(out, string(run[start:i]))
			start = i
		}
	}
	return append(out, string(run[start:]))
}

func hasLowerAfterDigits(run []rune, idx int) bool {
	for idx < len(run) && unicode.IsDigit(run[idx]) {
		idx++
	}
	return idx < len(run) && unicode.IsLower(run[idx])
}

func acronym(word string) bool {
	letters := 0
	for _, r := range word {
		if !unicode.IsLetter(r) {
			continue
		}
		if !unicode.IsUpper(r) {
			return false
		}
		letters++
	}
	return letters >= 2
}

// Case formats `name` in `style` (`pascal`, `camel`, `snake`, or `upper-snake`).
func Case(name, style string) (string, bool) {
	switch style {
	case StylePascal, StyleCamel, StyleSnake, StyleUpperSnake:
	default:
		return "", false
	}
	words := Words(name)
	switch style {
	case StyleSnake:
		return strings.ToLower(strings.Join(words, "_")), true
	case StyleUpperSnake:
		return strings.ToUpper(strings.Join(words, "_")), true
	}
	var b strings.Builder
	for i, w := range words {
		switch {
		case i == 0 && style == StyleCamel:
			b.WriteString(strings.ToLower(w))
		case acronym(w):
			b.WriteString(w)
		default:
			r := []rune(w)
			b.WriteRune(unicode.ToUpper(r[0]))
			b.WriteString(strings.ToLower(string(r[1:])))
		}
	}
	return b.String(), true
}

// ByteSpan is a half-open `[Start, End)` byte range within a `.proto` source buffer.
type ByteSpan struct {
	Start int
	End   int
}

// ProtoLine describes the lexical comment/code structure of one source line in a `.proto` file.
// Shared between `internal/check` (`// pb:ignore` scanning) and `internal/migrate` (`// buf:lint:ignore` rewriting).
type ProtoLine struct {
	Start   int        // 0-based byte offset of line start
	End     int        // 0-based byte offset of line end (excluding `\r` and `\n`)
	Code    bool       // true when non-whitespace bytes appear outside comments
	First   int        // byte offset of first code byte; -1 when !Code
	Blank   bool       // true when neither Code nor any comment segment is present
	Comment int        // byte offset of `//` outside strings and block comments; -1 when none
	Blocks  []ByteSpan // `/* ... */` interior segments on this line
}

// HasAnyComment reports whether the line holds a `//` comment or lies inside a `/* ... */` block comment.
func (l ProtoLine) HasAnyComment() bool {
	return l.Comment >= 0 || len(l.Blocks) > 0
}

func (l *ProtoLine) markCode(i int) {
	if !l.Code {
		l.First = i
	}
	l.Code = true
}

// ScanProtoLines lexically scans `src` once via `protoc-go/token.NewLexer`, tracking string
// literals, multi-line `/* ... */` block comments, and `//` line comments (`REQ-rule-suppressions`, `REQ-mig-rules-and-comments`).
func ScanProtoLines(src []byte) []ProtoLine {
	if len(src) == 0 {
		return nil
	}
	lines := make([]ProtoLine, 0, bytes.Count(src, []byte{'\n'})+1)
	for start := 0; start < len(src); {
		end := bytes.IndexByte(src[start:], '\n')
		next := len(src)
		if end < 0 {
			end = len(src)
		} else {
			end += start
			next = end + 1
		}
		if end > start && src[end-1] == '\r' {
			end--
		}
		lines = append(lines, ProtoLine{Start: start, End: end, First: -1, Comment: -1})
		start = next
	}

	lineCursor := 0
	lineAt := func(off int) int {
		for lineCursor+1 < len(lines) && off >= lines[lineCursor+1].Start {
			lineCursor++
		}
		return lineCursor
	}

	recordTrivia := func(tr token.Trivia) {
		s, e := tr.Span.Start, tr.Span.End
		if s >= len(src) && len(lines) > 0 {
			return
		}
		switch tr.Kind {
		case token.TriviaWhitespace, token.TriviaNewline:
		case token.TriviaBOM:
			if e-s != 3 || src[s] != 0xEF || src[s+1] != 0xBB || src[s+2] != 0xBF {
				li := lineAt(s)
				lines[li].markCode(s)
			}
		case token.TriviaInvalidControl:
			li := lineAt(s)
			if s < lines[li].End {
				lines[li].markCode(s)
			}
		case token.TriviaLineComment:
			li := lineAt(s)
			if lines[li].Comment < 0 {
				lines[li].Comment = s
			}
		case token.TriviaBlockComment:
			startLine := lineAt(s)
			endLine := startLine
			if e > s {
				endLine = lineAt(min(e-1, len(src)-1))
			}
			bodyStart := min(s+2, e)
			bodyEnd := e
			if e-s >= 4 && src[e-2] == '*' && src[e-1] == '/' {
				bodyEnd = e - 2
			}
			for k := startLine; k <= endLine; k++ {
				ln := &lines[k]
				segStart := min(max(bodyStart, ln.Start), ln.End)
				segEnd := min(max(bodyEnd, ln.Start), ln.End)
				ln.Blocks = append(ln.Blocks, ByteSpan{Start: segStart, End: segEnd})
			}
		}
	}

	var bag diag.Bag
	lx := token.NewLexer(src, token.Options{Mode: token.ModeProto, Bag: &bag})
	for {
		tok := lx.Next()
		for _, tr := range tok.Leading {
			recordTrivia(tr)
		}
		if tok.Kind == token.KindEOF {
			break
		}
		li := lineAt(tok.Span.Start)
		lines[li].markCode(tok.Span.Start)
		for _, tr := range tok.Trailing {
			recordTrivia(tr)
		}
	}

	for i := range lines {
		lines[i].Blank = !lines[i].Code && !lines[i].HasAnyComment()
	}
	return lines
}

// parsePbIgnoreDirective parses a single comment line body (text after `//` or a line from
// `SourceCodeInfo`) for a `pb:ignore` suppression directive (`REQ-rule-suppressions`).
// Returns `(selector, true, nil)` for a valid directive, `("", true, err)` for a malformed
// `pb:ignore` directive (such as `pb:ignore:`, missing selector, comma-separated selectors, or
// invalid qualified syntax), and `("", false, nil)` for ordinary prose comments.
func parsePbIgnoreDirective(commentBody string) (selector string, isDirective bool, err error) {
	trimmed := strings.TrimSpace(commentBody)
	if trimmed == "" {
		return "", false, nil
	}
	fields := strings.Fields(trimmed)
	head := fields[0]
	if head != "pb:ignore" {
		if rest, ok := strings.CutPrefix(head, "pb:ignore"); ok && len(rest) > 0 {
			c := rest[0]
			isIdent := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
			if !isIdent {
				return "", true, fmt.Errorf("malformed directive %q (expected 'pb:ignore <RULE> [reason]')", head)
			}
		}
		return "", false, nil
	}
	if len(fields) < 2 {
		return "", true, errors.New("missing rule or tag selector after 'pb:ignore'")
	}
	sel := fields[1]
	if strings.Contains(sel, ",") {
		return "", true, fmt.Errorf("invalid selector %q (list one rule or tag per '// pb:ignore <RULE>' line)", sel)
	}
	if strings.Contains(sel, ":") {
		alias, target, _ := strings.Cut(sel, ":")
		if alias == "" || target == "" || strings.Contains(target, ":") {
			return "", true, fmt.Errorf("invalid qualified selector %q (expected '<alias>:<ID>' or '<alias>:<TAG>')", sel)
		}
	}
	return sel, true, nil
}

// StripPbIgnoreCommentText removes `pb:ignore` directive lines from a `SourceCodeInfo`
// leading or trailing comment string while leaving untouched comments verbatim.
func StripPbIgnoreCommentText(s string) string {
	if s == "" || !strings.Contains(s, "pb:ignore") {
		return s
	}
	hasTrailingNL := strings.HasSuffix(s, "\n")
	body := strings.TrimSuffix(s, "\n")
	rawLines := strings.Split(body, "\n")
	kept := make([]string, 0, len(rawLines))
	removed := false
	for _, line := range rawLines {
		if _, isDir, _ := parsePbIgnoreDirective(line); isDir {
			removed = true
			continue
		}
		kept = append(kept, line)
	}
	if !removed {
		return s
	}
	joined := strings.Join(kept, "\n")
	if strings.TrimSpace(joined) == "" {
		return ""
	}
	if hasTrailingNL {
		return joined + "\n"
	}
	return joined
}

// StripPbIgnoreDetached removes `pb:ignore` directive lines from each detached comment block,
// dropping blocks that become empty.
func StripPbIgnoreDetached(detached []string) []string {
	if len(detached) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(detached))
	for _, block := range detached {
		cleaned := StripPbIgnoreCommentText(block)
		if strings.TrimSpace(cleaned) != "" {
			out = append(out, cleaned)
		}
	}
	return out
}
