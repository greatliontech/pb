package lsp_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/syntax"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/lsp"
)

func completionClientCaps(snippetSupport *bool, insertMode protocol.InsertTextMode, modeValueSet []protocol.InsertTextMode) protocol.ClientCapabilities {
	ci := &protocol.ClientCompletionItemOptions{
		SnippetSupport: snippetSupport,
	}
	if len(modeValueSet) > 0 {
		ci.InsertTextModeSupport = protocol.ClientCompletionItemInsertTextModeOptions{
			ValueSet: modeValueSet,
		}
	}
	return protocol.ClientCapabilities{
		TextDocument: &protocol.TextDocumentClientCapabilities{
			Completion: &protocol.CompletionClientCapabilities{
				CompletionItem: ci,
				InsertTextMode: insertMode,
			},
		},
	}
}

func boolOpt(v bool) *bool { return &v }

// expandSnippetDefaults expands LSP 3.17 snippet tabstops/placeholders/choices
// (`$0`, `$1`, `${1:def}`, `${1}`, `${1|a,b|}`) into their default text so tests
// can feed the expanded output directly into `syntax.Parse` and `config.Parse*`.
func expandSnippetDefaults(t *testing.T, snip string) string {
	t.Helper()
	defs := make(map[string]string)

	var parse func(s string) string
	parse = func(s string) string {
		var out strings.Builder
		for i := 0; i < len(s); {
			if s[i] == '\\' && i+1 < len(s) {
				out.WriteByte(s[i+1])
				i += 2
				continue
			}
			if s[i] != '$' {
				out.WriteByte(s[i])
				i++
				continue
			}
			if i+1 >= len(s) {
				t.Fatalf("dangling '$' in snippet %q", snip)
			}
			if s[i+1] >= '0' && s[i+1] <= '9' {
				j := i + 1
				for j < len(s) && s[j] >= '0' && s[j] <= '9' {
					j++
				}
				id := s[i+1 : j]
				if id != "0" {
					out.WriteString(defs[id])
				}
				i = j
				continue
			}
			if s[i+1] != '{' {
				t.Fatalf("unexpected snippet token after '$' in %q at %d", snip, i)
			}
			// Find matching '}' respecting escapes and nested braces.
			depth := 1
			j := i + 2
			for j < len(s) && depth > 0 {
				if s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				switch s[j] {
				case '{':
					depth++
				case '}':
					depth--
				}
				j++
			}
			if depth != 0 {
				t.Fatalf("unbalanced '${...}' in snippet %q", snip)
			}
			inner := s[i+2 : j-1]
			i = j

			// Parse numeric tabstop ID at start of inner.
			k := 0
			for k < len(inner) && inner[k] >= '0' && inner[k] <= '9' {
				k++
			}
			if k == 0 {
				t.Fatalf("non-numeric placeholder ${%s} in snippet %q (avoid TextMate-only transforms)", inner, snip)
			}
			id := inner[:k]
			rest := inner[k:]
			switch {
			case rest == "":
				if id != "0" {
					out.WriteString(defs[id])
				}
			case strings.HasPrefix(rest, ":"):
				val := parse(rest[1:])
				defs[id] = val
				out.WriteString(val)
			case strings.HasPrefix(rest, "|") && strings.HasSuffix(rest, "|"):
				choices := strings.Split(rest[1:len(rest)-1], ",")
				if len(choices) == 0 || choices[0] == "" {
					t.Fatalf("empty choice placeholder ${%s} in snippet %q", inner, snip)
				}
				defs[id] = choices[0]
				out.WriteString(choices[0])
			default:
				t.Fatalf("unsupported placeholder syntax ${%s} in snippet %q", inner, snip)
			}
		}
		return out.String()
	}
	return parse(snip)
}

func applyCompletionTextEdit(t *testing.T, text string, it protocol.CompletionItem, clientAutoIndent bool) string {
	t.Helper()
	te, ok := it.TextEdit.(*protocol.TextEdit)
	if !ok || te == nil {
		t.Fatalf("completion item %q has no *protocol.TextEdit", it.Label)
	}
	m := protocol.NewMapper([]byte(text), protocol.PositionEncodingKindUTF16)
	start := m.PositionOffset(te.Range.Start)
	end := m.PositionOffset(te.Range.End)
	newText := te.NewText
	if it.InsertTextFormat == protocol.InsertTextFormatSnippet {
		newText = expandSnippetDefaults(t, newText)
	}
	if clientAutoIndent && it.InsertTextMode != protocol.InsertTextModeAsIs && strings.Contains(newText, "\n") {
		lineStart := strings.LastIndexByte(text[:start], '\n') + 1
		linePref := text[lineStart:start]
		leadWS := linePref[:len(linePref)-len(strings.TrimLeft(linePref, " \t"))]
		parts := strings.Split(newText, "\n")
		for i := 1; i < len(parts); i++ {
			if parts[i] != "" {
				parts[i] = leadWS + parts[i]
			}
		}
		newText = strings.Join(parts, "\n")
	}
	return text[:start] + newText + text[end:]
}

func completionItemText(it protocol.CompletionItem) string {
	if te, ok := it.TextEdit.(*protocol.TextEdit); ok && te != nil {
		return te.NewText
	}
	if s, ok := it.InsertText.Get(); ok {
		return s
	}
	return it.Label
}

func assertNoSnippetItems(t *testing.T, ctxName string, items protocol.CompletionItemSlice) {
	t.Helper()
	for _, it := range items {
		if it.InsertTextFormat == protocol.InsertTextFormatSnippet {
			t.Errorf("%s: unexpected snippet item %q when snippetSupport is disabled (text=%q)", ctxName, it.Label, completionItemText(it))
		}
		txt := completionItemText(it)
		if strings.Contains(txt, "$0") || strings.Contains(txt, "$1") || strings.Contains(txt, "${") {
			t.Errorf("%s: item %q leaked snippet syntax %q when snippetSupport is disabled", ctxName, it.Label, txt)
		}
	}
}

func TestLSPSnippetCapabilityGatingAndIndentModes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mustWrite := func(rel, content string) uri.URI {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		return uri.File(p)
	}
	protoURI := mustWrite("a/v1/a.proto", "")
	rulesURI := mustWrite("rules/acme.rules.yaml", "celEnv: 1\nrules:\n  - \n")
	testURI := mustWrite("rules/acme.test.yaml", "cases:\n  - \n")
	manifestURI := mustWrite("pb.yaml", "module: github.com/acme/demo\ngenerate:\n  plugins:\n    - \n")

	type capCase struct {
		name           string
		caps           protocol.ClientCapabilities
		wantSnippets   bool
		wantAdjustMode bool
		wantAsIsIndent bool
		wantAsIsMode   bool
	}
	cases := []capCase{
		{
			name:         "omitted_capability",
			caps:         protocol.ClientCapabilities{},
			wantSnippets: false,
		},
		{
			name:         "explicit_false",
			caps:         completionClientCaps(boolOpt(false), 0, nil),
			wantSnippets: false,
		},
		{
			name:         "true_default_mode",
			caps:         completionClientCaps(boolOpt(true), 0, nil),
			wantSnippets: true,
		},
		{
			name:           "true_adjust_indent_supported",
			caps:           completionClientCaps(boolOpt(true), protocol.InsertTextModeAsIs, []protocol.InsertTextMode{protocol.InsertTextModeAdjustIndentation}),
			wantSnippets:   true,
			wantAdjustMode: true,
		},
		{
			name:           "true_as_is_only",
			caps:           completionClientCaps(boolOpt(true), protocol.InsertTextModeAsIs, nil),
			wantSnippets:   true,
			wantAsIsIndent: true,
		},
		{
			name:           "true_supports_as_is_only_omitted_top_level",
			caps:           completionClientCaps(boolOpt(true), 0, []protocol.InsertTextMode{protocol.InsertTextModeAsIs}),
			wantSnippets:   true,
			wantAsIsIndent: true,
			wantAsIsMode:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
			if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
				Capabilities: tc.caps,
				WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
					WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(dir), Name: "ws"}}),
				},
			}); err != nil {
				t.Fatalf("Initialize: %v", err)
			}
			_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})

			completeBuf := func(u uri.URI, text string, needle string) protocol.CompletionItemSlice {
				_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
					TextDocument: protocol.TextDocumentItem{URI: u, LanguageID: "plaintext", Version: 1, Text: text},
				})
				idx := strings.Index(text, needle)
				if idx < 0 {
					t.Fatalf("needle %q not found in %q", needle, text)
				}
				m := protocol.NewMapper([]byte(text), protocol.PositionEncodingKindUTF16)
				pos := m.OffsetPosition(idx + len(needle))
				res, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
					TextDocumentPositionParams: protocol.TextDocumentPositionParams{
						TextDocument: protocol.TextDocumentIdentifier{URI: u},
						Position:     pos,
					},
				})
				if err != nil {
					t.Fatalf("Completion(%s): %v", u, err)
				}
				_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: u},
				})
				return res.(protocol.CompletionItemSlice)
			}

			nestedProto := "edition = \"2024\";\npackage acme.v1;\nmessage Outer {\n  mes\n}\n"
			protoItems := completeBuf(protoURI, nestedProto, "  mes")
			impProto := "edition = \"2024\";\npackage acme.v1;\nimp\n"
			impItems := completeBuf(protoURI, impProto, "\nimp")
			impModProto := "edition = \"2024\";\npackage acme.v1;\nimport o\n"
			impModItems := completeBuf(protoURI, impModProto, "import o")
			rulesItems := completeBuf(rulesURI, "celEnv: 1\nrules:\n  - \n", "  - ")
			celItems := completeBuf(rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    cel: |\n      comm\n", "      comm")
			testItems := completeBuf(testURI, "cases:\n  - \n", "  - ")
			manItems := completeBuf(manifestURI, "module: github.com/acme/demo\ngenerate:\n  plugins:\n    - \n", "    - ")

			if !tc.wantSnippets {
				assertNoSnippetItems(t, "proto", protoItems)
				assertNoSnippetItems(t, "proto_import", impItems)
				assertNoSnippetItems(t, "proto_import_mod", impModItems)
				assertNoSnippetItems(t, "rules", rulesItems)
				assertNoSnippetItems(t, "cel", celItems)
				assertNoSnippetItems(t, "test", testItems)
				assertNoSnippetItems(t, "manifest", manItems)
				if _, hasOpt := findCompletionItemByLabel(impItems, "import option"); hasOpt {
					t.Errorf("unexpected import option snippet when snippetSupport is disabled")
				}
				if _, hasRule := findCompletionItemByLabel(rulesItems, "rule (lint)"); hasRule {
					t.Errorf("unexpected rule (lint) scaffold when snippetSupport is disabled")
				}
				return
			}

			msgIt, ok := findCompletionItemByLabel(protoItems, "message")
			if !ok || msgIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Fatalf("expected snippet for message, got %+v", msgIt)
			}
			if impOptIt, ok := findCompletionItemByLabel(impItems, "import option"); !ok || impOptIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Fatalf("expected snippet for import option at top-level imp|, got ok=%v it=%+v", ok, impOptIt)
			}
			if optModIt, ok := findCompletionItemByLabel(impModItems, "option"); !ok || optModIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Fatalf("expected snippet for import o|, got ok=%v it=%+v", ok, optModIt)
			}
			ruleIt, ok := findCompletionItemByLabel(rulesItems, "rule (lint)")
			if !ok || ruleIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Fatalf("expected snippet for rule (lint), got %+v", ruleIt)
			}
			commIt, ok := findCompletionItemByLabel(celItems, "comments")
			if !ok || commIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Fatalf("expected snippet for comments, got %+v", commIt)
			}
			if commIt.InsertTextMode != 0 {
				t.Errorf("single-line CEL snippet should not set InsertTextMode, got %v", commIt.InsertTextMode)
			}
			if _, ok := findCompletionItemByLabel(testItems, "case (lint)"); !ok {
				t.Fatalf("expected case (lint) scaffold in *.test.yaml")
			}
			if _, ok := findCompletionItemByLabel(manItems, "plugin (OCI)"); !ok {
				t.Fatalf("expected plugin (OCI) scaffold in pb.yaml")
			}

			wantMode := protocol.InsertTextMode(0)
			if tc.wantAdjustMode {
				wantMode = protocol.InsertTextModeAdjustIndentation
			} else if tc.wantAsIsMode {
				wantMode = protocol.InsertTextModeAsIs
			}
			if msgIt.InsertTextMode != wantMode || ruleIt.InsertTextMode != wantMode {
				t.Errorf("InsertTextMode got msg=%v rule=%v, want %v", msgIt.InsertTextMode, ruleIt.InsertTextMode, wantMode)
			}

			// Verify expanded output parses cleanly under this client's exact indentation model!
			expandedProto := applyCompletionTextEdit(t, nestedProto, msgIt, !tc.wantAsIsIndent)
			if tc.wantAsIsIndent {
				if !strings.Contains(completionItemText(msgIt), "\n  }") {
					t.Errorf("AsIs-only mode must pre-indent continuation lines of nested message snippet, got %q", completionItemText(msgIt))
				}
			}
			if !strings.Contains(expandedProto, "  message Name {\n    \n  }") {
				t.Errorf("unexpected expanded nested proto:\n%s", expandedProto)
			}
			expandedRules := applyCompletionTextEdit(t, "celEnv: 1\nrules:\n  - \n", ruleIt, !tc.wantAsIsIndent)
			if _, err := config.ParseRuleFile([]byte(expandedRules)); err != nil {
				t.Errorf("expanded rule (lint) failed ParseRuleFile (%s): %v\n%s", tc.name, err, expandedRules)
			}
		})
	}
}

func TestLSPProtoContextAwareSnippetsAndFieldTagComputation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	protoPath := filepath.Join(dir, "acme", "v1", "order.proto")
	if err := os.MkdirAll(filepath.Dir(protoPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(protoPath, []byte(""), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	protoURI := uri.File(protoPath)

	sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		Capabilities: completionClientCaps(boolOpt(true), 0, []protocol.InsertTextMode{protocol.InsertTextModeAdjustIndentation}),
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(dir), Name: "ws"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})

	var version int32
	completeAt := func(text string, cursorOffset int) protocol.CompletionItemSlice {
		version++
		if version == 1 {
			_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{URI: protoURI, LanguageID: "proto", Version: version, Text: text},
			})
		} else {
			_ = sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
				TextDocument: protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: protoURI}, Version: version},
				ContentChanges: []protocol.TextDocumentContentChangeEvent{
					&protocol.TextDocumentContentChangeWholeDocument{Text: text},
				},
			})
		}
		m := protocol.NewMapper([]byte(text), protocol.PositionEncodingKindUTF16)
		res, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protoURI},
				Position:     m.OffsetPosition(cursorOffset),
			},
		})
		if err != nil {
			t.Fatalf("Completion: %v", err)
		}
		return res.(protocol.CompletionItemSlice)
	}

	completeMarker := func(srcWithPipe string) (string, protocol.CompletionItemSlice) {
		idx := strings.IndexByte(srcWithPipe, '|')
		if idx < 0 {
			t.Fatalf("missing '|' cursor marker in %q", srcWithPipe)
		}
		text := srcWithPipe[:idx] + srcWithPipe[idx+1:]
		return text, completeAt(text, idx)
	}

	// 1. Headerless empty file: edition includes package, message/enum/service present; import option, rpc, map, oneof absent.
	text, items := completeMarker("|")
	for _, want := range []string{"edition", "message", "enum", "service"} {
		it, ok := findCompletionItemByLabel(items, want)
		if !ok {
			t.Fatalf("empty file missing snippet %q", want)
		}
		if it.Kind != protocol.CompletionItemKindSnippet || it.InsertTextFormat != protocol.InsertTextFormatSnippet {
			t.Errorf("empty file item %q not a snippet: kind=%v fmt=%v", want, it.Kind, it.InsertTextFormat)
		}
		expanded := applyCompletionTextEdit(t, text, it, true)
		if tree := syntax.Parse([]byte(expanded), syntax.Options{File: "order.proto"}); len(tree.Diagnostics()) != 0 {
			t.Errorf("expanded %q snippet produced syntax errors %v:\n%s", want, tree.Diagnostics(), expanded)
		}
	}
	edIt, _ := findCompletionItemByLabel(items, "edition")
	if !strings.Contains(completionItemText(edIt), "package ${2:pkg.v1};") {
		t.Errorf("headerless edition snippet should include package, got %q", completionItemText(edIt))
	}
	for _, forbidden := range []string{"import option", "rpc", "map", "oneof"} {
		if _, bad := findCompletionItemByLabel(items, forbidden); bad {
			t.Errorf("headerless top-level file must not suggest %q", forbidden)
		}
	}

	// 2. Headerless file that ALREADY has a package: edition omits duplicate package.
	_, items = completeMarker("ed|\npackage acme.v1;\n")
	edIt, ok := findCompletionItemByLabel(items, "edition")
	if !ok || edIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Fatalf("expected edition snippet when package exists, got %+v", edIt)
	}
	if strings.Contains(completionItemText(edIt), "package") {
		t.Errorf("edition snippet should omit package when file already declares package, got %q", completionItemText(edIt))
	}

	// 3. Edition 2024 file: edition absent; import option works both via `imp|` and `import o|`; export/local message/enum expand.
	text, items = completeMarker("edition = \"2024\";\npackage acme.v1;\nimp|")
	if _, bad := findCompletionItemByLabel(items, "edition"); bad {
		t.Errorf("file with edition header must not suggest edition snippet")
	}
	if impOpt, ok := findCompletionItemByLabel(items, "import option"); !ok || completionItemText(impOpt) != `import option "$1";$0` {
		t.Errorf("expected import option snippet, got ok=%v item=%+v", ok, impOpt)
	} else {
		expanded := applyCompletionTextEdit(t, text, impOpt, true)
		if tree := syntax.Parse([]byte(expanded), syntax.Options{File: "order.proto"}); len(tree.Diagnostics()) != 0 {
			t.Errorf("expanded import option snippet produced syntax errors %v:\n%s", tree.Diagnostics(), expanded)
		}
	}

	text, items = completeMarker("edition = \"2024\";\npackage acme.v1;\nimport o|")
	if optMod, ok := findCompletionItemByLabel(items, "option"); !ok || optMod.InsertTextFormat != protocol.InsertTextFormatSnippet || completionItemText(optMod) != `option "$1";$0` {
		t.Errorf("expected upgraded import option modifier snippet, got ok=%v item=%+v", ok, optMod)
	} else {
		expanded := applyCompletionTextEdit(t, text, optMod, true)
		if tree := syntax.Parse([]byte(expanded), syntax.Options{File: "order.proto"}); len(tree.Diagnostics()) != 0 {
			t.Errorf("expanded import o| snippet produced syntax errors %v:\n%s", tree.Diagnostics(), expanded)
		}
	}

	text, items = completeMarker("edition = \"2026\";\npackage acme.v1;\nexport mes|")
	if expMsg, ok := findCompletionItemByLabel(items, "message"); !ok || expMsg.InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Errorf("expected message snippet after export, got ok=%v item=%+v", ok, expMsg)
	} else {
		expanded := applyCompletionTextEdit(t, text, expMsg, true)
		if tree := syntax.Parse([]byte(expanded), syntax.Options{File: "order.proto"}); len(tree.Diagnostics()) != 0 {
			t.Errorf("expanded export message produced syntax errors %v:\n%s", tree.Diagnostics(), expanded)
		}
	}

	// 4. Proto3, Edition 2023, and unknown numeric editions: no import option snippet;
	// Edition UNSTABLE enables import option snippet matching syntax.Mode().AtLeastEdition2024().
	for _, hdr := range []string{`syntax = "proto3";`, `edition = "2023";`, `edition = "99999";`} {
		_, items = completeMarker(hdr + "\npackage acme.v1;\nimp|")
		if _, bad := findCompletionItemByLabel(items, "import option"); bad {
			t.Errorf("%s file must not suggest import option snippet", hdr)
		}
		_, items = completeMarker(hdr + "\npackage acme.v1;\nimport o|")
		if optMod, ok := findCompletionItemByLabel(items, "option"); ok && optMod.InsertTextFormat == protocol.InsertTextFormatSnippet {
			t.Errorf("%s file must not upgrade import option modifier to snippet", hdr)
		}
	}
	_, items = completeMarker("edition = \"UNSTABLE\";\npackage acme.v1;\nimp|")
	if impOpt, ok := findCompletionItemByLabel(items, "import option"); !ok || impOpt.InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Errorf("edition = \"UNSTABLE\" must suggest import option snippet, got ok=%v item=%+v", ok, impOpt)
	}

	// 5. Inside service: rpc expands with mirrored request/response names; message/enum/service/map/oneof absent.
	text, items = completeMarker("edition = \"2024\";\npackage acme.v1;\nservice OrderService {\n  rp|\n}\n")
	rpcIt, ok := findCompletionItemByLabel(items, "rpc")
	if !ok || rpcIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Fatalf("expected rpc snippet inside service, got %+v", rpcIt)
	}
	if got := completionItemText(rpcIt); got != "rpc ${1:Method}(${1}Request) returns (${1}Response);$0" {
		t.Errorf("rpc snippet = %q", got)
	}
	if expanded := applyCompletionTextEdit(t, text, rpcIt, true); !strings.Contains(expanded, "  rpc Method(MethodRequest) returns (MethodResponse);") {
		t.Errorf("expanded rpc mismatch:\n%s", expanded)
	}
	for _, forbidden := range []string{"message", "enum", "service", "map", "oneof", "edition"} {
		if _, bad := findCompletionItemByLabel(items, forbidden); bad {
			t.Errorf("service body must not suggest %q", forbidden)
		}
	}

	// 6. Inside message: next unused field tag computation across empty, reserved, ranges, extensions, oneof, 19000..19999, nested, exhausted.
	tagCases := []struct {
		name           string
		body           string
		wantTag        int
		allowSyntaxErr bool
	}{
		{
			name:    "empty_message",
			body:    "message M {\n  |\n}\n",
			wantTag: 1,
		},
		{
			name:    "reserved_and_ranges",
			body:    "message M {\n  string a = 1;\n  string b = 2;\n  reserved 3, 4 to 6;\n  |\n}\n",
			wantTag: 7,
		},
		{
			name:    "skip_19000_to_19999",
			body:    "message M {\n  string edge = 18999;\n  |\n}\n",
			wantTag: 20000,
		},
		{
			name:    "skip_extensions_range",
			body:    "message M {\n  string a = 1;\n  extensions 2 to 5;\n  |\n}\n",
			wantTag: 6,
		},
		{
			name:    "after_oneof_tags",
			body:    "message M {\n  oneof kind {\n    string a = 1;\n    int32 b = 4;\n  }\n  |\n}\n",
			wantTag: 5,
		},
		{
			name:    "nested_message_independent",
			body:    "message Outer {\n  string a = 1;\n  string b = 10;\n  message Inner {\n    |\n  }\n}\n",
			wantTag: 1,
		},
		{
			name:    "exhausted_fallback",
			body:    "message M {\n  reserved 1 to max;\n  |\n}\n",
			wantTag: 1,
		},
		{
			name:    "cursor_above_existing_field",
			body:    "message M {\n  |\n  string existing = 1;\n}\n",
			wantTag: 2,
		},
		{
			name:    "cursor_above_reserved_range",
			body:    "message M {\n  |\n  reserved 1 to 5;\n}\n",
			wantTag: 6,
		},
		{
			name:    "cursor_above_extensions_range",
			body:    "message M {\n  |\n  extensions 1 to 5;\n}\n",
			wantTag: 6,
		},
		{
			name:    "cursor_above_oneof_block",
			body:    "message M {\n  |\n  oneof payload {\n    string a = 1;\n    string b = 2;\n  }\n}\n",
			wantTag: 3,
		},
		{
			name:           "cursor_after_unterminated_field_above_existing_field",
			body:           "message M {\n  string first = 1\n  |\n  string second = 2;\n}\n",
			wantTag:        3,
			allowSyntaxErr: true,
		},
	}
	for _, tc := range tagCases {
		t.Run(tc.name, func(t *testing.T) {
			src := "edition = \"2024\";\npackage acme.v1;\n" + tc.body
			txt, its := completeMarker(src)
			wantSuffix := " = ${4:" + strconv.Itoa(tc.wantTag) + "};"
			for _, label := range []string{"map", "oneof"} {
				it, ok := findCompletionItemByLabel(its, label)
				if !ok || it.InsertTextFormat != protocol.InsertTextFormatSnippet {
					t.Fatalf("%s: expected snippet %q, got %+v", tc.name, label, it)
				}
				if !strings.Contains(completionItemText(it), wantSuffix) {
					t.Errorf("%s: %s snippet = %q, want substring %q", tc.name, label, completionItemText(it), wantSuffix)
				}
				if !tc.allowSyntaxErr {
					expanded := applyCompletionTextEdit(t, txt, it, true)
					if tree := syntax.Parse([]byte(expanded), syntax.Options{File: "order.proto"}); len(tree.Diagnostics()) != 0 {
						t.Errorf("%s: expanded %s produced syntax errors %v:\n%s", tc.name, label, tree.Diagnostics(), expanded)
					}
				}
			}
			for _, forbidden := range []string{"rpc", "service", "edition"} {
				if _, bad := findCompletionItemByLabel(its, forbidden); bad {
					t.Errorf("%s: message body must not suggest %q", tc.name, forbidden)
				}
			}
		})
	}

	// 7. Trailing backslash on an unclosed string does not swallow newline into next line.
	_, items = completeMarker("edition = \"2024\";\noption (x) = \"unclosed\\\nmes|\n")
	if msgIt, ok := findCompletionItemByLabel(items, "message"); !ok || msgIt.InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Errorf("trailing backslash before newline must not swallow next line as string, got ok=%v it=%+v", ok, msgIt)
	}

	// 8. Negative scopes: inside oneof, enum, extend, comments, strings, and lines with trailing code.
	for _, neg := range []struct {
		name string
		src  string
	}{
		{"inside_oneof", "edition = \"2024\";\nmessage M {\n  oneof k {\n    |\n  }\n}\n"},
		{"inside_enum", "edition = \"2024\";\nenum E {\n  E_UNSPECIFIED = 0;\n  |\n}\n"},
		{"inside_extend", "edition = \"2024\";\nextend Foo {\n  |\n}\n"},
		{"line_comment", "edition = \"2024\";\n// message |\n"},
		{"block_comment", "edition = \"2024\";\n/* service | */\n"},
		{"unclosed_block_comment", "edition = \"2024\";\n/* message |"},
		{"double_quoted_string", "edition = \"2024\";\noption (x) = \"message |\";\n"},
		{"escaped_quote_string", "edition = \"2024\";\noption (x) = \"a\\\" message |\";\n"},
		{"string_after_prev_line_unclosed_backslash", "edition = \"2024\";\noption (x) = \"unclosed\\\noption (y) = \"message |\"\n"},
		{"single_quoted_string", "edition = \"2024\";\noption (x) = 'message |';\n"},
		{"trailing_code_on_line", "edition = \"2024\";\nmes| Existing {}\n"},
		{"trailing_path_on_import_option", "edition = \"2024\";\nimport o| \"foo.proto\";\n"},
	} {
		t.Run("neg_"+neg.name, func(t *testing.T) {
			_, its := completeMarker(neg.src)
			assertNoSnippetItems(t, neg.name, its)
		})
	}
}

func TestLSPCELFunctionAndYAMLScaffoldSnippets(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mustWrite := func(rel, content string) uri.URI {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		return uri.File(p)
	}
	rulesURI := mustWrite("rules/acme.rules.yaml", "celEnv: 1\nrules: []\n")
	testURI := mustWrite("rules/acme.test.yaml", "cases: []\n")
	manURI := mustWrite("pb.yaml", "module: github.com/acme/demo\n")

	sess := startSession(t, lsp.Options{Getenv: func(string) string { return "" }})
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		Capabilities: completionClientCaps(boolOpt(true), 0, []protocol.InsertTextMode{protocol.InsertTextModeAdjustIndentation}),
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: fileURI(dir), Name: "ws"}}),
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_ = sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{})

	completeMarker := func(u uri.URI, srcWithCursor string) (string, protocol.CompletionItemSlice) {
		const marker = "<|>"
		idx := strings.Index(srcWithCursor, marker)
		if idx < 0 {
			t.Fatalf("missing %q in %q", marker, srcWithCursor)
		}
		text := srcWithCursor[:idx] + srcWithCursor[idx+len(marker):]
		_ = sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{URI: u, LanguageID: "yaml", Version: 1, Text: text},
		})
		m := protocol.NewMapper([]byte(text), protocol.PositionEncodingKindUTF16)
		res, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: u},
				Position:     m.OffsetPosition(idx),
			},
		})
		if err != nil {
			t.Fatalf("Completion(%s): %v", u, err)
		}
		_ = sess.peer.DidClose(sess.ctx, &protocol.DidCloseTextDocumentParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: u},
		})
		return text, res.(protocol.CompletionItemSlice)
	}

	// 1. celEnv: 1 built-in and local ruleset function snippets in `*.rules.yaml` and `pb.yaml`.
	rulesCEL := `celEnv: 1
functions:
  - name: noArg
    returns: bool
    cel: "true"
  - name: hasTag
    params:
      - name: s
        type: string
      - name: prefix
        type: string
    returns: bool
    cel: s.startsWith(prefix)
rules:
  - id: CHECK_ONE
    kind: lint
    target: message
    cel: |
      <|>
    message: bad
`
	_, celItems := completeMarker(rulesURI, rulesCEL)
	wantCEL := map[string]string{
		"comments":      "comments($1)",
		"case":          `case($1, "${2|pascal,camel,snake,upper-snake|}")`,
		"packageCycles": "packageCycles(${1:files})",
		"matches":       `matches("${1:regex}")`,
		"noArg":         "noArg()$0",
		"hasTag":        "hasTag(${1:s}, ${2:prefix})$0",
	}
	for label, want := range wantCEL {
		it, ok := findCompletionItemByLabel(celItems, label)
		if !ok {
			t.Fatalf("missing CEL function %q", label)
		}
		if it.InsertTextFormat != protocol.InsertTextFormatSnippet {
			t.Errorf("CEL function %q InsertTextFormat = %v, want Snippet", label, it.InsertTextFormat)
		}
		if got := completionItemText(it); got != want {
			t.Errorf("CEL function %q snippet = %q, want %q", label, got, want)
		}
	}

	// Generate override inline CEL in pb.yaml also gets CEL call snippets (both plain and YAML-quoted).
	_, genCEL := completeMarker(manURI, "module: github.com/acme/demo\ngenerate:\n  overrides:\n    - files:\n        - \"**/*.proto\"\n      option: go_package\n      cel: di<|>\n")
	if it, ok := findCompletionItemByLabel(genCEL, "dir"); !ok || it.InsertTextFormat != protocol.InsertTextFormatSnippet || completionItemText(it) != "dir($1)" {
		t.Errorf("expected dir($1) snippet in pb.yaml generate CEL, got ok=%v it=%+v", ok, it)
	}
	_, genQuotedCEL := completeMarker(manURI, "module: github.com/acme/demo\ngenerate:\n  overrides:\n    - files:\n        - \"**/*.proto\"\n      option: go_package\n      cel: \"file.package != '' ? optional.of('x/' + di<|>\"\n")
	if it, ok := findCompletionItemByLabel(genQuotedCEL, "dir"); !ok || it.InsertTextFormat != protocol.InsertTextFormatSnippet || completionItemText(it) != "dir($1)" {
		t.Errorf("expected dir($1) snippet in YAML double-quoted pb.yaml CEL, got ok=%v it=%+v", ok, it)
	}

	// Positive CEL quoting, raw string, triple-quote, comment-line-above, and draft-buffer helper extraction.
	for _, pos := range []struct {
		name      string
		src       string
		wantLabel string
		wantText  string
	}{
		{
			name:      "yaml_double_quoted_inline_cel",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: \"!core.stablePackage(file.package) || comm<|>\"\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "yaml_double_quoted_inline_cel_matches_uses_single_quotes",
			src:       "celEnv: 1\nrules:\n  - id: A\n    kind: lint\n    target: file\n    severity: error\n    cel: \"file.name.mat<|>\"\n    message: bad\n",
			wantLabel: "matches",
			wantText:  "matches('${1:regex}')",
		},
		{
			name:      "yaml_double_quoted_inline_cel_case_uses_single_quotes",
			src:       "celEnv: 1\nrules:\n  - id: A\n    kind: lint\n    target: message\n    severity: error\n    cel: \"message.name == ca<|>\"\n    message: bad\n",
			wantLabel: "case",
			wantText:  "case($1, '${2|pascal,camel,snake,upper-snake|}')",
		},
		{
			name:      "yaml_single_quoted_inline_cel_matches_uses_double_quotes",
			src:       "celEnv: 1\nrules:\n  - id: A\n    kind: lint\n    target: file\n    severity: error\n    cel: 'file.name.mat<|>'\n    message: bad\n",
			wantLabel: "matches",
			wantText:  `matches("${1:regex}")`,
		},
		{
			name:      "yaml_double_quoted_with_escaped_cel_string",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: \"file.name == \\\"foo\\\" && comm<|>\"\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "yaml_single_quoted_inline_cel",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: 'a == ''x'' || comm<|>'\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "cel_raw_string_trailing_backslash",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      file.name.matches(r\"foo\\\") && comm<|>\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "cel_raw_bytes_single_quoted_trailing_backslash",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      rb'foo\\' && comm<|>\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "cel_after_closed_triple_quoted_string",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      \"\"\"hello\"\"\" && comm<|>\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "cel_after_closed_raw_triple_quoted_string",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      r\"\"\"foo\\\"\"\" && comm<|>\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "cel_after_previous_line_comment",
			src:       "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      // note\n      comm<|>\n",
			wantLabel: "comments",
			wantText:  "comments($1)",
		},
		{
			name:      "local_helper_with_empty_draft_inline_cel_and_empty_message",
			src:       "celEnv: 1\nfunctions:\n  - name: helperOk\n    params:\n      - name: s\n        type: string\n    returns: bool\n    cel: \"true\"\nrules:\n  - id: A\n    cel: <|>\n    message:\n",
			wantLabel: "helperOk",
			wantText:  "helperOk(${1:s})$0",
		},
		{
			name:      "local_helper_with_unclosed_quote_on_cursor_line",
			src:       "celEnv: 1\nfunctions:\n  - name: helperOk\n    params:\n      - name: s\n        type: string\n    returns: bool\n    cel: \"true\"\nrules:\n  - id: A\n    cel: \"helper<|>\n    message:\n",
			wantLabel: "helperOk",
			wantText:  "helperOk(${1:s})$0",
		},
	} {
		t.Run("cel_pos_"+pos.name, func(t *testing.T) {
			_, its := completeMarker(rulesURI, pos.src)
			it, ok := findCompletionItemByLabel(its, pos.wantLabel)
			if !ok || it.InsertTextFormat != protocol.InsertTextFormatSnippet || completionItemText(it) != pos.wantText {
				t.Errorf("%s: got ok=%v fmt=%v text=%q, want snippet %q", pos.name, ok, it.InsertTextFormat, completionItemText(it), pos.wantText)
			}
		})
	}

	// End-to-end YAML validity check: inserting `matches` and `case` inside double-quoted
	// inline `cel:` / `replacement_cel:` in `*.rules.yaml` and `pb.yaml` must remain valid YAML.
	for _, qc := range []struct {
		name     string
		docURI   uri.URI
		src      string
		prefix   string
		label    string
		validate func(t *testing.T, s string)
	}{
		{
			name:     "rules_double_quoted_matches",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n  - id: A\n    kind: lint\n    target: file\n    severity: error\n    cel: \"file.name.mat<|>\"\n    message: bad\n",
			prefix:   "mat",
			label:    "matches",
			validate: func(t *testing.T, s string) {
				if _, err := config.ParseRuleFile([]byte(s)); err != nil {
					t.Errorf("ParseRuleFile failed after inserting double-quoted matches: %v\n%s", err, s)
				}
			},
		},
		{
			name:     "rules_double_quoted_replacement_cel_case",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n  - id: A\n    kind: lint\n    target: message\n    severity: error\n    cel: \"true\"\n    message: bad\n    fix:\n      replacement_cel: \"ca<|>\"\n",
			prefix:   "ca",
			label:    "case",
			validate: func(t *testing.T, s string) {
				if _, err := config.ParseRuleFile([]byte(s)); err != nil {
					t.Errorf("ParseRuleFile failed after inserting double-quoted case: %v\n%s", err, s)
				}
			},
		},
		{
			name:     "manifest_double_quoted_matches",
			docURI:   manURI,
			src:      "module: github.com/acme/demo\ngenerate:\n  overrides:\n    - files:\n        - \"**/*.proto\"\n      option: go_package\n      cel: \"file.name.mat<|>\"\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen/go\n",
			prefix:   "mat",
			label:    "matches",
			validate: func(t *testing.T, s string) {
				if _, err := config.ParseManifest([]byte(s)); err != nil {
					t.Errorf("ParseManifest failed after inserting double-quoted matches: %v\n%s", err, s)
				}
			},
		},
	} {
		t.Run("cel_quote_parse_"+qc.name, func(t *testing.T) {
			txt, its := completeMarker(qc.docURI, qc.src)
			it, ok := findCompletionItemByLabel(its, qc.label)
			if !ok || it.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Fatalf("%s: expected snippet %q, got ok=%v it=%+v", qc.name, qc.label, ok, it)
			}
			idx := strings.Index(qc.src, "<|>")
			start := idx - len(qc.prefix)
			expanded := txt[:start] + expandSnippetDefaults(t, completionItemText(it)) + txt[idx:]
			qc.validate(t, expanded)
		})
	}

	// Malformed draft function names (containing snippet metacharacters or spaces) are skipped.
	_, badFnItems := completeMarker(rulesURI, "celEnv: 1\nfunctions:\n  - name: \"$1\"\n    returns: bool\n    cel: \"true\"\n  - name: \"bad}name\"\n    returns: bool\n    cel: \"true\"\nrules:\n  - id: A\n    cel: |\n      <|>\n")
	for _, bad := range []string{"$1", "bad}name"} {
		if _, found := findCompletionItemByLabel(badFnItems, bad); found {
			t.Errorf("invalid draft function name %q must not be emitted in CEL completions", bad)
		}
	}

	// Negative CEL controls: existing `(`, CEL comment, single/triple/raw strings, YAML-quoted inner strings,
	// post-scalar YAML tail, and plain YAML `#` comments -> NO snippet call parens.
	for _, neg := range []struct {
		name string
		src  string
	}{
		{"before_open_paren", "celEnv: 1\nrules:\n  - id: A\n    cel: comm<|>(file)\n"},
		{"mid_word_before_open_paren", "celEnv: 1\nrules:\n  - id: A\n    cel: co<|>mments(file)\n"},
		{"cel_line_comment", "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      // comm<|>\n"},
		{"cel_string_literal", "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      \"comm<|>\n"},
		{"yaml_double_quoted_inside_cel_string", "celEnv: 1\nrules:\n  - id: A\n    cel: \"file.name == \\\"comm<|>\"\n"},
		{"yaml_single_quoted_inside_cel_string", "celEnv: 1\nrules:\n  - id: A\n    cel: 'a == ''comm<|>'\n"},
		{"yaml_double_quoted_after_closing_quote", "celEnv: 1\nrules:\n  - id: A\n    cel: \"foo\" # comm<|>\n"},
		{"yaml_double_quoted_trailing_backslash", "celEnv: 1\nrules:\n  - id: A\n    cel: \"a == \\<|>\"\n"},
		{"yaml_single_quoted_after_closing_quote", "celEnv: 1\nrules:\n  - id: A\n    cel: 'foo' # comm<|>\n"},
		{"yaml_plain_inline_comment", "celEnv: 1\nrules:\n  - id: A\n    cel: foo # comm<|>\n"},
		{"cel_raw_string_then_open_string", "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      r\"\\\" + \"comm<|>\"\n"},
		{"cel_triple_quoted_inline", "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      \"\"\"hello \"comm<|>\"\"\"\n"},
		{"cel_triple_quoted_multiline", "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      \"\"\"\n      comm<|>\n      \"\"\"\n"},
		{"cel_triple_quoted_line_starting_with_cel_key", "celEnv: 1\nrules:\n  - id: A\n    cel: |\n      \"\"\"\n      cel: comm<|>\n      \"\"\"\n"},
	} {
		t.Run("cel_neg_"+neg.name, func(t *testing.T) {
			_, its := completeMarker(rulesURI, neg.src)
			assertNoSnippetItems(t, neg.name, its)
		})
	}

	// 2. End-to-end YAML scaffold matrix: every scaffold across indented, `- `, `- prefix`,
	// indentless `- `, bare `-\n  `, and sibling-after-item positions parses cleanly with strict config parsers!
	type scaffoldCase struct {
		name     string
		docURI   uri.URI
		src      string
		labels   []string
		validate func(t *testing.T, expanded string)
	}
	validateRules := func(t *testing.T, s string) {
		t.Helper()
		if _, err := config.ParseRuleFile([]byte(s)); err != nil {
			t.Errorf("ParseRuleFile failed: %v\n%s", err, s)
		}
	}
	validateTests := func(t *testing.T, s string) {
		t.Helper()
		if _, err := config.ParseTestSuite([]byte(s)); err != nil {
			t.Errorf("ParseTestSuite failed: %v\n%s", err, s)
		}
	}
	validateManifest := func(t *testing.T, s string) {
		t.Helper()
		if _, err := config.ParseManifest([]byte(s)); err != nil {
			t.Errorf("ParseManifest failed: %v\n%s", err, s)
		}
	}

	scaffoldCases := []scaffoldCase{
		{
			name:     "rules_indented_empty",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n  <|>\n",
			labels:   []string{"rule (lint)", "rule (breaking)"},
			validate: validateRules,
		},
		{
			name:     "rules_after_dash",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n  - <|>\n",
			labels:   []string{"rule (lint)", "rule (breaking)"},
			validate: validateRules,
		},
		{
			name:     "rules_after_dash_prefix",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n  - br<|>\n",
			labels:   []string{"rule (breaking)"},
			validate: validateRules,
		},
		{
			name:     "rules_indentless_dash",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n- <|>\n",
			labels:   []string{"rule (lint)", "rule (breaking)"},
			validate: validateRules,
		},
		{
			name:     "rules_under_bare_dash_with_comment",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n  - # new rule\n    <|>\n",
			labels:   []string{"rule (lint)"},
			validate: validateRules,
		},
		{
			name:     "rules_under_indentless_bare_dash",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n-\n  <|>\n",
			labels:   []string{"rule (lint)"},
			validate: validateRules,
		},
		{
			name:     "rules_sibling_after_block_cel",
			docURI:   rulesURI,
			src:      "celEnv: 1\nrules:\n  - id: FIRST\n    kind: lint\n    target: file\n    severity: error\n    cel: |\n      true\n    message: ok\n  <|>\n",
			labels:   []string{"rule (lint)", "rule (breaking)"},
			validate: validateRules,
		},
		{
			name:     "functions_after_dash",
			docURI:   rulesURI,
			src:      "celEnv: 1\nfunctions:\n  - <|>\nrules:\n  - id: R\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
			labels:   []string{"function"},
			validate: validateRules,
		},
		{
			name:     "functions_indented_empty",
			docURI:   rulesURI,
			src:      "celEnv: 1\nfunctions:\n  <|>\nrules:\n  - id: R\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
			labels:   []string{"function"},
			validate: validateRules,
		},
		{
			name:     "test_cases_after_dash",
			docURI:   testURI,
			src:      "cases:\n  - <|>\n",
			labels:   []string{"case (lint)", "case (breaking)"},
			validate: validateTests,
		},
		{
			name:     "test_cases_indented_empty",
			docURI:   testURI,
			src:      "cases:\n  <|>\n",
			labels:   []string{"case (lint)", "case (breaking)"},
			validate: validateTests,
		},
		{
			name:     "manifest_plugins_after_dash",
			docURI:   manURI,
			src:      "module: github.com/acme/demo\ntrust:\n  allow_local: true\ngenerate:\n  plugins:\n    - <|>\n",
			labels:   []string{"plugin (OCI)", "plugin (local)"},
			validate: validateManifest,
		},
		{
			name:     "manifest_job_plugins_indented",
			docURI:   manURI,
			src:      "module: github.com/acme/demo\ntrust:\n  allow_local: true\ngenerate:\n  jobs:\n    go:\n      plugins:\n        <|>\n",
			labels:   []string{"plugin (OCI)", "plugin (local)"},
			validate: validateManifest,
		},
		{
			name:     "manifest_overrides_after_dash",
			docURI:   manURI,
			src:      "module: github.com/acme/demo\ngenerate:\n  overrides:\n    - <|>\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen/go\n",
			labels:   []string{"override (value)", "override (cel)", "override (preserve)"},
			validate: validateManifest,
		},
		{
			name:     "manifest_job_overrides_indented",
			docURI:   manURI,
			src:      "module: github.com/acme/demo\ngenerate:\n  jobs:\n    go:\n      overrides:\n        <|>\n      plugins:\n        - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n          out: gen/go\n",
			labels:   []string{"override (value)", "override (cel)", "override (preserve)"},
			validate: validateManifest,
		},
		{
			name:     "manifest_lint_ignore_after_dash",
			docURI:   manURI,
			src:      "module: github.com/acme/demo\nlint:\n  ignore:\n    - <|>\n",
			labels:   []string{"ignore"},
			validate: validateManifest,
		},
		{
			name:     "manifest_breaking_ignore_sibling_after_scalar",
			docURI:   manURI,
			src:      "module: github.com/acme/demo\nbreaking:\n  ignore:\n    - legacy/**\n    <|>\n",
			labels:   []string{"ignore"},
			validate: validateManifest,
		},
	}

	for _, sc := range scaffoldCases {
		t.Run(sc.name, func(t *testing.T) {
			txt, its := completeMarker(sc.docURI, sc.src)
			for _, label := range sc.labels {
				it, ok := findCompletionItemByLabel(its, label)
				if !ok {
					t.Fatalf("%s: missing scaffold %q", sc.name, label)
				}
				if it.Kind != protocol.CompletionItemKindSnippet || it.InsertTextFormat != protocol.InsertTextFormatSnippet {
					t.Errorf("%s: %q not a snippet (kind=%v fmt=%v)", sc.name, label, it.Kind, it.InsertTextFormat)
				}
				expanded := applyCompletionTextEdit(t, txt, it, true)
				sc.validate(t, expanded)
			}
		})
	}

	// 3. Negative YAML scaffold controls: NEVER emit sequence scaffolds inside existing mapping items,
	// under non-empty keys, on lines with trailing text, tabs, comments, or nested sub-blocks.
	negYAML := []struct {
		name   string
		docURI uri.URI
		src    string
	}{
		{"inside_existing_rule_mapping", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    <|>\n"},
		{"inside_existing_rule_after_key", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    kind: lint\n    <|>\n"},
		{"dash_inside_existing_rule_mapping", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    kind: lint\n    - <|>\n"},
		{"under_nonempty_rules_list", rulesURI, "celEnv: 1\nrules: []\n  <|>\n"},
		{"dash_under_nonempty_rules_list", rulesURI, "celEnv: 1\nrules: []\n  - <|>\n"},
		{"bare_dash_under_nonempty_rules_list", rulesURI, "celEnv: 1\nrules: []\n  -\n    <|>\n"},
		{"nested_bare_dash_under_rules", rulesURI, "celEnv: 1\nrules:\n  -\n    -\n      <|>\n"},
		{"bare_dash_under_scalar_ignore_item", manURI, "module: github.com/acme/demo\nlint:\n  ignore:\n    - legacy/**\n      -\n        <|>\n"},
		{"under_indented_after_existing_rule", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    kind: lint\n <|>\n"},
		{"under_indented_dash_after_existing_rule", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    kind: lint\n- <|>\n"},
		{"under_indented_partial_dash_after_existing_rule", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    kind: lint\n - <|>\n"},
		{"under_indented_inside_populated_bare_dash", rulesURI, "celEnv: 1\nrules:\n  -\n      id: FOO\n    <|>\n"},
		{"mixed_indent_dash_sibling_under_rules", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n- id: BAD\n- <|>\n"},
		{"under_indented_after_existing_ignore", manURI, "module: github.com/acme/demo\nlint:\n  ignore:\n    - legacy/**\n   <|>\n"},
		{"trailing_text_on_line", rulesURI, "celEnv: 1\nrules:\n  - <|>id: FOO\n"},
		{"tab_indent", rulesURI, "celEnv: 1\nrules:\n\t<|>\n"},
		{"tab_after_dash", rulesURI, "celEnv: 1\nrules:\n  -\t<|>\n"},
		{"comment_line", rulesURI, "celEnv: 1\nrules:\n  # <|>\n"},
		{"space_in_prefix", rulesURI, "celEnv: 1\nrules:\n  - foo bar<|>\n"},
		{"inside_rule_fix_submap", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    fix:\n      <|>\n"},
		{"indentless_rule_tags_child_seq", rulesURI, "celEnv: 1\nrules:\n  - id: FOO\n    tags:\n    - STYLE\n    <|>\n"},
		{"indentless_function_params_child_seq", rulesURI, "celEnv: 1\nfunctions:\n  - name: f\n    params:\n    - name: x\n      type: string\n    <|>\n"},
		{"inside_test_case_want", testURI, "cases:\n  - name: a\n    want:\n      - <|>\n"},
		{"indentless_test_case_want_child_seq", testURI, "cases:\n  - name: a\n    want:\n    - rule: R\n    <|>\n"},
		{"inside_test_case_files_block", testURI, "cases:\n  - name: a\n    files:\n      a/v1/a.proto: |\n        <|>\n"},
		{"inside_existing_plugin_mapping", manURI, "module: github.com/acme/demo\ngenerate:\n  plugins:\n    - ref: x:v1\n      <|>\n"},
		{"indentless_plugin_opt_child_seq", manURI, "module: github.com/acme/demo\ngenerate:\n  plugins:\n    - ref: x:v1\n      opt:\n      - paths=source_relative\n      <|>\n"},
		{"indentless_override_files_child_seq", manURI, "module: github.com/acme/demo\ngenerate:\n  overrides:\n    - files:\n      - \"**/*.proto\"\n      <|>\n"},
		{"indentless_ignore_paths_child_seq", manURI, "module: github.com/acme/demo\nlint:\n  ignore:\n    - paths:\n      - legacy/**\n      <|>\n"},
		{"inside_scalar_ignore_child", manURI, "module: github.com/acme/demo\nlint:\n  ignore:\n    - legacy/**\n      <|>\n"},
	}
	for _, neg := range negYAML {
		t.Run("yaml_neg_"+neg.name, func(t *testing.T) {
			_, its := completeMarker(neg.docURI, neg.src)
			assertNoSnippetItems(t, neg.name, its)
		})
	}
}
