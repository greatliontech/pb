package lsp_test

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/pb/internal/lsp"
	"github.com/greatliontech/pb/internal/pbtest"
)

func BenchmarkLSPIncrementalEditDiagnosticsHoverAndCompletion(b *testing.B) {
	sb := pbtest.NewSandbox(b)
	projDir := sb.WorkDir
	baseApp := `edition = "2024";
package acme.app.v1;

import "acme/common/v1/types.proto";
import "google/protobuf/timestamp.proto";

export message Order {
  acme.common.v1.AccountID buyer = 1;
  google.protobuf.Timestamp created_at = 2;
  int64 total_cents = 3;
}
`
	editedApp := strings.Replace(baseApp, "int64 total_cents = 3;", "int64 total_cents = 3; // updated comment", 1)

	sb.WriteFiles(b, map[string]string{
		"pb.yaml": `module: example.com/acme/app
lint:
  rulesets:
    - alias: r
      path: ./rules
`,
		"rules/style.rules.yaml": `celEnv: 1
rules:
  - id: MSG_NON_EMPTY
    kind: lint
    target: message
    severity: error
    cel: message.field.size() > 0
    message: message must declare fields
`,
		"acme/common/v1/types.proto": `edition = "2024";
package acme.common.v1;

// AccountID uniquely identifies an account.
export message AccountID {
  string value = 1;
}
`,
		"acme/app/v1/order.proto": baseApp,
	})

	sess := startSession(b, lsp.Options{
		Cache:  sb.Cache,
		Getenv: sb.Getenv,
	})
	defer sess.cleanShutdown(b)

	rootURI := fileURI(projDir)
	if _, err := sess.peer.Initialize(sess.ctx, &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{{URI: rootURI, Name: "bench"}}),
		},
	}); err != nil {
		b.Fatal(err)
	}
	if err := sess.peer.Initialized(sess.ctx, &protocol.InitializedParams{}); err != nil {
		b.Fatal(err)
	}
	sess.waitEval(b)

	orderURI := fileURI(filepath.Join(projDir, "acme/app/v1/order.proto"))
	if err := sess.peer.DidOpen(sess.ctx, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        orderURI,
			LanguageID: "protobuf",
			Version:    1,
			Text:       baseApp,
		},
	}); err != nil {
		b.Fatal(err)
	}
	sess.waitEval(b)

	hoverOff := strings.Index(baseApp, "AccountID") + 2
	compOff := strings.Index(baseApp, "common.v1.AccountID") + len("common.v1.")
	hoverPos := protocol.ByteOffsetToPosition([]byte(baseApp), hoverOff, protocol.PositionEncodingKindUTF16)
	compPos := protocol.ByteOffsetToPosition([]byte(baseApp), compOff, protocol.PositionEncodingKindUTF16)

	ver := int32(2)
	toggle := false
	b.ReportAllocs()
	for b.Loop() {
		nextText := editedApp
		if toggle {
			nextText = baseApp
		}
		toggle = !toggle
		if err := sess.peer.DidChange(sess.ctx, &protocol.DidChangeTextDocumentParams{
			TextDocument: protocol.VersionedTextDocumentIdentifier{
				TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: orderURI},
				Version:                ver,
			},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{
				&protocol.TextDocumentContentChangeWholeDocument{Text: nextText},
			},
		}); err != nil {
			b.Fatal(err)
		}
		ver++
		sess.waitEval(b)

		hov, err := sess.peer.Hover(sess.ctx, &protocol.HoverParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
				Position:     hoverPos,
			},
		})
		if err != nil {
			b.Fatal(err)
		}
		comp, err := sess.peer.Completion(sess.ctx, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: orderURI},
				Position:     compPos,
			},
		})
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(hov)
		runtime.KeepAlive(comp)
	}
}
