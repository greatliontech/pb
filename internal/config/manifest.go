package config

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/greatliontech/glob"
	"github.com/greatliontech/provenance"
)

// ReplaceTarget represents either a local directory (`Dir != ""`) or a forked
// `<module-path>@<version>` coordinate (`Module != ""`).
type ReplaceTarget struct {
	Dir     string
	Module  string
	Version string
}

// IsDir reports whether the replacement points to a local filesystem directory.
func (r ReplaceTarget) IsDir() bool { return r.Dir != "" }

// String formats the replacement value in its canonical pb.yaml / pb.work form.
func (r ReplaceTarget) String() string {
	if r.IsDir() {
		return r.Dir
	}
	return r.Module + "@" + r.Version
}

// parseReplaceTarget parses a `replace` value as either a local directory path
// or `<module-path>@<version>`.
func parseReplaceTarget(raw, where string) (ReplaceTarget, error) {
	if IsLocalOrAbsPath(raw) {
		if err := validateLocalOrAbsDir(raw); err != nil {
			return ReplaceTarget{}, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
		}
		return ReplaceTarget{Dir: raw}, nil
	}
	mod, ver, ok := strings.Cut(raw, "@")
	if !ok {
		return ReplaceTarget{}, fmt.Errorf("%w: %s: replacement %q must be a local directory (./, ../, or absolute) or <module-path>@<version>", ErrInvalidSchema, where, raw)
	}
	if err := ValidateModulePath(mod); err != nil {
		return ReplaceTarget{}, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
	}
	if err := ValidateVersionString(ver); err != nil {
		return ReplaceTarget{}, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
	}
	return ReplaceTarget{Module: mod, Version: ver}, nil
}

// InputSpec selects inputs for generation or checking (`module`, `path`, or `descriptor_set`, with optional `files` globs).
type InputSpec struct {
	Module        string
	Path          string
	DescriptorSet string
	Files         []string
}

// RulesetTarget represents a top-level `pb.yaml` `rulesets` map value: a local
// directory path (`./rules`), an unversioned workspace/replaced module path
// (`github.com/acme/rules`), or a version-pinned external module
// (`github.com/greatliontech/pb-rules@v0.1.1`).
type RulesetTarget struct {
	Path    string
	Version string // omitted for local directory or workspace/replaced module
}

// String formats the ruleset target in its canonical `pb.yaml` form.
func (r RulesetTarget) String() string {
	if r.Version != "" {
		return r.Path + "@" + r.Version
	}
	return r.Path
}

func parseRulesetTarget(raw, where string) (RulesetTarget, error) {
	if IsLocalOrAbsPath(raw) {
		if err := validateLocalOrAbsDir(raw); err != nil {
			return RulesetTarget{}, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
		}
		return RulesetTarget{Path: raw}, nil
	}
	mod, ver, hasAt := strings.Cut(raw, "@")
	if err := ValidateModulePath(mod); err != nil {
		return RulesetTarget{}, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
	}
	if hasAt {
		if err := ValidateVersionString(ver); err != nil {
			return RulesetTarget{}, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
		}
		return RulesetTarget{Path: mod, Version: ver}, nil
	}
	return RulesetTarget{Path: mod}, nil
}

// RulesetImport imports an external or local ruleset under an alias.
type RulesetImport struct {
	Path    string
	Version string // omitted for local directory or workspace/replaced module
	Alias   string
}

// IgnoreEntry suppresses rules across matching paths.
type IgnoreEntry struct {
	Paths []string
	Rules []string
}

// LintConfig configures `lint` inside `pb.yaml`.
type LintConfig struct {
	Inputs                 []InputSpec
	Enable                 []string
	HasEnable              bool // distinguishes omitted enable from explicit `enable: []`
	Exclude                []string
	Severity               map[string]string
	Params                 map[string]map[string]ParamValue
	Ignore                 []IgnoreEntry
	DisallowCommentIgnores bool
}

// ManifestSchemaHeader is the yaml-language-server schema directive emitted on
// freshly initialized or migrated `pb.yaml` manifests (`pb init`, `pb migrate`).
const ManifestSchemaHeader = "# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n"

// WorkSchemaHeader is the yaml-language-server schema directive emitted on
// freshly generated `pb.work` workspace files (`pb migrate`).
const WorkSchemaHeader = "# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.work.schema.json\n"

// BreakingConfig configures `breaking` inside `pb.yaml`.
type BreakingConfig struct {
	Against                string
	Inputs                 []InputSpec
	Enable                 []string
	HasEnable              bool
	Exclude                []string
	Severity               map[string]string
	Params                 map[string]map[string]ParamValue
	Ignore                 []IgnoreEntry
	DisallowCommentIgnores bool
}

// PluginSpec configures one plugin execution in `generate`.
type PluginSpec struct {
	Ref            string       // oci scheme (`<registry>/<repo>:<tag>`)
	Local          []string     // local scheme (executable + optional args)
	Out            string
	Opt            []string     // optional plugin parameter scalars (joined with `,` on the wire)
	OptKinds       []ScalarKind // optional YAML scalar kind per Opt entry (0 = ScalarString)
	Files          []string
	IncludeImports bool
	IncludeWKT     bool
	Clean          bool
}

// Parameter returns the wire `CodeGeneratorRequest.parameter` string for the plugin,
// joining multiple `Opt` entries with `,` in declaration order.
func (p PluginSpec) Parameter() string {
	return strings.Join(p.Opt, ",")
}

// OverrideSpec configures one declarative or CEL file-option override.
type OverrideSpec struct {
	Files     []string
	Module    string
	Except    []string
	Option    string
	Preserve  bool
	Value     string
	ValueKind ScalarKind // YAML scalar kind when HasValue is true (0 = ScalarString)
	HasValue  bool
	CEL       string
}

// GenerateJob configures either the default `generate` block or a named job under `generate.jobs.<name>`.
type GenerateJob struct {
	Inputs    []InputSpec
	Clean     bool
	Plugins   []PluginSpec
	Overrides []OverrideSpec
}

// GenerateConfig configures code generation in `pb.yaml`.
type GenerateConfig struct {
	GenerateJob
	Jobs map[string]GenerateJob
}

// TrustPosture names `allow-unsigned` or `require-provenance`.
type TrustPosture string

// Supported TrustPosture values.
const (
	PostureAllowUnsigned     TrustPosture = "allow-unsigned"
	PostureRequireProvenance TrustPosture = "require-provenance"
)

// TrustRule configures longest-prefix trust policy for modules/rulesets or OCI plugins.
type TrustRule struct {
	Prefix  string
	Posture TrustPosture
	Issuer  string
	SAN     string
	Keys    []string
}

// TrustConfig configures `trust` in `pb.yaml` or `pb.work`.
type TrustConfig struct {
	Posture    TrustPosture
	AllowLocal bool
	MinTier    string // "", "Strong", or "OS"
	Modules    []TrustRule
	Plugins    []TrustRule
}

// Manifest represents a parsed, validated `pb.yaml` project file.
type Manifest struct {
	Module   string
	Root     string // normalized to "." when omitted
	Deps     map[string]string
	Replace  map[string]ReplaceTarget
	Rulesets map[string]RulesetTarget
	Lint     *LintConfig
	Breaking *BreakingConfig
	Generate *GenerateConfig
	Trust    *TrustConfig
}

// RulesetImports returns the manifest's declared top-level rulesets in
// deterministic lexical alias order as `[]RulesetImport`.
func (m *Manifest) RulesetImports() []RulesetImport {
	if m == nil || len(m.Rulesets) == 0 {
		return nil
	}
	aliases := make([]string, 0, len(m.Rulesets))
	for a := range m.Rulesets {
		aliases = append(aliases, a)
	}
	slices.Sort(aliases)
	out := make([]RulesetImport, len(aliases))
	for i, a := range aliases {
		t := m.Rulesets[a]
		out[i] = RulesetImport{
			Alias:   a,
			Path:    t.Path,
			Version: t.Version,
		}
	}
	return out
}

// ForEachInputSpec visits every declared InputSpec across `lint.inputs`,
// `breaking.inputs`, `generate.inputs`, and `generate.jobs.<name>.inputs`
// (with named jobs visited in deterministic lexical order).
func (m *Manifest) ForEachInputSpec(fn func(InputSpec)) {
	if m == nil {
		return
	}
	if m.Lint != nil {
		for _, in := range m.Lint.Inputs {
			fn(in)
		}
	}
	if m.Breaking != nil {
		for _, in := range m.Breaking.Inputs {
			fn(in)
		}
	}
	if m.Generate != nil {
		for _, in := range m.Generate.Inputs {
			fn(in)
		}
		for _, jobName := range slices.Sorted(maps.Keys(m.Generate.Jobs)) {
			for _, in := range m.Generate.Jobs[jobName].Inputs {
				fn(in)
			}
		}
	}
}

// ForEachPluginSpec visits every declared PluginSpec across `generate.plugins`
// and `generate.jobs.<name>.plugins` (with named jobs visited in deterministic
// lexical order).
func (m *Manifest) ForEachPluginSpec(fn func(PluginSpec)) {
	if m == nil || m.Generate == nil {
		return
	}
	for _, p := range m.Generate.Plugins {
		fn(p)
	}
	for _, jobName := range slices.Sorted(maps.Keys(m.Generate.Jobs)) {
		for _, p := range m.Generate.Jobs[jobName].Plugins {
			fn(p)
		}
	}
}

// ExternalManifest holds the distribution-only projection `{module, root, deps}`
// loaded from fetched external dependencies (REQ-cfg-external-projection).
type ExternalManifest struct {
	Module string
	Root   string
	Deps   map[string]string
}

// ParseExternalManifest validates strict YAML document structure and projects
// only `{module, root, deps}`, ignoring authoring-only top-level sections.
func ParseExternalManifest(data []byte) (*ExternalManifest, error) {
	doc, err := Doc(data)
	if err != nil {
		return nil, fmt.Errorf("pb.yaml: %w", err)
	}
	out := &ExternalManifest{Root: "."}
	if doc == nil {
		return nil, fmt.Errorf("%w: external pb.yaml must declare module", ErrInvalidSchema)
	}
	err = WalkMapping(doc, "pb.yaml", func(string, ast.Node) {},
		Field{Name: "module", Required: true, Read: func(n ast.Node) error {
			s, err := SingleLine(n, "module")
			if err != nil {
				return err
			}
			if err := ValidateModulePath(s); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidSchema, err)
			}
			out.Module = s
			return nil
		}},
		Field{Name: "root", Read: func(n ast.Node) error {
			s, err := SingleLine(n, "root")
			if err != nil {
				return err
			}
			r, err := ValidateRootSubdir(s)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidSchema, err)
			}
			out.Root = r
			return nil
		}},
		Field{Name: "deps", Read: func(n ast.Node) error {
			deps, err := parseDepsMap(n, "deps")
			if err != nil {
				return err
			}
			out.Deps = deps
			return nil
		}},
	)
	if err != nil {
		return nil, err
	}
	if _, self := out.Deps[out.Module]; self {
		return nil, fmt.Errorf("%w: pb.yaml: module %q cannot depend on itself", ErrInvalidSchema, out.Module)
	}
	return out, nil
}

// ParseManifest parses and validates a local/owned `pb.yaml` manifest.
func ParseManifest(data []byte) (*Manifest, error) {
	m, _, err := ParseManifestWithDoc(data)
	return m, err
}

// ParseManifestWithDoc parses and validates a local/owned `pb.yaml` manifest and returns its AST root mapping.
func ParseManifestWithDoc(data []byte) (*Manifest, *ast.MappingNode, error) {
	doc, err := Doc(data)
	if err != nil {
		return nil, nil, fmt.Errorf("pb.yaml: %w", err)
	}
	m := &Manifest{Root: "."}
	if doc == nil {
		return m, nil, nil
	}
	var sawRoot bool
	err = WalkMapping(doc, "pb.yaml", nil,
		Field{Name: "module", Read: func(n ast.Node) error {
			s, err := SingleLine(n, "module")
			if err != nil {
				return err
			}
			if err := ValidateModulePath(s); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidSchema, err)
			}
			m.Module = s
			return nil
		}},
		Field{Name: "root", Read: func(n ast.Node) error {
			sawRoot = true
			s, err := SingleLine(n, "root")
			if err != nil {
				return err
			}
			r, err := ValidateRootSubdir(s)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidSchema, err)
			}
			m.Root = r
			return nil
		}},
		Field{Name: "deps", Read: func(n ast.Node) error {
			deps, err := parseDepsMap(n, "deps")
			if err != nil {
				return err
			}
			m.Deps = deps
			return nil
		}},
		Field{Name: "replace", Read: func(n ast.Node) error {
			rep, err := parseReplaceMap(n, "replace")
			if err != nil {
				return err
			}
			m.Replace = rep
			return nil
		}},
		Field{Name: "rulesets", Read: func(n ast.Node) error {
			rs, err := parseRulesetsMap(n, "rulesets")
			if err != nil {
				return err
			}
			m.Rulesets = rs
			return nil
		}},
		Field{Name: "lint", Read: func(n ast.Node) error {
			lc, err := parseLintConfig(n)
			if err != nil {
				return err
			}
			m.Lint = lc
			return nil
		}},
		Field{Name: "breaking", Read: func(n ast.Node) error {
			bc, err := parseBreakingConfig(n)
			if err != nil {
				return err
			}
			m.Breaking = bc
			return nil
		}},
		Field{Name: "generate", Read: func(n ast.Node) error {
			gc, err := parseGenerateConfig(n)
			if err != nil {
				return err
			}
			m.Generate = gc
			return nil
		}},
		Field{Name: "trust", Read: func(n ast.Node) error {
			tc, err := parseTrustConfig(n, "trust")
			if err != nil {
				return err
			}
			m.Trust = tc
			return nil
		}},
	)
	if err != nil {
		return nil, nil, err
	}
	if sawRoot && m.Module == "" {
		return nil, nil, fmt.Errorf("%w: pb.yaml: root is permitted only when module is set", ErrInvalidSchema)
	}
	if m.Module != "" {
		if _, self := m.Deps[m.Module]; self {
			return nil, nil, fmt.Errorf("%w: pb.yaml: module %q cannot depend on itself", ErrInvalidSchema, m.Module)
		}
		if _, self := m.Replace[m.Module]; self {
			return nil, nil, fmt.Errorf("%w: pb.yaml: module %q cannot replace itself", ErrInvalidSchema, m.Module)
		}
	}
	if m.Module == "" && m.Generate != nil {
		if len(m.Generate.Plugins) > 0 && len(m.Generate.Inputs) == 0 {
			return nil, nil, fmt.Errorf("%w: pb.yaml: generate.inputs is required when module is omitted", ErrInvalidSchema)
		}
		for name, job := range m.Generate.Jobs {
			if len(job.Plugins) > 0 && len(job.Inputs) == 0 {
				return nil, nil, fmt.Errorf("%w: pb.yaml: generate.jobs.%s.inputs is required when module is omitted", ErrInvalidSchema, name)
			}
		}
	}
	return m, doc, nil
}

func parseDepsMap(n ast.Node, where string) (map[string]string, error) {
	mp, ok := n.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a mapping", ErrInvalidSchema, where)
	}
	out := make(map[string]string, len(mp.Values))
	for _, kv := range mp.Values {
		mod := kv.Key.(*ast.StringNode).Value
		if err := ValidateModulePath(mod); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
		}
		ver, err := SingleLine(kv.Value, where+"."+mod)
		if err != nil {
			return nil, err
		}
		if err := ValidateVersionString(ver); err != nil {
			return nil, fmt.Errorf("%w: %s.%s: %v", ErrInvalidSchema, where, mod, err)
		}
		out[mod] = ver
	}
	return out, nil
}

func parseReplaceMap(n ast.Node, where string) (map[string]ReplaceTarget, error) {
	mp, ok := n.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a mapping", ErrInvalidSchema, where)
	}
	out := make(map[string]ReplaceTarget, len(mp.Values))
	for _, kv := range mp.Values {
		mod := kv.Key.(*ast.StringNode).Value
		if err := ValidateModulePath(mod); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, where, err)
		}
		raw, err := SingleLine(kv.Value, where+"."+mod)
		if err != nil {
			return nil, err
		}
		target, err := parseReplaceTarget(raw, where+"."+mod)
		if err != nil {
			return nil, err
		}
		out[mod] = target
	}
	return out, nil
}

func parseInputSpecs(n ast.Node, where string) ([]InputSpec, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok || len(seq.Values) == 0 {
		return nil, fmt.Errorf("%w: %s must be a non-empty list", ErrInvalidSchema, where)
	}
	out := make([]InputSpec, 0, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		var spec InputSpec
		err := WalkMapping(item, iw, nil,
			Field{Name: "module", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".module")
				if err != nil {
					return err
				}
				if err := ValidateModulePath(s); err != nil {
					return fmt.Errorf("%w: %s.module: %v", ErrInvalidSchema, iw, err)
				}
				spec.Module = s
				return nil
			}},
			Field{Name: "path", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".path")
				if err != nil {
					return err
				}
				if _, err := ValidateCleanRelDir(s); err != nil {
					return fmt.Errorf("%w: %s.path: %v", ErrInvalidSchema, iw, err)
				}
				spec.Path = s
				return nil
			}},
			Field{Name: "descriptor_set", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".descriptor_set")
				if err != nil {
					return err
				}
				if err := ValidateCleanSubpath(s); err != nil {
					return fmt.Errorf("%w: %s.descriptor_set: %v", ErrInvalidSchema, iw, err)
				}
				spec.DescriptorSet = s
				return nil
			}},
			Field{Name: "files", Read: func(v ast.Node) error {
				globs, err := parseGlobs(v, iw+".files")
				if err != nil {
					return err
				}
				spec.Files = globs
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		sources := 0
		if spec.Module != "" {
			sources++
		}
		if spec.Path != "" {
			sources++
		}
		if spec.DescriptorSet != "" {
			sources++
		}
		if sources != 1 {
			return nil, fmt.Errorf("%w: %s must specify exactly one of module, path, or descriptor_set", ErrInvalidSchema, iw)
		}
		out = append(out, spec)
	}
	return out, nil
}

func parseGlobs(n ast.Node, where string) ([]string, error) {
	list, err := SingleLineList(n, where, false)
	if err != nil {
		return nil, err
	}
	for _, pat := range list {
		if _, err := glob.Compile(pat); err != nil {
			return nil, fmt.Errorf("%w: %s: invalid glob %q: %v", ErrInvalidSchema, where, pat, err)
		}
	}
	return list, nil
}

func isValidAlias(s string) bool {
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

func parseRulesetImports(n ast.Node, where string) ([]RulesetImport, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list", ErrInvalidSchema, where)
	}
	out := make([]RulesetImport, 0, len(seq.Values))
	seenAliases := make(map[string]struct{}, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		var imp RulesetImport
		err := WalkMapping(item, iw, nil,
			Field{Name: "path", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".path")
				if err != nil {
					return err
				}
				if IsLocalOrAbsPath(s) {
					if err := validateLocalOrAbsDir(s); err != nil {
						return fmt.Errorf("%w: %s.path: %v", ErrInvalidSchema, iw, err)
					}
				} else if err := ValidateModulePath(s); err != nil {
					return fmt.Errorf("%w: %s.path: %v", ErrInvalidSchema, iw, err)
				}
				imp.Path = s
				return nil
			}},
			Field{Name: "version", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".version")
				if err != nil {
					return err
				}
				if err := ValidateVersionString(s); err != nil {
					return fmt.Errorf("%w: %s.version: %v", ErrInvalidSchema, iw, err)
				}
				imp.Version = s
				return nil
			}},
			Field{Name: "alias", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".alias")
				if err != nil {
					return err
				}
				if !isValidAlias(s) {
					return fmt.Errorf("%w: %s.alias %q must start with an ASCII letter followed by [A-Za-z0-9_]", ErrInvalidSchema, iw, s)
				}
				imp.Alias = s
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		if IsLocalOrAbsPath(imp.Path) && imp.Version != "" {
			return nil, fmt.Errorf("%w: %s: local directory ruleset %q must not specify version", ErrInvalidSchema, iw, imp.Path)
		}
		if _, dup := seenAliases[imp.Alias]; dup {
			return nil, fmt.Errorf("%w: %s: duplicate ruleset alias %q", ErrInvalidSchema, iw, imp.Alias)
		}
		seenAliases[imp.Alias] = struct{}{}
		out = append(out, imp)
	}
	return out, nil
}

func isValidRuleSelector(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func parseSeverityMap(n ast.Node, where string) (map[string]string, error) {
	mp, ok := n.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a mapping", ErrInvalidSchema, where)
	}
	out := make(map[string]string, len(mp.Values))
	for _, kv := range mp.Values {
		rule := kv.Key.(*ast.StringNode).Value
		if !isValidRuleSelector(rule) {
			return nil, fmt.Errorf("%w: %s: invalid rule selector %q", ErrInvalidSchema, where, rule)
		}
		sev, err := SingleLine(kv.Value, where+"."+rule)
		if err != nil {
			return nil, err
		}
		if sev != "error" && sev != "warning" {
			return nil, fmt.Errorf("%w: %s.%s: severity must be error or warning, got %q", ErrInvalidSchema, where, rule, sev)
		}
		out[rule] = sev
	}
	return out, nil
}

func parseRuleParamsMap(n ast.Node, where string) (map[string]map[string]ParamValue, error) {
	mp, ok := n.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a mapping", ErrInvalidSchema, where)
	}
	out := make(map[string]map[string]ParamValue, len(mp.Values))
	for _, kv := range mp.Values {
		selector := kv.Key.(*ast.StringNode).Value
		if !isValidRuleSelector(selector) {
			return nil, fmt.Errorf("%w: %s: invalid rule/tag selector %q", ErrInvalidSchema, where, selector)
		}
		inner, ok := kv.Value.(*ast.MappingNode)
		if !ok || len(inner.Values) == 0 {
			return nil, fmt.Errorf("%w: %s.%s must be a non-empty parameter mapping", ErrInvalidSchema, where, selector)
		}
		pm := make(map[string]ParamValue, len(inner.Values))
		for _, pkv := range inner.Values {
			pname := pkv.Key.(*ast.StringNode).Value
			if !isValidAlias(pname) {
				return nil, fmt.Errorf("%w: %s.%s: invalid parameter name %q", ErrInvalidSchema, where, selector, pname)
			}
			pv, err := ParseParamValue(pkv.Value, where+"."+selector+"."+pname)
			if err != nil {
				return nil, err
			}
			pm[pname] = pv
		}
		out[selector] = pm
	}
	return out, nil
}

func parseIgnoreList(n ast.Node, where string) ([]IgnoreEntry, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list", ErrInvalidSchema, where)
	}
	// Accept either a list of glob strings (`ignore: ["foo/**"]`) or a list of `{paths, rules}` mappings!
	out := make([]IgnoreEntry, 0, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		if _, isMap := item.(*ast.MappingNode); isMap {
			var entry IgnoreEntry
			err := WalkMapping(item, iw, nil,
				Field{Name: "paths", Required: true, Read: func(v ast.Node) error {
					globs, err := parseGlobs(v, iw+".paths")
					if err != nil {
						return err
					}
					entry.Paths = globs
					return nil
				}},
				Field{Name: "rules", Read: func(v ast.Node) error {
					rules, err := SingleLineList(v, iw+".rules", false)
					if err != nil {
						return err
					}
					entry.Rules = rules
					return nil
				}},
			)
			if err != nil {
				return nil, err
			}
			out = append(out, entry)
			continue
		}
		pat, err := SingleLine(item, iw)
		if err != nil {
			return nil, err
		}
		if _, err := glob.Compile(pat); err != nil {
			return nil, fmt.Errorf("%w: %s: invalid glob %q: %v", ErrInvalidSchema, iw, pat, err)
		}
		out = append(out, IgnoreEntry{Paths: []string{pat}})
	}
	return out, nil
}

func parseRulesetsMap(n ast.Node, where string) (map[string]RulesetTarget, error) {
	mp, ok := n.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a mapping", ErrInvalidSchema, where)
	}
	out := make(map[string]RulesetTarget, len(mp.Values))
	for _, kv := range mp.Values {
		alias := kv.Key.(*ast.StringNode).Value
		if !isValidAlias(alias) {
			return nil, fmt.Errorf("%w: %s: alias %q must start with an ASCII letter followed by [A-Za-z0-9_]", ErrInvalidSchema, where, alias)
		}
		raw, err := SingleLine(kv.Value, where+"."+alias)
		if err != nil {
			return nil, err
		}
		target, err := parseRulesetTarget(raw, where+"."+alias)
		if err != nil {
			return nil, err
		}
		out[alias] = target
	}
	return out, nil
}

func parseLintConfig(n ast.Node) (*LintConfig, error) {
	lc := &LintConfig{}
	err := WalkMapping(n, "lint", nil,
		Field{Name: "inputs", Read: func(v ast.Node) error {
			in, err := parseInputSpecs(v, "lint.inputs")
			if err != nil {
				return err
			}
			lc.Inputs = in
			return nil
		}},
		Field{Name: "enable", Read: func(v ast.Node) error {
			list, err := SingleLineList(v, "lint.enable", true)
			if err != nil {
				return err
			}
			lc.Enable, lc.HasEnable = list, true
			return nil
		}},
		Field{Name: "exclude", Read: func(v ast.Node) error {
			list, err := SingleLineList(v, "lint.exclude", false)
			if err != nil {
				return err
			}
			lc.Exclude = list
			return nil
		}},
		Field{Name: "severity", Read: func(v ast.Node) error {
			sm, err := parseSeverityMap(v, "lint.severity")
			if err != nil {
				return err
			}
			lc.Severity = sm
			return nil
		}},
		Field{Name: "params", Read: func(v ast.Node) error {
			pm, err := parseRuleParamsMap(v, "lint.params")
			if err != nil {
				return err
			}
			lc.Params = pm
			return nil
		}},
		Field{Name: "ignore", Read: func(v ast.Node) error {
			ig, err := parseIgnoreList(v, "lint.ignore")
			if err != nil {
				return err
			}
			lc.Ignore = ig
			return nil
		}},
		Field{Name: "disallow_comment_ignores", Read: func(v ast.Node) error {
			b, err := StrictBool(v, "lint.disallow_comment_ignores")
			if err != nil {
				return err
			}
			lc.DisallowCommentIgnores = b
			return nil
		}},
	)
	if err != nil {
		return nil, err
	}
	return lc, nil
}

func parseBreakingConfig(n ast.Node) (*BreakingConfig, error) {
	bc := &BreakingConfig{}
	err := WalkMapping(n, "breaking", nil,
		Field{Name: "against", Read: func(v ast.Node) error {
			s, err := SingleLine(v, "breaking.against")
			if err != nil {
				return err
			}
			bc.Against = s
			return nil
		}},
		Field{Name: "inputs", Read: func(v ast.Node) error {
			in, err := parseInputSpecs(v, "breaking.inputs")
			if err != nil {
				return err
			}
			bc.Inputs = in
			return nil
		}},
		Field{Name: "enable", Read: func(v ast.Node) error {
			list, err := SingleLineList(v, "breaking.enable", true)
			if err != nil {
				return err
			}
			bc.Enable, bc.HasEnable = list, true
			return nil
		}},
		Field{Name: "exclude", Read: func(v ast.Node) error {
			list, err := SingleLineList(v, "breaking.exclude", false)
			if err != nil {
				return err
			}
			bc.Exclude = list
			return nil
		}},
		Field{Name: "severity", Read: func(v ast.Node) error {
			sm, err := parseSeverityMap(v, "breaking.severity")
			if err != nil {
				return err
			}
			bc.Severity = sm
			return nil
		}},
		Field{Name: "params", Read: func(v ast.Node) error {
			pm, err := parseRuleParamsMap(v, "breaking.params")
			if err != nil {
				return err
			}
			bc.Params = pm
			return nil
		}},
		Field{Name: "ignore", Read: func(v ast.Node) error {
			ig, err := parseIgnoreList(v, "breaking.ignore")
			if err != nil {
				return err
			}
			bc.Ignore = ig
			return nil
		}},
		Field{Name: "disallow_comment_ignores", Read: func(v ast.Node) error {
			b, err := StrictBool(v, "breaking.disallow_comment_ignores")
			if err != nil {
				return err
			}
			bc.DisallowCommentIgnores = b
			return nil
		}},
	)
	if err != nil {
		return nil, err
	}
	return bc, nil
}

func parseGenerateConfig(n ast.Node) (*GenerateConfig, error) {
	gc := &GenerateConfig{}
	fields := append(generateJobFields(&gc.GenerateJob, "generate"), Field{
		Name: "jobs",
		Read: func(v ast.Node) error {
			mp, ok := v.(*ast.MappingNode)
			if !ok || len(mp.Values) == 0 {
				return fmt.Errorf("%w: generate.jobs must be a non-empty mapping", ErrInvalidSchema)
			}
			gc.Jobs = make(map[string]GenerateJob, len(mp.Values))
			for _, kv := range mp.Values {
				name := kv.Key.(*ast.StringNode).Value
				if !isValidAlias(name) && !isSimpleJobName(name) {
					return fmt.Errorf("%w: generate.jobs: invalid job name %q", ErrInvalidSchema, name)
				}
				var job GenerateJob
				if err := WalkMapping(kv.Value, "generate.jobs."+name, nil, generateJobFields(&job, "generate.jobs."+name)...); err != nil {
					return err
				}
				if len(job.Plugins) == 0 {
					return fmt.Errorf("%w: generate.jobs.%s: plugins must not be empty", ErrInvalidSchema, name)
				}
				gc.Jobs[name] = job
			}
			return nil
		},
	})
	if err := WalkMapping(n, "generate", nil, fields...); err != nil {
		return nil, err
	}
	if len(gc.Plugins) == 0 && len(gc.Jobs) == 0 {
		return nil, fmt.Errorf("%w: generate must declare plugins or jobs", ErrInvalidSchema)
	}
	return gc, nil
}

func isSimpleJobName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func generateJobFields(job *GenerateJob, where string) []Field {
	return []Field{
		{Name: "inputs", Read: func(v ast.Node) error {
			in, err := parseInputSpecs(v, where+".inputs")
			if err != nil {
				return err
			}
			job.Inputs = in
			return nil
		}},
		{Name: "clean", Read: func(v ast.Node) error {
			b, err := StrictBool(v, where+".clean")
			if err != nil {
				return err
			}
			job.Clean = b
			return nil
		}},
		{Name: "plugins", Read: func(v ast.Node) error {
			pl, err := parsePluginSpecs(v, where+".plugins")
			if err != nil {
				return err
			}
			job.Plugins = pl
			return nil
		}},
		{Name: "overrides", Read: func(v ast.Node) error {
			ov, err := parseOverrideSpecs(v, where+".overrides")
			if err != nil {
				return err
			}
			job.Overrides = ov
			return nil
		}},
	}
}

func parsePluginSpecs(n ast.Node, where string) ([]PluginSpec, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok || len(seq.Values) == 0 {
		return nil, fmt.Errorf("%w: %s must be a non-empty list", ErrInvalidSchema, where)
	}
	out := make([]PluginSpec, 0, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		var p PluginSpec
		err := WalkMapping(item, iw, nil,
			Field{Name: "ref", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".ref")
				if err != nil {
					return err
				}
				if err := ValidateOCIPluginRef(s); err != nil {
					return fmt.Errorf("%w: %s.ref: %v", ErrInvalidSchema, iw, err)
				}
				p.Ref = s
				return nil
			}},
			Field{Name: "local", Read: func(v ast.Node) error {
				if _, isSeq := v.(*ast.SequenceNode); isSeq {
					args, err := SingleLineList(v, iw+".local", false)
					if err != nil {
						return err
					}
					p.Local = args
					return nil
				}
				s, err := SingleLine(v, iw+".local")
				if err != nil {
					return err
				}
				p.Local = []string{s}
				return nil
			}},
			Field{Name: "out", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".out")
				if err != nil {
					return err
				}
				dir, err := ValidateCleanRelDir(s)
				if err != nil {
					return fmt.Errorf("%w: %s.out: %v", ErrInvalidSchema, iw, err)
				}
				p.Out = dir
				return nil
			}},
			Field{Name: "opt", Read: func(v ast.Node) error {
				if seq, isSeq := v.(*ast.SequenceNode); isSeq {
					if len(seq.Values) == 0 {
						return fmt.Errorf("%w: %s.opt must be a non-empty list", ErrInvalidSchema, iw)
					}
					opts := make([]string, 0, len(seq.Values))
					kinds := make([]ScalarKind, 0, len(seq.Values))
					for idx, elem := range seq.Values {
						s, kind, ok := TypedTextScalar(elem)
						if !ok {
							return fmt.Errorf("%w: %s.opt[%d] must be a scalar", ErrInvalidSchema, iw, idx)
						}
						if s == "" {
							return fmt.Errorf("%w: %s.opt[%d] must not be empty", ErrInvalidSchema, iw, idx)
						}
						opts = append(opts, s)
						kinds = append(kinds, kind)
					}
					p.Opt = opts
					p.OptKinds = kinds
					return nil
				}
				s, kind, ok := TypedTextScalar(v)
				if !ok {
					return fmt.Errorf("%w: %s.opt must be a scalar or non-empty list", ErrInvalidSchema, iw)
				}
				if s == "" {
					return fmt.Errorf("%w: %s.opt must not be empty", ErrInvalidSchema, iw)
				}
				p.Opt = []string{s}
				p.OptKinds = []ScalarKind{kind}
				return nil
			}},
			Field{Name: "files", Read: func(v ast.Node) error {
				globs, err := parseGlobs(v, iw+".files")
				if err != nil {
					return err
				}
				p.Files = globs
				return nil
			}},
			Field{Name: "include_imports", Read: func(v ast.Node) error {
				b, err := StrictBool(v, iw+".include_imports")
				if err != nil {
					return err
				}
				p.IncludeImports = b
				return nil
			}},
			Field{Name: "include_wkt", Read: func(v ast.Node) error {
				b, err := StrictBool(v, iw+".include_wkt")
				if err != nil {
					return err
				}
				p.IncludeWKT = b
				return nil
			}},
			Field{Name: "clean", Read: func(v ast.Node) error {
				b, err := StrictBool(v, iw+".clean")
				if err != nil {
					return err
				}
				p.Clean = b
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		if (p.Ref != "" && len(p.Local) > 0) || (p.Ref == "" && len(p.Local) == 0) {
			return nil, fmt.Errorf("%w: %s must specify exactly one of ref or local", ErrInvalidSchema, iw)
		}
		if p.IncludeWKT && !p.IncludeImports {
			return nil, fmt.Errorf("%w: %s: include_wkt requires include_imports: true", ErrInvalidSchema, iw)
		}
		out = append(out, p)
	}
	return out, nil
}

func parseOverrideSpecs(n ast.Node, where string) ([]OverrideSpec, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list", ErrInvalidSchema, where)
	}
	out := make([]OverrideSpec, 0, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		var ov OverrideSpec
		err := WalkMapping(item, iw, nil,
			Field{Name: "files", Required: true, Read: func(v ast.Node) error {
				globs, err := parseGlobs(v, iw+".files")
				if err != nil {
					return err
				}
				ov.Files = globs
				return nil
			}},
			Field{Name: "module", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".module")
				if err != nil {
					return err
				}
				if err := ValidateModulePath(s); err != nil {
					return fmt.Errorf("%w: %s.module: %v", ErrInvalidSchema, iw, err)
				}
				ov.Module = s
				return nil
			}},
			Field{Name: "except", Read: func(v ast.Node) error {
				list, err := SingleLineList(v, iw+".except", false)
				if err != nil {
					return err
				}
				seen := make(map[string]struct{}, len(list))
				for _, m := range list {
					if err := ValidateModulePath(m); err != nil {
						return fmt.Errorf("%w: %s.except: %v", ErrInvalidSchema, iw, err)
					}
					if _, dup := seen[m]; dup {
						return fmt.Errorf("%w: %s.except: duplicate module %q", ErrInvalidSchema, iw, m)
					}
					seen[m] = struct{}{}
				}
				ov.Except = list
				return nil
			}},
			Field{Name: "option", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".option")
				if err != nil {
					return err
				}
				ov.Option = s
				return nil
			}},
			Field{Name: "preserve", Read: func(v ast.Node) error {
				b, err := StrictBool(v, iw+".preserve")
				if err != nil {
					return err
				}
				if !b {
					return fmt.Errorf("%w: %s.preserve must be true when set", ErrInvalidSchema, iw)
				}
				ov.Preserve = true
				return nil
			}},
			Field{Name: "value", Read: func(v ast.Node) error {
				s, kind, ok := TypedTextScalar(v)
				if !ok {
					return fmt.Errorf("%w: %s.value must be a scalar", ErrInvalidSchema, iw)
				}
				ov.Value, ov.ValueKind, ov.HasValue = s, kind, true
				return nil
			}},
			Field{Name: "cel", Read: func(v ast.Node) error {
				s, ok := TextScalar(v, false)
				if !ok || strings.TrimSpace(s) == "" {
					return fmt.Errorf("%w: %s.cel must be non-empty CEL text", ErrInvalidSchema, iw)
				}
				ov.CEL = s
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		if ov.Module != "" && len(ov.Except) > 0 {
			return nil, fmt.Errorf("%w: %s cannot specify both module and except", ErrInvalidSchema, iw)
		}
		if err := validateOverrideMode(ov, iw); err != nil {
			return nil, err
		}
		out = append(out, ov)
	}
	return out, nil
}

func validateOverrideMode(ov OverrideSpec, where string) error {
	modes := 0
	if ov.Preserve {
		modes++
	}
	if ov.HasValue {
		modes++
	}
	if strings.TrimSpace(ov.CEL) != "" {
		modes++
	} else if ov.CEL != "" {
		return fmt.Errorf("%w: %s.cel must be non-empty CEL text", ErrInvalidSchema, where)
	}
	if modes != 1 {
		return fmt.Errorf("%w: %s must specify exactly one of preserve: true, value, or cel", ErrInvalidSchema, where)
	}
	return nil
}

func parseTrustConfig(n ast.Node, where string) (*TrustConfig, error) {
	tc := &TrustConfig{Posture: PostureAllowUnsigned}
	err := WalkMapping(n, where, nil,
		Field{Name: "posture", Read: func(v ast.Node) error {
			p, err := parsePosture(v, where+".posture")
			if err != nil {
				return err
			}
			tc.Posture = p
			return nil
		}},
		Field{Name: "allow_local", Read: func(v ast.Node) error {
			b, err := StrictBool(v, where+".allow_local")
			if err != nil {
				return err
			}
			tc.AllowLocal = b
			return nil
		}},
		Field{Name: "min_tier", Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".min_tier")
			if err != nil {
				return err
			}
			if s != "OS" && s != "Strong" {
				return fmt.Errorf("%w: %s.min_tier must be OS or Strong, got %q", ErrInvalidSchema, where, s)
			}
			tc.MinTier = s
			return nil
		}},
		Field{Name: "modules", Read: func(v ast.Node) error {
			rules, err := parseTrustRules(v, where+".modules", false)
			if err != nil {
				return err
			}
			tc.Modules = rules
			return nil
		}},
		Field{Name: "plugins", Read: func(v ast.Node) error {
			rules, err := parseTrustRules(v, where+".plugins", true)
			if err != nil {
				return err
			}
			tc.Plugins = rules
			return nil
		}},
	)
	if err != nil {
		return nil, err
	}
	return tc, nil
}

func parsePosture(n ast.Node, where string) (TrustPosture, error) {
	s, err := SingleLine(n, where)
	if err != nil {
		return "", err
	}
	switch TrustPosture(s) {
	case PostureAllowUnsigned, PostureRequireProvenance:
		return TrustPosture(s), nil
	default:
		return "", fmt.Errorf("%w: %s must be allow-unsigned or require-provenance, got %q", ErrInvalidSchema, where, s)
	}
}

// PBPluginsOCIRoot is the canonical OCI repository prefix for the official
// `pb-plugins` catalog whose images derive a built-in Sigstore OIDC identity
// (`REQ-trust-policy-eval`).
const PBPluginsOCIRoot = "ghcr.io/greatliontech/pb-plugins"

// IsPBPluginsTrustPrefix reports whether a `trust.plugins[].prefix` rule is
// scoped strictly within the official `pb-plugins` catalog (`PBPluginsOCIRoot`
// or a `/`-delimited subpath beneath it), allowing `require-provenance` without
// repeating explicit `{issuer, san}` or `keys`.
func IsPBPluginsTrustPrefix(prefix string) bool {
	return prefix == PBPluginsOCIRoot || strings.HasPrefix(prefix, PBPluginsOCIRoot+"/")
}

func parseTrustRules(n ast.Node, where string, isPlugin bool) ([]TrustRule, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list", ErrInvalidSchema, where)
	}
	out := make([]TrustRule, 0, len(seq.Values))
	seenPrefixes := make(map[string]struct{}, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		r := TrustRule{Posture: PostureRequireProvenance}
		err := WalkMapping(item, iw, nil,
			Field{Name: "prefix", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".prefix")
				if err != nil {
					return err
				}
				if err := ValidateTrustPrefix(s); err != nil {
					return fmt.Errorf("%w: %s.prefix: %v", ErrInvalidSchema, iw, err)
				}
				r.Prefix = s
				return nil
			}},
			Field{Name: "posture", Read: func(v ast.Node) error {
				p, err := parsePosture(v, iw+".posture")
				if err != nil {
					return err
				}
				r.Posture = p
				return nil
			}},
			Field{Name: "issuer", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".issuer")
				if err != nil {
					return err
				}
				if _, err := glob.Compile(s); err != nil {
					return fmt.Errorf("%w: %s.issuer: invalid glob %q: %v", ErrInvalidSchema, iw, s, err)
				}
				r.Issuer = s
				return nil
			}},
			Field{Name: "san", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".san")
				if err != nil {
					return err
				}
				if _, err := glob.Compile(s); err != nil {
					return fmt.Errorf("%w: %s.san: invalid glob %q: %v", ErrInvalidSchema, iw, s, err)
				}
				r.SAN = s
				return nil
			}},
			Field{Name: "keys", Read: func(v ast.Node) error {
				ks, ok := v.(*ast.SequenceNode)
				if !ok || len(ks.Values) == 0 {
					return fmt.Errorf("%w: %s.keys must be a non-empty list of public keys", ErrInvalidSchema, iw)
				}
				for j, kv := range ks.Values {
					raw, ok := TextScalar(kv, false)
					if !ok || strings.TrimSpace(raw) == "" {
						return fmt.Errorf("%w: %s.keys[%d] must be non-empty public key material", ErrInvalidSchema, iw, j)
					}
					trimmed := strings.TrimSpace(raw)
					if isPlugin {
						if _, err := provenance.ParsePinnedKey(provenance.PKIX, trimmed); err != nil {
							return fmt.Errorf("%w: %s.keys[%d]: plugin trust rules require valid PEM PKIX public keys: %v", ErrInvalidSchema, iw, j, err)
						}
					} else if strings.HasPrefix(trimmed, "-----BEGIN") {
						if _, err := provenance.ParsePinnedKey(provenance.OpenPGP, trimmed); err != nil {
							return fmt.Errorf("%w: %s.keys[%d]: module/ruleset trust rules accept OpenPGP or SSH public keys only: %v", ErrInvalidSchema, iw, j, err)
						}
					} else {
						if _, err := provenance.ParsePinnedKey(provenance.SSH, trimmed); err != nil {
							return fmt.Errorf("%w: %s.keys[%d]: module/ruleset trust rules accept OpenPGP or SSH public keys only: %v", ErrInvalidSchema, iw, j, err)
						}
					}
					r.Keys = append(r.Keys, trimmed)
				}
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		canonPrefix := CanonicalTrustPrefix(r.Prefix)
		if _, dup := seenPrefixes[canonPrefix]; dup {
			return nil, fmt.Errorf("%w: %s: duplicate trust prefix %q", ErrInvalidSchema, iw, r.Prefix)
		}
		seenPrefixes[canonPrefix] = struct{}{}
		hasOIDC := r.Issuer != "" || r.SAN != ""
		if hasOIDC && (r.Issuer == "" || r.SAN == "") {
			return nil, fmt.Errorf("%w: %s: issuer and san must both be set when matching OIDC identity", ErrInvalidSchema, iw)
		}
		if hasOIDC && len(r.Keys) > 0 {
			return nil, fmt.Errorf("%w: %s: cannot specify both {issuer, san} and pinned keys in one rule", ErrInvalidSchema, iw)
		}
		if r.Posture == PostureAllowUnsigned && (hasOIDC || len(r.Keys) > 0) {
			return nil, fmt.Errorf("%w: %s: allow-unsigned rule cannot declare identity or keys", ErrInvalidSchema, iw)
		}
		if isPlugin && r.Posture == PostureRequireProvenance && !hasOIDC && len(r.Keys) == 0 && !IsPBPluginsTrustPrefix(r.Prefix) {
			return nil, fmt.Errorf("%w: %s: plugin require-provenance rule must specify {issuer, san} or keys", ErrInvalidSchema, iw)
		}
		out = append(out, r)
	}
	return out, nil
}

// FormatManifest emits `pb.yaml` canonically and verifies round-trip identity.
func FormatManifest(m *Manifest) ([]byte, error) {
	if m == nil {
		return nil, fmt.Errorf("%w: nil manifest", ErrInvalidSchema)
	}
	if err := validateManifestParams(m); err != nil {
		return nil, err
	}
	norm := *m
	if norm.Root == "" {
		norm.Root = "."
	}
	out := emitManifest(&norm, nil, nil)
	reparsed, _, err := ParseManifestWithDoc(out)
	if err != nil {
		return nil, err
	}
	out2 := emitManifest(reparsed, nil, nil)
	if !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: manifest emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func validateManifestParams(m *Manifest) error {
	for _, alias := range slices.Sorted(maps.Keys(m.Rulesets)) {
		target := m.Rulesets[alias]
		if !isValidAlias(alias) {
			return fmt.Errorf("%w: rulesets: alias %q must start with an ASCII letter followed by [A-Za-z0-9_]", ErrInvalidSchema, alias)
		}
		if IsLocalOrAbsPath(target.Path) {
			if target.Version != "" {
				return fmt.Errorf("%w: rulesets.%s: local directory ruleset %q must not specify version", ErrInvalidSchema, alias, target.Path)
			}
			if err := validateLocalOrAbsDir(target.Path); err != nil {
				return fmt.Errorf("%w: rulesets.%s: %v", ErrInvalidSchema, alias, err)
			}
		} else {
			if err := ValidateModulePath(target.Path); err != nil {
				return fmt.Errorf("%w: rulesets.%s: %v", ErrInvalidSchema, alias, err)
			}
			if target.Version != "" {
				if err := ValidateVersionString(target.Version); err != nil {
					return fmt.Errorf("%w: rulesets.%s: %v", ErrInvalidSchema, alias, err)
				}
			}
		}
	}
	if m.Lint != nil {
		if err := validateParamsMapValues(m.Lint.Params, "lint.params"); err != nil {
			return err
		}
	}
	if m.Breaking != nil {
		if err := validateParamsMapValues(m.Breaking.Params, "breaking.params"); err != nil {
			return err
		}
	}
	return nil
}

func validateParamsMapValues(params map[string]map[string]ParamValue, where string) error {
	for sel, pm := range params {
		for pk, pv := range pm {
			if err := validateParamValue(pv, where+"."+sel+"."+pk); err != nil {
				return err
			}
		}
	}
	return nil
}

func isEmptyLintConfig(lc *LintConfig) bool {
	return len(lc.Inputs) == 0 && !lc.HasEnable &&
		len(lc.Exclude) == 0 && len(lc.Severity) == 0 && len(lc.Params) == 0 &&
		len(lc.Ignore) == 0 && !lc.DisallowCommentIgnores
}

func isEmptyBreakingConfig(bc *BreakingConfig) bool {
	return bc.Against == "" && len(bc.Inputs) == 0 && !bc.HasEnable &&
		len(bc.Exclude) == 0 && len(bc.Severity) == 0 && len(bc.Params) == 0 &&
		len(bc.Ignore) == 0 && !bc.DisallowCommentIgnores
}
