package migrate

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
	"github.com/goccy/go-yaml/token"
	"github.com/greatliontech/glob"
	"golang.org/x/mod/semver"
)

// Buf configuration filenames (`REQ-mig-invocation`, `REQ-mig-generation`).
const (
	BufFileName     = "buf.yaml"
	BufWorkFileName = "buf.work.yaml"
	BufGenFileName  = "buf.gen.yaml"
	BufLockFileName = "buf.lock"
	genTemplatePfx  = "buf.gen."
	genTemplateSfx  = ".yaml"
)

// ErrInvalidBuf classifies syntactic or schema errors in input Buf configuration files.
var ErrInvalidBuf = errors.New("invalid buf configuration")

// IsGenTemplate reports whether `name` is `buf.gen.<name>.yaml` with a non-empty `<name>`.
func IsGenTemplate(name string) bool {
	return strings.HasPrefix(name, genTemplatePfx) &&
		strings.HasSuffix(name, genTemplateSfx) &&
		len(name) > len(genTemplatePfx)+len(genTemplateSfx)
}

// GenTemplateJobName extracts `<name>` from `buf.gen.<name>.yaml`.
func GenTemplateJobName(name string) (string, bool) {
	if !IsGenTemplate(name) {
		return "", false
	}
	return name[len(genTemplatePfx) : len(name)-len(genTemplateSfx)], true
}

func isBufV1Family(version string) bool {
	return version == "v1" || version == "v1beta1"
}

// BufSection models a `lint` or `breaking` block in `buf.yaml`.
type BufSection struct {
	Use        []string
	Except     []string
	Ignore     []string
	IgnoreOnly map[string][]string
	Options    map[string]string
}

// BufModule models one module entry in `buf.yaml`.
type BufModule struct {
	Path        string
	SpelledPath string
	Name        string
	Lint        *BufSection
	Breaking    *BufSection
	Excludes    []string
	Includes    []string
	FromKey     string // optional override key (e.g. "buf.yaml build.roots[0]" in v1beta1)
}

// BufFile models a parsed `buf.yaml` (`v1beta1`, `v1`, or `v2`).
type BufFile struct {
	Version    string
	Modules    []BufModule
	SharedName string // set only when v1beta1 declares both `name` and >1 `build.roots`
	Deps       []string
	Lint       *BufSection
	Breaking   *BufSection
	Unmodeled  []string
}

// BufWork models a parsed `buf.work.yaml` (`v1beta1` or `v1`).
type BufWork struct {
	Version     string
	Directories []string
	Unmodeled   []string
}

// BufPlugin models one `plugins` entry in `buf.gen.yaml` or `buf.gen.<name>.yaml`.
type BufPlugin struct {
	Remote         string
	Local          []string
	ProtocBuiltin  string
	Out            string
	Opt            string
	IncludeImports bool
	IncludeWKT     bool
	Unmodeled      []string
}

// BufInput models one `v2` `inputs` entry in `buf.gen.yaml`.
type BufInput struct {
	Kind         string
	Value        string
	Paths        []string
	ExcludePaths []string
	Unmodeled    []string
}

// BufOverride models one declarative `managed.override` entry.
type BufOverride struct {
	FileOption  string
	FieldOption string
	Value       string
	Module      string
	Path        string
	Field       string
}

// BufForm models a `v1`/`v1beta1` managed-mode option form (`go_package_prefix`, `optimize_for`, etc.).
type BufForm struct {
	Option   string
	Default  string
	Except   []string
	Override map[string]string
}

// BufDisable models a `v2` `managed.disable` entry.
type BufDisable struct {
	FileOption  string
	FieldOption string
	Module      string
	Path        string
	Field       string
	Spelled     string
}

// BufManaged models `managed` mode in `buf.gen.yaml`.
type BufManaged struct {
	Enabled   bool
	Overrides []BufOverride
	Disables  []BufDisable
	Forms     []BufForm
}

// BufGen models a parsed `buf.gen.yaml` or `buf.gen.<name>.yaml`.
type BufGen struct {
	Version   string
	Plugins   []BufPlugin
	Managed   *BufManaged
	Inputs    []BufInput
	Clean     bool
	Unmodeled []string
}

// BufLockDep models one `deps` entry in `buf.lock`.
type BufLockDep struct {
	Name   string
	Commit string
	Digest string
}

// BufLock models a parsed `buf.lock` (`v1beta1`, `v1`, or `v2`).
type BufLock struct {
	Version   string
	Deps      []BufLockDep
	Unmodeled []string
}

// cleanRelUnder validates a Buf relative directory/file path so it stays clean and inside its anchor root.
func cleanRelUnder(spelled, anchorNoun string) (string, error) {
	if spelled == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.ContainsRune(spelled, '\\') {
		return "", fmt.Errorf("path %q must use '/' separators", spelled)
	}
	if strings.HasPrefix(spelled, "/") {
		return "", fmt.Errorf("path %q must be relative to %s", spelled, anchorNoun)
	}
	for _, r := range spelled {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("path %q contains control characters", spelled)
		}
	}
	c := path.Clean(spelled)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q escapes %s", spelled, anchorNoun)
	}
	return c, nil
}

func pathContains(outer, inner string) bool {
	if outer == "." {
		return inner != "." && inner != ".." && !strings.HasPrefix(inner, "../")
	}
	return strings.HasPrefix(inner, outer+"/")
}

// bufSubpathGlob converts a clean module-relative Buf path (directory prefix or `.proto` file)
// into a `pb` glob pattern: `"."` -> `"**"`, `<file>.proto` -> `glob.Quote(<file>.proto)`,
// and `<dir>` -> `glob.Quote(<dir>) + "/**"`.
func bufSubpathGlob(cleanRel string) string {
	if cleanRel == "." {
		return "**"
	}
	if strings.HasSuffix(cleanRel, ".proto") && len(cleanRel) > len(".proto") {
		return glob.Quote(cleanRel)
	}
	return glob.Quote(cleanRel) + "/**"
}

type bufField struct {
	Name     string
	Required bool
	Read     func(ast.Node) error
}

type bufReader struct {
	file      string
	version   string
	unmodeled []string
}

func openBufDoc(data []byte, file string, allowedVersions ...string) (*bufReader, *ast.MappingNode, error) {
	if !utf8.Valid(data) {
		return nil, nil, fmt.Errorf("%w: %s: input is not valid UTF-8", ErrInvalidBuf, file)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, nil, fmt.Errorf("%w: %s: input contains NUL byte", ErrInvalidBuf, file)
	}
	parsed, err := parser.ParseBytes(data, 0, parser.AllowDuplicateMapKey())
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s: %v", ErrInvalidBuf, file, err)
	}
	if len(parsed.Docs) != 1 || parsed.Docs[0].Body == nil {
		return nil, nil, fmt.Errorf("%w: %s: expected a single non-empty YAML document", ErrInvalidBuf, file)
	}
	body := parsed.Docs[0].Body
	if err := checkBufAST(body); err != nil {
		return nil, nil, fmt.Errorf("%w: %s: %v", ErrInvalidBuf, file, err)
	}
	m, ok := body.(*ast.MappingNode)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s: top-level YAML node must be a mapping", ErrInvalidBuf, file)
	}
	r := &bufReader{file: file}
	for _, kv := range m.Values {
		if kv.Key.(*ast.StringNode).Value == "version" {
			v, ok := bufLineScalar(kv.Value)
			if !ok {
				return nil, nil, fmt.Errorf("%w: %s: version must be a single-line string", ErrInvalidBuf, file)
			}
			r.version = v
		}
	}
	if r.version == "" {
		return nil, nil, fmt.Errorf("%w: %s: missing required version (%s)", ErrInvalidBuf, file, strings.Join(allowedVersions, ", "))
	}
	if !slices.Contains(allowedVersions, r.version) {
		return nil, nil, fmt.Errorf("%w: %s: unsupported version %q (want %s)", ErrInvalidBuf, file, r.version, strings.Join(allowedVersions, ", "))
	}
	return r, m, nil
}

func checkBufAST(node ast.Node) error {
	switch n := node.(type) {
	case nil, *ast.NullNode:
		return nil
	case *ast.MergeKeyNode:
		return errors.New("merge keys (<<) are forbidden")
	case *ast.AnchorNode:
		return errors.New("anchors (&) are forbidden")
	case *ast.AliasNode:
		return errors.New("aliases (*) are forbidden")
	case *ast.TagNode:
		return errors.New("explicit tags (!) are forbidden")
	case *ast.MappingNode:
		seen := make(map[string]bool, len(n.Values))
		for _, kv := range n.Values {
			if err := checkBufAST(kv.Key); err != nil {
				return err
			}
			ks, ok := kv.Key.(*ast.StringNode)
			if !ok {
				return errors.New("mapping keys must be strings")
			}
			if ks.GetToken() != nil && isUnquotedNullToken(ks.GetToken()) {
				return fmt.Errorf("unquoted null mapping key %q is forbidden", ks.Value)
			}
			if strings.IndexByte(ks.Value, 0) >= 0 {
				return errors.New("mapping key contains NUL byte")
			}
			if seen[ks.Value] {
				return fmt.Errorf("duplicate mapping key %q", ks.Value)
			}
			seen[ks.Value] = true
			if err := checkBufAST(kv.Value); err != nil {
				return err
			}
		}
	case *ast.SequenceNode:
		for _, item := range n.Values {
			if err := checkBufAST(item); err != nil {
				return err
			}
		}
	case *ast.StringNode:
		if strings.IndexByte(n.Value, 0) >= 0 {
			return errors.New("string contains NUL byte")
		}
	case *ast.LiteralNode:
		if n.Value != nil && strings.IndexByte(n.Value.Value, 0) >= 0 {
			return errors.New("block scalar contains NUL byte")
		}
	}
	return nil
}

func isUnquotedNullToken(tok *token.Token) bool {
	if tok.Type == token.DoubleQuoteType || tok.Type == token.SingleQuoteType {
		return false
	}
	switch tok.Value {
	case "null", "Null", "NULL", "~":
		return true
	}
	return false
}

func isBufNullNode(n ast.Node) bool {
	if n == nil {
		return true
	}
	if _, ok := n.(*ast.NullNode); ok {
		return true
	}
	if sn, ok := n.(*ast.StringNode); ok && sn.GetToken() != nil && isUnquotedNullToken(sn.GetToken()) {
		return true
	}
	return false
}

func bufStringScalar(n ast.Node) (string, bool) {
	if isBufNullNode(n) {
		return "", false
	}
	switch v := n.(type) {
	case *ast.StringNode:
		return v.Value, true
	case *ast.LiteralNode:
		return v.Value.Value, true
	}
	return "", false
}

func bufAnyScalar(n ast.Node) (string, bool) {
	if s, ok := bufStringScalar(n); ok {
		return s, true
	}
	switch n.(type) {
	case *ast.IntegerNode, *ast.FloatNode, *ast.BoolNode, *ast.InfinityNode, *ast.NanNode:
		return n.GetToken().Value, true
	}
	return "", false
}

func bufLineScalar(n ast.Node) (string, bool) {
	s, ok := bufStringScalar(n)
	if !ok {
		return "", false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	return s, true
}

func bufBoolScalar(n ast.Node, where string) (string, error) {
	v, ok := bufAnyScalar(n)
	if !ok {
		return "", fmt.Errorf("%w: %s must be true or false", ErrInvalidBuf, where)
	}
	if tok := n.GetToken(); tok == nil || tok.Type == token.SingleQuoteType || tok.Type == token.DoubleQuoteType {
		return "", fmt.Errorf("%w: %s must be unquoted true or false", ErrInvalidBuf, where)
	}
	switch v {
	case "true", "True", "TRUE":
		return "true", nil
	case "false", "False", "FALSE":
		return "false", nil
	default:
		return "", fmt.Errorf("%w: %s must be true or false", ErrInvalidBuf, where)
	}
}

func (r *bufReader) named(err error) error {
	if err == nil || r == nil {
		return err
	}
	msg := strings.TrimPrefix(err.Error(), ErrInvalidBuf.Error()+": ")
	return fmt.Errorf("%w: %s: %s", ErrInvalidBuf, r.file, msg)
}

func (r *bufReader) walk(n ast.Node, where string, fields ...bufField) error {
	mp, ok := n.(*ast.MappingNode)
	if !ok {
		target := where
		if target == "" {
			target = "document"
		}
		return fmt.Errorf("%w: %s must be a mapping", ErrInvalidBuf, target)
	}
	byName := make(map[string]bufField, len(fields))
	for _, f := range fields {
		byName[f.Name] = f
	}
	seen := make(map[string]bool, len(mp.Values))
	for _, kv := range mp.Values {
		k := kv.Key.(*ast.StringNode).Value
		seen[k] = true
		f, modeled := byName[k]
		if !modeled {
			if !isBufNullNode(kv.Value) {
				p := k
				if where != "" {
					p = where + "." + k
				}
				r.unmodeled = append(r.unmodeled, p)
			}
			continue
		}
		if isBufNullNode(kv.Value) {
			if f.Required {
				p := k
				if where != "" {
					p = where + "." + k
				}
				return fmt.Errorf("%w: %s must not be null", ErrInvalidBuf, p)
			}
			continue
		}
		if f.Read != nil {
			if err := f.Read(kv.Value); err != nil {
				return err
			}
		}
	}
	for _, f := range fields {
		if f.Required && !seen[f.Name] {
			p := f.Name
			if where != "" {
				p = where + "." + f.Name
			}
			return fmt.Errorf("%w: missing required key %s", ErrInvalidBuf, p)
		}
	}
	return nil
}

func (r *bufReader) line(n ast.Node, where string, into *string) error {
	s, ok := bufLineScalar(n)
	if !ok {
		return fmt.Errorf("%w: %s must be a single-line string", ErrInvalidBuf, where)
	}
	*into = s
	return nil
}

func (r *bufReader) flag(n ast.Node, where string, into *bool) error {
	v, err := bufBoolScalar(n, where)
	if err != nil {
		return err
	}
	*into = v == "true"
	return nil
}

func (r *bufReader) strings(n ast.Node, where string, into *[]string) error {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return fmt.Errorf("%w: %s must be a list", ErrInvalidBuf, where)
	}
	out := make([]string, 0, len(seq.Values))
	for i, item := range seq.Values {
		s, ok := bufLineScalar(item)
		if !ok {
			return fmt.Errorf("%w: %s[%d] must be a single-line string", ErrInvalidBuf, where, i)
		}
		out = append(out, s)
	}
	*into = out
	return nil
}

func walkSequence(n ast.Node, where string, fn func(i int, item ast.Node) error) error {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return fmt.Errorf("%w: %s must be a list", ErrInvalidBuf, where)
	}
	for i, item := range seq.Values {
		if err := fn(i, item); err != nil {
			return err
		}
	}
	return nil
}

var (
	lintOptionKeys = map[string][]string{
		"v1beta1": {"enum_zero_value_suffix", "rpc_allow_same_request_response", "rpc_allow_google_protobuf_empty_requests", "rpc_allow_google_protobuf_empty_responses", "service_suffix", "allow_comment_ignores"},
		"v1":      {"enum_zero_value_suffix", "rpc_allow_same_request_response", "rpc_allow_google_protobuf_empty_requests", "rpc_allow_google_protobuf_empty_responses", "service_suffix", "allow_comment_ignores"},
		"v2":      {"enum_zero_value_suffix", "rpc_allow_same_request_response", "rpc_allow_google_protobuf_empty_requests", "rpc_allow_google_protobuf_empty_responses", "service_suffix", "disallow_comment_ignores"},
	}
	breakingOptionKeys = map[string][]string{
		"v1beta1": {"ignore_unstable_packages"},
		"v1":      {"ignore_unstable_packages"},
		"v2":      {"ignore_unstable_packages"},
	}
)

func (r *bufReader) section(n ast.Node, where string, into **BufSection, optionNames []string) error {
	s := &BufSection{}
	fields := []bufField{
		{Name: "use", Read: func(v ast.Node) error { return r.strings(v, where+".use", &s.Use) }},
		{Name: "except", Read: func(v ast.Node) error { return r.strings(v, where+".except", &s.Except) }},
		{Name: "ignore", Read: func(v ast.Node) error { return r.strings(v, where+".ignore", &s.Ignore) }},
		{Name: "ignore_only", Read: func(v ast.Node) error {
			mp, ok := v.(*ast.MappingNode)
			if !ok {
				return fmt.Errorf("%w: %s.ignore_only must be a mapping", ErrInvalidBuf, where)
			}
			s.IgnoreOnly = make(map[string][]string, len(mp.Values))
			for _, kv := range mp.Values {
				id := kv.Key.(*ast.StringNode).Value
				var paths []string
				if isBufNullNode(kv.Value) {
					s.IgnoreOnly[id] = nil
					continue
				}
				if err := r.strings(kv.Value, where+".ignore_only."+id, &paths); err != nil {
					return err
				}
				s.IgnoreOnly[id] = paths
			}
			return nil
		}},
	}
	for _, opt := range optionNames {
		name := opt
		fields = append(fields, bufField{Name: name, Read: func(v ast.Node) error {
			val, ok := bufAnyScalar(v)
			if !ok {
				return fmt.Errorf("%w: %s.%s must be a scalar", ErrInvalidBuf, where, name)
			}
			if s.Options == nil {
				s.Options = make(map[string]string)
			}
			s.Options[name] = val
			return nil
		}})
	}
	if err := r.walk(n, where, fields...); err != nil {
		return err
	}
	*into = s
	return nil
}

func checkBufDirectories(entries []string, noun, twice, root string, forbidNesting bool) error {
	spelled := make(map[string]string, len(entries))
	for _, d := range entries {
		c, err := cleanRelUnder(d, root)
		if err != nil {
			return fmt.Errorf("%w: %s %q: %v", ErrInvalidBuf, noun, d, err)
		}
		if _, dup := spelled[c]; dup {
			return fmt.Errorf("%w: %s %q %s", ErrInvalidBuf, noun, d, twice)
		}
		if forbidNesting {
			if c == "." {
				return fmt.Errorf("%w: %s %q cannot be the workspace directory itself", ErrInvalidBuf, noun, d)
			}
			for other, prior := range spelled {
				if pathContains(other, c) {
					return fmt.Errorf("%w: %s %q contains %s %q", ErrInvalidBuf, noun, prior, noun, d)
				}
				if pathContains(c, other) {
					return fmt.Errorf("%w: %s %q contains %s %q", ErrInvalidBuf, noun, d, noun, prior)
				}
			}
		}
		spelled[c] = d
	}
	return nil
}

// ParseBufFile parses `buf.yaml` (`v1beta1`, `v1`, or `v2`) (`REQ-mig-invocation`).
func ParseBufFile(data []byte) (*BufFile, error) {
	r, m, err := openBufDoc(data, BufFileName, "v1beta1", "v1", "v2")
	if err != nil {
		return nil, err
	}
	f := &BufFile{Version: r.version}
	fields := []bufField{
		{Name: "version"},
		{Name: "deps", Read: func(n ast.Node) error { return r.strings(n, "deps", &f.Deps) }},
		{Name: "lint", Read: func(n ast.Node) error { return r.section(n, "lint", &f.Lint, lintOptionKeys[r.version]) }},
		{Name: "breaking", Read: func(n ast.Node) error { return r.section(n, "breaking", &f.Breaking, breakingOptionKeys[r.version]) }},
	}

	if isBufV1Family(r.version) {
		one := BufModule{Path: ".", SpelledPath: "."}
		var v1beta1Roots []string
		fields = append(fields,
			bufField{Name: "name", Read: func(n ast.Node) error { return r.line(n, "name", &one.Name) }},
			bufField{Name: "build", Read: func(n ast.Node) error {
				buildFields := []bufField{
					{Name: "excludes", Read: func(v ast.Node) error { return r.strings(v, "build.excludes", &one.Excludes) }},
				}
				if r.version == "v1beta1" {
					buildFields = append(buildFields, bufField{
						Name: "roots",
						Read: func(v ast.Node) error { return r.strings(v, "build.roots", &v1beta1Roots) },
					})
				}
				return r.walk(n, "build", buildFields...)
			}},
		)
		if err := r.walk(m, "", fields...); err != nil {
			return nil, r.named(err)
		}
		if r.version == "v1beta1" && len(v1beta1Roots) > 0 {
			if err := checkBufDirectories(v1beta1Roots, "build.roots entry", "is listed more than once", "the configuration's directory", false); err != nil {
				return nil, r.named(err)
			}
			if len(v1beta1Roots) == 1 {
				one.Path = v1beta1Roots[0]
				one.SpelledPath = v1beta1Roots[0]
				one.FromKey = "buf.yaml build.roots[0]"
				f.Modules = []BufModule{one}
			} else {
				f.SharedName = one.Name
				for i, rt := range v1beta1Roots {
					f.Modules = append(f.Modules, BufModule{
						Path:        rt,
						SpelledPath: rt,
						Excludes:    slices.Clone(one.Excludes),
						FromKey:     fmt.Sprintf("buf.yaml build.roots[%d]", i),
					})
				}
			}
		} else {
			f.Modules = []BufModule{one}
		}
	} else {
		var v2TopName string
		sawModules := false
		fields = append(fields,
			bufField{Name: "name", Read: func(n ast.Node) error { return r.line(n, "name", &v2TopName) }},
			bufField{Name: "modules", Read: func(n ast.Node) error {
				sawModules = true
				return walkSequence(n, "modules", func(i int, item ast.Node) error {
					where := fmt.Sprintf("modules[%d]", i)
					var mod BufModule
					err := r.walk(item, where,
						bufField{Name: "path", Required: true, Read: func(v ast.Node) error { return r.line(v, where+".path", &mod.Path) }},
						bufField{Name: "name", Read: func(v ast.Node) error { return r.line(v, where+".name", &mod.Name) }},
						bufField{Name: "excludes", Read: func(v ast.Node) error { return r.strings(v, where+".excludes", &mod.Excludes) }},
						bufField{Name: "includes", Read: func(v ast.Node) error { return r.strings(v, where+".includes", &mod.Includes) }},
						bufField{Name: "lint", Read: func(v ast.Node) error { return r.section(v, where+".lint", &mod.Lint, lintOptionKeys[r.version]) }},
						bufField{Name: "breaking", Read: func(v ast.Node) error {
							return r.section(v, where+".breaking", &mod.Breaking, breakingOptionKeys[r.version])
						}},
					)
					if err != nil {
						return err
					}
					mod.SpelledPath = mod.Path
					for _, prior := range f.Modules {
						if mod.Name != "" && prior.Name == mod.Name {
							return fmt.Errorf("%w: %s: module name %q declared twice", ErrInvalidBuf, where, mod.Name)
						}
					}
					f.Modules = append(f.Modules, mod)
					return nil
				})
			}},
		)
		if err := r.walk(m, "", fields...); err != nil {
			return nil, r.named(err)
		}
		if v2TopName != "" && sawModules {
			return nil, r.named(fmt.Errorf("%w: top-level name cannot be combined with modules in v2", ErrInvalidBuf))
		}
		if len(f.Modules) == 0 {
			f.Modules = []BufModule{{Path: ".", SpelledPath: ".", Name: v2TopName, FromKey: BufFileName}}
		}
		dirs := make([]string, len(f.Modules))
		for i, mod := range f.Modules {
			dirs[i] = mod.Path
		}
		if err := checkBufDirectories(dirs, "module directory", "seen more than once", "the configuration's directory", false); err != nil {
			return nil, r.named(err)
		}
	}

	seenDeps := make(map[string]bool, len(f.Deps))
	for _, d := range f.Deps {
		name, _, _ := strings.Cut(d, ":")
		if seenDeps[name] {
			return nil, r.named(fmt.Errorf("%w: dependency %q declared twice", ErrInvalidBuf, name))
		}
		seenDeps[name] = true
	}
	f.Unmodeled = r.unmodeled
	return f, nil
}

// ParseBufWork parses `buf.work.yaml` (`v1beta1` or `v1`) (`REQ-mig-invocation`).
func ParseBufWork(data []byte) (*BufWork, error) {
	r, m, err := openBufDoc(data, BufWorkFileName, "v1beta1", "v1")
	if err != nil {
		return nil, err
	}
	w := &BufWork{Version: r.version}
	err = r.walk(m, "",
		bufField{Name: "version"},
		bufField{Name: "directories", Required: true, Read: func(n ast.Node) error {
			return r.strings(n, "directories", &w.Directories)
		}},
	)
	if err != nil {
		return nil, r.named(err)
	}
	if len(w.Directories) == 0 {
		return nil, r.named(fmt.Errorf("%w: directories must not be empty", ErrInvalidBuf))
	}
	if err := checkBufDirectories(w.Directories, "directory", "is listed more than once", "the workspace directory", true); err != nil {
		return nil, r.named(err)
	}
	w.Unmodeled = r.unmodeled
	return w, nil
}

// ParseBufLock parses `buf.lock` (`v1beta1`, `v1`, or `v2`) (`REQ-mig-deps`).
func ParseBufLock(data []byte) (*BufLock, error) {
	r, m, err := openBufDoc(data, BufLockFileName, "v1beta1", "v1", "v2")
	if err != nil {
		return nil, err
	}
	l := &BufLock{Version: r.version}
	err = r.walk(m, "",
		bufField{Name: "version"},
		bufField{Name: "deps", Read: func(n ast.Node) error {
			return walkSequence(n, "deps", func(i int, item ast.Node) error {
				where := fmt.Sprintf("deps[%d]", i)
				var d BufLockDep
				var remote, owner, repository string
				fields := []bufField{
					{Name: "commit", Read: func(v ast.Node) error { return r.line(v, where+".commit", &d.Commit) }},
					{Name: "digest", Read: func(v ast.Node) error { return r.line(v, where+".digest", &d.Digest) }},
				}
				if r.version == "v2" {
					fields = append(fields, bufField{Name: "name", Required: true, Read: func(v ast.Node) error { return r.line(v, where+".name", &d.Name) }})
				} else {
					fields = append(fields,
						bufField{Name: "remote", Required: true, Read: func(v ast.Node) error { return r.line(v, where+".remote", &remote) }},
						bufField{Name: "owner", Required: true, Read: func(v ast.Node) error { return r.line(v, where+".owner", &owner) }},
						bufField{Name: "repository", Required: true, Read: func(v ast.Node) error { return r.line(v, where+".repository", &repository) }},
					)
				}
				if err := r.walk(item, where, fields...); err != nil {
					return err
				}
				if isBufV1Family(r.version) {
					d.Name = remote + "/" + owner + "/" + repository
				}
				l.Deps = append(l.Deps, d)
				return nil
			})
		}},
	)
	if err != nil {
		return nil, r.named(err)
	}
	l.Unmodeled = r.unmodeled
	return l, nil
}

// ParseBufGen parses `buf.gen.yaml` or `buf.gen.<name>.yaml` (`v1beta1`, `v1`, or `v2`) (`REQ-mig-generation`).
func ParseBufGen(data []byte) (*BufGen, error) {
	return ParseBufGenNamed(data, BufGenFileName)
}

// ParseBufGenNamed parses a Buf generation template naming `fileName` in diagnostics.
func ParseBufGenNamed(data []byte, fileName string) (*BufGen, error) {
	r, m, err := openBufDoc(data, fileName, "v1beta1", "v1", "v2")
	if err != nil {
		return nil, err
	}
	g := &BufGen{Version: r.version}
	fields := []bufField{
		{Name: "version"},
		{Name: "plugins", Read: func(n ast.Node) error {
			return walkSequence(n, "plugins", func(i int, item ast.Node) error {
				p, pErr := r.readPlugin(item, fmt.Sprintf("plugins[%d]", i))
				if pErr != nil {
					return pErr
				}
				g.Plugins = append(g.Plugins, p)
				return nil
			})
		}},
		{Name: "managed", Read: func(n ast.Node) error {
			mg, mErr := r.readManaged(n, "managed")
			g.Managed = mg
			return mErr
		}},
	}
	if r.version == "v2" {
		fields = append(fields,
			bufField{Name: "inputs", Read: func(n ast.Node) error {
				g.Inputs = []BufInput{}
				return walkSequence(n, "inputs", func(i int, item ast.Node) error {
					in, iErr := r.readInput(item, fmt.Sprintf("inputs[%d]", i))
					if iErr != nil {
						return iErr
					}
					g.Inputs = append(g.Inputs, in)
					return nil
				})
			}},
			bufField{Name: "clean", Read: func(n ast.Node) error { return r.flag(n, "clean", &g.Clean) }},
		)
	}
	if err := r.walk(m, "", fields...); err != nil {
		return nil, r.named(err)
	}
	g.Unmodeled = r.unmodeled
	return g, nil
}

var (
	bufInputKinds  = []string{"directory", "module", "git_repo", "tarball", "zip_archive", "proto_file", "binary_image", "json_image", "txt_image", "yaml_image"}
	protocBuiltins = map[string]bool{"cpp": true, "csharp": true, "java": true, "js": true, "objc": true, "php": true, "python": true, "pyi": true, "ruby": true, "kotlin": true, "rust": true}
	bufFileOptions = map[string]bool{
		"java_package": true, "java_package_prefix": true, "java_package_suffix": true,
		"java_outer_classname": true, "java_multiple_files": true, "java_string_check_utf8": true,
		"optimize_for": true, "go_package": true, "go_package_prefix": true,
		"cc_enable_arenas": true, "objc_class_prefix": true,
		"csharp_namespace": true, "csharp_namespace_prefix": true,
		"php_namespace": true, "php_metadata_namespace": true, "php_metadata_namespace_suffix": true,
		"ruby_package": true, "ruby_package_suffix": true, "swift_prefix": true,
	}
	bufFieldOptions = map[string]bool{"jstype": true}
	v1BoolOptions   = []string{"cc_enable_arenas", "java_multiple_files", "java_string_check_utf8"}
	v1ManagedForms  = []struct {
		key     string
		scalar  bool
		defined bool
	}{
		{"java_package_prefix", true, true},
		{"optimize_for", true, true},
		{"go_package_prefix", false, true},
		{"objc_class_prefix", false, true},
		{"swift_prefix", false, true},
		{"csharp_namespace", false, false},
		{"ruby_package", false, false},
	}
	pluginForbiddenKeys = map[string][]string{
		"v1 remote":  {"path", "strategy", "protoc_path"},
		"v2 remote":  {"strategy", "protoc_path"},
		"v2 local":   {"revision", "protoc_path"},
		"v2 builtin": {"revision"},
	}
)

func (r *bufReader) readInput(n ast.Node, where string) (BufInput, error) {
	var in BufInput
	forms := 0
	fields := []bufField{
		{Name: "paths", Read: func(v ast.Node) error { return r.strings(v, where+".paths", &in.Paths) }},
		{Name: "exclude_paths", Read: func(v ast.Node) error { return r.strings(v, where+".exclude_paths", &in.ExcludePaths) }},
	}
	for _, k := range bufInputKinds {
		kindName := k
		fields = append(fields, bufField{Name: kindName, Read: func(v ast.Node) error {
			forms++
			in.Kind = kindName
			return r.line(v, where+"."+kindName, &in.Value)
		}})
	}
	before := len(r.unmodeled)
	if err := r.walk(n, where, fields...); err != nil {
		return in, err
	}
	if forms != 1 {
		return in, fmt.Errorf("%w: %s names %d input kinds, expected 1", ErrInvalidBuf, where, forms)
	}
	if in.Value == "" {
		return in, fmt.Errorf("%w: %s.%s must not be empty", ErrInvalidBuf, where, in.Kind)
	}
	in.Unmodeled = append([]string(nil), r.unmodeled[before:]...)
	r.unmodeled = r.unmodeled[:before]
	return in, nil
}

func isV2RemoteRef(s string) bool {
	name := s
	if colon := strings.LastIndexByte(s, ':'); colon > strings.LastIndexByte(s, '/') {
		name = s[:colon]
		if !semver.IsValid(s[colon+1:]) {
			return false
		}
	}
	parts := strings.Split(name, "/")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return false
		}
	}
	return !strings.Contains(parts[2], ":")
}

func isV1PluginRef(s string) bool {
	name, version, cut := strings.Cut(s, ":")
	if cut && version == "" {
		return false
	}
	parts := strings.Split(name, "/")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return false
		}
	}
	return true
}

func (r *bufReader) readPlugin(n ast.Node, where string) (BufPlugin, error) {
	var p BufPlugin
	var opts, cmdPath []string
	before := len(r.unmodeled)
	forms := 0
	var short, namingKey string
	present := make(map[string]bool)

	naming := func(k string, into *string) bufField {
		return bufField{Name: k, Read: func(v ast.Node) error {
			if err := r.line(v, where+"."+k, into); err != nil {
				return err
			}
			if *into == "" {
				return fmt.Errorf("%w: %s.%s names no plugin", ErrInvalidBuf, where, k)
			}
			forms++
			namingKey = k
			return nil
		}}
	}
	noted := func(k string) bufField {
		return bufField{Name: k, Read: func(ast.Node) error {
			present[k] = true
			r.unmodeled = append(r.unmodeled, where+"."+k)
			return nil
		}}
	}
	command := func(k string, into *[]string) bufField {
		return bufField{Name: k, Read: func(v ast.Node) error {
			present[k] = true
			if s, ok := bufLineScalar(v); ok {
				*into = []string{s}
			} else if err := r.strings(v, where+"."+k, into); err != nil {
				return err
			}
			if len(*into) == 0 || (*into)[0] == "" {
				return fmt.Errorf("%w: %s.%s names no command", ErrInvalidBuf, where, k)
			}
			return nil
		}}
	}

	fields := []bufField{
		{Name: "out", Read: func(v ast.Node) error { return r.line(v, where+".out", &p.Out) }},
		{Name: "opt", Read: func(v ast.Node) error {
			if s, ok := bufLineScalar(v); ok {
				opts = []string{s}
				return nil
			}
			return walkSequence(v, where+".opt", func(i int, item ast.Node) error {
				s, ok := bufLineScalar(item)
				if !ok {
					return fmt.Errorf("%w: %s.opt[%d] must be a single-line string", ErrInvalidBuf, where, i)
				}
				opts = append(opts, s)
				return nil
			})
		}},
		noted("strategy"),
		noted("revision"),
		noted("protoc_path"),
	}
	if r.version == "v2" {
		fields = append(fields,
			naming("remote", &p.Remote),
			naming("protoc_builtin", &p.ProtocBuiltin),
			bufField{Name: "local", Read: func(v ast.Node) error {
				forms++
				return command("local", &p.Local).Read(v)
			}},
			bufField{Name: "include_imports", Read: func(v ast.Node) error { return r.flag(v, where+".include_imports", &p.IncludeImports) }},
			bufField{Name: "include_wkt", Read: func(v ast.Node) error { return r.flag(v, where+".include_wkt", &p.IncludeWKT) }},
		)
	} else {
		fields = append(fields, naming("plugin", &short), naming("name", &short), command("path", &cmdPath))
	}

	if err := r.walk(n, where, fields...); err != nil {
		return p, err
	}
	if p.IncludeWKT && !p.IncludeImports {
		return p, fmt.Errorf("%w: %s: cannot include well-known types without include_imports", ErrInvalidBuf, where)
	}
	vFamily := "v1"
	if r.version == "v2" {
		vFamily = "v2"
	}
	if forms == 0 && vFamily == "v1" && slices.Contains(r.unmodeled[before:], where+".remote") {
		for _, k := range pluginForbiddenKeys["v1 remote"] {
			if present[k] {
				return p, fmt.Errorf("%w: %s: a remote plugin cannot specify %s", ErrInvalidBuf, where, k)
			}
		}
		if p.Out == "" {
			return p, fmt.Errorf("%w: %s is missing out", ErrInvalidBuf, where)
		}
		p.Opt = strings.Join(opts, ",")
		p.Unmodeled = append([]string(nil), r.unmodeled[before:]...)
		r.unmodeled = r.unmodeled[:before]
		return p, nil
	}
	if forms != 1 {
		return p, fmt.Errorf("%w: %s names %d plugin forms, expected 1", ErrInvalidBuf, where, forms)
	}

	var form string
	switch {
	case vFamily == "v2" && p.Remote != "":
		if !isV2RemoteRef(p.Remote) {
			return p, fmt.Errorf("%w: %s.remote %q is not a valid plugin reference", ErrInvalidBuf, where, p.Remote)
		}
		form = "remote"
	case vFamily == "v2" && p.Local != nil:
		form = "local"
	case vFamily == "v2":
		form = "builtin"
	case isV1PluginRef(short):
		if namingKey == "name" {
			return p, fmt.Errorf("%w: %s: name %q is a remote plugin reference, not a local plugin name", ErrInvalidBuf, where, short)
		}
		p.Remote, form = short, "remote"
	case present["path"]:
		p.Local, form = cmdPath, "local"
	case present["protoc_path"] || protocBuiltins[short]:
		p.ProtocBuiltin, form = short, "builtin"
	default:
		p.Local, form = []string{"protoc-gen-" + short}, "local"
	}

	for _, k := range pluginForbiddenKeys[vFamily+" "+form] {
		if present[k] {
			return p, fmt.Errorf("%w: %s: a %s plugin cannot specify %s", ErrInvalidBuf, where, form, k)
		}
	}
	if p.Out == "" {
		return p, fmt.Errorf("%w: %s is missing out", ErrInvalidBuf, where)
	}
	p.Opt = strings.Join(opts, ",")
	p.Unmodeled = append([]string(nil), r.unmodeled[before:]...)
	r.unmodeled = r.unmodeled[:before]
	return p, nil
}

func checkOptionName(raw, where string, known map[string]bool) (string, error) {
	lower := strings.ToLower(raw)
	if !known[lower] {
		return "", fmt.Errorf("%w: %s %q is not a known Buf option", ErrInvalidBuf, where, lower)
	}
	return lower, nil
}

func (r *bufReader) readOptionName(n ast.Node, where string, known map[string]bool, into *string) error {
	if err := r.line(n, where, into); err != nil {
		return err
	}
	name, err := checkOptionName(strings.TrimSpace(*into), where, known)
	*into = name
	return err
}

func (r *bufReader) readManaged(n ast.Node, where string) (*BufManaged, error) {
	mg := &BufManaged{}
	enabled := bufField{Name: "enabled", Read: func(v ast.Node) error {
		b, err := bufBoolScalar(v, where+".enabled")
		mg.Enabled = b == "true"
		return err
	}}
	if r.version == "v2" {
		err := r.walk(n, where, enabled,
			bufField{Name: "override", Read: func(v ast.Node) error {
				return walkSequence(v, where+".override", func(i int, item ast.Node) error {
					w := fmt.Sprintf("%s.override[%d]", where, i)
					var o BufOverride
					valued := false
					err := r.walk(item, w,
						bufField{Name: "file_option", Read: func(x ast.Node) error { return r.readOptionName(x, w+".file_option", bufFileOptions, &o.FileOption) }},
						bufField{Name: "field_option", Read: func(x ast.Node) error { return r.readOptionName(x, w+".field_option", bufFieldOptions, &o.FieldOption) }},
						bufField{Name: "value", Read: func(x ast.Node) error {
							val, ok := bufAnyScalar(x)
							if !ok {
								return fmt.Errorf("%w: %s.value must be a scalar", ErrInvalidBuf, w)
							}
							o.Value, valued = val, true
							return nil
						}},
						bufField{Name: "module", Read: func(x ast.Node) error { return r.line(x, w+".module", &o.Module) }},
						bufField{Name: "path", Read: func(x ast.Node) error { return r.line(x, w+".path", &o.Path) }},
						bufField{Name: "field", Read: func(x ast.Node) error { return r.line(x, w+".field", &o.Field) }},
					)
					if err != nil {
						return err
					}
					switch {
					case o.FileOption == "" && o.FieldOption == "":
						return fmt.Errorf("%w: %s must specify file_option or field_option", ErrInvalidBuf, w)
					case o.FileOption != "" && o.FieldOption != "":
						return fmt.Errorf("%w: %s cannot specify both file_option and field_option", ErrInvalidBuf, w)
					case !valued:
						return fmt.Errorf("%w: %s must specify value", ErrInvalidBuf, w)
					case o.Field != "" && o.FileOption != "":
						return fmt.Errorf("%w: %s cannot scope file_option to a field", ErrInvalidBuf, w)
					}
					mg.Overrides = append(mg.Overrides, o)
					return nil
				})
			}},
			bufField{Name: "disable", Read: func(v ast.Node) error {
				return walkSequence(v, where+".disable", func(i int, item ast.Node) error {
					w := fmt.Sprintf("%s.disable[%d]", where, i)
					var d BufDisable
					var parts []string
					has := make(map[string]bool)
					named := func(k string, known map[string]bool, into *string) bufField {
						return bufField{Name: k, Read: func(x ast.Node) error {
							has[k] = true
							if known != nil {
								if err := r.readOptionName(x, w+"."+k, known, into); err != nil {
									return err
								}
							} else {
								val, ok := bufAnyScalar(x)
								if !ok {
									return fmt.Errorf("%w: %s.%s must be a scalar", ErrInvalidBuf, w, k)
								}
								*into = val
							}
							parts = append(parts, k+"="+*into)
							return nil
						}}
					}
					err := r.walk(item, w,
						named("file_option", bufFileOptions, &d.FileOption),
						named("field_option", bufFieldOptions, &d.FieldOption),
						named("module", nil, &d.Module),
						named("path", nil, &d.Path),
						named("field", nil, &d.Field),
					)
					if err != nil {
						return err
					}
					switch {
					case len(parts) == 0:
						return fmt.Errorf("%w: %s must not be empty", ErrInvalidBuf, w)
					case has["file_option"] && has["field_option"]:
						return fmt.Errorf("%w: %s cannot specify both file_option and field_option", ErrInvalidBuf, w)
					case has["file_option"] && has["field"]:
						return fmt.Errorf("%w: %s cannot scope file_option to a field", ErrInvalidBuf, w)
					}
					d.Spelled = w + " " + strings.Join(parts, " ")
					mg.Disables = append(mg.Disables, d)
					return nil
				})
			}},
		)
		return mg, err
	}

	// v1 / v1beta1 managed mode.
	fields := []bufField{enabled}
	type perFile struct {
		key string
		o   BufOverride
	}
	var perFiles []perFile
	for _, opt := range v1BoolOptions {
		option := opt
		fields = append(fields, bufField{Name: option, Read: func(v ast.Node) error {
			b, err := bufBoolScalar(v, where+"."+option)
			if err != nil {
				return err
			}
			mg.Overrides = append(mg.Overrides, BufOverride{FileOption: option, Value: b})
			return nil
		}})
	}
	for _, form := range v1ManagedForms {
		form := form
		fields = append(fields, bufField{Name: form.key, Read: func(v ast.Node) error {
			w := where + "." + form.key
			f := BufForm{Option: form.key}
			if s, ok := bufLineScalar(v); ok && form.scalar {
				f.Default = s
				mg.Forms = append(mg.Forms, f)
				return nil
			}
			if _, ok := v.(*ast.MappingNode); !ok {
				return fmt.Errorf("%w: %s must be a mapping", ErrInvalidBuf, w)
			}
			keys := []bufField{
				{Name: "except", Read: func(x ast.Node) error { return r.strings(x, w+".except", &f.Except) }},
				{Name: "override", Read: func(x ast.Node) error {
					om, ok := x.(*ast.MappingNode)
					if !ok {
						return fmt.Errorf("%w: %s.override must be a mapping", ErrInvalidBuf, w)
					}
					f.Override = make(map[string]string, len(om.Values))
					for _, kv := range om.Values {
						val, ok := bufAnyScalar(kv.Value)
						if !ok {
							return fmt.Errorf("%w: %s.override values must be scalars", ErrInvalidBuf, w)
						}
						f.Override[kv.Key.(*ast.StringNode).Value] = val
					}
					return nil
				}},
			}
			if form.defined {
				keys = append(keys, bufField{Name: "default", Read: func(x ast.Node) error { return r.line(x, w+".default", &f.Default) }})
			}
			if err := r.walk(v, w, keys...); err != nil {
				return err
			}
			mg.Forms = append(mg.Forms, f)
			return nil
		}})
	}
	fields = append(fields, bufField{Name: "override", Read: func(v ast.Node) error {
		om, ok := v.(*ast.MappingNode)
		if !ok {
			return fmt.Errorf("%w: %s.override must be a mapping", ErrInvalidBuf, where)
		}
		for _, okv := range om.Values {
			rawOpt := okv.Key.(*ast.StringNode).Value
			option, err := checkOptionName(rawOpt, where+".override", bufFileOptions)
			if err != nil {
				return err
			}
			fm, ok := okv.Value.(*ast.MappingNode)
			if !ok {
				return fmt.Errorf("%w: %s.override.%s must be a mapping from file to value", ErrInvalidBuf, where, option)
			}
			for _, fkv := range fm.Values {
				val, ok := bufAnyScalar(fkv.Value)
				if !ok {
					return fmt.Errorf("%w: %s.override.%s values must be scalars", ErrInvalidBuf, where, option)
				}
				perFiles = append(perFiles, perFile{
					key: rawOpt,
					o:   BufOverride{FileOption: option, Value: val, Path: fkv.Key.(*ast.StringNode).Value},
				})
			}
		}
		return nil
	}})
	if err := r.walk(n, where, fields...); err != nil {
		return nil, err
	}
	sort.SliceStable(perFiles, func(i, j int) bool {
		if perFiles[i].key != perFiles[j].key {
			return perFiles[i].key < perFiles[j].key
		}
		return perFiles[i].o.Path < perFiles[j].o.Path
	})
	for _, pf := range perFiles {
		mg.Overrides = append(mg.Overrides, pf.o)
	}
	return mg, nil
}
