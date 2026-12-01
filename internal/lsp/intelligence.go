package lsp

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/workspace"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/schema"
)

// Hover serves rich Markdown hover documentation (`REQ-editor-intelligence`):
// fenced `protobuf` declaration signature, wire field tag/type/cardinality,
// resolved Editions features, and stripped leading comments.
func (s *Server) Hover(ctx context.Context, params *protocol.HoverParams) (*protocol.Hover, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.snapshotForRequest(ctx)
	pctx, f := s.resolveFileContext(snap, params.TextDocument.URI)
	if pctx == nil || pctx.wsSnap == nil || f == nil {
		return nil, nil
	}
	offset := f.mapper.PositionOffset(params.Position)
	hov, err := pctx.wsSnap.Hover(f.importPath, offset)
	if err != nil || hov == nil {
		return nil, nil
	}
	md := renderHoverMarkdown(hov)
	if md == "" {
		return nil, nil
	}
	rng := f.mapper.OffsetRange(hov.Span.Start, hov.Span.End)
	return &protocol.Hover{
		Contents: &protocol.MarkupContent{
			Kind:  protocol.MarkupKindMarkdown,
			Value: md,
		},
		Range: &rng,
	}, nil
}

func renderHoverMarkdown(hov *workspace.HoverInfo) string {
	var b strings.Builder
	if hov.Signature != "" {
		b.WriteString("```protobuf\n")
		b.WriteString(hov.Signature)
		b.WriteString("\n```\n")
	}
	if hov.Deprecated {
		b.WriteString("\n*Deprecated*\n")
	}
	if fld, ok := hov.Descriptor.(protoreflect.FieldDescriptor); ok {
		if wireLine := formatWireDetails(fld); wireLine != "" {
			b.WriteString("\n")
			b.WriteString(wireLine)
			b.WriteString("\n")
		}
	}
	if featLine := formatHoverFeatures(hov.Features, hov.Kind, hov.Descriptor); featLine != "" {
		b.WriteString("\n")
		b.WriteString(featLine)
		b.WriteString("\n")
	}
	if doc := strings.TrimSpace(hov.Documentation); doc != "" {
		b.WriteString("\n---\n\n")
		b.WriteString(doc)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func formatWireDetails(fld protoreflect.FieldDescriptor) string {
	if fld == nil {
		return ""
	}
	wireType := protoWireTypeName(fld.Kind())
	packed := ""
	if fld.IsList() && fld.IsPacked() {
		packed = " (`packed = true`, wire `LEN`)"
	}
	return fmt.Sprintf("**Wire:** tag `%d`, kind `%s` (wire `%s`), cardinality `%s`%s",
		fld.Number(), fld.Kind().String(), wireType, fld.Cardinality().String(), packed)
}

func protoWireTypeName(k protoreflect.Kind) string {
	switch k {
	case protoreflect.BoolKind, protoreflect.EnumKind,
		protoreflect.Int32Kind, protoreflect.Int64Kind,
		protoreflect.Uint32Kind, protoreflect.Uint64Kind,
		protoreflect.Sint32Kind, protoreflect.Sint64Kind:
		return "VARINT"
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return "I64"
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return "I32"
	case protoreflect.GroupKind:
		return "SGROUP/EGROUP"
	default:
		return "LEN"
	}
}

func formatHoverFeatures(fs *descriptorpb.FeatureSet, kind compile.SymbolKind, desc protoreflect.Descriptor) string {
	if fs == nil || kind.IsPackage() {
		return ""
	}
	featMsg := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName("FeatureSet")
	if featMsg == nil {
		return ""
	}
	var wanted []string
	switch kind {
	case compile.SymbolField, compile.SymbolExtension:
		wanted = []string{"field_presence", "repeated_field_encoding", "utf8_validation", "message_encoding"}
	case compile.SymbolEnum:
		wanted = []string{"enum_type"}
	case compile.SymbolMessage:
		wanted = []string{"message_encoding", "json_format"}
	default:
		if _, isFile := desc.(protoreflect.FileDescriptor); isFile {
			wanted = []string{"field_presence", "enum_type", "repeated_field_encoding", "utf8_validation", "message_encoding", "json_format"}
		} else {
			return ""
		}
	}

	fsm := fs.ProtoReflect()
	var pairs []string
	for _, fname := range wanted {
		ff := featMsg.Fields().ByName(protoreflect.Name(fname))
		if ff == nil || !fsm.Has(ff) {
			continue
		}
		val := fsm.Get(ff)
		if !val.IsValid() {
			continue
		}
		valStr := val.String()
		if ff.Kind() == protoreflect.EnumKind && ff.Enum() != nil {
			if ev := ff.Enum().Values().ByNumber(val.Enum()); ev != nil {
				valStr = string(ev.Name())
			}
		}
		pairs = append(pairs, fmt.Sprintf("`%s=%s`", fname, valStr))
	}
	if len(pairs) == 0 {
		return ""
	}
	return "**Features:** " + strings.Join(pairs, ", ")
}

// Completion serves context-aware completions across `.proto`, `pb.yaml`, `pb.work`,
// `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml` buffers (`REQ-editor-intelligence`).
func (s *Server) Completion(ctx context.Context, params *protocol.CompletionParams) (protocol.CompletionResult, error) {
	if params == nil {
		return protocol.CompletionItemSlice{}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	raw, ok := s.currentBytesForURI(snap, cu)
	if !ok {
		return protocol.CompletionItemSlice{}, nil
	}
	mapper := protocol.NewMapper(raw, snap.enc)
	offset := mapper.PositionOffset(params.Position)
	linePrefix := linePrefixBeforeOffset(raw, offset)

	absPath, _ := uriToFilePath(cu)
	base := filepath.Base(absPath)

	switch {
	case base == config.ManifestFileName:
		return protocol.CompletionItemSlice(completeManifestYAML(raw, offset, linePrefix)), nil
	case base == config.WorkFileName:
		return protocol.CompletionItemSlice(completeWorkYAML(linePrefix)), nil
	case config.IsRuleFileName(base):
		return protocol.CompletionItemSlice(completeRulesYAML(raw, offset, linePrefix)), nil
	case config.IsTestFileName(base):
		return protocol.CompletionItemSlice(completeTestYAML(raw, offset, linePrefix)), nil
	case s.isMachineConfigFile(absPath):
		return protocol.CompletionItemSlice(completeMachineConfigYAML(linePrefix)), nil
	case strings.HasSuffix(base, ".proto") || strings.HasSuffix(string(cu), ".proto"):
		return protocol.CompletionItemSlice(s.completeProto(snap, cu, raw, mapper, offset, linePrefix)), nil
	default:
		return protocol.CompletionItemSlice{}, nil
	}
}

func (s *Server) isMachineConfigFile(absPath string) bool {
	if absPath == "" {
		return false
	}
	if config.IsMachineConfigPath(absPath) {
		return true
	}
	if defCfg, hasDef, err := config.DefaultMachineConfigPath(runtime.GOOS, s.getenv); err == nil && hasDef {
		if cleanDef, cErr := canonicalFilePath(defCfg); cErr == nil && cleanDef == absPath {
			return true
		}
	}
	return false
}

func linePrefixBeforeOffset(text []byte, offset int) string {
	offset = min(max(0, offset), len(text))
	start := offset
	for start > 0 && text[start-1] != '\n' && text[start-1] != '\r' {
		start--
	}
	return string(text[start:offset])
}

func completeWorkYAML(linePrefix string) []protocol.CompletionItem {
	trimmed := strings.TrimSpace(linePrefix)
	if strings.HasPrefix(linePrefix, " ") || strings.HasPrefix(linePrefix, "\t") {
		return nil
	}
	if strings.Contains(trimmed, ":") {
		return nil
	}
	return makeYAMLKeyItems([]yamlKeyDoc{
		{"use", "Workspace member module directories (`use: [a, b]`)"},
		{"replace", "Workspace-wide dependency replacements"},
		{"trust", "Workspace-wide provenance trust floor"},
	})
}

func completeMachineConfigYAML(linePrefix string) []protocol.CompletionItem {
	trimmed := strings.TrimSpace(linePrefix)
	if strings.HasPrefix(linePrefix, " ") || strings.HasPrefix(linePrefix, "\t") {
		return nil
	}
	if key, _, hasColon := strings.Cut(trimmed, ":"); hasColon {
		switch strings.TrimSpace(key) {
		case "runner":
			return []protocol.CompletionItem{
				{Label: "auto", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Prefer native OS sandbox, falling back to Docker/Podman (`default`)")},
				{Label: "native", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Require native OS sandbox without container fallback")},
				{Label: "docker", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Run OCI plugins in Docker")},
				{Label: "podman", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Run OCI plugins in Podman")},
			}
		case "plugin_pull":
			return []protocol.CompletionItem{
				{Label: "if-not-present", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Pull plugin image only when absent from local store (`default`)")},
				{Label: "always", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Resolve and verify plugin manifest on every run")},
				{Label: "never", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Never contact registries; require cached plugin image")},
			}
		case "proxy":
			return []protocol.CompletionItem{
				{Label: "direct", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Fetch modules directly from VCS origins (`default`)")},
				{Label: "off", Kind: protocol.CompletionItemKindEnumMember, Detail: protocol.NewOptional("Forbid network module fetches")},
			}
		}
		return nil
	}
	return makeYAMLKeyItems([]yamlKeyDoc{
		{"proxy", "Comma-separated module proxy URLs, `direct`, or `off` (`PBPROXY`)"},
		{"noproxy", "Comma-separated module path-prefix globs bypassing proxies (`PBNOPROXY`)"},
		{"cache", "Module and OCI plugin cache directory (`PBCACHE`)"},
		{"trusted_root", "Custom Sigstore `trusted_root.json` path (`PBTRUSTEDROOT`)"},
		{"netrc", "Custom `.netrc` path for HTTPS module/proxy auth (`PBNETRC`)"},
		{"ssh", "Comma-separated `<glob>[=[<user>@]<host>[:<port>]]` SSH Git rules (`PBSSH`)"},
		{"runner", "Plugin execution backend (`auto` | `native` | `docker` | `podman`, `PBRUNNER`)"},
		{"plugin_pull", "OCI plugin pull policy (`if-not-present` | `always` | `never`, `PBPLUGINPULL`)"},
	})
}

func completeTestYAML(raw []byte, offset int, linePrefix string) []protocol.CompletionItem {
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	if indent == 0 {
		if strings.Contains(strings.TrimSpace(linePrefix), ":") {
			return nil
		}
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"rules", "Default enabled rule IDs or tags for the suite"},
			{"cases", "Declarative lint and breaking test cases"},
		})
	}
	if isInsideTestWantSection(raw, offset, indent) {
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"rule", "Expected rule ID (`<ID>`)"},
			{"severity", "Expected diagnostic severity (`error` | `warning`)"},
			{"path", "Expected `.proto` path (`a/v1/foo.proto`)"},
			{"line", "Expected 1-based start line"},
			{"column", "Expected 1-based UTF-32 start column"},
			{"end_line", "Expected 1-based end line"},
			{"end_column", "Expected 1-based UTF-32 end column"},
			{"message", "Expected single-line diagnostic message"},
			{"base", "Expect diagnostic anchored on baseline schema (`true` for deleted entities)"},
		})
	}
	return makeYAMLKeyItems([]yamlKeyDoc{
		{"name", "Unique test case name within the suite"},
		{"rules", "Case-specific enabled rule IDs or tags"},
		{"severity", "Per-rule or per-tag severity overrides (`error` | `warning`)"},
		{"params", "Rule parameter overrides (`{param: val}` or `{RULE: {param: val}}`)"},
		{"files", "Checked `.proto` file map for a lint case (`path.proto: | ...`)"},
		{"deps_files", "Unchecked imported dependency `.proto` files for a lint case"},
		{"old_files", "Baseline checked `.proto` file map for a breaking case"},
		{"old_deps_files", "Baseline dependency `.proto` files for a breaking case"},
		{"new_files", "Candidate checked `.proto` file map for a breaking case"},
		{"new_deps_files", "Candidate dependency `.proto` files for a breaking case"},
		{"want", "Expected diagnostics (`rule`, `severity`, `path`, `line`, `column`, `message`, `base`)"},
		{"want_fixed", "Expected `--fix` output `.proto` file map for a lint case"},
	})
}

func isInsideTestWantSection(raw []byte, offset int, curIndent int) bool {
	prefix := string(raw[:min(len(raw), max(0, offset))])
	lines := strings.Split(strings.ReplaceAll(prefix, "\r\n", "\n"), "\n")
	for i := len(lines) - 2; i >= 0; i-- {
		l := lines[i]
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		_, keyCol, rest := yamlLineKeyColumnAndText(l)
		if keyCol >= curIndent {
			continue
		}
		if key, _, ok := strings.Cut(rest, ":"); ok {
			return strings.TrimSpace(key) == "want"
		}
	}
	return false
}

type yamlKeyDoc struct {
	key string
	doc string
}

func makeYAMLKeyItems(keys []yamlKeyDoc) []protocol.CompletionItem {
	out := make([]protocol.CompletionItem, 0, len(keys))
	for _, k := range keys {
		out = append(out, protocol.CompletionItem{
			Label:      k.key,
			Kind:       protocol.CompletionItemKindProperty,
			Detail:     protocol.NewOptional(k.doc),
			InsertText: protocol.NewOptional(k.key + ": "),
		})
	}
	return out
}

func enclosingYAMLTopKey(text []byte, offset int) string {
	prefix := string(text[:min(len(text), max(0, offset))])
	lines := strings.Split(strings.ReplaceAll(prefix, "\r\n", "\n"), "\n")
	for i := len(lines) - 2; i >= 0; i-- {
		line := lines[i]
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
			continue
		}
		if key, _, ok := strings.Cut(line, ":"); ok {
			return strings.TrimSpace(key)
		}
	}
	return ""
}

func completeManifestYAML(raw []byte, offset int, linePrefix string) []protocol.CompletionItem {
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	if indent == 0 {
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"module", "Canonical module path (`<host>/<owner>/<repo>[/<subpath>][/vN]`)"},
			{"root", "Relative `.proto` root directory (defaults to `.`)"},
			{"deps", "Direct module dependencies (`<module-path>: <version>`)"},
			{"replace", "Root-only local path or `<module>@<version>` replacements"},
			{"lint", "Lint rulesets, selection, parameters, and suppressions"},
			{"breaking", "Breaking-change baseline, rulesets, selection, and suppressions"},
			{"generate", "Sandboxed/OCI code generation inputs and jobs"},
			{"trust", "Provenance trust policy (`posture`, `allow_local`, `min_tier`, `modules`, `plugins`)"},
		})
	}
	switch enclosingYAMLTopKey(raw, offset) {
	case "lint":
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"rulesets", "Imported external or local rulesets"},
			{"enable", "Enabled rule IDs or tags"},
			{"exclude", "Excluded rule IDs or tags"},
			{"severity", "Per-rule or per-tag severity overrides (`error` | `warning`)"},
			{"params", "Typed parameter overrides for rules"},
			{"ignore", "Path/rule suppression entries"},
			{"disallow_comment_ignores", "Reject inline `// pb:ignore` comments when `true`"},
			{"inputs", "Explicit checked input population (`module`, `path`, `descriptor_set`)"},
		})
	case "breaking":
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"against", "Default baseline (`pinned`, `<rev>`, `<dir>`, `*.binpb`, `<repo>.git#<ref>`)"},
			{"rulesets", "Imported external or local rulesets"},
			{"enable", "Enabled breaking rule IDs or tags"},
			{"exclude", "Excluded breaking rule IDs or tags"},
			{"severity", "Per-rule or per-tag severity overrides (`error` | `warning`)"},
			{"params", "Typed parameter overrides for rules"},
			{"ignore", "Path/rule suppression entries"},
			{"inputs", "Explicit checked input population"},
		})
	case "generate":
		if isInsideCELBlock(raw, offset, linePrefix) {
			items := []protocol.CompletionItem{
				{
					Label:  "file",
					Kind:   protocol.CompletionItemKindVariable,
					Detail: protocol.NewOptional("Current FileDescriptorProto (`target: file` override)"),
				},
				{
					Label:  "optional",
					Kind:   protocol.CompletionItemKindModule,
					Detail: protocol.NewOptional("CEL optionals (`optional.of(v)`, `optional.none()`)"),
				},
			}
			for _, fn := range celEnv1BuiltinFunctions {
				items = append(items, protocol.CompletionItem{
					Label:  fn.name,
					Kind:   protocol.CompletionItemKindFunction,
					Detail: protocol.NewOptional(fn.sig),
				})
			}
			return items
		}
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"inputs", "Explicit generation inputs (`module`, `path`, `descriptor_set`, `files`)"},
			{"clean", "Remove managed output directories before writing generated files"},
			{"overrides", "Declarative or CEL file-option overrides (`files`, `module`, `except`, `option`, `preserve`, `value`, `cel`)"},
			{"plugins", "Ordered OCI or local plugin invocations (`ref`, `local`, `out`, `opt`, `files`, `include_imports`, `include_wkt`, `clean`)"},
			{"jobs", "Named generation jobs (`generate.jobs.<name>`)"},
			{"files", "Target `.proto` path glob(s)"},
			{"module", "Module path scope"},
			{"except", "Excluded module path(s)"},
			{"option", "Target `FileOptions` field or custom extension"},
			{"preserve", "Restore `.proto`-authored option (`preserve: true`)"},
			{"value", "Exact literal option value"},
			{"cel", "Bounded-cost `celEnv: 1` expression over `file` (`optional.none()` skips)"},
		})
	case "trust":
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"posture", "Default trust posture (`allow-unsigned` | `require-provenance`)"},
			{"allow_local", "Allow sandboxed `local` host plugin commands in `generate.plugins`"},
			{"min_tier", "Minimum sandbox isolation tier (`Strong` | `OS`)"},
			{"modules", "Longest-prefix module/ruleset trust rules (`prefix`, `posture`, `issuer`, `san`, `keys`)"},
			{"plugins", "Longest-prefix OCI plugin trust rules (`prefix`, `posture`, `issuer`, `san`, `keys`)"},
		})
	}
	return nil
}

var celEnv1BuiltinFunctions = []struct {
	name string
	sig  string
}{
	{"comments", "comments(desc) -> map<string, dyn> — leading/trailing/detached source comments"},
	{"parent", "parent(desc) -> dyn? — enclosing parent descriptor"},
	{"file", "file(desc) -> FileDescriptorProto — declaring file descriptor"},
	{"fullName", "fullName(desc) -> string — fully qualified Protobuf name"},
	{"messages", "messages(fileOrMsg) -> list<DescriptorProto> — nested message descriptors"},
	{"enums", "enums(fileOrMsg) -> list<EnumDescriptorProto> — nested enum descriptors"},
	{"extensions", "extensions(fileOrMsg) -> list<FieldDescriptorProto> — extension descriptors"},
	{"services", "services(file) -> list<ServiceDescriptorProto> — service descriptors"},
	{"resolve", "resolve(fqn: string) -> dyn? — look up descriptor by fully qualified name"},
	{"fileByName", "fileByName(path: string) -> FileDescriptorProto? — look up file by import path"},
	{"imports", "imports(file) -> list<FileDescriptorProto> — direct imported file descriptors"},
	{"visible", "visible(file) -> list<FileDescriptorProto> — file + direct + public transitive imports"},
	{"references", "references(file) -> list<string> — referenced fully qualified names"},
	{"features", "features(desc) -> google.protobuf.FeatureSet — resolved Editions FeatureSet"},
	{"syntax", "syntax(file) -> string — declared syntax or edition"},
	{"dir", "dir(file) -> string — slash-separated directory of import path"},
	{"unique", "unique(list<T>) -> list<T> — order-preserving structural deduplication"},
	{"options", "options(desc) -> map<string, dyn> — decoded standard and custom extension options"},
	{"words", "words(string) -> list<string> — identifier word tokenization"},
	{"case", "case(name: string, style: string) -> string — convert identifier to pascal|camel|snake|upper-snake"},
	{"packageCycles", "packageCycles(files) -> list<list<string>> — Tarjan strongly connected package cycles"},
	{"matches", "string.matches(regex: string) -> bool"},
}

var celEnv1Variables = []struct {
	name string
	doc  string
}{
	{"file", "Current FileDescriptorProto (`lint` rules)"},
	{"files", "Checked list<FileDescriptorProto> (`target: package` / `target: set`)"},
	{"pkg", "Current package name string (`lint`, `target: package`)"},
	{"message", "Current DescriptorProto (`lint`, `target: message`)"},
	{"field", "Current FieldDescriptorProto (`lint`, `target: field`)"},
	{"oneof", "Current OneofDescriptorProto (`lint`, `target: oneof`)"},
	{"enum", "Current EnumDescriptorProto (`lint`, `target: enum`)"},
	{"enumValue", "Current EnumValueDescriptorProto (`lint`, `target: enum-value`)"},
	{"service", "Current ServiceDescriptorProto (`lint`, `target: service`)"},
	{"method", "Current MethodDescriptorProto (`lint`, `target: method`)"},
	{"extension", "Current FieldDescriptorProto (`lint`, `target: extension`)"},
	{"params", "Typed rule parameters (`params.<name>`)"},
	{"old", "Baseline entity descriptor (`breaking` rules; nullable when added)"},
	{"new", "Candidate entity descriptor (`breaking` rules; nullable when deleted)"},
	{"oldFile", "Baseline FileDescriptorProto (`breaking` entity rules)"},
	{"newFile", "Candidate FileDescriptorProto (`breaking` entity rules)"},
	{"oldFiles", "Baseline list<FileDescriptorProto> (`breaking`, `target: package` / `set`)"},
	{"newFiles", "Candidate list<FileDescriptorProto> (`breaking`, `target: package` / `set`)"},
	{"oldPackage", "Baseline package name (`breaking`, `target: package`)"},
	{"newPackage", "Candidate package name (`breaking`, `target: package`)"},
}

func completeRulesYAML(raw []byte, offset int, linePrefix string) []protocol.CompletionItem {
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	if indent == 0 {
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"celEnv", "CEL environment version (`celEnv: 1`)"},
			{"imports", "External or local helper ruleset imports (`alias`, `path`, `version`)"},
			{"functions", "Reusable non-recursive CEL helper functions (`name`, `params`, `returns`, `cel`)"},
			{"rules", "Lint and breaking rule definitions"},
		})
	}

	if isInsideCELBlock(raw, offset, linePrefix) {
		var items []protocol.CompletionItem
		for _, v := range celEnv1Variables {
			items = append(items, protocol.CompletionItem{
				Label:  v.name,
				Kind:   protocol.CompletionItemKindVariable,
				Detail: protocol.NewOptional(v.doc),
			})
		}
		for _, fn := range celEnv1BuiltinFunctions {
			items = append(items, protocol.CompletionItem{
				Label:  fn.name,
				Kind:   protocol.CompletionItemKindFunction,
				Detail: protocol.NewOptional(fn.sig),
			})
		}
		// Include any helper `functions:` declared in the current `.rules.yaml` buffer!
		if rf, err := config.ParseRuleFile(raw); err == nil {
			for _, fn := range rf.Functions {
				items = append(items, protocol.CompletionItem{
					Label:  fn.Name,
					Kind:   protocol.CompletionItemKindFunction,
					Detail: protocol.NewOptional(fmt.Sprintf("ruleset function %s(...) -> %s", fn.Name, fn.Returns)),
				})
			}
		}
		return items
	}

	return makeYAMLKeyItems([]yamlKeyDoc{
		{"id", "UPPER_SNAKE_CASE rule identifier"},
		{"kind", "Rule kind (`lint` | `breaking`)"},
		{"target", "Bound schema target (`file`, `package`, `message`, `field`, `oneof`, `enum`, `enum-value`, `service`, `method`, `extension`, `set`)"},
		{"severity", "Default diagnostic severity (`error` | `warning`)"},
		{"tags", "UPPER_SNAKE_CASE category tags"},
		{"params", "Typed rule parameters (`name`, `type`, `default`)"},
		{"cel", "Boolean `celEnv: 1` invariant (`true` = pass, `false` = finding)"},
		{"message", "Static string or `{ cel: <string-expr> }` finding message"},
		{"fix", "Deterministic quick-fix `{ replacement_cel: <string-expr> }`"},
		{"replacement_cel", "CEL expression yielding replacement source text"},
		{"name", "Function or parameter name"},
		{"type", "Closed `celEnv: 1` parameter type (`bool`, `int`, `uint`, `double`, `string`, `list<T>`, `map<K,V>`)"},
		{"default", "Default parameter literal"},
		{"returns", "Declared helper function return type"},
	})
}

func yamlLineKeyColumnAndText(line string) (lineIndent int, keyCol int, rest string) {
	lineIndent = len(line) - len(strings.TrimLeft(line, " \t"))
	s := line[lineIndent:]
	keyCol = lineIndent
	if strings.HasPrefix(s, "-") && (len(s) == 1 || s[1] == ' ' || s[1] == '\t') {
		afterDash := strings.TrimLeft(s[1:], " \t")
		keyCol = len(line) - len(afterDash)
		s = afterDash
	}
	return lineIndent, keyCol, s
}

func isCELYAMLHeader(rest string) (isHeader bool, isBlockScalar bool) {
	if !strings.HasPrefix(rest, "cel:") && !strings.HasPrefix(rest, "replacement_cel:") {
		return false, false
	}
	after := strings.TrimSpace(rest[strings.IndexByte(rest, ':')+1:])
	if strings.HasPrefix(after, "|") || strings.HasPrefix(after, ">") {
		return true, true
	}
	return true, false
}

func isInsideCELBlock(raw []byte, offset int, linePrefix string) bool {
	prefix := string(raw[:min(len(raw), max(0, offset))])
	lines := strings.Split(strings.ReplaceAll(prefix, "\r\n", "\n"), "\n")
	inBlock := false
	blockKeyIndent := 0
	for i := 0; i < len(lines)-1; i++ {
		l := lines[i]
		if strings.TrimSpace(l) == "" {
			continue
		}
		lineInd, keyCol, rest := yamlLineKeyColumnAndText(l)
		if inBlock && lineInd <= blockKeyIndent {
			inBlock = false
		}
		if !inBlock {
			if isHdr, isBlk := isCELYAMLHeader(rest); isHdr && isBlk {
				inBlock = true
				blockKeyIndent = keyCol
			}
		}
	}

	curLineInd, _, curRest := yamlLineKeyColumnAndText(linePrefix)
	if isHdr, isBlk := isCELYAMLHeader(curRest); isHdr {
		return !isBlk
	}
	if inBlock {
		return curLineInd > blockKeyIndent
	}
	return false
}

func (s *Server) completeProto(snap *Snapshot, cu uri.URI, raw []byte, mapper *protocol.Mapper, offset int, linePrefix string) []protocol.CompletionItem {
	var wsSnap *workspace.Snapshot
	var impPath string
	hasWorkspaceCtx := false
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil {
		wsSnap = pctx.wsSnap
		impPath = f.importPath
		hasWorkspaceCtx = true
	} else {
		wsSnap, impPath = s.ephemeralSnapshot(raw)
	}
	if wsSnap == nil {
		return nil
	}

	lineStart, lineEnd := lineBoundsAtOffset(raw, offset)

	var out []protocol.CompletionItem
	seen := make(map[string]bool)
	if wsItems, err := wsSnap.Completions(impPath, offset); err == nil {
		for _, wi := range wsItems {
			if seen[wi.Label] {
				continue
			}
			seen[wi.Label] = true
			newText := wi.Label
			if wi.InsertText != "" {
				newText = wi.InsertText
			}
			item := protocol.CompletionItem{
				Label: wi.Label,
				Kind:  workspaceCompletionKindToLSP(wi.Kind),
			}
			if wi.Detail != "" {
				item.Detail = protocol.NewOptional(wi.Detail)
			}
			if newText != wi.Label {
				item.InsertText = protocol.NewOptional(newText)
			}
			if mapper != nil {
				repStart := max(lineStart, min(wi.ReplaceSpan.Start, offset))
				repEnd := min(lineEnd, max(offset, wi.ReplaceSpan.End))
				if repEnd < repStart {
					repEnd = repStart
				}
				item.TextEdit = &protocol.TextEdit{
					Range:   mapper.OffsetRange(repStart, repEnd),
					NewText: newText,
				}
			}
			out = append(out, item)
		}
	}

	trimmed := strings.TrimSpace(linePrefix)
	if !hasWorkspaceCtx && strings.HasPrefix(trimmed, "import ") && strings.Contains(trimmed, `"`) {
		for _, extra := range s.completeImportPaths(cu, raw, mapper, offset, lineStart, lineEnd) {
			if !seen[extra.Label] {
				seen[extra.Label] = true
				out = append(out, extra)
			}
		}
	}

	slices.SortFunc(out, func(a, b protocol.CompletionItem) int {
		return strings.Compare(a.Label, b.Label)
	})
	return out
}

func lineBoundsAtOffset(raw []byte, offset int) (int, int) {
	offset = min(max(0, offset), len(raw))
	start := offset
	for start > 0 && raw[start-1] != '\n' && raw[start-1] != '\r' {
		start--
	}
	end := offset
	for end < len(raw) && raw[end] != '\n' && raw[end] != '\r' {
		end++
	}
	return start, end
}

func workspaceCompletionKindToLSP(k workspace.CompletionKind) protocol.CompletionItemKind {
	switch k {
	case workspace.CompletionImportPath:
		return protocol.CompletionItemKindFile
	case workspace.CompletionMessageType:
		return protocol.CompletionItemKindClass
	case workspace.CompletionEnumType:
		return protocol.CompletionItemKindEnum
	case workspace.CompletionEnumValue:
		return protocol.CompletionItemKindEnumMember
	case workspace.CompletionOption, workspace.CompletionFeature:
		return protocol.CompletionItemKindProperty
	case workspace.CompletionFieldNumber:
		return protocol.CompletionItemKindValue
	default:
		return protocol.CompletionItemKindKeyword
	}
}

func (s *Server) completeImportPaths(cu uri.URI, raw []byte, mapper *protocol.Mapper, offset, lineStart, lineEnd int) []protocol.CompletionItem {
	// Find enclosing `"..."` string bounds on the current line for prefix filtering and TextEdit replacement.
	repStart, repEnd := offset, offset
	typedPrefix := ""
	if openQ := bytes.LastIndexByte(raw[lineStart:offset], '"'); openQ >= 0 {
		repStart = lineStart + openQ + 1
		typedPrefix = string(raw[repStart:offset])
		repEnd = offset
		if closeQ := bytes.IndexByte(raw[offset:lineEnd], '"'); closeQ >= 0 {
			repEnd = offset + closeQ
		}
	}

	seen := make(map[string]string) // importPath -> provider label
	for _, p := range schema.WellKnownPaths() {
		if strings.HasPrefix(p, typedPrefix) {
			seen[p] = "embedded well-known type"
		}
	}

	selfPath, _ := uriToFilePath(cu)
	selfDir := ""
	if selfPath != "" {
		selfDir = canonicalDirPath(filepath.Dir(selfPath))
	}

	s.mu.Lock()
	var worlds []*schema.World
	for _, cs := range s.contexts {
		if cs.world == nil {
			continue
		}
		if selfDir != "" && cs.spec.rootDir != "" {
			rel, err := filepath.Rel(cs.spec.rootDir, selfDir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
		}
		worlds = append(worlds, cs.world)
	}
	s.mu.Unlock()

	for _, w := range worlds {
		for _, src := range w.Sources {
			for imp, hp := range src.ProtoHostPath {
				if !strings.HasPrefix(imp, typedPrefix) {
					continue
				}
				if clean, err := canonicalFilePath(hp); err == nil && clean == selfPath {
					continue
				}
				if _, exists := seen[imp]; !exists {
					seen[imp] = src.Label
				}
			}
		}
	}

	var out []protocol.CompletionItem
	for _, imp := range slices.Sorted(maps.Keys(seen)) {
		item := protocol.CompletionItem{
			Label:  imp,
			Kind:   protocol.CompletionItemKindFile,
			Detail: protocol.NewOptional(seen[imp]),
		}
		if mapper != nil {
			item.TextEdit = &protocol.TextEdit{
				Range:   mapper.OffsetRange(repStart, repEnd),
				NewText: imp,
			}
		}
		out = append(out, item)
	}
	return out
}

type rawSemToken struct {
	line      uint32
	startChar uint32
	length    uint32
	tokType   uint32
	tokMods   uint32
}

// SemanticTokensFull serves LSP 3.18 full-document semantic tokens (`REQ-editor-intelligence`).
func (s *Server) SemanticTokensFull(ctx context.Context, params *protocol.SemanticTokensParams) (*protocol.SemanticTokens, error) {
	if params == nil {
		return &protocol.SemanticTokens{Data: []uint32{}}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	raw, ok := s.currentBytesForURI(snap, cu)
	if !ok || !strings.HasSuffix(string(cu), ".proto") {
		return &protocol.SemanticTokens{Data: []uint32{}}, nil
	}

	var semToks []workspace.SemanticToken
	var mapper *protocol.Mapper
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		var err error
		semToks, err = pctx.wsSnap.SemanticTokens(f.importPath)
		if err != nil {
			return &protocol.SemanticTokens{Data: []uint32{}}, nil
		}
		mapper = f.mapper
	} else {
		semToks = workspace.SemanticTokensFromTree(parseProtoLenient(string(cu), raw))
		mapper = protocol.NewMapper(raw, snap.enc)
	}
	if mapper == nil || len(semToks) == 0 {
		return &protocol.SemanticTokens{Data: []uint32{}}, nil
	}

	tokens := make([]rawSemToken, 0, len(semToks))
	emitByteSpan := func(startB, endB int, tokType, tokMods uint32) {
		if endB <= startB || startB < 0 || endB > len(raw) {
			return
		}
		cur := startB
		for cur < endB {
			lineEnd := cur
			for lineEnd < endB && raw[lineEnd] != '\n' && raw[lineEnd] != '\r' {
				lineEnd++
			}
			if lineEnd > cur {
				rng := mapper.OffsetRange(cur, lineEnd)
				if rng.Start.Line == rng.End.Line && rng.End.Character > rng.Start.Character {
					tokens = append(tokens, rawSemToken{
						line:      rng.Start.Line,
						startChar: rng.Start.Character,
						length:    rng.End.Character - rng.Start.Character,
						tokType:   tokType,
						tokMods:   tokMods,
					})
				}
			}
			cur = lineEnd
			if cur < endB && raw[cur] == '\r' {
				cur++
			}
			if cur < endB && raw[cur] == '\n' {
				cur++
			}
		}
	}

	for _, st := range semToks {
		tt, okT := workspaceSemanticKindToLSP(st.Kind)
		if !okT {
			continue
		}
		emitByteSpan(st.Span.Start, st.Span.End, tt, workspaceSemanticModsToLSP(st.Modifiers))
	}

	data := make([]uint32, 0, len(tokens)*5)
	var prevLine, prevStart uint32
	var lastEndLine, lastEndChar uint32
	hasLast := false
	for _, t := range tokens {
		if hasLast && t.line == lastEndLine && t.startChar < lastEndChar {
			continue
		}
		dLine := t.line - prevLine
		dStart := t.startChar
		if dLine == 0 {
			dStart = t.startChar - prevStart
		}
		data = append(data, dLine, dStart, t.length, t.tokType, t.tokMods)
		prevLine = t.line
		prevStart = t.startChar
		lastEndLine = t.line
		lastEndChar = t.startChar + t.length
		hasLast = true
	}

	return &protocol.SemanticTokens{Data: data}, nil
}

func workspaceSemanticKindToLSP(k workspace.SemanticTokenKind) (uint32, bool) {
	switch k {
	case workspace.SemNamespace:
		return tokNamespace, true
	case workspace.SemType:
		return tokType, true
	case workspace.SemEnum:
		return tokEnum, true
	case workspace.SemEnumMember:
		return tokEnumMember, true
	case workspace.SemService:
		return tokInterface, true
	case workspace.SemMethod:
		return tokMethod, true
	case workspace.SemProperty:
		return tokProperty, true
	case workspace.SemKeyword, workspace.SemModifier:
		return tokKeyword, true
	case workspace.SemString:
		return tokString, true
	case workspace.SemNumber:
		return tokNumber, true
	case workspace.SemComment:
		return tokComment, true
	case workspace.SemDecorator:
		return tokDecorator, true
	default:
		return 0, false
	}
}

func workspaceSemanticModsToLSP(m workspace.SemanticTokenModifiers) uint32 {
	var out uint32
	if m&workspace.SemModDeclaration != 0 {
		out |= modDeclaration
	}
	if m&workspace.SemModReadOnly != 0 {
		out |= modReadonly
	}
	if m&workspace.SemModDeprecated != 0 {
		out |= modDeprecated
	}
	if m&workspace.SemModDefaultLibrary != 0 {
		out |= modDefaultLib
	}
	return out
}

// FoldingRanges computes folding ranges for `.proto` and YAML files (`REQ-editor-intelligence`).
func (s *Server) FoldingRanges(ctx context.Context, params *protocol.FoldingRangeParams) ([]protocol.FoldingRange, error) {
	if params == nil {
		return []protocol.FoldingRange{}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	raw, ok := s.currentBytesForURI(snap, cu)
	if !ok {
		return []protocol.FoldingRange{}, nil
	}
	if strings.HasSuffix(string(cu), ".proto") {
		return s.computeProtoFoldingRanges(snap, cu, raw), nil
	}
	return computeYAMLFoldingRanges(raw), nil
}

func (s *Server) computeProtoFoldingRanges(snap *Snapshot, cu uri.URI, raw []byte) []protocol.FoldingRange {
	var folds []workspace.FoldingRange
	var mapper *protocol.Mapper
	if pctx, f := s.resolveFileContext(snap, cu); pctx != nil && pctx.wsSnap != nil && f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		var err error
		folds, err = pctx.wsSnap.FoldingRanges(f.importPath)
		if err != nil {
			return []protocol.FoldingRange{}
		}
		mapper = f.mapper
	} else {
		folds = workspace.FoldingRangesFromTree(parseProtoLenient(string(cu), raw))
		mapper = protocol.NewMapper(raw, snap.enc)
	}
	if mapper == nil || len(folds) == 0 {
		return []protocol.FoldingRange{}
	}
	out := make([]protocol.FoldingRange, 0, len(folds))
	for _, fr := range folds {
		rng := mapper.OffsetRange(fr.Span.Start, fr.Span.End)
		if rng.End.Line <= rng.Start.Line {
			continue
		}
		kind := protocol.FoldingRangeKindRegion
		switch fr.Kind {
		case workspace.FoldImports:
			kind = protocol.FoldingRangeKindImports
		case workspace.FoldComment:
			kind = protocol.FoldingRangeKindComment
		}
		out = append(out, protocol.FoldingRange{
			StartLine: rng.Start.Line,
			EndLine:   rng.End.Line,
			Kind:      kind,
		})
	}
	slices.SortFunc(out, func(a, b protocol.FoldingRange) int {
		return cmp.Or(cmp.Compare(a.StartLine, b.StartLine), cmp.Compare(a.EndLine, b.EndLine))
	})
	return out
}

func computeYAMLFoldingRanges(raw []byte) []protocol.FoldingRange {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	type openBlock struct {
		line   int
		indent int
	}
	var stack []openBlock
	var out []protocol.FoldingRange
	lastNonBlank := -1

	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		ind := len(l) - len(strings.TrimLeft(l, " \t"))
		for len(stack) > 0 && ind <= stack[len(stack)-1].indent {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if lastNonBlank > top.line {
				out = append(out, protocol.FoldingRange{
					StartLine: uint32(top.line),
					EndLine:   uint32(lastNonBlank),
					Kind:      protocol.FoldingRangeKindRegion,
				})
			}
		}
		stack = append(stack, openBlock{line: i, indent: ind})
		lastNonBlank = i
	}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if lastNonBlank > top.line {
			out = append(out, protocol.FoldingRange{
				StartLine: uint32(top.line),
				EndLine:   uint32(lastNonBlank),
				Kind:      protocol.FoldingRangeKindRegion,
			})
		}
	}
	slices.SortFunc(out, func(a, b protocol.FoldingRange) int {
		return cmp.Or(cmp.Compare(a.StartLine, b.StartLine), cmp.Compare(a.EndLine, b.EndLine))
	})
	return out
}

// Formatting runs `pb fmt` (`format.FormatFile`) over `.proto`, `pb.yaml`, `pb.work`,
// `*.rules.yaml`, `*.test.yaml`, and machine `pb/config.yaml` buffers without mutating disk (`REQ-editor-intelligence`).
func (s *Server) Formatting(ctx context.Context, params *protocol.DocumentFormattingParams) ([]protocol.TextEdit, error) {
	if params == nil {
		return []protocol.TextEdit{}, nil
	}
	snap := s.snapshotForRequest(ctx)
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	if s.isReadOnlyURI(cu) {
		return []protocol.TextEdit{}, nil
	}
	absPath, ok := uriToFilePath(cu)
	if !ok || !format.IsSupportedFile(absPath) {
		return []protocol.TextEdit{}, nil
	}
	raw, exists := s.currentBytesForURI(snap, cu)
	if !exists {
		return []protocol.TextEdit{}, nil
	}
	formatted, err := format.FormatFile(absPath, raw)
	if err != nil || bytes.Equal(raw, formatted) {
		return []protocol.TextEdit{}, nil
	}
	return []protocol.TextEdit{{
		Range:   protocol.ByteRange(raw, 0, len(raw), snap.enc),
		NewText: string(formatted),
	}}, nil
}

func (s *Server) isReadOnlyURI(cu uri.URI) bool {
	if s.wkt != nil {
		if _, isWKT := s.wkt.imByURI[cu]; isWKT {
			return true
		}
	}
	absPath, ok := uriToFilePath(cu)
	if !ok {
		return true
	}
	cleanCache := canonicalDirPath(s.cacheDir)
	if cleanCache != "" {
		if rel, err := filepath.Rel(cleanCache, absPath); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
