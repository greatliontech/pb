package lsp_test

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/lsp"
	"github.com/greatliontech/pb/internal/pbtest"
)

func TestLSPSessionStateMachineRapid(t *testing.T) {
	sharedTR, err := fetch.EmbeddedTrustedRoot()
	if err != nil {
		t.Fatal(err)
	}
	rapid.MakeCheck(func(rt *rapid.T) {
		sb := pbtest.NewSandbox(rt)

		// Seed cached read-only external dependency (`github.com/ext/shared@v1.0.0`).
		extPin := pbtest.StoreCachedModule(rt, sb.Cache, pbtest.ModuleSpec{
			Path:    "github.com/ext/shared",
			Version: "v1.0.0",
			Files: map[string]string{
				"shared/v1/tag.proto": "syntax = \"proto3\";\npackage shared.v1;\n\nmessage SharedTag {\n  string label = 1;\n}\n",
			},
		})

		// Seed 2-member `pb.work` workspace with multibyte UTF-8/UTF-16/UTF-32 comments!
		entityName := "EntityAlpha"
		idDiskContent := func(sym string) string {
			return fmt.Sprintf("edition = \"2023\";\npackage common.v1;\n\n/* αβγ 🚀 日本語 */ message %s {\n  string value = 1;\n}\n", sym)
		}
		svcValidContent := func(sym string, extraField int) string {
			extra := ""
			if extraField > 0 {
				extra = fmt.Sprintf("  int32 seq_%d = %d;\n", extraField, 10+extraField)
			}
			return fmt.Sprintf("edition = \"2023\";\npackage api.v1;\n\nimport \"common/v1/id.proto\";\nimport \"google/protobuf/timestamp.proto\";\nimport \"shared/v1/tag.proto\";\n\nmessage FetchRequest {\n  /* 🚀 UTF-16 offset probe */ common.v1.%s id = 1;\n  shared.v1.SharedTag tag = 2;\n  google.protobuf.Timestamp at = 3;\n%s}\n\nservice FetchService {\n  rpc Fetch(FetchRequest) returns (FetchRequest);\n}\n",
				sym, extra)
		}

		sb.WriteWork(rt, ".", &config.WorkFile{Use: []string{"common", "api"}})
		sb.WriteManifest(rt, "common", &config.Manifest{Module: "github.com/acme/common", Root: "."})
		sb.WriteManifest(rt, "api", &config.Manifest{
			Module: "github.com/acme/api",
			Root:   ".",
			Deps:   map[string]string{"github.com/ext/shared": "v1.0.0"},
		})
		pbtest.WriteLockFile(rt, sb.Path(config.LockFileName), extPin)
		sb.WriteFiles(rt, map[string]string{
			"common/common/v1/id.proto": idDiskContent(entityName),
			"api/api/v1/svc.proto":      svcValidContent(entityName, 0),
		})

		idPath := sb.Path("common/common/v1/id.proto")
		svcPath := sb.Path("api/api/v1/svc.proto")
		idURI := fileURI(idPath)
		svcURI := fileURI(svcPath)

		// Randomly negotiate UTF-8, UTF-16, or UTF-32 position encoding for this entire session!
		chosenEnc := rapid.SampledFrom([]protocol.PositionEncodingKind{
			protocol.PositionEncodingKindUTF8,
			protocol.PositionEncodingKindUTF16,
			protocol.PositionEncodingKindUTF32,
		}).Draw(rt, "encoding")

		sess := startSession(rt, lsp.Options{Cache: sb.Cache, CacheDir: sb.CacheDir, TrustedRoot: sharedTR})
		initRes, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
			WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
				WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{
					{URI: fileURI(sb.WorkDir), Name: "ws"},
				}),
			},
			Capabilities: protocol.ClientCapabilities{
				General: &protocol.GeneralClientCapabilities{
					PositionEncodings: []protocol.PositionEncodingKind{chosenEnc},
				},
			},
		})
		if err != nil {
			rt.Fatalf("Initialize(%s): %v", chosenEnc, err)
		}
		if initRes.Capabilities.PositionEncoding != chosenEnc {
			rt.Fatalf("negotiated encoding = %q, want %q", initRes.Capabilities.PositionEncoding, chosenEnc)
		}
		if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
			rt.Fatalf("Initialized: %v", err)
		}
		sess.waitEval(rt)

		// Shadow state for svc.proto open buffer
		svcOpen := false
		svcBroken := false
		svcVersion := int32(0)
		svcCurrentText := svcValidContent(entityName, 0)
		seqCounter := 0
		renameIdx := 0

		openOrChangeSvc := func(newText string) {
			svcCurrentText = newText
			if !svcOpen {
				svcOpen = true
				svcVersion = 1
				if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
					TextDocument: protocol.TextDocumentItem{
						URI:        svcURI,
						LanguageID: "protobuf",
						Version:    svcVersion,
						Text:       newText,
					},
				}); err != nil {
					rt.Fatalf("DidOpen(svc.proto): %v", err)
				}
			} else {
				svcVersion++
				if err := sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
					TextDocument: protocol.VersionedTextDocumentIdentifier{
						TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: svcURI},
						Version:                svcVersion,
					},
					ContentChanges: []protocol.TextDocumentContentChangeEvent{
						&protocol.TextDocumentContentChangeWholeDocument{Text: newText},
					},
				}); err != nil {
					rt.Fatalf("DidChange(svc.proto): %v", err)
				}
			}
			sess.waitEval(rt)
		}

		sm := &lspStateMachine{
			enc:            chosenEnc,
			sess:           sess,
			idPath:         idPath,
			svcPath:        svcPath,
			idURI:          idURI,
			svcURI:         svcURI,
			entityName:     &entityName,
			svcOpen:        &svcOpen,
			svcBroken:      &svcBroken,
			svcVersion:     &svcVersion,
			svcCurrentText: &svcCurrentText,
			seqCounter:     &seqCounter,
			renameIdx:      &renameIdx,
			idDiskContent:  idDiskContent,
			svcValid:       svcValidContent,
			openOrChange:   openOrChangeSvc,
		}
		steps := rapid.IntRange(3, 5).Draw(rt, "steps")
		for step := range steps {
			act := rapid.SampledFrom([]string{
				"editValid",
				"editBroken",
				"closeBuffer",
				"queryIntel",
				"completionAndFormat",
				"renameWorkspace",
			}).Draw(rt, fmt.Sprintf("act_%d", step))
			switch act {
			case "editValid":
				sm.EditValidBuffer(rt)
			case "editBroken":
				sm.EditBrokenBufferStillNavigatesViaFallback(rt)
			case "closeBuffer":
				if *sm.svcOpen {
					sm.CloseBufferRestoresCleanDisk(rt)
				}
			case "queryIntel":
				sm.QueryHoverDefinitionReferencesAndSymbols(rt)
			case "completionAndFormat":
				if !*sm.svcBroken {
					sm.VerifyCompletionTextEditAndSemanticTokens(rt)
				}
			case "renameWorkspace":
				if !*sm.svcBroken {
					sm.RenameAcrossWorkspaceAndVerifyZeroDiagnostics(rt)
				}
			}
			sm.Check(rt)
		}

		sess.cleanShutdown(rt)
	})(t)
}

type lspStateMachine struct {
	enc            protocol.PositionEncodingKind
	sess           *lspSession
	idPath         string
	svcPath        string
	idURI          uri.URI
	svcURI         uri.URI
	entityName     *string
	svcOpen        *bool
	svcBroken      *bool
	svcVersion     *int32
	svcCurrentText *string
	seqCounter     *int
	renameIdx      *int
	idDiskContent  func(string) string
	svcValid       func(string, int) string
	openOrChange   func(string)
}

func (m *lspStateMachine) EditValidBuffer(rt *rapid.T) {
	*m.seqCounter++
	*m.svcBroken = false
	m.openOrChange(m.svcValid(*m.entityName, *m.seqCounter))
	if diags := m.sess.client.diagsFor(m.svcURI); len(diags) != 0 {
		rt.Fatalf("expected 0 diagnostics on valid svc.proto, got %+v", diags)
	}
}

func (m *lspStateMachine) EditBrokenBufferStillNavigatesViaFallback(rt *rapid.T) {
	*m.svcBroken = true
	broken := m.svcValid(*m.entityName, *m.seqCounter) + "\nmessage BrokenSyntax {\n  string bad =\n}\n"
	m.openOrChange(broken)
	if diags := m.sess.client.diagsFor(m.svcURI); len(diags) == 0 {
		rt.Fatal("expected syntax diagnostic on broken svc.proto, got none")
	}

	// Even while broken, `lastCompiling` fallback MUST resolve cross-member `Definition` on `*m.entityName`!
	raw := []byte(*m.svcCurrentText)
	idx := bytes.Index(raw, []byte(*m.entityName))
	pos := protocol.ByteOffsetToPosition(raw, idx+2, m.enc)
	defRes, err := m.sess.peer.Definition(m.sess.ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: m.svcURI},
			Position:     pos,
		},
	})
	if err != nil {
		rt.Fatalf("Definition on broken buffer: %v", err)
	}
	loc, ok := defRes.(*protocol.Location)
	if !ok || loc == nil || uri.Canonicalize(string(loc.URI)) != m.idURI {
		rt.Fatalf("expected fallback Definition to %s, got %#v", m.idURI, defRes)
	}
}

func (m *lspStateMachine) CloseBufferRestoresCleanDisk(rt *rapid.T) {
	if !*m.svcOpen {
		rt.Skip("svc.proto not open")
	}
	*m.svcOpen = false
	*m.svcBroken = false
	diskBytes, err := os.ReadFile(m.svcPath)
	if err != nil {
		rt.Fatal(err)
	}
	*m.svcCurrentText = string(diskBytes)
	if err := m.sess.peer.DidClose(m.sess.ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: m.svcURI},
	}); err != nil {
		rt.Fatalf("DidClose: %v", err)
	}
	m.sess.waitEval(rt)
}

func (m *lspStateMachine) QueryHoverDefinitionReferencesAndSymbols(rt *rapid.T) {
	raw := []byte(*m.svcCurrentText)
	idx := bytes.Index(raw, []byte(*m.entityName))
	pos := protocol.ByteOffsetToPosition(raw, idx+2, m.enc)

	hov, err := m.sess.peer.Hover(m.sess.ctx, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: m.svcURI},
			Position:     pos,
		},
	})
	if err != nil || hov == nil {
		rt.Fatalf("Hover(%s, enc=%s) = %#v, err=%v", *m.entityName, m.enc, hov, err)
	}
	mc, ok := hov.Contents.(*protocol.MarkupContent)
	if !ok || !strings.Contains(mc.Value, *m.entityName) {
		rt.Fatalf("Hover(%s, enc=%s) contents = %#v", *m.entityName, m.enc, hov.Contents)
	}

	incDecl := rapid.Bool().Draw(rt, "incDecl")
	refs, err := m.sess.peer.References(m.sess.ctx, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: m.idURI},
			Position: protocol.ByteOffsetToPosition(
				[]byte(m.idDiskContent(*m.entityName)),
				strings.Index(m.idDiskContent(*m.entityName), *m.entityName)+1,
				m.enc,
			),
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: incDecl},
	})
	if err != nil {
		rt.Fatalf("References: %v", err)
	}
	wantMin := 0
	if !*m.svcBroken {
		wantMin++
	}
	if incDecl {
		wantMin++
	}
	if len(refs) < wantMin {
		rt.Fatalf("References(incDecl=%v, svcBroken=%v) len=%d, want >= %d: %+v", incDecl, *m.svcBroken, len(refs), wantMin, refs)
	}

	// Workspace symbols must include both owned `*m.entityName` and WKT `Timestamp`!
	for _, q := range []string{*m.entityName, "Timestamp"} {
		syms, sErr := m.sess.peer.Symbols(m.sess.ctx, &protocol.WorkspaceSymbolParams{Query: q})
		if sErr != nil {
			rt.Fatalf("Symbols(%q): %v", q, sErr)
		}
		count := 0
		switch s := syms.(type) {
		case protocol.SymbolInformationSlice:
			count = len(s)
		case protocol.WorkspaceSymbolSlice:
			count = len(s)
		}
		if count == 0 {
			rt.Fatalf("Symbols(%q) returned 0 matches", q)
		}
	}

	// Read-only external cached `SharedTag` and WKT `Timestamp` MUST refuse PrepareRename
	// (either due to workspace compilation errors when `svcBroken`, or read-only refusal when clean)!
	wantErrSub := "read-only"
	if *m.svcBroken {
		wantErrSub = "compilation errors"
	}
	for _, targetStr := range []string{"SharedTag", "Timestamp"} {
		tIdx := bytes.Index(raw, []byte(targetStr))
		pr, pErr := m.sess.peer.PrepareRename(m.sess.ctx, &protocol.PrepareRenameParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: m.svcURI},
				Position:     protocol.ByteOffsetToPosition(raw, tIdx+2, m.enc),
			},
		})
		if pr != nil || pErr == nil || !strings.Contains(pErr.Error(), wantErrSub) {
			rt.Fatalf("expected PrepareRename %q error on %s, got pr=%#v err=%v", wantErrSub, targetStr, pr, pErr)
		}
	}
}

func (m *lspStateMachine) VerifyCompletionTextEditAndSemanticTokens(rt *rapid.T) {
	if *m.svcBroken {
		rt.Skip("skipping completion edit check on intentionally broken buffer")
	}
	// Inject partial qualified prefix `common.v1.Ent` in open buffer and verify `CompletionItem.TextEdit` applies cleanly!
	prefix := "common.v1." + (*m.entityName)[:4]
	draft := strings.Replace(m.svcValid(*m.entityName, *m.seqCounter),
		"common.v1."+*m.entityName+" id = 1;",
		prefix+"\n",
		1)
	m.openOrChange(draft)
	cursorOff := strings.Index(draft, prefix) + len(prefix)
	cursorPos := protocol.ByteOffsetToPosition([]byte(draft), cursorOff, m.enc)

	comp, err := m.sess.peer.Completion(m.sess.ctx, &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: m.svcURI},
			Position:     cursorPos,
		},
	})
	if err != nil || comp == nil {
		rt.Fatalf("Completion: comp=%#v err=%v", comp, err)
	}
	var items []protocol.CompletionItem
	switch c := comp.(type) {
	case protocol.CompletionItemSlice:
		items = c
	case *protocol.CompletionList:
		items = c.Items
	}
	var matchedEdit *protocol.TextEdit
	for _, it := range items {
		if it.TextEdit != nil {
			te, isTE := it.TextEdit.(*protocol.TextEdit)
			if isTE && (te.Range.Start.Line != te.Range.End.Line || te.Range.Start.Line != cursorPos.Line) {
				rt.Fatalf("non-single-line CompletionItem.TextEdit %+v at cursor %+v", te.Range, cursorPos)
			}
			if isTE && strings.HasSuffix(it.Label, *m.entityName) {
				cp := *te
				matchedEdit = &cp
			}
		}
	}
	if matchedEdit == nil {
		rt.Fatalf("expected completion item for %s with non-nil TextEdit", *m.entityName)
	}
	applied, err := protocol.ApplyTextEdits([]byte(draft), []protocol.TextEdit{*matchedEdit}, m.enc)
	if err != nil || bytes.Contains(applied, []byte("common.v1.common.v1.")) || !bytes.Contains(applied, []byte("common.v1."+*m.entityName)) {
		rt.Fatalf("ApplyTextEdits corrupted completion prefix (enc=%s): err=%v\n%s", m.enc, err, applied)
	}

	// Restore valid buffer and verify SemanticTokensFull delta invariants + Formatting!
	m.openOrChange(m.svcValid(*m.entityName, *m.seqCounter))
	toks, err := m.sess.peer.SemanticTokensFull(m.sess.ctx, &protocol.SemanticTokensParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: m.svcURI},
	})
	if err != nil || toks == nil || len(toks.Data) == 0 || len(toks.Data)%5 != 0 {
		rt.Fatalf("SemanticTokensFull invalid: %#v err=%v", toks, err)
	}

	messy := pbtest.MessUpProtoWhitespace(rt, []byte(m.svcValid(*m.entityName, *m.seqCounter)))
	m.openOrChange(string(messy))
	fEdits, err := m.sess.peer.Formatting(m.sess.ctx, &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: m.svcURI},
	})
	if err != nil {
		rt.Fatalf("Formatting: %v", err)
	}
	formattedViaLSP, err := protocol.ApplyTextEdits(messy, fEdits, m.enc)
	if err != nil {
		rt.Fatalf("ApplyTextEdits(Formatting, enc=%s): %v", m.enc, err)
	}
	wantFmt, err := format.Format("api/v1/svc.proto", messy)
	if err != nil || !bytes.Equal(formattedViaLSP, wantFmt) {
		rt.Fatalf("LSP Formatting mismatch (enc=%s): err=%v\ngot:\n%s\nwant:\n%s", m.enc, err, formattedViaLSP, wantFmt)
	}
	m.openOrChange(string(formattedViaLSP))
}

func (m *lspStateMachine) RenameAcrossWorkspaceAndVerifyZeroDiagnostics(rt *rapid.T) {
	if *m.svcBroken {
		rt.Skip("cannot rename across broken svc.proto")
	}
	*m.renameIdx++
	suffix := string(rune('A' + (*m.renameIdx % 20)))
	newSym := "Entity" + suffix + "Record"
	if newSym == *m.entityName {
		newSym = "EntityAltRecord"
	}

	idRaw := []byte(m.idDiskContent(*m.entityName))
	pos := protocol.ByteOffsetToPosition(idRaw, bytes.Index(idRaw, []byte(*m.entityName))+2, m.enc)

	pr, err := m.sess.peer.PrepareRename(m.sess.ctx, &protocol.PrepareRenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: m.idURI},
			Position:     pos,
		},
	})
	if err != nil || pr == nil {
		rt.Fatalf("PrepareRename(%s): pr=%#v err=%v", *m.entityName, pr, err)
	}

	we, err := m.sess.peer.Rename(m.sess.ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: m.idURI},
			Position:     pos,
		},
		NewName: newSym,
	})
	if err != nil || we == nil {
		rt.Fatalf("Rename(%s -> %s): we=%#v err=%v", *m.entityName, newSym, we, err)
	}

	newIDBytes, err := protocol.ApplyTextEdits(idRaw, we.Changes[m.idURI], m.enc)
	if err != nil || !bytes.Contains(newIDBytes, []byte("message "+newSym)) {
		rt.Fatalf("ApplyTextEdits(id.proto, enc=%s): err=%v\n%s", m.enc, err, newIDBytes)
	}
	newSvcBytes, err := protocol.ApplyTextEdits([]byte(*m.svcCurrentText), we.Changes[m.svcURI], m.enc)
	if err != nil || !bytes.Contains(newSvcBytes, []byte("common.v1."+newSym)) {
		rt.Fatalf("ApplyTextEdits(svc.proto, enc=%s): err=%v\n%s", m.enc, err, newSvcBytes)
	}

	// Persist renamed files to disk & open buffer and verify workspace compiles with 0 diagnostics!
	if err := os.WriteFile(m.idPath, newIDBytes, 0o644); err != nil {
		rt.Fatal(err)
	}
	if err := os.WriteFile(m.svcPath, newSvcBytes, 0o644); err != nil {
		rt.Fatal(err)
	}
	*m.entityName = newSym
	if *m.svcOpen {
		m.openOrChange(string(newSvcBytes))
	} else {
		*m.svcCurrentText = string(newSvcBytes)
		if err := m.sess.peer.DidChangeWatchedFiles(m.sess.ctx, &protocol.DidChangeWatchedFilesParams{
			Changes: []protocol.FileEvent{
				{URI: m.idURI, Type: protocol.FileChangeTypeChanged},
				{URI: m.svcURI, Type: protocol.FileChangeTypeChanged},
			},
		}); err != nil {
			rt.Fatalf("DidChangeWatchedFiles: %v", err)
		}
		m.sess.waitEval(rt)
	}
	if diags := m.sess.client.diagsFor(m.svcURI); len(diags) != 0 {
		rt.Fatalf("unexpected diagnostics on svc.proto after rename to %s: %+v", newSym, diags)
	}
}

func (m *lspStateMachine) Check(rt *rapid.T) {
	if !*m.svcBroken {
		if diags := m.sess.client.diagsFor(m.svcURI); len(diags) != 0 {
			rt.Fatalf("Check invariant failed: expected 0 diagnostics on valid svc.proto, got %+v", diags)
		}
	}
}
