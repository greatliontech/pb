package lsp

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/goccy/go-yaml/lexer"
	yamltoken "github.com/goccy/go-yaml/token"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"github.com/greatliontech/protoc-go/workspace"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/check"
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
		return protocol.CompletionItemSlice(s.completeManifestYAML(ctx, snap, absPath, raw, mapper, offset, linePrefix)), nil
	case base == config.WorkFileName:
		return protocol.CompletionItemSlice(completeWorkYAML(raw, mapper, offset, linePrefix)), nil
	case config.IsRuleFileName(base):
		return protocol.CompletionItemSlice(completeRulesYAML(snap, raw, mapper, offset, linePrefix)), nil
	case config.IsTestFileName(base):
		return protocol.CompletionItemSlice(s.completeTestYAML(snap, absPath, raw, mapper, offset, linePrefix)), nil
	case s.isMachineConfigFile(absPath):
		return protocol.CompletionItemSlice(completeMachineConfigYAML(raw, mapper, offset, linePrefix)), nil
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

func parseYAMLLineKey(curRest string) (key string, hasColon bool) {
	sepIdx := yamlMappingSeparatorIndex(curRest)
	if sepIdx < 0 {
		return strings.TrimSpace(curRest), false
	}
	if sepIdx+1 < len(curRest) && curRest[sepIdx+1] != ' ' && curRest[sepIdx+1] != '\t' {
		return strings.TrimSpace(curRest), false
	}
	k := strings.TrimSpace(curRest[:sepIdx])
	if len(k) >= 2 && ((k[0] == '"' && k[len(k)-1] == '"') || (k[0] == '\'' && k[len(k)-1] == '\'')) {
		k = k[1 : len(k)-1]
	}
	return k, true
}

func isRawDashItem(linePrefix string) bool {
	trimmedLeft := strings.TrimLeft(linePrefix, " \t")
	return strings.HasPrefix(trimmedLeft, "-") && (len(trimmedLeft) == 1 || trimmedLeft[1] == ' ' || trimmedLeft[1] == '\t')
}

func canStartYAMLToken(s string, i int, flowDepth int) bool {
	if i == 0 {
		return true
	}
	prev := s[i-1]
	return prev == ' ' || prev == '\t' || (flowDepth > 0 && (prev == '[' || prev == '{' || prev == ',' || prev == ':'))
}

// scanYAMLHeader scans a single YAML line prefix in one quote- and flow-aware pass,
// returning the mapping separator index (first unquoted `:` followed by whitespace/EOL
// before any comment, falling back to the first unquoted `:` before any comment, or -1)
// and whether an unquoted `#` comment appears.
func scanYAMLHeader(s string) (sepIdx int, hasComment bool) {
	var quote byte
	flowDepth := 0
	firstColon := -1
	sepIdx = -1
	for i := 0; i < len(s); i++ {
		b := s[i]
		if quote != 0 {
			if quote == '"' && b == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if quote == '\'' && b == '\'' && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			if b == quote {
				quote = 0
			}
			continue
		}
		switch b {
		case '"', '\'':
			if canStartYAMLToken(s, i, flowDepth) {
				quote = b
			}
		case '[', '{':
			if canStartYAMLToken(s, i, flowDepth) {
				flowDepth++
			}
		case ']', '}':
			if flowDepth > 0 {
				flowDepth--
			}
		case '#':
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				if sepIdx < 0 {
					sepIdx = firstColon
				}
				return sepIdx, true
			}
		case ':':
			if firstColon < 0 {
				firstColon = i
			}
			if sepIdx < 0 && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
				sepIdx = i
			}
		}
	}
	if sepIdx < 0 {
		sepIdx = firstColon
	}
	return sepIdx, false
}

func hasUnquotedYAMLComment(s string) bool {
	_, hasComment := scanYAMLHeader(s)
	return hasComment
}

func isValidYAMLDynamicMappingKey(rawKey string) bool {
	s := strings.TrimSpace(rawKey)
	if strings.HasPrefix(s, "{") {
		s = strings.TrimSpace(s[1:])
	}
	if s == "" {
		return false
	}
	if s[0] == '"' || s[0] == '\'' {
		q := s[0]
		for i := 1; i < len(s); i++ {
			b := s[i]
			if q == '"' && b == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if q == '\'' && b == '\'' && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			if b == q {
				return i == len(s)-1 && strings.TrimSpace(s[1:i]) != ""
			}
		}
		return false
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '[', ']', '{', '}', ',':
			return false
		}
	}
	return true
}

func isBlockedYAMLPrefix(linePrefix string) bool {
	return strings.TrimLeft(linePrefix, " \t") == "-" || hasUnquotedYAMLComment(linePrefix)
}

func completeTrustYAMLSection(
	raw []byte,
	mapper *protocol.Mapper,
	offset int,
	linePrefix string,
	ancPath []string,
	curKey string,
	hasColon bool,
	rawDashItem bool,
) []protocol.CompletionItem {
	inTop := len(ancPath) == 1
	inRuleItem := len(ancPath) == 2 && (ancPath[1] == "modules" || ancPath[1] == "plugins")
	if (!inTop && !inRuleItem) || (inTop && rawDashItem) {
		return nil
	}
	if hasColon {
		rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
		switch curKey {
		case "posture":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"allow-unsigned", "Permit unsigned modules or plugins"},
				{"require-provenance", "Require verified cryptographic provenance"},
			}, rep)
		case "min_tier":
			if !inTop {
				return nil
			}
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"Strong", "Require strong namespace/container isolation"},
				{"OS", "Permit host OS sandbox (`default`)"},
			}, rep)
		case "allow_local":
			if !inTop {
				return nil
			}
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"true", "Permit sandboxed local host plugin commands"},
				{"false", "Forbid local host plugin commands (`default`)"},
			}, rep)
		}
		return nil
	}
	if inRuleItem {
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"prefix", "Segment-aligned module or plugin path prefix"},
			{"posture", "Rule trust posture (`allow-unsigned` | `require-provenance`)"},
			{"issuer", "Expected OIDC token issuer URL for Sigstore verification"},
			{"san", "Expected certificate Subject Alternative Name"},
			{"keys", "List of inline PEM public keys or armored OpenPGP key blocks"},
		})
	}
	return makeYAMLKeyItems([]yamlKeyDoc{
		{"posture", "Default trust posture (`allow-unsigned` | `require-provenance`)"},
		{"allow_local", "Allow sandboxed `local` host plugin commands in `generate.plugins`"},
		{"min_tier", "Minimum sandbox isolation tier (`Strong` | `OS`)"},
		{"modules", "Longest-prefix module/ruleset trust rules (`prefix`, `posture`, `issuer`, `san`, `keys`)"},
		{"plugins", "Longest-prefix OCI plugin trust rules (`prefix`, `posture`, `issuer`, `san`, `keys`)"},
	})
}

func completeWorkYAML(raw []byte, mapper *protocol.Mapper, offset int, linePrefix string) []protocol.CompletionItem {
	if isBlockedYAMLPrefix(linePrefix) {
		return nil
	}
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	_, _, curRest := yamlLineKeyColumnAndText(linePrefix)
	curKey, hasColon := parseYAMLLineKey(curRest)
	rawDashItem := isRawDashItem(linePrefix)
	if indent == 0 && !rawDashItem {
		if hasColon {
			return nil
		}
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"use", "Workspace member module directories (`use: [a, b]`)"},
			{"replace", "Workspace-wide dependency replacements"},
			{"trust", "Workspace-wide provenance trust floor"},
		})
	}
	ancPath := enclosingYAMLSectionPath(raw, offset, indent, rawDashItem)
	if len(ancPath) > 0 && ancPath[0] == "trust" {
		return completeTrustYAMLSection(raw, mapper, offset, linePrefix, ancPath, curKey, hasColon, rawDashItem)
	}
	return nil
}

func completeMachineConfigYAML(raw []byte, mapper *protocol.Mapper, offset int, linePrefix string) []protocol.CompletionItem {
	if strings.HasPrefix(linePrefix, " ") || strings.HasPrefix(linePrefix, "\t") || isRawDashItem(linePrefix) || isBlockedYAMLPrefix(linePrefix) {
		return nil
	}
	_, _, curRest := yamlLineKeyColumnAndText(linePrefix)
	curKey, hasColon := parseYAMLLineKey(curRest)
	if hasColon {
		rep := yamlValuePrefixAndRangeOpts(raw, mapper, offset, linePrefix, yamlValueOpts{hasColon: true, allowComma: curKey == "proxy"})
		switch curKey {
		case "runner":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"auto", "Prefer native OS sandbox, falling back to Docker/Podman (`default`)"},
				{"native", "Require native OS sandbox without container fallback"},
				{"docker", "Run OCI plugins in Docker"},
				{"podman", "Run OCI plugins in Podman"},
			}, rep)
		case "plugin_pull":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"if-not-present", "Pull plugin image only when absent from local store (`default`)"},
				{"always", "Resolve and verify plugin manifest on every run"},
				{"never", "Never contact registries; require cached plugin image"},
			}, rep)
		case "proxy":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"direct", "Fetch modules directly from VCS origins (`default`)"},
				{"off", "Forbid network module fetches"},
			}, rep)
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

func (s *Server) completeTestYAML(snap *Snapshot, absPath string, raw []byte, mapper *protocol.Mapper, offset int, linePrefix string) []protocol.CompletionItem {
	if isBlockedYAMLPrefix(linePrefix) {
		return nil
	}
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	_, keyCol, curRest := yamlLineKeyColumnAndText(linePrefix)
	curKey, hasColon := parseYAMLLineKey(curRest)
	rawDashItem := isRawDashItem(linePrefix)
	isSeqItem := rawDashItem && !hasColon
	ancPath := enclosingYAMLSectionPath(raw, offset, indent, rawDashItem)
	inWant := len(ancPath) == 2 && ancPath[0] == "cases" && ancPath[1] == "want"
	inRulesList := (len(ancPath) == 1 && ancPath[0] == "rules") || (len(ancPath) == 2 && ancPath[0] == "cases" && ancPath[1] == "rules")

	if (hasColon && curKey == "rules" && ((indent == 0 && !rawDashItem) || (len(ancPath) == 1 && ancPath[0] == "cases"))) || (isSeqItem && inRulesList) {
		rep := yamlValuePrefixAndRangeOpts(raw, mapper, offset, linePrefix, yamlValueOpts{hasColon: hasColon, requireSeq: hasColon})
		return s.siblingRuleCompletionItems(snap, absPath, rep, true, false)
	}
	if hasColon && curKey == "rule" && inWant {
		rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
		return s.siblingRuleCompletionItems(snap, absPath, rep, false, false)
	}
	sepIdx := yamlMappingSeparatorIndex(curRest)
	if hasColon && ((curKey == "severity" && inWant) || (!rawDashItem && len(ancPath) == 2 && ancPath[0] == "cases" && ancPath[1] == "severity" && sepIdx > 0 && isValidYAMLDynamicMappingKey(curRest[:sepIdx]))) {
		rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
		return filterStaticYAMLValueItems([]yamlKeyDoc{
			{"error", "Fail with a non-zero exit code"},
			{"warning", "Report finding without failing by default"},
		}, rep)
	}
	if !hasColon && !isSeqItem && len(ancPath) == 2 && ancPath[0] == "cases" && ancPath[1] == "severity" {
		rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, false)
		return s.siblingRuleCompletionItems(snap, absPath, rep, true, true)
	}

	if indent == 0 && !rawDashItem {
		if hasColon {
			return nil
		}
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"rules", "Default enabled rule IDs or tags for the suite"},
			{"cases", "Declarative lint and breaking test cases"},
		})
	}
	if inWant {
		if hasColon {
			if curKey == "base" {
				rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
				return filterStaticYAMLValueItems([]yamlKeyDoc{
					{"true", "Anchor expected finding on baseline schema"},
					{"false", "Anchor expected finding on candidate schema"},
				}, rep)
			}
			return nil
		}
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
	if hasColon || len(ancPath) != 1 || ancPath[0] != "cases" {
		return nil
	}
	items := makeYAMLKeyItems([]yamlKeyDoc{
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
	return append(items, makeYAMLSequenceScaffoldItems(snap, raw, mapper, offset, linePrefix, indent, keyCol, rawDashItem, testYAMLCaseScaffolds)...)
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

func enclosingYAMLSectionPath(text []byte, offset int, curIndent int, curIsDash bool) []string {
	prefix := string(text[:min(len(text), max(0, offset))])
	lines := strings.Split(strings.ReplaceAll(prefix, "\r\n", "\n"), "\n")
	bound := curIndent
	allowIndentless := curIsDash
	var rev []string
	for i := len(lines) - 2; i >= 0; i-- {
		l := lines[i]
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		_, keyCol, rest := yamlLineKeyColumnAndText(l)
		if keyCol >= bound {
			// Support YAML 1.2 indentless block sequences (`key:\n- item` and
			// `- key:\n  - item`) where the sequence indicator `-` shares its
			// column with its parent mapping key.
			if len(rev) == 0 && allowIndentless && keyCol == bound {
				allowIndentless = false
				if !yamlMappingValueIsEmpty(rest) {
					continue
				}
			} else {
				continue
			}
		}
		if k, ok := parseYAMLLineKey(rest); ok && k != "" {
			rev = append(rev, k)
			bound = keyCol
			allowIndentless = false
			if bound == 0 {
				break
			}
		}
	}
	slices.Reverse(rev)
	return rev
}

func yamlMappingValueIsEmpty(rest string) bool {
	sepIdx := yamlMappingSeparatorIndex(rest)
	if sepIdx < 0 {
		return false
	}
	if sepIdx+1 < len(rest) && rest[sepIdx+1] != ' ' && rest[sepIdx+1] != '\t' {
		return false
	}
	after := strings.TrimSpace(rest[sepIdx+1:])
	return after == "" || strings.HasPrefix(after, "#")
}

func yamlMappingSeparatorIndex(rest string) int {
	sepIdx, _ := scanYAMLHeader(rest)
	return sepIdx
}

type yamlValueReplace struct {
	prefix        string
	rng           *protocol.Range
	leadSpace     bool
	trailSpace    bool
	suppressColon bool
	blocked       bool
}

func (r yamlValueReplace) apply(it *protocol.CompletionItem, newText string) {
	if r.leadSpace {
		newText = " " + newText
	}
	if r.trailSpace && !strings.HasSuffix(newText, " ") && !strings.HasSuffix(newText, "\t") {
		newText += " "
	}
	if r.leadSpace || r.trailSpace {
		it.FilterText = protocol.NewOptional(it.Label)
	}
	if newText != it.Label {
		it.InsertText = protocol.NewOptional(newText)
	}
	if r.rng != nil {
		it.TextEdit = &protocol.TextEdit{Range: *r.rng, NewText: newText}
	}
}

func hasClosingParenBeforeDelim(rest []byte) bool {
	depth := 0
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return true
			}
			depth--
		case '\n', '\r', '[', ']', '{', '}', '"', '\'':
			return false
		case ':':
			if i+1 >= len(rest) || rest[i+1] == ' ' || rest[i+1] == '\t' || rest[i+1] == '\r' || rest[i+1] == '\n' ||
				rest[i+1] == ',' || rest[i+1] == ']' || rest[i+1] == '}' {
				return false
			}
		case '#':
			if i == 0 || rest[i-1] == ' ' || rest[i-1] == '\t' {
				return false
			}
		}
	}
	return false
}

type yamlValueOpts struct {
	hasColon   bool
	requireSeq bool
	allowComma bool
}

func yamlValuePrefixAndRange(raw []byte, mapper *protocol.Mapper, offset int, linePrefix string, hasColon bool) yamlValueReplace {
	return yamlValuePrefixAndRangeOpts(raw, mapper, offset, linePrefix, yamlValueOpts{hasColon: hasColon})
}

func yamlValuePrefixAndRangeOpts(raw []byte, mapper *protocol.Mapper, offset int, linePrefix string, opts yamlValueOpts) yamlValueReplace {
	lineStartB := offset - len(linePrefix)
	_, keyCol, rest := yamlLineKeyColumnAndText(linePrefix)
	minRel := keyCol
	if opts.hasColon {
		if colonIdx := yamlMappingSeparatorIndex(rest); colonIdx >= 0 {
			minRel = keyCol + colonIdx + 1
		}
	}
	isMappingKey := !opts.hasColon && !isRawDashItem(linePrefix)
	rel := len(linePrefix)
	startRel := minRel
	parenDepth := 0
	seqDepth := 0
	mapDepth := 0
	var quote byte
	hasToken := false
	closedToken := false
	inCommaList := false
	blocked := false
	for i := minRel; i < rel; i++ {
		b := linePrefix[i]
		if quote != 0 {
			if quote == '"' && b == '\\' && i+1 < rel {
				i++
				continue
			}
			if quote == '\'' && b == '\'' && i+1 < rel && linePrefix[i+1] == '\'' {
				i++
				continue
			}
			if b == quote {
				quote = 0
				parenDepth = 0
				hasToken = false
				closedToken = true
			}
			continue
		}
		if b == '#' && (i == 0 || linePrefix[i-1] == ' ' || linePrefix[i-1] == '\t') {
			blocked = true
			break
		}
		switch {
		case b == '"' || b == '\'':
			if hasToken || closedToken || inCommaList {
				blocked = true
				break
			}
			quote = b
			parenDepth = 0
			startRel = i + 1
		case b == '[':
			if !opts.requireSeq || !opts.hasColon || hasToken || closedToken || seqDepth > 0 || inCommaList {
				blocked = true
				break
			}
			seqDepth++
			parenDepth = 0
			startRel = i + 1
		case b == '{':
			if !isMappingKey || hasToken || closedToken || mapDepth > 0 {
				blocked = true
				break
			}
			mapDepth++
			parenDepth = 0
			startRel = i + 1
		case b == ']':
			if seqDepth == 0 {
				blocked = true
				break
			}
			seqDepth--
			parenDepth = 0
			hasToken = false
			closedToken = true
		case b == '}':
			if mapDepth == 0 {
				blocked = true
				break
			}
			mapDepth--
			parenDepth = 0
			hasToken = false
			closedToken = true
		case parenDepth == 0 && b == ',':
			if seqDepth > 0 && (hasToken || closedToken) {
				hasToken = false
				closedToken = false
				startRel = i + 1
			} else if seqDepth == 0 && opts.allowComma && hasToken && !closedToken {
				inCommaList = true
				hasToken = false
				closedToken = false
				startRel = i + 1
			} else {
				blocked = true
				break
			}
		case parenDepth == 0 && (b == ' ' || b == '\t'):
			if !hasToken && !closedToken {
				startRel = i + 1
			} else {
				closedToken = true
			}
		case b == '(':
			if closedToken {
				blocked = true
				break
			}
			parenDepth++
			hasToken = true
		case b == ')':
			if closedToken {
				blocked = true
				break
			}
			if parenDepth > 0 {
				parenDepth--
			}
			hasToken = true
		default:
			if closedToken {
				blocked = true
				break
			}
			hasToken = true
		}
		if blocked {
			break
		}
	}
	if closedToken || (opts.requireSeq && seqDepth == 0) {
		blocked = true
	}
	if blocked {
		return yamlValueReplace{blocked: true}
	}

	prefix := linePrefix[startRel:rel]
	leadSpace := opts.hasColon && startRel == minRel
	endB := offset
	if quote != 0 {
		for endB < len(raw) {
			b := raw[endB]
			if b == '\n' || b == '\r' {
				break
			}
			if quote == '"' && b == '\\' && endB+1 < len(raw) && raw[endB+1] != '\n' && raw[endB+1] != '\r' {
				endB += 2
				continue
			}
			if quote == '\'' && b == '\'' && endB+1 < len(raw) && raw[endB+1] == '\'' {
				endB += 2
				continue
			}
			if b == quote {
				break
			}
			endB++
		}
	} else {
		endParen := parenDepth
		for endB < len(raw) {
			b := raw[endB]
			if b == '\n' || b == '\r' || b == '[' || b == ']' || b == '{' || b == '}' || b == '"' || b == '\'' {
				break
			}
			if b == '#' && (endB == lineStartB || raw[endB-1] == ' ' || raw[endB-1] == '\t' || (endB == offset && prefix == "")) {
				break
			}
			if b == ' ' || b == '\t' {
				if endParen == 0 {
					break
				}
				j := endB
				for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
					j++
				}
				if j >= len(raw) || !hasClosingParenBeforeDelim(raw[j:]) {
					break
				}
			}
			if b == ',' && (endParen == 0 || !hasClosingParenBeforeDelim(raw[endB+1:])) {
				break
			}
			if isMappingKey && endParen == 0 && b == ':' && (endB+1 >= len(raw) || raw[endB+1] == ' ' || raw[endB+1] == '\t' || raw[endB+1] == '\r' || raw[endB+1] == '\n') {
				break
			}
			if b == '(' {
				endParen++
			} else if b == ')' && endParen > 0 {
				endParen--
			}
			endB++
		}
	}
	trailSpace := quote == 0 && endB < len(raw) && raw[endB] == '#'
	suppressColon := quote != 0 || (isMappingKey && endB < len(raw) && raw[endB] == ':')
	if mapper == nil {
		return yamlValueReplace{prefix: prefix, leadSpace: leadSpace, trailSpace: trailSpace, suppressColon: suppressColon}
	}
	rng := mapper.OffsetRange(lineStartB+startRel, endB)
	return yamlValueReplace{prefix: prefix, rng: &rng, leadSpace: leadSpace, trailSpace: trailSpace, suppressColon: suppressColon}
}

func filterStaticYAMLValueItems(vals []yamlKeyDoc, rep yamlValueReplace) []protocol.CompletionItem {
	if rep.blocked {
		return nil
	}
	var out []protocol.CompletionItem
	for _, v := range vals {
		if !strings.HasPrefix(v.key, rep.prefix) {
			continue
		}
		it := protocol.CompletionItem{
			Label:  v.key,
			Kind:   protocol.CompletionItemKindEnumMember,
			Detail: protocol.NewOptional(v.doc),
		}
		rep.apply(&it, v.key)
		out = append(out, it)
	}
	return out
}

func manifestTopLevelKey(line string) string {
	if line == "" || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
		return ""
	}
	k, _, ok := strings.Cut(line, ":")
	if !ok {
		return ""
	}
	k = strings.TrimSpace(k)
	if len(k) >= 2 && ((k[0] == '"' && k[len(k)-1] == '"') || (k[0] == '\'' && k[len(k)-1] == '\'')) {
		k = k[1 : len(k)-1]
	}
	switch k {
	case "module", "root", "deps", "replace", "rulesets", "lint", "breaking", "generate", "trust":
		return k
	default:
		return ""
	}
}

func trackedTopLevelKey(line string) string {
	switch k := manifestTopLevelKey(line); k {
	case "rulesets", "trust":
		return k
	default:
		return ""
	}
}

// scanTrackedYAMLSection tokenizes `src[lineStarts[start]:]` with a fresh
// YAML 1.2 lexer (`goccy/go-yaml/lexer`) for a candidate column-0 `rulesets:`
// or `trust:` section and validates the isolated slice directly via
// `config.ParseManifest` (single source of truth). Unrelated preceding sections
// are never lexed, so broken quotes or unclosed flow blocks in earlier
// `lint:`/`breaking:` sections can never leak into `rulesets:` or `trust:`.
func scanTrackedYAMLSection(src string, lineStarts []int, start int) (key string, parsed *config.Manifest, endIdx int, ok bool) {
	numLines := len(lineStarts)
	if start < 0 || start >= numLines {
		return "", nil, start + 1, false
	}
	tokens := lexer.Tokenize(src[lineStarts[start]:])
	firstIdx := -1
	for i, tk := range tokens {
		if tk == nil || tk.Position == nil || tk.Type == yamltoken.CommentType || tk.Type == yamltoken.SpaceType {
			continue
		}
		firstIdx = i
		break
	}
	if firstIdx < 0 {
		return "", nil, start + 1, false
	}
	tk0 := tokens[firstIdx]
	if tk0.Position.Line != 1 || tk0.Position.Column != 1 || tk0.Type == yamltoken.InvalidType {
		return "", nil, start + 1, false
	}
	if tk0.Value != "rulesets" && tk0.Value != "trust" {
		return "", nil, start + 1, false
	}

	colonIdx := -1
	for j := firstIdx + 1; j < len(tokens); j++ {
		tk := tokens[j]
		if tk == nil || tk.Type == yamltoken.CommentType || tk.Type == yamltoken.SpaceType {
			continue
		}
		if tk.Type == yamltoken.MappingValueType {
			colonIdx = j
		}
		break
	}
	if colonIdx < 0 {
		return "", nil, start + 1, false
	}

	key = tk0.Value
	var flowStack []yamltoken.Type
	invalid := false
	end := numLines

	for _, tk := range tokens[colonIdx+1:] {
		if tk == nil || tk.Position == nil {
			continue
		}
		if tk.Type == yamltoken.CommentType || tk.Type == yamltoken.SpaceType {
			continue
		}
		if tk.Type == yamltoken.MappingEndType || tk.Type == yamltoken.SequenceEndType {
			if len(flowStack) > 0 {
				want := yamltoken.MappingStartType
				if tk.Type == yamltoken.SequenceEndType {
					want = yamltoken.SequenceStartType
				}
				if flowStack[len(flowStack)-1] != want {
					invalid = true
				} else {
					flowStack = flowStack[:len(flowStack)-1]
				}
				continue
			}
			// Unmatched `]` or `}` at column 1 terminates the preceding section cleanly;
			// indented unmatched closing delimiters mark the current section invalid.
			if tk.Position.Line > 1 && tk.Position.Column == 1 {
				end = min(start+tk.Position.Line-1, numLines)
				break
			}
			invalid = true
			continue
		}
		if len(flowStack) == 0 && tk.Position.Line > 1 && tk.Position.Column == 1 {
			end = min(start+tk.Position.Line-1, numLines)
			break
		}
		if tk.Type == yamltoken.MappingStartType || tk.Type == yamltoken.SequenceStartType {
			flowStack = append(flowStack, tk.Type)
			continue
		}
		if tk.Type == yamltoken.InvalidType {
			invalid = true
			continue
		}
	}
	if len(flowStack) != 0 || invalid || end <= start {
		return "", nil, start + 1, false
	}
	endByte := len(src)
	if end < numLines {
		endByte = lineStarts[end]
	}
	section := src[lineStarts[start]:endByte]
	if !strings.HasSuffix(section, "\n") {
		section += "\n"
	}
	m, err := config.ParseManifest([]byte("module: example.com/resilient\n" + section))
	if err != nil || m == nil {
		return "", nil, start + 1, false
	}
	return key, m, end, true
}

// extractTrackedManifest parses the top-level `rulesets:` and optional `trust:`
// sections out of a possibly incomplete `pb.yaml` draft, lexing only candidate
// column-0 `rulesets:`/`trust:` sections so broken unrelated sections never
// interfere and manifests without `rulesets:` short-circuit immediately.
func extractTrackedManifest(raw []byte) *config.Manifest {
	if !bytes.Contains(raw, []byte("rulesets")) {
		return nil
	}
	src := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	lineStarts := []int{0}
	for i := 0; i < len(src); i++ {
		if src[i] == '\n' {
			lineStarts = append(lineStarts, i+1)
		}
	}
	lineText := func(idx int) string {
		lo := lineStarts[idx]
		hi := len(src)
		if idx+1 < len(lineStarts) {
			hi = lineStarts[idx+1] - 1
		}
		return src[lo:hi]
	}

	hasCandidateRulesets := false
	for i := range lineStarts {
		if trackedTopLevelKey(lineText(i)) == "rulesets" {
			hasCandidateRulesets = true
			break
		}
	}
	if !hasCandidateRulesets {
		return nil
	}

	var (
		rulesets      map[string]config.RulesetTarget
		rulesetsCount int
		trust         *config.TrustConfig
		trustCount    int
	)
	for i := 0; i < len(lineStarts); {
		if trackedTopLevelKey(lineText(i)) == "" {
			i++
			continue
		}
		key, parsed, endIdx, ok := scanTrackedYAMLSection(src, lineStarts, i)
		if ok && endIdx > i {
			// A valid `trust:` block has a closed schema whose keys (`posture`,
			// `allow_local`, `min_tier`, `modules`, `plugins`, `prefix`, `issuer`,
			// `san`, `keys`) are disjoint from all top-level `pb.yaml` keys; reject
			// broken `trust:` blocks that pair unclosed flow tokens across another
			// top-level manifest section.
			if key == "trust" {
				swallowedSection := false
				for k := i + 1; k < endIdx; k++ {
					if manifestTopLevelKey(lineText(k)) != "" {
						swallowedSection = true
						break
					}
				}
				if swallowedSection {
					i++
					continue
				}
				trustCount++
				trust = parsed.Trust
			} else if key == "rulesets" {
				rulesetsCount++
				rulesets = parsed.Rulesets
			}
			i = endIdx
			continue
		}
		i++
	}
	if rulesetsCount != 1 {
		return nil
	}
	if trustCount > 1 {
		trust = nil
	}
	return &config.Manifest{
		Module:   "example.com/resilient",
		Root:     ".",
		Rulesets: rulesets,
		Trust:    trust,
	}
}

func parseManifestRulesetsResilient(raw []byte, offset int) *config.Manifest {
	if m, err := config.ParseManifest(raw); err == nil && m != nil {
		return m
	}
	var cloned []byte
	ls, le := lineBoundsAtOffset(raw, offset)
	if le > ls {
		cloned = slices.Clone(raw)
		for i := ls; i < le; i++ {
			cloned[i] = ' '
		}
		if m, err := config.ParseManifest(cloned); err == nil && m != nil {
			return m
		}
	}
	if m := extractTrackedManifest(raw); m != nil {
		return m
	}
	if len(cloned) > 0 {
		return extractTrackedManifest(cloned)
	}
	return nil
}

func (s *Server) contextForManifestPath(absPath string) *contextState {
	if absPath == "" {
		return nil
	}
	cleanAbs, _ := canonicalFilePath(absPath)
	cleanCfg := ""
	if strings.TrimSpace(s.opts.ConfigPath) != "" {
		cleanCfg, _ = canonicalFilePath(s.opts.ConfigPath)
	}
	baseDir := canonicalDirPath(filepath.Dir(absPath))
	for _, cs := range s.snapshotContexts() {
		if cleanAbs != "" && cleanCfg != "" && cleanAbs == cleanCfg {
			return cs
		}
		if baseDir == "" {
			continue
		}
		if canonicalDirPath(cs.spec.rootDir) == baseDir {
			return cs
		}
		w := cs.effectiveWorld()
		if w == nil {
			continue
		}
		if canonicalDirPath(w.RootDir) == baseDir {
			return cs
		}
		for _, src := range w.Sources {
			if src.Kind == schema.SourceOwned && canonicalDirPath(src.ModuleDir) == baseDir {
				return cs
			}
		}
	}
	return nil
}

func (s *Server) loadManifestRulesetsForCompletion(
	ctx context.Context,
	snap *Snapshot,
	absPath string,
	raw []byte,
	offset int,
) []*check.ImportedRuleset {
	m := parseManifestRulesetsResilient(raw, offset)
	if m == nil {
		return nil
	}
	imports := m.RulesetImports()
	if len(imports) == 0 {
		return nil
	}
	overlay, err := snap.BuildOverlay()
	if err != nil {
		return nil
	}
	baseDir := ""
	if absPath != "" {
		baseDir = filepath.Dir(absPath)
	}
	var matchWorld *schema.World
	if cs := s.contextForManifestPath(absPath); cs != nil {
		matchWorld = cs.effectiveWorld()
	}
	var all []*check.ImportedRuleset
	for _, imp := range imports {
		loaded, _, lErr := check.LoadRulesets(ctx, check.RulesetLoadOptions{
			World:         matchWorld,
			BaseDir:       baseDir,
			TrustOverride: m.Trust,
			Overlay:       overlay,
			Cache:         s.modCache,
			TrustedRoot:   s.trustedRoot,
			OfflineOnly:   true,
			Getenv:        s.getenv,
		}, []config.RulesetImport{imp})
		if lErr != nil {
			continue
		}
		for _, ir := range loaded {
			if ir != nil && ir.Ruleset != nil {
				all = append(all, ir)
			}
		}
	}
	return all
}

func (s *Server) manifestRuleCompletionItems(
	ctx context.Context,
	snap *Snapshot,
	absPath string,
	raw []byte,
	offset int,
	wantKind check.Kind,
	rep yamlValueReplace,
	includeTags bool,
	onlyParameterized bool,
	appendColon bool,
) []protocol.CompletionItem {
	if rep.blocked {
		return nil
	}
	rulesets := s.loadManifestRulesetsForCompletion(ctx, snap, absPath, raw, offset)
	if len(rulesets) == 0 {
		return nil
	}

	var out []protocol.CompletionItem
	seen := make(map[string]bool)
	addCandidate := func(label, detail string, kind protocol.CompletionItemKind) {
		if seen[label] || !strings.HasPrefix(label, rep.prefix) {
			return
		}
		seen[label] = true
		newText := label
		if appendColon && !rep.suppressColon {
			newText = label + ": "
		}
		it := protocol.CompletionItem{
			Label:  label,
			Kind:   kind,
			Detail: protocol.NewOptional(detail),
		}
		rep.apply(&it, newText)
		out = append(out, it)
	}

	for _, ir := range rulesets {
		for _, r := range ir.Ruleset.Rules {
			if r.Kind != wantKind {
				continue
			}
			if onlyParameterized && len(r.ParamDefs) == 0 {
				continue
			}
			qID := ir.Alias + ":" + r.ID
			addCandidate(qID, fmt.Sprintf("%s rule (%s, target: %s)", r.Kind, r.Severity, r.Target), protocol.CompletionItemKindConstant)
			if includeTags {
				for _, tg := range r.Tags {
					qTag := ir.Alias + ":" + tg
					addCandidate(qTag, fmt.Sprintf("%s tag in %s", r.Kind, ir.Alias), protocol.CompletionItemKindModule)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b protocol.CompletionItem) int { return strings.Compare(a.Label, b.Label) })
	return out
}

func (s *Server) manifestRuleParamCompletionItems(
	ctx context.Context,
	snap *Snapshot,
	absPath string,
	raw []byte,
	mapper *protocol.Mapper,
	offset int,
	linePrefix string,
	wantKind check.Kind,
	ruleSel string,
	curKey string,
	hasColon bool,
) []protocol.CompletionItem {
	rulesets := s.loadManifestRulesetsForCompletion(ctx, snap, absPath, raw, offset)
	if len(rulesets) == 0 {
		return nil
	}

	selAlias, selName, hasAlias := strings.Cut(ruleSel, ":")
	matchesRule := func(alias string, r check.RuleDefinition) bool {
		if r.Kind != wantKind {
			return false
		}
		if hasAlias {
			if alias != selAlias {
				return false
			}
			return r.ID == selName || slices.Contains(r.Tags, selName)
		}
		return r.ID == ruleSel || slices.Contains(r.Tags, ruleSel)
	}

	rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, hasColon)
	if rep.blocked {
		return nil
	}
	var out []protocol.CompletionItem
	seen := make(map[string]bool)
	for _, ir := range rulesets {
		for _, r := range ir.Ruleset.Rules {
			if !matchesRule(ir.Alias, r) {
				continue
			}
			for _, pd := range r.ParamDefs {
				if hasColon {
					if pd.Name == curKey && pd.ParsedType.Name == "bool" {
						return filterStaticYAMLValueItems([]yamlKeyDoc{
							{"true", "Boolean true"},
							{"false", "Boolean false"},
						}, rep)
					}
					continue
				}
				if seen[pd.Name] || !strings.HasPrefix(pd.Name, rep.prefix) {
					continue
				}
				seen[pd.Name] = true
				newText := pd.Name
				if !rep.suppressColon {
					newText = pd.Name + ": "
				}
				it := protocol.CompletionItem{
					Label:  pd.Name,
					Kind:   protocol.CompletionItemKindProperty,
					Detail: protocol.NewOptional(fmt.Sprintf("%s parameter (`%s`)", r.ID, pd.ParsedType.String())),
				}
				rep.apply(&it, newText)
				out = append(out, it)
			}
		}
	}
	slices.SortFunc(out, func(a, b protocol.CompletionItem) int { return strings.Compare(a.Label, b.Label) })
	return out
}

func (s *Server) siblingRuleCompletionItems(
	snap *Snapshot,
	absPath string,
	rep yamlValueReplace,
	includeTags bool,
	appendColon bool,
) []protocol.CompletionItem {
	if rep.blocked || absPath == "" {
		return nil
	}
	dir := canonicalDirPath(filepath.Dir(absPath))
	if dir == "" {
		return nil
	}
	ruleFiles := make(map[string][]byte)
	if entries, err := os.ReadDir(dir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() && config.IsRuleFileName(ent.Name()) {
				fp := filepath.Join(dir, ent.Name())
				if b, exists, rErr := snap.ReadBytes(fp); rErr == nil && exists {
					ruleFiles[fp] = b
				}
			}
		}
	}
	for docPath, doc := range snap.openDocs {
		if canonicalDirPath(filepath.Dir(docPath)) == dir && config.IsRuleFileName(filepath.Base(docPath)) {
			ruleFiles[docPath] = doc.text
		}
	}

	var out []protocol.CompletionItem
	seen := make(map[string]bool)
	addCand := func(label, detail string, kind protocol.CompletionItemKind) {
		if seen[label] || !strings.HasPrefix(label, rep.prefix) {
			return
		}
		seen[label] = true
		newText := label
		if appendColon && !rep.suppressColon {
			newText = label + ": "
		}
		it := protocol.CompletionItem{
			Label:  label,
			Kind:   kind,
			Detail: protocol.NewOptional(detail),
		}
		rep.apply(&it, newText)
		out = append(out, it)
	}

	for _, fp := range slices.Sorted(maps.Keys(ruleFiles)) {
		rf, err := config.ParseRuleFile(ruleFiles[fp])
		if err != nil || rf == nil {
			continue
		}
		for _, r := range rf.Rules {
			if r.ID != "" {
				addCand(r.ID, fmt.Sprintf("%s rule (%s, target: %s)", r.Kind, r.Severity, r.Target), protocol.CompletionItemKindConstant)
			}
			if includeTags {
				for _, tg := range r.Tags {
					if tg != "" {
						addCand(tg, fmt.Sprintf("tag in %s", filepath.Base(fp)), protocol.CompletionItemKindModule)
					}
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b protocol.CompletionItem) int { return strings.Compare(a.Label, b.Label) })
	return out
}

func (s *Server) fileOptionsOverrideCompletionItems(absPath string, rep yamlValueReplace) []protocol.CompletionItem {
	if rep.blocked {
		return nil
	}
	var out []protocol.CompletionItem
	seen := make(map[string]bool)
	addOpt := func(name, detail string) {
		if seen[name] || !strings.HasPrefix(name, rep.prefix) {
			return
		}
		seen[name] = true
		it := protocol.CompletionItem{
			Label:  name,
			Kind:   protocol.CompletionItemKindProperty,
			Detail: protocol.NewOptional(detail),
		}
		rep.apply(&it, name)
		out = append(out, it)
	}

	var emitOptionTargets func(optPath, ownerLabel string, fd protoreflect.FieldDescriptor, visited map[protoreflect.FullName]bool)
	emitOptionTargets = func(optPath, ownerLabel string, fd protoreflect.FieldDescriptor, visited map[protoreflect.FullName]bool) {
		if fd == nil || fd.IsList() || fd.IsMap() || fd.Kind() == protoreflect.GroupKind {
			return
		}
		if fd.Kind() != protoreflect.MessageKind {
			addOpt(optPath, fmt.Sprintf("%s (%s)", ownerLabel, fd.Kind()))
			return
		}
		md := fd.Message()
		if md == nil || visited[md.FullName()] {
			return
		}
		nextVisited := make(map[protoreflect.FullName]bool, len(visited)+1)
		maps.Copy(nextVisited, visited)
		nextVisited[md.FullName()] = true
		subFields := md.Fields()
		for i := range subFields.Len() {
			sub := subFields.Get(i)
			emitOptionTargets(optPath+"."+string(sub.Name()), string(md.FullName()), sub, nextVisited)
		}
	}

	foptsDesc := (*descriptorpb.FileOptions)(nil).ProtoReflect().Descriptor()
	fields := foptsDesc.Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		emitOptionTargets(string(fd.Name()), "google.protobuf.FileOptions", fd, nil)
	}

	// Include custom scalar/enum (and singular message subfield) `google.protobuf.FileOptions`
	// extensions from the active project or `pb.work` workspace context.
	var walkFileExts func(fd protoreflect.FileDescriptor)
	var walkMsgExts func(md protoreflect.MessageDescriptor)
	checkExt := func(xd protoreflect.FieldDescriptor) {
		if xd == nil || xd.ContainingMessage() == nil || xd.ContainingMessage().FullName() != "google.protobuf.FileOptions" {
			return
		}
		emitOptionTargets("("+string(xd.FullName())+")", "custom FileOptions", xd, nil)
	}
	walkMsgExts = func(md protoreflect.MessageDescriptor) {
		exts := md.Extensions()
		for i := range exts.Len() {
			checkExt(exts.Get(i))
		}
		nested := md.Messages()
		for i := range nested.Len() {
			walkMsgExts(nested.Get(i))
		}
	}
	walkFileExts = func(fd protoreflect.FileDescriptor) {
		if fd == nil {
			return
		}
		exts := fd.Extensions()
		for i := range exts.Len() {
			checkExt(exts.Get(i))
		}
		msgs := fd.Messages()
		for i := range msgs.Len() {
			walkMsgExts(msgs.Get(i))
		}
	}

	if cs := s.contextForManifestPath(absPath); cs != nil {
		pctx := cmp.Or(cs.latest, cs.lastCompiling, cs.current, cs.lastProto)
		if pctx != nil && pctx.wsSnap != nil {
			var visible []string
			for _, vp := range pctx.wsSnap.VisibleFiles() {
				if !schema.IsWellKnownImport(vp) {
					visible = append(visible, vp)
				}
			}
			if len(visible) > 0 {
				if compRes, cErr := pctx.wsSnap.Compile(visible, workspace.CompileOptions{
					IncludeImports: true,
					Partial:        true,
				}); cErr == nil && compRes != nil && compRes.Set() != nil {
					for _, fd := range compRes.Set().Files() {
						walkFileExts(fd)
					}
				}
			}
		}
	}

	slices.SortFunc(out, func(a, b protocol.CompletionItem) int { return strings.Compare(a.Label, b.Label) })
	return out
}

func (s *Server) completeManifestYAML(
	ctx context.Context,
	snap *Snapshot,
	absPath string,
	raw []byte,
	mapper *protocol.Mapper,
	offset int,
	linePrefix string,
) []protocol.CompletionItem {
	if isBlockedYAMLPrefix(linePrefix) && !isInsideCELBlock(raw, offset, linePrefix) {
		return nil
	}
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	_, keyCol, curRest := yamlLineKeyColumnAndText(linePrefix)
	curKey, hasColon := parseYAMLLineKey(curRest)
	rawDashItem := isRawDashItem(linePrefix)

	if indent == 0 && !rawDashItem {
		if hasColon {
			return nil
		}
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"module", "Canonical module path (`<host>/<owner>/<repo>[/<subpath>]`)"},
			{"root", "Relative `.proto` root directory (defaults to `.`)"},
			{"deps", "Direct module dependencies (`<module-path>: <version>`)"},
			{"replace", "Root-only local path or `<module>@<version>` replacements"},
			{"rulesets", "Imported external or local CEL rulesets (`<alias>: <path>[@<version>]`)"},
			{"lint", "Lint inputs, selection, parameters, and suppressions"},
			{"breaking", "Breaking-change baseline, inputs, selection, and suppressions"},
			{"generate", "Sandboxed/OCI code generation inputs and jobs"},
			{"trust", "Provenance trust policy (`posture`, `allow_local`, `min_tier`, `modules`, `plugins`)"},
		})
	}

	ancPath := enclosingYAMLSectionPath(raw, offset, indent, rawDashItem)
	if len(ancPath) == 0 {
		return nil
	}
	topKey := ancPath[0]

	switch topKey {
	case "lint", "breaking":
		wantKind := check.KindLint
		if topKey == "breaking" {
			wantKind = check.KindBreaking
		}
		inIgnoreRulesList := len(ancPath) == 3 && ancPath[1] == "ignore" && ancPath[2] == "rules"
		if rawDashItem && ((len(ancPath) == 2 && (ancPath[1] == "enable" || ancPath[1] == "exclude")) || inIgnoreRulesList) {
			rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, false)
			return s.manifestRuleCompletionItems(ctx, snap, absPath, raw, offset, wantKind, rep, true, false, false)
		}
		sepIdx := yamlMappingSeparatorIndex(curRest)
		isRuleKeyMapSep := hasColon && (sepIdx+1 < len(curRest) || (sepIdx > 0 && strings.IndexByte(curRest[:sepIdx], ':') >= 0))
		if !rawDashItem && len(ancPath) == 2 && (ancPath[1] == "severity" || ancPath[1] == "params") && !isRuleKeyMapSep {
			rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, false)
			if ancPath[1] == "severity" {
				if items := s.manifestRuleCompletionItems(ctx, snap, absPath, raw, offset, wantKind, rep, true, false, true); len(items) > 0 || !hasColon {
					return items
				}
			} else {
				return s.manifestRuleCompletionItems(ctx, snap, absPath, raw, offset, wantKind, rep, true, true, true)
			}
		}
		if !rawDashItem && len(ancPath) == 3 && ancPath[1] == "params" {
			return s.manifestRuleParamCompletionItems(ctx, snap, absPath, raw, mapper, offset, linePrefix, wantKind, ancPath[2], curKey, hasColon)
		}
		if hasColon {
			switch {
			case len(ancPath) == 1 && !rawDashItem && curKey == "disallow_comment_ignores":
				rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
				return filterStaticYAMLValueItems([]yamlKeyDoc{
					{"true", "Reject inline `// pb:ignore` comments"},
					{"false", "Allow inline `// pb:ignore` comments (`default`)"},
				}, rep)
			case len(ancPath) == 2 && !rawDashItem && ancPath[1] == "severity" && sepIdx > 0 && isValidYAMLDynamicMappingKey(curRest[:sepIdx]):
				rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
				return filterStaticYAMLValueItems([]yamlKeyDoc{
					{"error", "Fail with a non-zero exit code"},
					{"warning", "Report finding without failing by default"},
				}, rep)
			case (len(ancPath) == 1 && !rawDashItem && (curKey == "enable" || curKey == "exclude")) || (len(ancPath) == 2 && ancPath[1] == "ignore" && curKey == "rules"):
				rep := yamlValuePrefixAndRangeOpts(raw, mapper, offset, linePrefix, yamlValueOpts{hasColon: true, requireSeq: true})
				return s.manifestRuleCompletionItems(ctx, snap, absPath, raw, offset, wantKind, rep, true, false, false)
			default:
				return nil
			}
		}
		if len(ancPath) == 2 && ancPath[1] == "ignore" {
			items := makeYAMLKeyItems([]yamlKeyDoc{
				{"paths", "Import-path glob(s) matching ignored `.proto` files"},
				{"rules", "Optional rule IDs or tags to suppress on `paths`"},
			})
			return append(items, makeYAMLSequenceScaffoldItems(snap, raw, mapper, offset, linePrefix, indent, keyCol, rawDashItem, manifestIgnoreScaffolds)...)
		}
		if len(ancPath) == 2 && ancPath[1] == "inputs" {
			return makeYAMLKeyItems([]yamlKeyDoc{
				{"module", "Module path from workspace or `deps`"},
				{"path", "Local directory or `.proto` file path"},
				{"descriptor_set", "Compiled `.binpb` FileDescriptorSet path"},
				{"files", "Optional path glob filter over the selected input"},
			})
		}
		if len(ancPath) != 1 || rawDashItem {
			return nil
		}
		if topKey == "lint" {
			return makeYAMLKeyItems([]yamlKeyDoc{
				{"enable", "Enabled rule IDs or tags"},
				{"exclude", "Excluded rule IDs or tags"},
				{"severity", "Per-rule or per-tag severity overrides (`error` | `warning`)"},
				{"params", "Typed parameter overrides for rules"},
				{"ignore", "Path/rule suppression entries"},
				{"disallow_comment_ignores", "Reject inline `// pb:ignore` comments when `true`"},
				{"inputs", "Explicit checked input population (`module`, `path`, `descriptor_set`)"},
			})
		}
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"against", "Default baseline (`pinned`, `<module>@<version>`, `<rev>`, `<dir>`, `*.binpb`, `<repo>.git#<ref>`)"},
			{"enable", "Enabled breaking rule IDs or tags"},
			{"exclude", "Excluded breaking rule IDs or tags"},
			{"severity", "Per-rule or per-tag severity overrides (`error` | `warning`)"},
			{"params", "Typed parameter overrides for rules"},
			{"ignore", "Path/rule suppression entries"},
			{"disallow_comment_ignores", "Reject inline `// pb:ignore` comments when `true`"},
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
					Label:  "files",
					Kind:   protocol.CompletionItemKindVariable,
					Detail: protocol.NewOptional("All non-WKT FileDescriptorProtos in the generation closure (`list(FileDescriptorProto)`)"),
				},
				{
					Label:  "optional",
					Kind:   protocol.CompletionItemKindModule,
					Detail: protocol.NewOptional("CEL optionals (`optional.of(v)`, `optional.none()`)"),
				},
			}
			items = append(items, makeCELFunctionItems(snap, raw, offset, linePrefix, nil)...)
			return items
		}
		inTop := len(ancPath) == 1
		inJobBody := len(ancPath) == 3 && ancPath[1] == "jobs"
		subSection := ""
		if len(ancPath) == 2 {
			subSection = ancPath[1]
		} else if len(ancPath) == 4 && ancPath[1] == "jobs" {
			subSection = ancPath[3]
		}
		if hasColon {
			rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
			switch {
			case curKey == "option" && subSection == "overrides":
				return s.fileOptionsOverrideCompletionItems(absPath, rep)
			case curKey == "preserve" && subSection == "overrides":
				return filterStaticYAMLValueItems([]yamlKeyDoc{
					{"true", "Restore `.proto`-authored option value"},
				}, rep)
			case curKey == "clean" && (((inTop || inJobBody) && !rawDashItem) || subSection == "plugins"):
				return filterStaticYAMLValueItems([]yamlKeyDoc{
					{"true", "Boolean true"},
					{"false", "Boolean false"},
				}, rep)
			case (curKey == "include_imports" || curKey == "include_wkt") && subSection == "plugins":
				return filterStaticYAMLValueItems([]yamlKeyDoc{
					{"true", "Boolean true"},
					{"false", "Boolean false"},
				}, rep)
			}
			return nil
		}
		switch {
		case subSection == "inputs":
			return makeYAMLKeyItems([]yamlKeyDoc{
				{"module", "Module path from workspace or `deps`"},
				{"path", "Local directory or `.proto` file path"},
				{"descriptor_set", "Compiled `.binpb` FileDescriptorSet path"},
				{"files", "Optional path glob filter over the selected input"},
			})
		case subSection == "plugins":
			items := makeYAMLKeyItems([]yamlKeyDoc{
				{"ref", "OCI plugin image reference (`<registry>/<repo>:<tag>`, without `@digest`)"},
				{"local", "Local host plugin executable or argv list (requires `trust.allow_local: true`)"},
				{"out", "Output directory relative to project root"},
				{"opt", "Plugin parameter string or list of key/value options"},
				{"files", "Optional import-path glob filter for this plugin"},
				{"include_imports", "Generate code for non-WKT imported files as well"},
				{"include_wkt", "Generate code for embedded well-known types as well"},
				{"clean", "Remove this plugin's output directory before writing"},
			})
			return append(items, makeYAMLSequenceScaffoldItems(snap, raw, mapper, offset, linePrefix, indent, keyCol, rawDashItem, manifestPluginScaffolds)...)
		case subSection == "overrides":
			items := makeYAMLKeyItems([]yamlKeyDoc{
				{"files", "Target `.proto` path glob(s)"},
				{"module", "Restrict override to one module path"},
				{"except", "Exclude specific module path(s)"},
				{"option", "Target `FileOptions` field or custom extension"},
				{"preserve", "Restore `.proto`-authored option (`preserve: true`)"},
				{"value", "Exact literal option value"},
				{"cel", "Bounded-cost `celEnv: 1` expression over `file` and `files` (`optional.none()` skips)"},
			})
			return append(items, makeYAMLSequenceScaffoldItems(snap, raw, mapper, offset, linePrefix, indent, keyCol, rawDashItem, manifestOverrideScaffolds)...)
		case inJobBody && !rawDashItem:
			return makeYAMLKeyItems([]yamlKeyDoc{
				{"inputs", "Explicit generation inputs (`module`, `path`, `descriptor_set`, `files`)"},
				{"clean", "Remove managed output directories before writing generated files"},
				{"overrides", "Declarative or CEL file-option overrides"},
				{"plugins", "Ordered OCI or local plugin invocations"},
			})
		case inTop && !rawDashItem:
			return makeYAMLKeyItems([]yamlKeyDoc{
				{"inputs", "Explicit generation inputs (`module`, `path`, `descriptor_set`, `files`)"},
				{"clean", "Remove managed output directories before writing generated files"},
				{"overrides", "Declarative or CEL file-option overrides (`files`, `module`, `except`, `option`, `preserve`, `value`, `cel`)"},
				{"plugins", "Ordered OCI or local plugin invocations (`ref`, `local`, `out`, `opt`, `files`, `include_imports`, `include_wkt`, `clean`)"},
				{"jobs", "Named generation jobs (`generate.jobs.<name>`)"},
			})
		default:
			return nil
		}

	case "trust":
		return completeTrustYAMLSection(raw, mapper, offset, linePrefix, ancPath, curKey, hasColon, rawDashItem)
	}
	return nil
}

var celEnv1BuiltinFunctions = []struct {
	name    string
	sig     string
	snippet string
}{
	{"comments", "comments(desc) -> map(string, dyn) — leading/trailing/detached source comments (excluding // pb:ignore)", "comments($1)"},
	{"parent", "parent(desc) -> dyn? — enclosing parent descriptor", "parent($1)"},
	{"file", "file(desc) -> FileDescriptorProto — declaring file descriptor", "file($1)"},
	{"fullName", "fullName(desc) -> string — fully qualified Protobuf name", "fullName($1)"},
	{"messages", "messages(fileOrMsg) -> list(DescriptorProto) — nested message descriptors", "messages($1)"},
	{"enums", "enums(fileOrMsg) -> list(EnumDescriptorProto) — nested enum descriptors", "enums($1)"},
	{"extensions", "extensions(fileOrMsg) -> list(FieldDescriptorProto) — extension descriptors", "extensions($1)"},
	{"services", "services(file) -> list(ServiceDescriptorProto) — service descriptors", "services($1)"},
	{"resolve", "resolve(fqn: string) -> dyn? — look up descriptor by fully qualified name", "resolve($1)"},
	{"fileByName", "fileByName(path: string) -> FileDescriptorProto? — look up file by import path", "fileByName($1)"},
	{"imports", "imports(file) -> list(FileDescriptorProto) — direct imported file descriptors", "imports($1)"},
	{"optionImports", "optionImports(file) -> list(FileDescriptorProto) — direct Edition 2024+ import option file descriptors", "optionImports($1)"},
	{"visible", "visible(file) -> list(FileDescriptorProto) — file + direct + public transitive imports", "visible($1)"},
	{"references", "references(file) -> list(string) — referenced fully qualified names", "references($1)"},
	{"features", "features(desc) -> google.protobuf.FeatureSet — resolved Editions FeatureSet", "features($1)"},
	{"syntax", "syntax(file) -> string — declared syntax or edition", "syntax($1)"},
	{"dir", "dir(file) -> string — slash-separated directory of import path", "dir($1)"},
	{"unique", "unique(list(T)) -> list(T) — order-preserving structural deduplication", "unique($1)"},
	{"options", "options(desc) -> map(string, dyn) — decoded standard and custom extension options", "options($1)"},
	{"words", "words(string) -> list(string) — identifier word tokenization", "words($1)"},
	{"case", "case(name: string, style: string) -> string — convert identifier to pascal|camel|snake|upper-snake", `case($1, "${2|pascal,camel,snake,upper-snake|}")`},
	{"packageCycles", "packageCycles(files) -> list(list(string)) — Tarjan strongly connected package cycles", "packageCycles(${1:files})"},
	{"matches", "string.matches(regex: string) -> bool", `matches("${1:regex}")`},
}

var celEnv1Variables = []struct {
	name string
	doc  string
}{
	{"file", "Current FileDescriptorProto (`lint` rules)"},
	{"files", "All checked FileDescriptorProtos (`lint` rules, uniform across all targets)"},
	{"pkg", "Current package name string (`lint`, `target: package`)"},
	{"packageFiles", "Package-grouped FileDescriptorProtos (`lint`, `target: package`)"},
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
	{"oldFiles", "All baseline FileDescriptorProtos (`breaking` rules, uniform across all targets)"},
	{"newFiles", "All candidate FileDescriptorProtos (`breaking` rules, uniform across all targets)"},
	{"oldPackage", "Baseline package name (`breaking`, `target: package`)"},
	{"newPackage", "Candidate package name (`breaking`, `target: package`)"},
	{"oldPackageFiles", "Baseline package-grouped FileDescriptorProtos (`breaking`, `target: package`)"},
	{"newPackageFiles", "Candidate package-grouped FileDescriptorProtos (`breaking`, `target: package`)"},
}

func completeRulesYAML(snap *Snapshot, raw []byte, mapper *protocol.Mapper, offset int, linePrefix string) []protocol.CompletionItem {
	if isBlockedYAMLPrefix(linePrefix) && !isInsideCELBlock(raw, offset, linePrefix) {
		return nil
	}
	indent := len(linePrefix) - len(strings.TrimLeft(linePrefix, " \t"))
	_, keyCol, curRest := yamlLineKeyColumnAndText(linePrefix)
	curKey, hasColon := parseYAMLLineKey(curRest)
	rawDashItem := isRawDashItem(linePrefix)

	if indent == 0 && !rawDashItem {
		if hasColon {
			if curKey == "celEnv" {
				rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
				return filterStaticYAMLValueItems([]yamlKeyDoc{
					{"1", "CEL environment version 1"},
				}, rep)
			}
			return nil
		}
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
		items = append(items, makeCELFunctionItems(snap, raw, offset, linePrefix, extractRuleFunctionsFromYAML(raw, offset))...)
		return items
	}

	ancPath := enclosingYAMLSectionPath(raw, offset, indent, rawDashItem)
	if len(ancPath) == 0 {
		return nil
	}
	topKey := ancPath[0]

	if hasColon {
		rep := yamlValuePrefixAndRange(raw, mapper, offset, linePrefix, true)
		switch {
		case topKey == "rules" && len(ancPath) == 1 && curKey == "kind":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"lint", "Single-schema lint rule"},
				{"breaking", "Baseline-vs-candidate breaking-change rule"},
			}, rep)
		case topKey == "rules" && len(ancPath) == 1 && curKey == "target":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"file", "Each checked `.proto` file"},
				{"package", "Each Protobuf package grouped across files"},
				{"message", "Each non-map-entry message declaration"},
				{"field", "Each message field (excluding extensions)"},
				{"oneof", "Each non-synthetic oneof declaration"},
				{"enum", "Each enum declaration"},
				{"enum-value", "Each enum value declaration"},
				{"service", "Each service declaration"},
				{"method", "Each RPC method declaration"},
				{"extension", "Each extension field declaration"},
				{"set", "Whole checked schema set once"},
			}, rep)
		case topKey == "rules" && len(ancPath) == 1 && curKey == "severity":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"error", "Fail with a non-zero exit code"},
				{"warning", "Report finding without failing by default"},
			}, rep)
		case topKey == "rules" && len(ancPath) == 2 && ancPath[1] == "fix" && !rawDashItem && curKey == "span":
			return filterStaticYAMLValueItems([]yamlKeyDoc{
				{"name", "Replace the declaration identifier token"},
				{"declaration", "Replace the full entity declaration span"},
				{"package", "Replace the `package` name span"},
				{"file", "Replace the entire file contents"},
			}, rep)
		case (topKey == "functions" && ((len(ancPath) == 1 && curKey == "returns") || (len(ancPath) == 2 && ancPath[1] == "params" && curKey == "type"))) ||
			(topKey == "rules" && len(ancPath) == 2 && ancPath[1] == "params" && curKey == "type"):
			types := []yamlKeyDoc{
				{"bool", "CEL boolean"},
				{"int", "CEL 64-bit signed integer"},
				{"uint", "CEL 64-bit unsigned integer"},
				{"double", "CEL 64-bit float"},
				{"string", "CEL UTF-8 string"},
				{"list(string)", "List of strings"},
				{"list(int)", "List of integers"},
				{"map(string, string)", "Map from string to string"},
				{"map(string, int)", "Map from string to int"},
			}
			if topKey == "functions" {
				types = append(types,
					yamlKeyDoc{"bytes", "CEL byte string"},
					yamlKeyDoc{"dyn", "CEL dynamic value"},
					yamlKeyDoc{"map(string, dyn)", "Dynamic map"},
					yamlKeyDoc{"google.protobuf.FileDescriptorProto", "Protobuf file descriptor"},
					yamlKeyDoc{"list(google.protobuf.FileDescriptorProto)", "List of file descriptors"},
					yamlKeyDoc{"google.protobuf.DescriptorProto", "Protobuf message descriptor"},
					yamlKeyDoc{"google.protobuf.FieldDescriptorProto", "Protobuf field or extension descriptor"},
					yamlKeyDoc{"google.protobuf.OneofDescriptorProto", "Protobuf oneof descriptor"},
					yamlKeyDoc{"google.protobuf.EnumDescriptorProto", "Protobuf enum descriptor"},
					yamlKeyDoc{"google.protobuf.EnumValueDescriptorProto", "Protobuf enum value descriptor"},
					yamlKeyDoc{"google.protobuf.ServiceDescriptorProto", "Protobuf service descriptor"},
					yamlKeyDoc{"google.protobuf.MethodDescriptorProto", "Protobuf RPC method descriptor"},
				)
			}
			return filterStaticYAMLValueItems(types, rep)
		}
		return nil
	}

	switch topKey {
	case "imports":
		if len(ancPath) != 1 {
			return nil
		}
		return makeYAMLKeyItems([]yamlKeyDoc{
			{"alias", "Local identifier prefix used to call imported functions (`<alias>.<fn>`)"},
			{"path", "External module path or relative local ruleset directory"},
			{"version", "Pinned semantic version for external ruleset module imports"},
		})
	case "functions":
		if len(ancPath) == 2 && ancPath[1] == "params" {
			return makeYAMLKeyItems([]yamlKeyDoc{
				{"name", "Function parameter identifier"},
				{"type", "Closed `celEnv: 1` parameter type (`bool`, `int`, `string`, `list(T)`, `map(K, V)`, `google.protobuf.*DescriptorProto`)"},
			})
		}
		if len(ancPath) != 1 {
			return nil
		}
		items := makeYAMLKeyItems([]yamlKeyDoc{
			{"name", "Helper function identifier"},
			{"params", "Ordered typed function parameters (`name`, `type`)"},
			{"returns", "Declared helper function return type (`bool`, `string`, `list(T)`, `map(K, V)`, ...)"},
			{"cel", "Helper function body CEL expression"},
		})
		return append(items, makeYAMLSequenceScaffoldItems(snap, raw, mapper, offset, linePrefix, indent, keyCol, rawDashItem, rulesYAMLFunctionScaffolds)...)
	case "rules":
		if len(ancPath) == 2 {
			switch ancPath[1] {
			case "params":
				return makeYAMLKeyItems([]yamlKeyDoc{
					{"name", "Parameter identifier (`params.<name>`)"},
					{"type", "Closed `celEnv: 1` parameter type (`bool`, `int`, `uint`, `double`, `string`, `list(T)`, `map(K, V)`)"},
					{"default", "Default parameter literal"},
				})
			case "message":
				if rawDashItem {
					return nil
				}
				return makeYAMLKeyItems([]yamlKeyDoc{
					{"cel", "String CEL expression producing the diagnostic message"},
				})
			case "fix":
				if rawDashItem {
					return nil
				}
				return makeYAMLKeyItems([]yamlKeyDoc{
					{"span", "Quick-fix replacement span (`name`, `declaration`, `package`, `file`)"},
					{"replacement_cel", "CEL expression yielding replacement source text"},
				})
			}
			return nil
		}
		if len(ancPath) != 1 {
			return nil
		}
		items := makeYAMLKeyItems([]yamlKeyDoc{
			{"id", "UPPER_SNAKE_CASE rule identifier"},
			{"kind", "Rule kind (`lint` | `breaking`)"},
			{"target", "Bound schema target (`file`, `package`, `message`, `field`, `oneof`, `enum`, `enum-value`, `service`, `method`, `extension`, `set`)"},
			{"severity", "Default diagnostic severity (`error` | `warning`)"},
			{"tags", "UPPER_SNAKE_CASE category tags"},
			{"params", "Typed rule parameters (`name`, `type`, `default`)"},
			{"cel", "Boolean `celEnv: 1` invariant (`true` = pass, `false` = finding)"},
			{"message", "Static string or `{ cel: <string-expr> }` finding message"},
			{"fix", "Deterministic quick-fix `{ replacement_cel: <string-expr>, span?: <mode> }`"},
		})
		return append(items, makeYAMLSequenceScaffoldItems(snap, raw, mapper, offset, linePrefix, indent, keyCol, rawDashItem, rulesYAMLRuleScaffolds)...)
	}
	return nil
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
	inCEL, _, _, _ := celContextAtOffset(raw, offset, linePrefix)
	return inCEL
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
	editableProto := !s.isReadOnlyURI(cu)
	snipCtx := newProtoSnippetContext(snap, impPath, raw, offset, lineStart, lineEnd, linePrefix)

	type protoDedupKey struct {
		label      string
		importPath string
	}
	var out []protocol.CompletionItem
	seen := make(map[protoDedupKey]bool)
	if wsItems, err := wsSnap.Completions(impPath, offset); err == nil {
		for _, wi := range wsItems {
			dk := protoDedupKey{label: wi.Label, importPath: wi.ImportPath}
			if seen[dk] {
				continue
			}
			if wi.ImportPath != "" && !editableProto {
				continue
			}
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
			if doc := strings.TrimSpace(wi.Documentation); doc != "" {
				item.Documentation = &protocol.MarkupContent{
					Kind:  protocol.MarkupKindMarkdown,
					Value: doc,
				}
			}
			if wi.Deprecated {
				item.Tags = []protocol.CompletionItemTag{protocol.CompletionItemTagDeprecated}
			}
			if newText != wi.Label {
				item.InsertText = protocol.NewOptional(newText)
			}
			repStart := max(lineStart, min(wi.ReplaceSpan.Start, offset))
			repEnd := min(lineEnd, max(offset, wi.ReplaceSpan.End))
			if repEnd < repStart {
				repEnd = repStart
			}
			var mainRngPtr *protocol.Range
			if mapper != nil {
				mainRng := mapper.OffsetRange(repStart, repEnd)
				mainRngPtr = &mainRng
				item.TextEdit = &protocol.TextEdit{
					Range:   mainRng,
					NewText: newText,
				}
			}
			tier := "0"
			if wi.ImportPath != "" {
				tier = "1"
				addEdits, okEdit := buildAutoImportTextEdit(raw, mapper, wi.ImportPath, mainRngPtr)
				if !okEdit {
					continue
				}
				item.AdditionalTextEdits = addEdits
			}
			companions := snipCtx.applyProtoKeywordSnippet(wi, &item, repStart, repEnd, mainRngPtr)
			item.SortText = protocol.NewOptional(fmt.Sprintf("%s_%s_%s", tier, wi.Label, wi.ImportPath))
			seen[dk] = true
			out = append(out, item)
			for _, comp := range companions {
				cdk := protoDedupKey{label: comp.Label}
				if !seen[cdk] {
					seen[cdk] = true
					out = append(out, comp)
				}
			}
		}
	}

	trimmed := strings.TrimSpace(linePrefix)
	if !hasWorkspaceCtx && strings.HasPrefix(trimmed, "import ") && strings.Contains(trimmed, `"`) {
		for _, extra := range s.completeImportPaths(cu, raw, mapper, offset, lineStart, lineEnd) {
			dk := protoDedupKey{label: extra.Label}
			if !seen[dk] {
				seen[dk] = true
				extra.SortText = protocol.NewOptional("0_" + extra.Label + "_")
				out = append(out, extra)
			}
		}
	}

	slices.SortFunc(out, func(a, b protocol.CompletionItem) int {
		sa, _ := a.SortText.Get()
		sb, _ := b.SortText.Get()
		return cmp.Or(
			strings.Compare(sa, sb),
			strings.Compare(a.Label, b.Label),
		)
	})
	return out
}

func posStrictlyBefore(a, b protocol.Position) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Character < b.Character
}

func rangesTouchOrOverlap(a, b protocol.Range) bool {
	if posStrictlyBefore(a.End, b.Start) || posStrictlyBefore(b.End, a.Start) {
		return false
	}
	return true
}

func lineContentEndAndNewline(raw []byte, pos int) (contentEnd int, afterNewline int, hadNewline bool) {
	p := min(max(0, pos), len(raw))
	for p < len(raw) && raw[p] != '\n' && raw[p] != '\r' {
		p++
	}
	contentEnd = p
	if p < len(raw) && raw[p] == '\r' {
		p++
		hadNewline = true
	}
	if p < len(raw) && raw[p] == '\n' {
		p++
		hadNewline = true
	}
	return contentEnd, p, hadNewline
}

func canAdvanceAfterStatementOnLine(tree *syntax.Tree, raw []byte, endByte, ce int) bool {
	if endByte < 0 || ce < endByte || ce > len(raw) {
		return false
	}
	for tok := range tree.Root().Tokens() {
		if tok.Kind() == token.KindEOF {
			break
		}
		sp := tok.Span()
		if sp.Start >= ce {
			break
		}
		if sp.Start >= endByte {
			return false
		}
	}
	for i := endByte; i < ce; {
		if raw[i] == ' ' || raw[i] == '\t' {
			i++
			continue
		}
		if i+1 < ce && raw[i] == '/' && raw[i+1] == '/' {
			return true
		}
		if i+1 < ce && raw[i] == '/' && raw[i+1] == '*' {
			closeRel := bytes.Index(raw[i+2:ce], []byte("*/"))
			if closeRel < 0 {
				return false
			}
			i += 2 + closeRel + 2
			continue
		}
		return false
	}
	return true
}

func canInsertAtLineStartBeforeToken(tree *syntax.Tree, raw []byte, ls, tokStart int) bool {
	if ls < 0 || tokStart < ls || tokStart > len(raw) {
		return false
	}
	for i := ls; i < tokStart; i++ {
		if raw[i] != ' ' && raw[i] != '\t' {
			return false
		}
	}
	prevTokEnd := 0
	for tok := range tree.Root().Tokens() {
		if tok.Kind() == token.KindEOF {
			break
		}
		sp := tok.Span()
		if sp.Start >= tokStart {
			break
		}
		if sp.End > ls {
			return false
		}
		prevTokEnd = sp.End
	}
	inBlock := false
	for i := prevTokEnd; i < ls; {
		if !inBlock && i+1 < ls && raw[i] == '/' && raw[i+1] == '/' {
			for i < ls && raw[i] != '\n' {
				i++
			}
			continue
		}
		if !inBlock && i+1 < ls && raw[i] == '/' && raw[i+1] == '*' {
			inBlock = true
			i += 2
			continue
		}
		if inBlock && i+1 < ls && raw[i] == '*' && raw[i+1] == '/' {
			inBlock = false
			i += 2
			continue
		}
		i++
	}
	return !inBlock
}

// buildAutoImportTextEdit constructs a non-overlapping `import "<importPath>";`
// insertion edit for `raw`, placing regular imports after the last non-option
// import, or before the first `import option` declaration (preserving Edition 2024
// grammar order), or after `package` / `edition` / `syntax`.
func buildAutoImportTextEdit(
	raw []byte,
	mapper *protocol.Mapper,
	importPath string,
	mainEditRange *protocol.Range,
) ([]protocol.TextEdit, bool) {
	if importPath == "" || mapper == nil {
		return nil, true
	}
	tree := parseProtoLenient("buffer.proto", raw)
	if tree == nil {
		return nil, false
	}

	nl := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		nl = "\r\n"
	}

	lastRegImportBeforeOptEnd := -1
	lastRegImportEnd := -1
	firstOptImportStart := -1
	for imp := range tree.View().Imports() {
		unq, ok := imp.UnquotedPath()
		if imp.Modifier() == syntax.ImportOption {
			if firstOptImportStart < 0 {
				firstOptImportStart = imp.Node().Span().Start
			}
			continue
		}
		if ok && unq == importPath {
			return nil, true
		}
		lastRegImportEnd = imp.Node().Span().End
		if firstOptImportStart < 0 {
			lastRegImportBeforeOptEnd = imp.Node().Span().End
		}
	}

	var insByte int
	var newText string

	insertAfterImportEnd := func(endByte int) {
		ce, _, hadNL := lineContentEndAndNewline(raw, endByte)
		if canAdvanceAfterStatementOnLine(tree, raw, endByte, ce) {
			insByte = ce
			if hadNL {
				newText = fmt.Sprintf("%simport %q;", nl, importPath)
			} else {
				newText = fmt.Sprintf("%simport %q;%s", nl, importPath, nl)
			}
			return
		}
		insByte = endByte
		newText = fmt.Sprintf("%simport %q;%s", nl, importPath, nl)
	}

	switch {
	case firstOptImportStart >= 0 && lastRegImportBeforeOptEnd >= 0:
		insertAfterImportEnd(lastRegImportBeforeOptEnd)

	case firstOptImportStart >= 0:
		ls, _ := lineBoundsAtOffset(raw, firstOptImportStart)
		if canInsertAtLineStartBeforeToken(tree, raw, ls, firstOptImportStart) {
			insByte = ls
			newText = fmt.Sprintf("import %q;%s", importPath, nl)
		} else {
			insByte = firstOptImportStart
			newText = fmt.Sprintf("%simport %q;%s", nl, importPath, nl)
		}

	case lastRegImportEnd >= 0:
		insertAfterImportEnd(lastRegImportEnd)

	default:
		headerEnd := -1
		for pkg := range tree.View().Packages() {
			headerEnd = pkg.Node().Span().End
		}
		if headerEnd < 0 {
			if ed, ok := tree.View().Edition(); ok {
				headerEnd = ed.Node().Span().End
			} else if syn, sOK := tree.View().Syntax(); sOK {
				headerEnd = syn.Node().Span().End
			}
		}
		if headerEnd >= 0 {
			ce, afterNL, hadNL := lineContentEndAndNewline(raw, headerEnd)
			if canAdvanceAfterStatementOnLine(tree, raw, headerEnd, ce) {
				insByte = ce
				hasBlankLineAfter := hadNL && afterNL < len(raw) && (raw[afterNL] == '\n' || raw[afterNL] == '\r')
				if hasBlankLineAfter {
					newText = fmt.Sprintf("%s%simport %q;", nl, nl, importPath)
				} else if hadNL && afterNL < len(raw) {
					newText = fmt.Sprintf("%s%simport %q;%s", nl, nl, importPath, nl)
				} else if hadNL {
					newText = fmt.Sprintf("%s%simport %q;", nl, nl, importPath)
				} else {
					newText = fmt.Sprintf("%s%simport %q;%s", nl, nl, importPath, nl)
				}
			} else {
				insByte = headerEnd
				newText = fmt.Sprintf("%simport %q;%s", nl, importPath, nl)
			}
		} else {
			insByte = 0
			newText = fmt.Sprintf("import %q;%s%s", importPath, nl, nl)
		}
	}

	insPos := mapper.OffsetPosition(insByte)
	editRng := protocol.Range{Start: insPos, End: insPos}
	if mainEditRange != nil && rangesTouchOrOverlap(editRng, *mainEditRange) {
		return nil, false
	}
	return []protocol.TextEdit{{
		Range:   editRng,
		NewText: newText,
	}}, true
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

// SemanticTokensFull serves full-document semantic tokens (`REQ-editor-intelligence`).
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
