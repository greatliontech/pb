package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/goccy/go-yaml/ast"
)

// Valid rule targets in `*.rules.yaml` (`REQ-cfg-rules-schema`).
var validRuleTargets = map[string]bool{
	"set":        true,
	"package":    true,
	"file":       true,
	"message":    true,
	"field":      true,
	"extension":  true,
	"oneof":      true,
	"enum":       true,
	"enum-value": true,
	"service":    true,
	"method":     true,
}

// FuncParam declares one typed parameter of a CEL helper function in `*.rules.yaml`.
type FuncParam struct {
	Name string
	Type string
}

// FunctionSpec declares one non-recursive typed CEL function in `*.rules.yaml`.
type FunctionSpec struct {
	Name    string
	Params  []FuncParam
	Returns string
	CEL     string
}

// RuleParamSpec declares one typed parameter with default on a rule in `*.rules.yaml`.
type RuleParamSpec struct {
	Name    string
	Type    string
	Default ParamValue
}

// RuleMessage holds either a static single-line diagnostic or `{cel: <expr>}`.
type RuleMessage struct {
	Text string
	CEL  string
}

// Supported RuleFixSpec.Span values.
const (
	FixSpanName        = "name"
	FixSpanDeclaration = "declaration"
	FixSpanPackage     = "package"
	FixSpanFile        = "file"
)

// RuleFixSpec declares an optional deterministic quick-fix expression on a rule.
type RuleFixSpec struct {
	Span           string // optional; defaults by target (name | declaration | package | file)
	ReplacementCEL string
}

// ValidateFixSpan checks whether `span` (or empty for target default) is valid
// for a `kind: lint` rule targeting `target`.
func ValidateFixSpan(target, span string) error {
	if target == "set" {
		return fmt.Errorf("fix is not supported on target %q", target)
	}
	if span == "" {
		return nil
	}
	switch target {
	case "file":
		if span == FixSpanFile || span == FixSpanPackage {
			return nil
		}
		return fmt.Errorf("fix.span %q is invalid for target %q (want %q or %q)", span, target, FixSpanFile, FixSpanPackage)
	case "package":
		if span == FixSpanPackage || span == FixSpanDeclaration {
			return nil
		}
		return fmt.Errorf("fix.span %q is invalid for target %q (want %q or %q)", span, target, FixSpanPackage, FixSpanDeclaration)
	default:
		if span == FixSpanName || span == FixSpanDeclaration {
			return nil
		}
		return fmt.Errorf("fix.span %q is invalid for target %q (want %q or %q)", span, target, FixSpanName, FixSpanDeclaration)
	}
}

// RuleSpec declares one `lint` or `breaking` rule in `*.rules.yaml`.
type RuleSpec struct {
	ID       string
	Kind     string // "lint" or "breaking"
	Target   string // one of validRuleTargets
	Severity string // "error" or "warning"
	Tags     []string
	Params   []RuleParamSpec
	CEL      string
	Message  RuleMessage
	Fix      *RuleFixSpec
}

// RuleFile represents a parsed, validated `*.rules.yaml` file (`REQ-cfg-rules-schema`).
type RuleFile struct {
	CELEnv    int
	Imports   []RulesetImport
	Functions []FunctionSpec
	Rules     []RuleSpec
}

// ParseRuleFile parses and validates a `*.rules.yaml` file.
func ParseRuleFile(data []byte) (*RuleFile, error) {
	rf, _, err := ParseRuleFileWithDoc(data)
	return rf, err
}

// ParseRuleFileWithDoc parses and validates a `*.rules.yaml` file and returns its AST root mapping.
func ParseRuleFileWithDoc(data []byte) (*RuleFile, *ast.MappingNode, error) {
	doc, err := Doc(data)
	if err != nil {
		return nil, nil, fmt.Errorf("rules file: %w", err)
	}
	if doc == nil {
		return nil, nil, fmt.Errorf("%w: rules file: missing required key(s): celEnv, rules", ErrInvalidSchema)
	}
	rf := &RuleFile{}
	err = WalkMapping(doc, "rules file", nil,
		Field{Name: "celEnv", Required: true, Read: func(n ast.Node) error {
			v, err := StrictUint(n, "celEnv")
			if err != nil {
				return err
			}
			if v != 1 {
				return fmt.Errorf("%w: celEnv: unsupported CEL environment version %d (want 1)", ErrInvalidSchema, v)
			}
			rf.CELEnv = 1
			return nil
		}},
		Field{Name: "imports", Read: func(n ast.Node) error {
			imps, err := parseRulesetImports(n, "imports")
			if err != nil {
				return err
			}
			rf.Imports = imps
			return nil
		}},
		Field{Name: "functions", Read: func(n ast.Node) error {
			fns, err := parseFunctionSpecs(n)
			if err != nil {
				return err
			}
			rf.Functions = fns
			return nil
		}},
		Field{Name: "rules", Required: true, Read: func(n ast.Node) error {
			rules, err := parseRuleSpecs(n)
			if err != nil {
				return err
			}
			rf.Rules = rules
			return nil
		}},
	)
	if err != nil {
		return nil, nil, err
	}
	return rf, doc, nil
}

func parseFunctionSpecs(n ast.Node) ([]FunctionSpec, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: functions must be a list", ErrInvalidSchema)
	}
	out := make([]FunctionSpec, 0, len(seq.Values))
	seen := make(map[string]struct{}, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("functions[%d]", i)
		var fn FunctionSpec
		err := WalkMapping(item, iw, nil,
			Field{Name: "name", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".name")
				if err != nil {
					return err
				}
				if !isValidAlias(s) {
					return fmt.Errorf("%w: %s.name %q must be a valid identifier", ErrInvalidSchema, iw, s)
				}
				fn.Name = s
				return nil
			}},
			Field{Name: "params", Read: func(v ast.Node) error {
				pseq, ok := v.(*ast.SequenceNode)
				if !ok {
					return fmt.Errorf("%w: %s.params must be a list", ErrInvalidSchema, iw)
				}
				pseen := make(map[string]struct{}, len(pseq.Values))
				for j, pitem := range pseq.Values {
					pw := fmt.Sprintf("%s.params[%d]", iw, j)
					var fp FuncParam
					err := WalkMapping(pitem, pw, nil,
						Field{Name: "name", Required: true, Read: func(x ast.Node) error {
							s, err := SingleLine(x, pw+".name")
							if err != nil {
								return err
							}
							if !isValidAlias(s) {
								return fmt.Errorf("%w: %s.name %q must be a valid identifier", ErrInvalidSchema, pw, s)
							}
							fp.Name = s
							return nil
						}},
						Field{Name: "type", Required: true, Read: func(x ast.Node) error {
							s, err := SingleLine(x, pw+".type")
							if err != nil {
								return err
							}
							fp.Type = s
							return nil
						}},
					)
					if err != nil {
						return err
					}
					if _, dup := pseen[fp.Name]; dup {
						return fmt.Errorf("%w: %s: duplicate parameter %q", ErrInvalidSchema, pw, fp.Name)
					}
					pseen[fp.Name] = struct{}{}
					fn.Params = append(fn.Params, fp)
				}
				return nil
			}},
			Field{Name: "returns", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".returns")
				if err != nil {
					return err
				}
				fn.Returns = s
				return nil
			}},
			Field{Name: "cel", Required: true, Read: func(v ast.Node) error {
				s, ok := TextScalar(v, false)
				if !ok || strings.TrimSpace(s) == "" {
					return fmt.Errorf("%w: %s.cel must be non-empty CEL text", ErrInvalidSchema, iw)
				}
				fn.CEL = s
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[fn.Name]; dup {
			return nil, fmt.Errorf("%w: %s: duplicate function name %q", ErrInvalidSchema, iw, fn.Name)
		}
		seen[fn.Name] = struct{}{}
		out = append(out, fn)
	}
	return out, nil
}

func parseRuleSpecs(n ast.Node) ([]RuleSpec, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: rules must be a list", ErrInvalidSchema)
	}
	out := make([]RuleSpec, 0, len(seq.Values))
	seenIDs := make(map[string]struct{}, len(seq.Values))
	seenTags := make(map[string]string)
	for i, item := range seq.Values {
		iw := fmt.Sprintf("rules[%d]", i)
		var r RuleSpec
		err := WalkMapping(item, iw, nil,
			Field{Name: "id", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".id")
				if err != nil {
					return err
				}
				if strings.ContainsAny(s, " \t:") {
					return fmt.Errorf("%w: %s.id %q must not contain whitespace or ':'", ErrInvalidSchema, iw, s)
				}
				r.ID = s
				return nil
			}},
			Field{Name: "kind", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".kind")
				if err != nil {
					return err
				}
				if s != "lint" && s != "breaking" {
					return fmt.Errorf("%w: %s.kind must be lint or breaking, got %q", ErrInvalidSchema, iw, s)
				}
				r.Kind = s
				return nil
			}},
			Field{Name: "target", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".target")
				if err != nil {
					return err
				}
				if !validRuleTargets[s] {
					return fmt.Errorf("%w: %s.target: invalid target %q", ErrInvalidSchema, iw, s)
				}
				r.Target = s
				return nil
			}},
			Field{Name: "severity", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".severity")
				if err != nil {
					return err
				}
				if s != "error" && s != "warning" {
					return fmt.Errorf("%w: %s.severity must be error or warning, got %q", ErrInvalidSchema, iw, s)
				}
				r.Severity = s
				return nil
			}},
			Field{Name: "tags", Read: func(v ast.Node) error {
				tags, err := SingleLineList(v, iw+".tags", false)
				if err != nil {
					return err
				}
				tagSeen := make(map[string]struct{}, len(tags))
				for _, t := range tags {
					if strings.ContainsAny(t, " \t:") {
						return fmt.Errorf("%w: %s.tags: tag %q must not contain whitespace or ':'", ErrInvalidSchema, iw, t)
					}
					if _, dup := tagSeen[t]; dup {
						return fmt.Errorf("%w: %s.tags: duplicate tag %q", ErrInvalidSchema, iw, t)
					}
					tagSeen[t] = struct{}{}
				}
				r.Tags = tags
				return nil
			}},
			Field{Name: "params", Read: func(v ast.Node) error {
				pseq, ok := v.(*ast.SequenceNode)
				if !ok || len(pseq.Values) == 0 {
					return fmt.Errorf("%w: %s.params must be a non-empty list", ErrInvalidSchema, iw)
				}
				pseen := make(map[string]struct{}, len(pseq.Values))
				for j, pitem := range pseq.Values {
					pw := fmt.Sprintf("%s.params[%d]", iw, j)
					var rp RuleParamSpec
					err := WalkMapping(pitem, pw, nil,
						Field{Name: "name", Required: true, Read: func(x ast.Node) error {
							s, err := SingleLine(x, pw+".name")
							if err != nil {
								return err
							}
							if !isValidAlias(s) {
								return fmt.Errorf("%w: %s.name %q must be a valid identifier", ErrInvalidSchema, pw, s)
							}
							rp.Name = s
							return nil
						}},
						Field{Name: "type", Required: true, Read: func(x ast.Node) error {
							s, err := SingleLine(x, pw+".type")
							if err != nil {
								return err
							}
							rp.Type = s
							return nil
						}},
						Field{Name: "default", Required: true, Read: func(x ast.Node) error {
							pv, err := ParseParamValue(x, pw+".default")
							if err != nil {
								return err
							}
							rp.Default = pv
							return nil
						}},
					)
					if err != nil {
						return err
					}
					if _, dup := pseen[rp.Name]; dup {
						return fmt.Errorf("%w: %s: duplicate rule parameter %q", ErrInvalidSchema, pw, rp.Name)
					}
					pseen[rp.Name] = struct{}{}
					r.Params = append(r.Params, rp)
				}
				return nil
			}},
			Field{Name: "cel", Required: true, Read: func(v ast.Node) error {
				s, ok := TextScalar(v, false)
				if !ok || strings.TrimSpace(s) == "" {
					return fmt.Errorf("%w: %s.cel must be non-empty CEL text", ErrInvalidSchema, iw)
				}
				r.CEL = s
				return nil
			}},
			Field{Name: "message", Required: true, Read: func(v ast.Node) error {
				if _, isMap := v.(*ast.MappingNode); isMap {
					return WalkMapping(v, iw+".message", nil,
						Field{Name: "cel", Required: true, Read: func(x ast.Node) error {
							s, ok := TextScalar(x, false)
							if !ok || strings.TrimSpace(s) == "" {
								return fmt.Errorf("%w: %s.message.cel must be non-empty CEL text", ErrInvalidSchema, iw)
							}
							r.Message = RuleMessage{CEL: s}
							return nil
						}},
					)
				}
				s, err := SingleLine(v, iw+".message")
				if err != nil {
					return err
				}
				r.Message = RuleMessage{Text: s}
				return nil
			}},
			Field{Name: "fix", Read: func(v ast.Node) error {
				var fix RuleFixSpec
				err := WalkMapping(v, iw+".fix", nil,
					Field{Name: "span", Read: func(x ast.Node) error {
						s, err := SingleLine(x, iw+".fix.span")
						if err != nil {
							return err
						}
						switch s {
						case FixSpanName, FixSpanDeclaration, FixSpanPackage, FixSpanFile:
							fix.Span = s
							return nil
						default:
							return fmt.Errorf("%w: %s.fix.span: invalid span %q (want name, declaration, package, or file)", ErrInvalidSchema, iw, s)
						}
					}},
					Field{Name: "replacement_cel", Required: true, Read: func(x ast.Node) error {
						s, ok := TextScalar(x, false)
						if !ok || strings.TrimSpace(s) == "" {
							return fmt.Errorf("%w: %s.fix.replacement_cel must be non-empty CEL text", ErrInvalidSchema, iw)
						}
						fix.ReplacementCEL = s
						return nil
					}},
				)
				if err != nil {
					return err
				}
				r.Fix = &fix
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		if r.Fix != nil {
			if r.Kind != "lint" {
				return nil, fmt.Errorf("%w: %s: fix is only supported on lint rules", ErrInvalidSchema, iw)
			}
			if err := ValidateFixSpan(r.Target, r.Fix.Span); err != nil {
				return nil, fmt.Errorf("%w: %s: %v", ErrInvalidSchema, iw, err)
			}
		}
		if _, dup := seenIDs[r.ID]; dup {
			return nil, fmt.Errorf("%w: %s: duplicate rule id %q", ErrInvalidSchema, iw, r.ID)
		}
		if ownerRule, collides := seenTags[r.ID]; collides {
			return nil, fmt.Errorf("%w: %s: rule id %q collides with tag on rule %q", ErrInvalidSchema, iw, r.ID, ownerRule)
		}
		seenIDs[r.ID] = struct{}{}
		for _, t := range r.Tags {
			if _, collides := seenIDs[t]; collides {
				return nil, fmt.Errorf("%w: %s: tag %q collides with rule id %q", ErrInvalidSchema, iw, t, t)
			}
			if _, ok := seenTags[t]; !ok {
				seenTags[t] = r.ID
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// FormatRuleFile emits a `*.rules.yaml` file canonically and verifies round-trip idempotence.
func FormatRuleFile(rf *RuleFile) ([]byte, error) {
	if rf == nil {
		return nil, fmt.Errorf("%w: nil rule file", ErrInvalidSchema)
	}
	if rf.CELEnv != 0 && rf.CELEnv != 1 {
		return nil, fmt.Errorf("%w: celEnv: unsupported CEL environment version %d (want 1)", ErrInvalidSchema, rf.CELEnv)
	}
	for i, r := range rf.Rules {
		if r.Message.CEL != "" && r.Message.Text != "" {
			return nil, fmt.Errorf("%w: rules[%d].message cannot specify both static text and cel", ErrInvalidSchema, i)
		}
		for j, rp := range r.Params {
			if err := validateParamValue(rp.Default, fmt.Sprintf("rules[%d].params[%d].default", i, j)); err != nil {
				return nil, err
			}
		}
	}
	out := emitRuleFile(rf, nil, nil)
	reparsed, _, err := ParseRuleFileWithDoc(out)
	if err != nil {
		return nil, err
	}
	out2 := emitRuleFile(reparsed, nil, nil)
	if !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: rule file emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

// MachineSettingKey names a machine-scoped configuration setting (`REQ-cfg-machine-settings`).
type MachineSettingKey string

// Supported MachineSettingKey values (`REQ-cfg-machine-settings`).
const (
	KeyProxy       MachineSettingKey = "proxy"
	KeyNoProxy     MachineSettingKey = "noproxy"
	KeyCache       MachineSettingKey = "cache"
	KeyTrustedRoot MachineSettingKey = "trusted_root"
	KeyNetrc       MachineSettingKey = "netrc"
	KeySSH         MachineSettingKey = "ssh"
	KeyRunner      MachineSettingKey = "runner"
	KeyPluginPull  MachineSettingKey = "plugin_pull"
)

type machineSettingDef struct {
	env          string
	defaultValue string
	isPath       bool
	allowed      []string
	validate     func(string) error
}

var canonicalMachineSettingOrder = []MachineSettingKey{
	KeyProxy,
	KeyNoProxy,
	KeyCache,
	KeyTrustedRoot,
	KeyNetrc,
	KeySSH,
	KeyRunner,
	KeyPluginPull,
}

var machineSettingDefs = map[MachineSettingKey]machineSettingDef{
	KeyProxy:       {env: "PBPROXY", defaultValue: "direct", validate: func(v string) error { _, err := ParseProxyList(v); return err }},
	KeyNoProxy:     {env: "PBNOPROXY", validate: func(v string) error { _, err := CompilePathMatchers(v); return err }},
	KeyCache:       {env: "PBCACHE", isPath: true},
	KeyTrustedRoot: {env: "PBTRUSTEDROOT", isPath: true},
	KeyNetrc:       {env: "PBNETRC", isPath: true},
	KeySSH:         {env: "PBSSH", validate: func(v string) error { _, err := CompileSSHMatchers(v); return err }},
	KeyRunner:      {env: "PBRUNNER", defaultValue: "auto", allowed: []string{"auto", "native", "docker", "podman"}},
	KeyPluginPull:  {env: "PBPLUGINPULL", defaultValue: "if-not-present", allowed: []string{"if-not-present", "always", "never"}},
}

// ResolvedSetting pairs a resolved value with its authoritative layer (`flag`, `env`, `file`, or `default`).
type ResolvedSetting struct {
	Value string
	Layer string
}

// MachineSettings holds parsed `pb/config.yaml` values and environment lookup for layered resolution.
type MachineSettings struct {
	configPath string
	fileValues map[MachineSettingKey]string
	getenv     func(string) string
}

func isWindowsAbsPath(p string) bool {
	if len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	if len(p) >= 5 && ((p[0] == '\\' && p[1] == '\\') || (p[0] == '/' && p[1] == '/')) {
		rest := strings.ReplaceAll(p[2:], "\\", "/")
		server, share, ok := strings.Cut(rest, "/")
		return ok && server != "" && share != "" && share[0] != '/'
	}
	return false
}

func joinWindowsConfigPath(appData string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(appData, "pb", "config.yaml")
	}
	sep := `\`
	if !strings.ContainsRune(appData, '\\') {
		sep = "/"
	}
	return strings.TrimRight(appData, `\/`) + sep + "pb" + sep + "config.yaml"
}

// DefaultMachineConfigPath resolves `<UserConfigDir>/pb/config.yaml`, rejecting relative
// `$XDG_CONFIG_HOME` / `%AppData%` overrides per `REQ-cfg-machine-settings`.
func DefaultMachineConfigPath(goos string, getenv func(string) string) (string, bool, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch goos {
	case "windows":
		appData := getenv("AppData")
		if appData == "" {
			return "", false, nil
		}
		if !isWindowsAbsPath(appData) {
			return "", false, fmt.Errorf("%w: %%AppData%% %q must be an absolute path", ErrInvalidSchema, appData)
		}
		return joinWindowsConfigPath(appData), true, nil
	case "darwin":
		home := getenv("HOME")
		if home == "" {
			return "", false, nil
		}
		if !filepath.IsAbs(home) {
			return "", false, fmt.Errorf("%w: $HOME %q must be an absolute path", ErrInvalidSchema, home)
		}
		return filepath.Join(home, "Library", "Application Support", "pb", "config.yaml"), true, nil
	default:
		if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
			if !filepath.IsAbs(xdg) {
				return "", false, fmt.Errorf("%w: $XDG_CONFIG_HOME %q must be an absolute path", ErrInvalidSchema, xdg)
			}
			return filepath.Join(xdg, "pb", "config.yaml"), true, nil
		}
		home := getenv("HOME")
		if home == "" {
			return "", false, nil
		}
		if !filepath.IsAbs(home) {
			return "", false, fmt.Errorf("%w: $HOME %q must be an absolute path", ErrInvalidSchema, home)
		}
		return filepath.Join(home, ".config", "pb", "config.yaml"), true, nil
	}
}

// DefaultCacheDir resolves `<UserCacheDir>/pb` across Linux, macOS, and Windows,
// rejecting relative `$XDG_CACHE_HOME`, `$HOME`, or `%LocalAppData%` paths (`REQ-cfg-machine-settings`).
func DefaultCacheDir(goos string, getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch goos {
	case "windows":
		local := getenv("LocalAppData")
		if local == "" {
			return "", errors.New("%LocalAppData% is not set; set PBCACHE explicitly")
		}
		if !isWindowsAbsPath(local) {
			return "", fmt.Errorf("%%LocalAppData%% %q must be an absolute path", local)
		}
		if runtime.GOOS == "windows" {
			return filepath.Join(local, "pb"), nil
		}
		sep := `\`
		if !strings.ContainsRune(local, '\\') {
			sep = "/"
		}
		return strings.TrimRight(local, `\/`) + sep + "pb", nil
	case "darwin":
		home := getenv("HOME")
		if home == "" {
			return "", errors.New("$HOME is not set; set PBCACHE explicitly")
		}
		if !strings.HasPrefix(home, "/") {
			return "", fmt.Errorf("$HOME %q must be an absolute path", home)
		}
		if runtime.GOOS == "windows" {
			return strings.TrimRight(home, "/") + "/Library/Caches/pb", nil
		}
		return filepath.Join(home, "Library", "Caches", "pb"), nil
	default:
		if xdg := getenv("XDG_CACHE_HOME"); xdg != "" {
			if !strings.HasPrefix(xdg, "/") && !filepath.IsAbs(xdg) {
				return "", fmt.Errorf("$XDG_CACHE_HOME %q must be an absolute path", xdg)
			}
			if runtime.GOOS == "windows" && strings.HasPrefix(xdg, "/") {
				return strings.TrimRight(xdg, "/") + "/pb", nil
			}
			return filepath.Join(xdg, "pb"), nil
		}
		home := getenv("HOME")
		if home == "" {
			return "", errors.New("$HOME is not set; set PBCACHE explicitly")
		}
		if !strings.HasPrefix(home, "/") && !filepath.IsAbs(home) {
			return "", fmt.Errorf("$HOME %q must be an absolute path", home)
		}
		if runtime.GOOS == "windows" && strings.HasPrefix(home, "/") {
			return strings.TrimRight(home, "/") + "/.cache/pb", nil
		}
		return filepath.Join(home, ".cache", "pb"), nil
	}
}

// ResolveCacheDir resolves the effective pb cache directory (`PBCACHE > pb/config.yaml > DefaultCacheDir`)
// for the given OS and environment reader (`REQ-cfg-machine-settings`).
func ResolveCacheDir(goos string, getenv func(string) string) (string, error) {
	ms, err := LoadMachineSettingsWithEnv(goos, getenv)
	if err != nil {
		return "", err
	}
	rs, err := ms.Resolve(KeyCache, "", false)
	if err != nil {
		return "", err
	}
	if rs.Value != "" {
		return rs.Value, nil
	}
	return DefaultCacheDir(goos, getenv)
}

// EmptyMachineSettingsWithEnv constructs MachineSettings backed solely by
// environment variables and built-in defaults without a pb/config.yaml file layer.
func EmptyMachineSettingsWithEnv(getenv func(string) string) *MachineSettings {
	return &MachineSettings{fileValues: map[MachineSettingKey]string{}, getenv: getenv}
}

// FallbackMachineSettingsPreservingTrustedRoot recovers an environment/default
// MachineSettings when `<UserConfigDir>/pb/config.yaml` has a YAML or schema error
// on non-trust keys, while strictly preserving any configured `trusted_root` path
// and failing closed if `trusted_root` itself is malformed or ambiguous (`REQ-trust-offline-root`).
func FallbackMachineSettingsPreservingTrustedRoot(goos string, getenv func(string) string, origErr error) (*MachineSettings, error) {
	if !errors.Is(origErr, ErrInvalidSchema) && !errors.Is(origErr, ErrForbiddenYAML) {
		return nil, origErr
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	defPath, hasPath, pErr := DefaultMachineConfigPath(goos, getenv)
	if pErr != nil || !hasPath {
		return nil, origErr
	}
	if getenv("PBTRUSTEDROOT") != "" {
		return EmptyMachineSettingsWithEnv(getenv), nil
	}
	raw, rErr := os.ReadFile(defPath)
	if errors.Is(rErr, fs.ErrNotExist) {
		return EmptyMachineSettingsWithEnv(getenv), nil
	}
	if rErr != nil {
		return nil, origErr
	}
	doc, dErr := Doc(raw)
	if dErr != nil {
		if bytes.Contains(bytes.ToLower(raw), []byte("trusted_root")) ||
			bytes.Contains(raw, []byte(`\x`)) ||
			bytes.Contains(raw, []byte(`\u`)) ||
			bytes.Contains(raw, []byte(`\U`)) {
			return nil, origErr
		}
		return EmptyMachineSettingsWithEnv(getenv), nil
	}
	ms := &MachineSettings{
		configPath: defPath,
		fileValues: map[MachineSettingKey]string{},
		getenv:     getenv,
	}
	if doc == nil {
		return ms, nil
	}
	for _, kv := range doc.Values {
		if kv.Key.(*ast.StringNode).Value != string(KeyTrustedRoot) {
			continue
		}
		val, sErr := SingleLine(kv.Value, "config file "+defPath+": key \"trusted_root\"")
		if sErr != nil || strings.TrimSpace(val) == "" {
			return nil, origErr
		}
		if !filepath.IsAbs(val) && !isWindowsAbsPath(val) {
			val = filepath.Join(filepath.Dir(defPath), filepath.FromSlash(val))
		}
		ms.fileValues[KeyTrustedRoot] = val
	}
	return ms, nil
}

// LoadMachineSettingsWithEnv loads machine settings using an explicit GOOS and environment reader.
func LoadMachineSettingsWithEnv(goos string, getenv func(string) string) (*MachineSettings, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	path, hasPath, err := DefaultMachineConfigPath(goos, getenv)
	if err != nil {
		return nil, err
	}
	if !hasPath {
		return EmptyMachineSettingsWithEnv(getenv), nil
	}
	return LoadMachineSettingsFile(path, getenv)
}

// ParseMachineConfig parses and validates a machine `pb/config.yaml` file (`REQ-cfg-machine-settings`).
func ParseMachineConfig(data []byte) (map[MachineSettingKey]string, error) {
	vals, _, err := ParseMachineConfigWithDoc(data, "machine config")
	return vals, err
}

// ParseMachineConfigWithDoc parses and validates a machine `pb/config.yaml` file, returning raw
// authored values (before relative-path expansion) and the root AST mapping.
func ParseMachineConfigWithDoc(data []byte, layer string) (map[MachineSettingKey]string, *ast.MappingNode, error) {
	if strings.TrimSpace(layer) == "" {
		layer = "machine config"
	}
	doc, err := Doc(data)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", layer, err)
	}
	vals := make(map[MachineSettingKey]string)
	if doc == nil {
		return vals, nil, nil
	}
	for _, kv := range doc.Values {
		key := MachineSettingKey(kv.Key.(*ast.StringNode).Value)
		def, ok := machineSettingDefs[key]
		if !ok {
			return nil, nil, fmt.Errorf("%w: %s: unknown key %q", ErrInvalidSchema, layer, key)
		}
		val, err := SingleLine(kv.Value, fmt.Sprintf("%s: key %q", layer, key))
		if err != nil || strings.TrimSpace(val) == "" {
			return nil, nil, fmt.Errorf("%w: %s: key %q must be a non-empty single-line string without control characters", ErrInvalidSchema, layer, key)
		}
		if len(def.allowed) > 0 && !slices.Contains(def.allowed, val) {
			return nil, nil, fmt.Errorf("%w: %s: key %q has invalid value %q (allowed: %s)", ErrInvalidSchema, layer, key, val, strings.Join(def.allowed, ", "))
		}
		if def.validate != nil {
			if err := def.validate(val); err != nil {
				return nil, nil, fmt.Errorf("%w: %s: key %q has invalid value %q: %v", ErrInvalidSchema, layer, key, val, err)
			}
		}
		vals[key] = val
	}
	return vals, doc, nil
}

// FormatMachineConfig emits a machine `pb/config.yaml` file canonically and verifies round-trip idempotence.
func FormatMachineConfig(vals map[MachineSettingKey]string) ([]byte, error) {
	for k, v := range vals {
		def, ok := machineSettingDefs[k]
		if !ok {
			return nil, fmt.Errorf("%w: machine config: unknown key %q", ErrInvalidSchema, k)
		}
		if strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: machine config: key %q must be a non-empty single-line string", ErrInvalidSchema, k)
		}
		if len(def.allowed) > 0 && !slices.Contains(def.allowed, v) {
			return nil, fmt.Errorf("%w: machine config: key %q has invalid value %q", ErrInvalidSchema, k, v)
		}
		if def.validate != nil {
			if err := def.validate(v); err != nil {
				return nil, fmt.Errorf("%w: machine config: key %q has invalid value %q: %v", ErrInvalidSchema, k, v, err)
			}
		}
	}
	out := emitMachineConfig(vals, nil, nil)
	reparsed, _, err := ParseMachineConfigWithDoc(out, "machine config")
	if err != nil {
		return nil, err
	}
	out2 := emitMachineConfig(reparsed, nil, nil)
	if !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: machine config emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

// LoadMachineSettingsFile loads a specific `config.yaml` file (treating ENOENT as empty).
func LoadMachineSettingsFile(path string, getenv func(string) string) (*MachineSettings, error) {
	ms := &MachineSettings{
		configPath: path,
		fileValues: map[MachineSettingKey]string{},
		getenv:     getenv,
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ms, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	rawVals, _, err := ParseMachineConfigWithDoc(data, "config file "+path)
	if err != nil {
		return nil, err
	}
	for key, val := range rawVals {
		def := machineSettingDefs[key]
		if def.isPath && !filepath.IsAbs(val) && !isWindowsAbsPath(val) {
			val = filepath.Join(filepath.Dir(path), filepath.FromSlash(val))
		}
		ms.fileValues[key] = val
	}
	return ms, nil
}

// Resolve evaluates `flag > env > config.yaml > default` for key (`REQ-cfg-machine-settings`),
// validating constrained settings at the winning layer and attributing errors to that layer.
func (ms *MachineSettings) Resolve(key MachineSettingKey, flagVal string, flagSet bool) (ResolvedSetting, error) {
	def, ok := machineSettingDefs[key]
	if !ok {
		return ResolvedSetting{}, fmt.Errorf("%w: unknown setting %q", ErrInvalidSchema, key)
	}
	checkVal := func(val, layer string) (ResolvedSetting, error) {
		if len(def.allowed) > 0 && !slices.Contains(def.allowed, val) {
			return ResolvedSetting{}, fmt.Errorf("%w: %s: invalid %s value %q (allowed: %s)", ErrInvalidSchema, layer, key, val, strings.Join(def.allowed, ", "))
		}
		if val != "" && def.validate != nil {
			if err := def.validate(val); err != nil {
				return ResolvedSetting{}, fmt.Errorf("%w: %s: invalid %s value %q: %v", ErrInvalidSchema, layer, key, val, err)
			}
		}
		return ResolvedSetting{Value: val, Layer: layer}, nil
	}
	if flagSet {
		if flagVal == "" {
			return ResolvedSetting{}, fmt.Errorf("%w: flag --%s must not be empty", ErrInvalidSchema, strings.ReplaceAll(string(key), "_", "-"))
		}
		return checkVal(flagVal, "flag --"+strings.ReplaceAll(string(key), "_", "-"))
	}
	if ms.getenv != nil {
		if ev := ms.getenv(def.env); ev != "" {
			return checkVal(ev, "environment variable "+def.env)
		}
	}
	if fv, ok := ms.fileValues[key]; ok {
		return checkVal(fv, "config file "+ms.configPath)
	}
	return ResolvedSetting{Value: def.defaultValue, Layer: "default"}, nil
}
