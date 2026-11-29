package lsp

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/edition"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/schema"
)

// Hover serves rich Markdown hover documentation (`REQ-editor-intelligence`):
// fenced `protobuf` declaration signature, wire field tag/type/cardinality,
// resolved Editions features, and stripped leading comments.
func (s *Server) Hover(_ context.Context, params *protocol.HoverParams) (*protocol.Hover, error) {
	if params == nil {
		return nil, nil
	}
	snap := s.takeSnapshot()
	idx, f := s.resolveFileIndex(snap, params.TextDocument.URI)
	if idx == nil || f == nil {
		return nil, nil
	}
	offset := f.mapper.PositionOffset(params.Position)
	sb, ok := f.spanAtOffset(offset)
	if !ok {
		return nil, nil
	}
	decl := idx.decls[sb.targetKey]
	if decl == nil {
		return nil, nil
	}

	md := renderHoverMarkdown(decl)
	if md == "" {
		return nil, nil
	}
	rng := sb.rng
	return &protocol.Hover{
		Contents: &protocol.MarkupContent{
			Kind:  protocol.MarkupKindMarkdown,
			Value: md,
		},
		Range: &rng,
	}, nil
}

func renderHoverMarkdown(decl *declSymbol) string {
	var b strings.Builder
	sig := formatDeclarationSignature(decl)
	if sig != "" {
		b.WriteString("```protobuf\n")
		b.WriteString(sig)
		b.WriteString("\n```\n")
	}

	if decl.deprecated {
		b.WriteString("\n*Deprecated*\n")
	}

	if wireLine := formatWireDetails(decl.desc); wireLine != "" {
		b.WriteString("\n")
		b.WriteString(wireLine)
		b.WriteString("\n")
	}

	if featLine := formatResolvedEditionsFeatures(decl.desc, decl.kind); featLine != "" {
		b.WriteString("\n")
		b.WriteString(featLine)
		b.WriteString("\n")
	}

	doc := decl.leadingComment
	if doc == "" && decl.desc != nil && decl.desc.ParentFile() != nil {
		loc := decl.desc.ParentFile().SourceLocations().ByDescriptor(decl.desc)
		if loc.LeadingComments != "" {
			var lines []string
			for l := range strings.SplitSeq(strings.ReplaceAll(loc.LeadingComments, "\r\n", "\n"), "\n") {
				lines = append(lines, strings.TrimPrefix(l, " "))
			}
			doc = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	if doc != "" {
		b.WriteString("\n---\n\n")
		b.WriteString(doc)
		b.WriteString("\n")
	}

	return strings.TrimSpace(b.String())
}

func formatDeclarationSignature(decl *declSymbol) string {
	switch decl.kind {
	case declPackage:
		return fmt.Sprintf("package %s;", decl.fullName)
	case declFile:
		if decl.pkg != "" {
			return fmt.Sprintf("import %q; // package %s", decl.importPath, decl.pkg)
		}
		return fmt.Sprintf("import %q;", decl.importPath)
	case declMessage:
		return fmt.Sprintf("message %s", decl.fullName)
	case declEnum:
		return fmt.Sprintf("enum %s", decl.fullName)
	case declEnumValue:
		if evd, ok := decl.desc.(protoreflect.EnumValueDescriptor); ok {
			return fmt.Sprintf("%s = %d;", evd.Name(), evd.Number())
		}
		return decl.fullName
	case declOneof:
		return fmt.Sprintf("oneof %s", decl.name)
	case declService:
		return fmt.Sprintf("service %s", decl.fullName)
	case declMethod:
		if mtd, ok := decl.desc.(protoreflect.MethodDescriptor); ok {
			inStream, outStream := "", ""
			if mtd.IsStreamingClient() {
				inStream = "stream "
			}
			if mtd.IsStreamingServer() {
				outStream = "stream "
			}
			return fmt.Sprintf("rpc %s(%s%s) returns (%s%s);",
				mtd.Name(), inStream, mtd.Input().FullName(), outStream, mtd.Output().FullName())
		}
		return fmt.Sprintf("rpc %s", decl.name)
	case declField, declExtension:
		if fld, ok := decl.desc.(protoreflect.FieldDescriptor); ok {
			if fld.IsMap() {
				return fmt.Sprintf("map<%s, %s> %s = %d;",
					fieldTypeLabel(fld.MapKey()), fieldTypeLabel(fld.MapValue()), fld.Name(), fld.Number())
			}
			prefix := ""
			switch {
			case fld.Cardinality() == protoreflect.Repeated:
				prefix = "repeated "
			case fld.Cardinality() == protoreflect.Required:
				prefix = "required "
			case fld.HasOptionalKeyword():
				prefix = "optional "
			}
			sig := fmt.Sprintf("%s%s %s = %d;", prefix, fieldTypeLabel(fld), fld.Name(), fld.Number())
			if fld.IsExtension() {
				return fmt.Sprintf("extend %s {\n  %s\n}", fld.ContainingMessage().FullName(), sig)
			}
			return sig
		}
	}
	return decl.fullName
}

func fieldTypeLabel(fld protoreflect.FieldDescriptor) string {
	if fld == nil {
		return ""
	}
	switch fld.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if fld.Message() != nil {
			return string(fld.Message().FullName())
		}
	case protoreflect.EnumKind:
		if fld.Enum() != nil {
			return string(fld.Enum().FullName())
		}
	}
	return fld.Kind().String()
}

func formatWireDetails(desc protoreflect.Descriptor) string {
	fld, ok := desc.(protoreflect.FieldDescriptor)
	if !ok {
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

func formatResolvedEditionsFeatures(desc protoreflect.Descriptor, kind declKind) string {
	if desc == nil || kind == declPackage {
		return ""
	}
	featMsg := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName("FeatureSet")
	if featMsg == nil {
		return ""
	}
	var wanted []string
	switch kind {
	case declField, declExtension:
		wanted = []string{"field_presence", "repeated_field_encoding", "utf8_validation", "message_encoding"}
	case declEnum:
		wanted = []string{"enum_type"}
	case declMessage:
		wanted = []string{"message_encoding", "json_format"}
	case declFile:
		wanted = []string{"field_presence", "enum_type", "repeated_field_encoding", "utf8_validation", "message_encoding", "json_format"}
	default:
		return ""
	}

	fs := resolveHoverFeatureSet(desc)
	if fs == nil {
		return ""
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

func resolveHoverFeatureSet(desc protoreflect.Descriptor) *descriptorpb.FeatureSet {
	var fs *descriptorpb.FeatureSet
	if hasRF, ok := desc.(interface {
		ResolvedFeatures() *descriptorpb.FeatureSet
	}); ok {
		if rf := hasRF.ResolvedFeatures(); rf != nil {
			fs = proto.Clone(rf).(*descriptorpb.FeatureSet)
		}
	}
	if fs == nil {
		ed := edition.Proto2
		if pf := desc.ParentFile(); pf != nil {
			switch pf.Syntax() {
			case protoreflect.Proto3:
				ed = edition.Proto3
			case protoreflect.Editions:
				if hasEd, ok := pf.(interface{ EditionValue() edition.Edition }); ok {
					ed = hasEd.EditionValue()
				} else {
					ed = edition.Edition2023
				}
			}
		}
		if res, err := edition.NewDefaultResolver(ed); err == nil && res != nil {
			fs = res.Baseline()
		}
	}
	if fs == nil {
		return nil
	}
	if fld, ok := desc.(protoreflect.FieldDescriptor); ok {
		switch {
		case fld.Cardinality() == protoreflect.Required:
			fs.FieldPresence = descriptorpb.FeatureSet_LEGACY_REQUIRED.Enum()
		case fld.Syntax() == protoreflect.Proto3 && (fld.HasOptionalKeyword() || (fld.ContainingOneof() != nil && !fld.ContainingOneof().IsSynthetic())):
			fs.FieldPresence = descriptorpb.FeatureSet_EXPLICIT.Enum()
		}
		if fld.Kind() == protoreflect.GroupKind {
			fs.MessageEncoding = descriptorpb.FeatureSet_DELIMITED.Enum()
		}
		if fld.IsList() && !fld.IsMap() {
			switch fld.Kind() {
			case protoreflect.MessageKind, protoreflect.GroupKind, protoreflect.StringKind, protoreflect.BytesKind:
			default:
				if fld.IsPacked() {
					fs.RepeatedFieldEncoding = descriptorpb.FeatureSet_PACKED.Enum()
				} else {
					fs.RepeatedFieldEncoding = descriptorpb.FeatureSet_EXPANDED.Enum()
				}
			}
		}
	}
	return fs
}

// Completion serves context-aware completions across `.proto`, `pb.yaml`, `pb.work`,
// and `*.rules.yaml` buffers (`REQ-editor-intelligence`).
func (s *Server) Completion(_ context.Context, params *protocol.CompletionParams) (protocol.CompletionResult, error) {
	if params == nil {
		return protocol.CompletionItemSlice{}, nil
	}
	snap := s.takeSnapshot()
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
	case strings.HasSuffix(base, ".rules.yaml"):
		return protocol.CompletionItemSlice(completeRulesYAML(raw, offset, linePrefix)), nil
	case strings.HasSuffix(base, ".proto") || strings.HasSuffix(string(cu), ".proto"):
		return protocol.CompletionItemSlice(s.completeProto(snap, cu, raw, offset, linePrefix)), nil
	default:
		return protocol.CompletionItemSlice{}, nil
	}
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

func (s *Server) completeProto(snap *Snapshot, cu uri.URI, raw []byte, offset int, linePrefix string) []protocol.CompletionItem {
	trimmed := strings.TrimSpace(linePrefix)

	// 1. Import path completion inside `import "..."` (`REQ-editor-intelligence`).
	if strings.HasPrefix(trimmed, "import ") && strings.Contains(trimmed, `"`) {
		return s.completeImportPaths(cu)
	}

	idx, f := s.resolveFileIndex(snap, cu)

	// 2. Built-in and custom extension option completion inside `option ...` or `[...]` (`REQ-editor-intelligence`).
	if strings.HasPrefix(trimmed, "option ") || isInsideOptionBrackets(linePrefix) {
		return s.completeOptions(idx, f)
	}

	// 3. Visible message/enum/service types, scalar types, and Protobuf keywords (`REQ-editor-intelligence`).
	var items []protocol.CompletionItem
	seen := make(map[string]bool)
	addItem := func(it protocol.CompletionItem) {
		if !seen[it.Label] {
			seen[it.Label] = true
			items = append(items, it)
		}
	}

	filePkg := ""
	if f != nil && f.fd != nil {
		filePkg = string(f.fd.Package())
		for _, visFD := range collectVisibleFiles(f.fd) {
			collectTypeCompletionsFromFD(visFD, filePkg, addItem)
		}
	} else {
		for _, activeIdx := range s.allActiveIndexes() {
			for _, d := range activeIdx.decls {
				if d.kind == declMessage || d.kind == declEnum || d.kind == declService {
					kind := protocol.CompletionItemKindClass
					switch d.kind {
					case declEnum:
						kind = protocol.CompletionItemKindEnum
					case declService:
						kind = protocol.CompletionItemKindInterface
					}
					addItem(protocol.CompletionItem{
						Label:  d.fullName,
						Kind:   kind,
						Detail: protocol.NewOptional(d.importPath),
					})
				}
			}
		}
	}

	for scalar := range maps.Keys(protoScalarTypes) {
		addItem(protocol.CompletionItem{
			Label: scalar,
			Kind:  protocol.CompletionItemKindKeyword,
		})
	}
	for _, kw := range []string{
		"edition", "syntax", "package", "import", "public", "weak", "option",
		"export", "local", "message", "enum", "service", "rpc", "returns", "stream",
		"oneof", "repeated", "optional", "required", "map",
		"reserved", "extensions", "extend", "max", "to",
	} {
		addItem(protocol.CompletionItem{
			Label: kw,
			Kind:  protocol.CompletionItemKindKeyword,
		})
	}

	_ = offset
	_ = raw
	slices.SortFunc(items, func(a, b protocol.CompletionItem) int {
		return strings.Compare(a.Label, b.Label)
	})
	return items
}

func isInsideOptionBrackets(linePrefix string) bool {
	openSq := strings.LastIndexByte(linePrefix, '[')
	closeSq := strings.LastIndexByte(linePrefix, ']')
	if openSq >= 0 && openSq > closeSq {
		// Ensure we are after `=` of a field/enum-value declaration (`int32 x = 1 [|`).
		return strings.Contains(linePrefix[:openSq], "=")
	}
	return false
}

func (s *Server) completeImportPaths(cu uri.URI) []protocol.CompletionItem {
	seen := make(map[string]string) // importPath -> provider label
	for _, p := range schema.WellKnownPaths() {
		seen[p] = "embedded well-known type"
	}

	s.mu.Lock()
	worlds := make([]*schema.World, 0, len(s.contexts))
	for _, cs := range s.contexts {
		if cs.world != nil {
			worlds = append(worlds, cs.world)
		}
	}
	s.mu.Unlock()

	selfPath, _ := uriToFilePath(cu)
	for _, w := range worlds {
		for _, src := range w.Sources {
			for imp, hp := range src.ProtoHostPath {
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
		out = append(out, protocol.CompletionItem{
			Label:  imp,
			Kind:   protocol.CompletionItemKindFile,
			Detail: protocol.NewOptional(seen[imp]),
		})
	}
	return out
}

func (s *Server) completeOptions(idx *semanticIndex, f *indexedFile) []protocol.CompletionItem {
	seen := make(map[string]bool)
	var out []protocol.CompletionItem
	add := func(label, detail string, kind protocol.CompletionItemKind) {
		if !seen[label] {
			seen[label] = true
			out = append(out, protocol.CompletionItem{
				Label:  label,
				Kind:   kind,
				Detail: protocol.NewOptional(detail),
			})
		}
	}

	// Standard built-in options from `google/protobuf/descriptor.proto`.
	for _, msgName := range []string{
		"FileOptions", "MessageOptions", "FieldOptions",
		"OneofOptions", "EnumOptions", "EnumValueOptions",
		"ServiceOptions", "MethodOptions",
	} {
		md := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName(protoreflect.Name(msgName))
		if md == nil {
			continue
		}
		for i := 0; i < md.Fields().Len(); i++ {
			fld := md.Fields().Get(i)
			if fld.Name() == "uninterpreted_option" {
				continue
			}
			add(string(fld.Name()), fmt.Sprintf("google.protobuf.%s (%s)", msgName, fieldTypeLabel(fld)), protocol.CompletionItemKindProperty)
		}
	}

	// Visible custom extension options `(pkg.my_opt)`.
	if f != nil && f.fd != nil {
		filePkg := string(f.fd.Package())
		var byImp map[string]*indexedFile
		if idx != nil {
			byImp = idx.byImport
		}
		for _, visFD := range collectOptionVisibleFiles(f.fd, byImp) {
			collectCustomOptionCompletions(visFD, filePkg, add)
		}
	} else if idx != nil {
		for _, exts := range idx.extsByMsg {
			for _, xd := range exts {
				if strings.HasPrefix(string(xd.ContainingMessage().FullName()), "google.protobuf.") &&
					strings.HasSuffix(string(xd.ContainingMessage().FullName()), "Options") {
					add("("+string(xd.FullName())+")", fmt.Sprintf("custom %s (%s)", xd.ContainingMessage().Name(), fieldTypeLabel(xd)), protocol.CompletionItemKindProperty)
				}
			}
		}
	}

	slices.SortFunc(out, func(a, b protocol.CompletionItem) int {
		return strings.Compare(a.Label, b.Label)
	})
	return out
}

func collectCustomOptionCompletions(
	fd protoreflect.FileDescriptor,
	currentPkg string,
	add func(string, string, protocol.CompletionItemKind),
) {
	visitExts := func(exts protoreflect.ExtensionDescriptors) {
		for i := 0; i < exts.Len(); i++ {
			xd := exts.Get(i)
			extee := string(xd.ContainingMessage().FullName())
			if !strings.HasPrefix(extee, "google.protobuf.") || !strings.HasSuffix(extee, "Options") {
				continue
			}
			full := string(xd.FullName())
			lbl := "(" + full + ")"
			if currentPkg != "" && strings.HasPrefix(full, currentPkg+".") {
				short := strings.TrimPrefix(full, currentPkg+".")
				add("("+short+")", fmt.Sprintf("custom %s (%s)", xd.ContainingMessage().Name(), fieldTypeLabel(xd)), protocol.CompletionItemKindProperty)
			}
			add(lbl, fmt.Sprintf("custom %s (%s)", xd.ContainingMessage().Name(), fieldTypeLabel(xd)), protocol.CompletionItemKindProperty)
		}
	}
	visitExts(fd.Extensions())
	var walkMsgs func(ms protoreflect.MessageDescriptors)
	walkMsgs = func(ms protoreflect.MessageDescriptors) {
		for i := 0; i < ms.Len(); i++ {
			md := ms.Get(i)
			visitExts(md.Extensions())
			walkMsgs(md.Messages())
		}
	}
	walkMsgs(fd.Messages())
}

func collectTypeCompletionsFromFD(
	fd protoreflect.FileDescriptor,
	currentPkg string,
	add func(protocol.CompletionItem),
) {
	emit := func(full string, kind protocol.CompletionItemKind) {
		if currentPkg != "" && strings.HasPrefix(full, currentPkg+".") {
			rel := strings.TrimPrefix(full, currentPkg+".")
			add(protocol.CompletionItem{
				Label:  rel,
				Kind:   kind,
				Detail: protocol.NewOptional(full),
			})
		}
		add(protocol.CompletionItem{
			Label:  full,
			Kind:   kind,
			Detail: protocol.NewOptional(fd.Path()),
		})
	}
	var walkMsgs func(ms protoreflect.MessageDescriptors)
	walkMsgs = func(ms protoreflect.MessageDescriptors) {
		for i := 0; i < ms.Len(); i++ {
			md := ms.Get(i)
			if !md.IsMapEntry() {
				emit(string(md.FullName()), protocol.CompletionItemKindClass)
				for j := 0; j < md.Enums().Len(); j++ {
					emit(string(md.Enums().Get(j).FullName()), protocol.CompletionItemKindEnum)
				}
				walkMsgs(md.Messages())
			}
		}
	}
	walkMsgs(fd.Messages())
	for i := 0; i < fd.Enums().Len(); i++ {
		emit(string(fd.Enums().Get(i).FullName()), protocol.CompletionItemKindEnum)
	}
	for i := 0; i < fd.Services().Len(); i++ {
		emit(string(fd.Services().Get(i).FullName()), protocol.CompletionItemKindInterface)
	}
}

type rawSemToken struct {
	line      uint32
	startChar uint32
	length    uint32
	tokType   uint32
	tokMods   uint32
}

// SemanticTokensFull serves LSP 3.18 full-document semantic tokens (`REQ-editor-intelligence`).
func (s *Server) SemanticTokensFull(_ context.Context, params *protocol.SemanticTokensParams) (*protocol.SemanticTokens, error) {
	if params == nil {
		return &protocol.SemanticTokens{Data: []uint32{}}, nil
	}
	snap := s.takeSnapshot()
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	raw, ok := s.currentBytesForURI(snap, cu)
	if !ok {
		return &protocol.SemanticTokens{Data: []uint32{}}, nil
	}

	idx, f := s.resolveFileIndex(snap, cu)
	var tree *syntax.Tree
	var mapper *protocol.Mapper
	if f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		tree = f.tree
		mapper = f.mapper
	} else if strings.HasSuffix(string(cu), ".proto") {
		tree = parseProtoLenient(string(cu), raw)
		mapper = protocol.NewMapper(raw, snap.enc)
	}
	if tree == nil || mapper == nil {
		return &protocol.SemanticTokens{Data: []uint32{}}, nil
	}

	var tokens []rawSemToken
	occupied := make(map[int]bool) // startByte -> already classified by semantic index

	emitByteSpan := func(startB, endB int, tokType, tokMods uint32) {
		if endB <= startB || startB < 0 || endB > len(raw) {
			return
		}
		// Split multi-line spans (e.g. block comments or multi-line strings) per line as required by LSP SemanticTokens.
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

	// Pass 1: emit rich semantic symbol spans from `indexedFile` when linked.
	if idx != nil && f != nil && s.isUnmodifiedInSnapshot(snap, f) {
		for _, sb := range f.spans {
			decl := idx.decls[sb.targetKey]
			if decl == nil || decl.kind == declFile {
				continue
			}
			var tt uint32
			var mods uint32
			if sb.isDecl {
				mods |= modDeclaration
			}
			if decl.deprecated {
				mods |= modDeprecated
			}
			if !decl.owned {
				mods |= modReadonly
			}
			if decl.isWKT {
				mods |= modDefaultLib
			}
			switch decl.kind {
			case declPackage:
				tt = tokNamespace
			case declMessage:
				tt = tokType
			case declEnum:
				tt = tokEnum
			case declEnumValue:
				tt = tokEnumMember
			case declOneof:
				tt = tokStruct
			case declService:
				tt = tokInterface
			case declMethod:
				tt = tokMethod
			case declExtension:
				if !sb.isDecl {
					tt = tokDecorator
				} else {
					tt = tokProperty
				}
			default:
				tt = tokProperty
			}
			occupied[sb.startByte] = true
			emitByteSpan(sb.startByte, sb.endByte, tt, mods)
		}
	}

	// Pass 2: walk CST tokens and trivia for comments, keywords, literals, numbers, and scalar types.
	emitTrivia := func(tr cst.Trivia) {
		switch tr.Kind() {
		case token.TriviaLineComment, token.TriviaBlockComment:
			sp := tr.Span()
			emitByteSpan(sp.Start, sp.End, tokComment, 0)
		}
	}
	for tok := range tree.Root().Tokens() {
		for tr := range tok.Leading() {
			emitTrivia(tr)
		}
		if tok.Kind() != token.KindEOF {
			sp := tok.Span()
			if !occupied[sp.Start] && sp.End > sp.Start {
				switch tok.Kind() {
				case token.KindString:
					emitByteSpan(sp.Start, sp.End, tokString, 0)
				case token.KindInt, token.KindFloat:
					emitByteSpan(sp.Start, sp.End, tokNumber, 0)
				case token.KindIdent:
					if tt, mods, okK := classifyProtoIdentToken(tok, tree.Mode()); okK {
						emitByteSpan(sp.Start, sp.End, tt, mods)
					}
				}
			}
		}
		for tr := range tok.Trailing() {
			emitTrivia(tr)
		}
	}

	slices.SortFunc(tokens, func(a, b rawSemToken) int {
		return cmp.Or(
			cmp.Compare(a.line, b.line),
			cmp.Compare(a.startChar, b.startChar),
			cmp.Compare(a.length, b.length),
		)
	})

	// Deduplicate overlapping tokens (keeping the first at each `(line, startChar)`).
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

func classifyProtoIdentToken(tok cst.Token, mode syntax.SyntaxMode) (uint32, uint32, bool) {
	parent, hasParent := tok.Parent()
	if !hasParent {
		return 0, 0, false
	}
	txt := tok.Text()
	isFirstIdent := func(n cst.Node) bool {
		for ch := range n.ChildTokens() {
			if ch.Kind() == token.KindIdent {
				return ch.Span() == tok.Span()
			}
		}
		return false
	}
	switch parent.Kind() {
	case cst.KindTypeRef:
		if protoScalarTypes[txt] {
			return tokType, modDefaultLib, true
		}
	case cst.KindSyntaxDecl:
		if txt == "syntax" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindEditionDecl:
		if txt == "edition" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindPackageDecl:
		if txt == "package" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindImportDecl:
		switch txt {
		case "import":
			if isFirstIdent(parent) {
				return tokKeyword, 0, true
			}
		case "public", "weak", "option":
			return tokKeyword, 0, true
		}
	case cst.KindOptionDecl:
		if txt == "option" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
		if txt == "true" || txt == "false" {
			return tokKeyword, 0, true
		}
	case cst.KindOptionAssign:
		if txt == "true" || txt == "false" {
			return tokKeyword, 0, true
		}
	case cst.KindMessageDecl:
		md, _ := syntax.CastMessageDecl(parent)
		if vTok, ok := md.VisibilityToken(); ok && vTok.Span() == tok.Span() {
			return tokKeyword, 0, true
		}
		if kTok, ok := md.Keyword(); ok && kTok.Span() == tok.Span() {
			return tokKeyword, 0, true
		}
	case cst.KindEnumDecl:
		ed, _ := syntax.CastEnumDecl(parent)
		if vTok, ok := ed.VisibilityToken(); ok && vTok.Span() == tok.Span() {
			return tokKeyword, 0, true
		}
		if kTok, ok := ed.Keyword(); ok && kTok.Span() == tok.Span() {
			return tokKeyword, 0, true
		}
	case cst.KindServiceDecl:
		if txt == "service" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindExtendDecl:
		if txt == "extend" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindOneofDecl:
		if txt == "oneof" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindMethodDecl:
		if (txt == "rpc" && isFirstIdent(parent)) || txt == "returns" {
			return tokKeyword, 0, true
		}
	case cst.KindMethodType:
		if txt == "stream" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindFieldDecl:
		switch txt {
		case "optional", "repeated", "required":
			if isFirstIdent(parent) && (txt != "required" || !mode.IsEdition()) {
				return tokKeyword, 0, true
			}
		}
	case cst.KindGroupDecl:
		switch txt {
		case "optional", "repeated", "required":
			if isFirstIdent(parent) {
				return tokKeyword, 0, true
			}
		case "group":
			return tokKeyword, 0, true
		}
	case cst.KindMapType:
		if txt == "map" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindReservedDecl:
		if txt == "reserved" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindExtensionsDecl:
		if txt == "extensions" && isFirstIdent(parent) {
			return tokKeyword, 0, true
		}
	case cst.KindReservedRange, cst.KindExtensionRange:
		if txt == "to" || txt == "max" {
			return tokKeyword, 0, true
		}
	}
	return 0, 0, false
}

// FoldingRanges computes folding ranges for `.proto` and YAML files (`REQ-editor-intelligence`).
func (s *Server) FoldingRanges(_ context.Context, params *protocol.FoldingRangeParams) ([]protocol.FoldingRange, error) {
	if params == nil {
		return []protocol.FoldingRange{}, nil
	}
	snap := s.takeSnapshot()
	cu := uri.Canonicalize(string(params.TextDocument.URI))
	raw, ok := s.currentBytesForURI(snap, cu)
	if !ok {
		return []protocol.FoldingRange{}, nil
	}
	if strings.HasSuffix(string(cu), ".proto") {
		return computeProtoFoldingRanges(string(cu), raw, snap.enc), nil
	}
	return computeYAMLFoldingRanges(raw), nil
}

func computeProtoFoldingRanges(name string, raw []byte, enc protocol.PositionEncodingKind) []protocol.FoldingRange {
	tree := parseProtoLenient(name, raw)
	if tree == nil {
		return []protocol.FoldingRange{}
	}
	m := protocol.NewMapper(raw, enc)
	var out []protocol.FoldingRange

	addNodeFold := func(n cst.Node, kind protocol.FoldingRangeKind) {
		_, _, rng, ok := spanRange(m, n.Span())
		if ok && rng.End.Line > rng.Start.Line {
			out = append(out, protocol.FoldingRange{
				StartLine: rng.Start.Line,
				EndLine:   rng.End.Line,
				Kind:      kind,
			})
		}
	}

	// Fold contiguous top-level `import` blocks.
	impStart := -1
	impEnd := -1
	flushImports := func() {
		if impStart >= 0 && impEnd > impStart {
			out = append(out, protocol.FoldingRange{
				StartLine: uint32(impStart),
				EndLine:   uint32(impEnd),
				Kind:      protocol.FoldingRangeKindImports,
			})
		}
		impStart, impEnd = -1, -1
	}

	var walkDecls func(n cst.Node)
	walkDecls = func(n cst.Node) {
		switch n.Kind() {
		case cst.KindMessageDecl, cst.KindGroupDecl, cst.KindServiceDecl:
			addNodeFold(n, protocol.FoldingRangeKindRegion)
			for sub := range n.ChildNodes() {
				walkDecls(sub)
			}
		case cst.KindEnumDecl, cst.KindOneofDecl, cst.KindExtendDecl, cst.KindMethodDecl, cst.KindOptionDecl:
			addNodeFold(n, protocol.FoldingRangeKindRegion)
		}
	}

	for top := range tree.Root().ChildNodes() {
		if top.Kind() == cst.KindImportDecl {
			if _, _, rng, okR := spanRange(m, top.Span()); okR {
				if impStart < 0 {
					impStart = int(rng.Start.Line)
				}
				impEnd = int(rng.End.Line)
				continue
			}
		}
		if top.Kind() == cst.KindEmptyDecl {
			continue
		}
		flushImports()
		walkDecls(top)
	}
	flushImports()

	// Fold multi-line `/* ... */` comments and contiguous `//` comment blocks.
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	cmtStart := -1
	inBlock := false
	blockStart := -1
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if inBlock {
			if strings.Contains(t, "*/") {
				if i > blockStart {
					out = append(out, protocol.FoldingRange{
						StartLine: uint32(blockStart),
						EndLine:   uint32(i),
						Kind:      protocol.FoldingRangeKindComment,
					})
				}
				inBlock = false
			}
			continue
		}
		if strings.HasPrefix(t, "/*") {
			if cmtStart >= 0 && i-1 > cmtStart {
				out = append(out, protocol.FoldingRange{
					StartLine: uint32(cmtStart),
					EndLine:   uint32(i - 1),
					Kind:      protocol.FoldingRangeKindComment,
				})
			}
			cmtStart = -1
			if !strings.Contains(t, "*/") {
				inBlock = true
				blockStart = i
			}
			continue
		}
		if strings.HasPrefix(t, "//") {
			if cmtStart < 0 {
				cmtStart = i
			}
			continue
		}
		if cmtStart >= 0 && i-1 > cmtStart {
			out = append(out, protocol.FoldingRange{
				StartLine: uint32(cmtStart),
				EndLine:   uint32(i - 1),
				Kind:      protocol.FoldingRangeKindComment,
			})
		}
		cmtStart = -1
	}
	if cmtStart >= 0 && len(lines)-1 > cmtStart {
		out = append(out, protocol.FoldingRange{
			StartLine: uint32(cmtStart),
			EndLine:   uint32(len(lines) - 1),
			Kind:      protocol.FoldingRangeKindComment,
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
// and `*.rules.yaml` buffers without mutating disk (`REQ-editor-intelligence`).
func (s *Server) Formatting(_ context.Context, params *protocol.DocumentFormattingParams) ([]protocol.TextEdit, error) {
	if params == nil {
		return []protocol.TextEdit{}, nil
	}
	snap := s.takeSnapshot()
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
