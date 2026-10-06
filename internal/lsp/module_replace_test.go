package lsp

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
)

func TestModuleReplacementSiblingNavigationAndOverlay(t *testing.T) {
	files := map[string]string{
		"ws/pb.yaml":                "module: example.com/weather\ndeps:\n  example.com/common: v1.4.0\nreplace:\n  example.com/common: ../common\n",
		"ws/api.proto":              "syntax = \"proto3\";\nimport \"common/types.proto\";\nmessage API { common.C value = 1; }\n",
		"common/pb.yaml":            "module: example.com/common\n",
		"common/common/types.proto": "syntax = \"proto3\";\npackage common;\nmessage C { string value = 1; }\n",
	}
	fx := newFixture(t, files)
	fx.start(t)
	fx.initialize(t, protocol.ClientCapabilities{})
	fx.open(t, "ws/api.proto", 1, files["ws/api.proto"])
	fx.until(t, "API navigation context", func() bool { return fx.srv.index != nil && fx.srv.standing[fx.uri("ws/api.proto")] })
	answer, err := fx.server.Definition(context.Background(), &protocol.DefinitionParams{TextDocumentPositionParams: protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: fx.uri("ws/api.proto")},
		Position:     fx.token(t, "ws/api.proto", "common.C", 0),
	}})
	if err != nil {
		t.Fatal(err)
	}
	loc, ok := answer.(*protocol.Location)
	if !ok || loc.URI != fx.uri("common/common/types.proto") {
		t.Fatalf("definition did not use sibling source: %#v", answer)
	}
	fx.open(t, "common/common/types.proto", 1, files["common/common/types.proto"])
	fx.until(t, "sibling dependency in the build", func() bool { return fx.srv.standing[fx.uri("common/common/types.proto")] })
	edits, err := fx.server.Formatting(context.Background(), &protocol.DocumentFormattingParams{TextDocument: protocol.TextDocumentIdentifier{URI: fx.uri("common/common/types.proto")}})
	if err != nil || len(edits) != 0 {
		t.Fatalf("replacement acquired edit ownership: %v %v", edits, err)
	}
	broken := strings.Replace(files["common/common/types.proto"], "string value", "Missing value", 1)
	fx.change(t, "common/common/types.proto", 2, broken)
	p := fx.publishes(t, "common/common/types.proto")[fx.uri("common/common/types.proto")]
	if len(p.Diagnostics) == 0 || p.Diagnostics[0].Code != protocol.String("compile") {
		t.Fatalf("sibling overlay was not compiled: %s", render(p))
	}
	if string(fx.text(t, "common/common/types.proto")) != files["common/common/types.proto"] {
		t.Fatal("editor overlay wrote dependency source")
	}
}

func TestAncestorReplacementKeepsOwnedEditorFiles(t *testing.T) {
	for _, used := range []bool{false, true} {
		t.Run(fmt.Sprintf("used=%v", used), func(t *testing.T) {
			api := "syntax = \"proto3\"; message API { string value=1; }"
			deps := ""
			if used {
				api = "syntax = \"proto3\"; import \"common.proto\"; message API { Common value=1; }"
				deps = "deps:\n  example.com/common: v1.4.0\n"
			}
			fx := newFixture(t, map[string]string{
				"pb.yaml":      "module: example.com/common\n",
				"common.proto": "syntax = \"proto3\"; message Common {}",
				"ws/pb.yaml":   "module: example.com/weather\n",
				"ws/api.proto": api,
			})
			absolute := filepath.ToSlash(fx.root)
			if err := util.WriteFile(fx.ws, "ws/pb.yaml", []byte(fmt.Sprintf("module: example.com/weather\n%sreplace:\n  example.com/common: %q\n", deps, absolute)), 0o644); err != nil {
				t.Fatal(err)
			}
			fx.start(t)
			fx.srv.deps.OpenTree = func(string) billy.Filesystem { return fx.ws }
			fx.initialize(t, protocol.ClientCapabilities{})
			fx.open(t, "ws/api.proto", 1, api)
			fx.until(t, "owned API under ancestor replacement", func() bool { return fx.srv.index != nil && fx.srv.standing[fx.uri("ws/api.proto")] })
			edits, err := fx.server.Formatting(context.Background(), &protocol.DocumentFormattingParams{TextDocument: protocol.TextDocumentIdentifier{URI: fx.uri("ws/api.proto")}})
			if err != nil || len(edits) == 0 {
				t.Fatalf("ancestor replacement removed own edit authority: %v %v", edits, err)
			}
			fx.change(t, "ws/api.proto", 2, "syntax = \"proto3\"; message API { Missing value = 1; }")
			p := fx.publishes(t, "ws/api.proto")[fx.uri("ws/api.proto")]
			if len(p.Diagnostics) == 0 || p.Diagnostics[0].Code != protocol.String("compile") {
				t.Fatalf("own overlay was lost to ancestor context: %s", render(p))
			}
		})
	}
}

func TestUnusedReplacementCannotChooseEditorNamespace(t *testing.T) {
	fx := newFixture(t, map[string]string{
		"ws/pb.yaml":          "module: example.com/weather\n",
		"ws/api.proto":        "syntax = \"proto3\"; import \"common.proto\"; message API { Common value = 1; }",
		"common/pb.yaml":      "module: example.com/common\n",
		"common/common.proto": "syntax = \"proto3\"; message Common {}",
	})
	absolute := filepath.ToSlash(filepath.Join(fx.root, "common"))
	if err := util.WriteFile(fx.ws, "ws/pb.yaml", []byte(fmt.Sprintf("module: example.com/weather\ndeps:\n  example.com/b: v1.0.0\nreplace:\n  example.com/a: %q\n  example.com/b: ../common\n", absolute)), 0o644); err != nil {
		t.Fatal(err)
	}
	source, err := fx.ws.Chroot("common")
	if err != nil {
		t.Fatal(err)
	}
	fx.start(t)
	fx.srv.deps.OpenTree = func(string) billy.Filesystem { return source }
	fx.initialize(t, protocol.ClientCapabilities{})
	fx.open(t, "common/common.proto", 1, "syntax = \"proto3\"; message Common { Missing value = 1; }")
	p := fx.publishes(t, "common/common.proto")[fx.uri("common/common.proto")]
	if len(p.Diagnostics) == 0 || p.Diagnostics[0].Code != protocol.String("compile") {
		t.Fatalf("unused directive displaced selected source identity: %s", render(p))
	}
}

func TestAbsoluteReplacementOutsideEditorTree(t *testing.T) {
	for _, volumeRoot := range []bool{false, true} {
		t.Run(fmt.Sprintf("volume-root=%v", volumeRoot), func(t *testing.T) { absoluteReplacementOutsideTree(t, volumeRoot) })
	}
}

func absoluteReplacementOutsideTree(t *testing.T, volumeRoot bool) {
	t.Helper()
	fx := newFixture(t, map[string]string{
		"ws/pb.yaml":   "module: example.com/weather\n",
		"ws/api.proto": "syntax = \"proto3\";\nimport \"common.proto\";\nmessage API { Common value = 1; }\n",
	})
	absolute := filepath.ToSlash(filepath.Join(filepath.Dir(fx.root), "external-common"))
	if runtime.GOOS == "windows" {
		absolute = "Z:/external-common"
		if strings.EqualFold(filepath.VolumeName(fx.root), "Z:") {
			absolute = "Y:/external-common"
		}
	}
	if volumeRoot {
		absolute = filepath.ToSlash(filepath.VolumeName(filepath.FromSlash(absolute)) + string(filepath.Separator))
	}
	if err := util.WriteFile(fx.ws, "ws/pb.yaml", []byte(fmt.Sprintf("module: example.com/weather\ndeps:\n  example.com/common: v1.4.0\nreplace:\n  example.com/common: %q\n", absolute)), 0o644); err != nil {
		t.Fatal(err)
	}
	source := memfs.New()
	common := "syntax = \"proto3\";\nmessage Target {}\nmessage Common { Target value = 1; }\n"
	for name, text := range map[string]string{"pb.yaml": "module: example.com/common\n", "common.proto": common} {
		if err := util.WriteFile(source, name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fx.start(t)
	fx.srv.deps.OpenTree = func(dir string) billy.Filesystem {
		if filepath.ToSlash(dir) != absolute {
			t.Fatalf("absolute directory rebased: %q", dir)
		}
		return source
	}
	fx.initialize(t, protocol.ClientCapabilities{})
	fx.open(t, "ws/api.proto", 1, string(fx.text(t, "ws/api.proto")))
	fx.until(t, "absolute-source navigation", func() bool { return fx.srv.index != nil && fx.srv.standing[fx.uri("ws/api.proto")] })
	u := uri.File(filepath.Join(filepath.FromSlash(absolute), "common.proto"))
	answer, err := fx.server.Definition(context.Background(), &protocol.DefinitionParams{TextDocumentPositionParams: protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: fx.uri("ws/api.proto")}, Position: fx.token(t, "ws/api.proto", "Common value", 0),
	}})
	loc, ok := answer.(*protocol.Location)
	if err != nil || !ok || loc.URI != u {
		t.Fatalf("absolute definition: %#v %v, want %s", answer, err, u)
	}
	if err := fx.server.DidOpen(context.Background(), &protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: u, LanguageID: "proto", Version: 1, Text: common,
	}}); err != nil {
		t.Fatal(err)
	}
	fx.until(t, "valid absolute dependency document", func() bool { return fx.srv.standing[u] })
	offset := strings.Index(common, "Target value")
	position := protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: u}, Position: rangeAt([]byte(common), offset, offset, utf16).Start}
	definition, err := fx.server.Definition(context.Background(), &protocol.DefinitionParams{TextDocumentPositionParams: position})
	decl, ok := definition.(*protocol.Location)
	if err != nil || !ok || decl.URI != u || decl.Range.Start.Line != 1 {
		t.Fatalf("definition from absolute dependency: %#v %v", definition, err)
	}
	if hover, err := fx.server.Hover(context.Background(), &protocol.HoverParams{TextDocumentPositionParams: position}); err != nil || hover == nil {
		t.Fatalf("hover from absolute dependency: %v %v", hover, err)
	}
	refs, err := fx.server.References(context.Background(), &protocol.ReferenceParams{TextDocumentPositionParams: position, Context: protocol.ReferenceContext{IncludeDeclaration: true}})
	if err != nil || len(refs) != 2 || refs[0].URI != u || refs[1].URI != u {
		t.Fatalf("references from absolute dependency: %v %v", refs, err)
	}
	if err := fx.server.DidChange(context.Background(), &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: u}, Version: 2},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: strings.Replace(common, "Target value", "Missing value", 1)}},
	}); err != nil {
		t.Fatal(err)
	}
	p := fx.publishFor(t, "absolute source overlay", func(p *protocol.PublishDiagnosticsParams) bool { return p.URI == u })
	if len(p.Diagnostics) == 0 || p.Diagnostics[0].Code != protocol.String("compile") {
		t.Fatalf("absolute source not included in overlay: %s", render(p))
	}
	if edits, err := fx.server.Formatting(context.Background(), &protocol.DocumentFormattingParams{TextDocument: protocol.TextDocumentIdentifier{URI: u}}); err != nil || len(edits) != 0 {
		t.Fatalf("absolute dependency acquired edit ownership: %v %v", edits, err)
	}
}
