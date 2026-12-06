package format

import (
	"bytes"
	"testing"
)

func FuzzFormatProtoAndYAMLIdempotence(f *testing.F) {
	f.Add(uint8(0), []byte("edition = \"2024\";\npackage acme.v1;\nmessage Foo { string id = 1; }\n"))
	f.Add(uint8(0), []byte("syntax = \"proto3\";\n// header\npackage p;\nenum E { E_ZERO = 0; }\n"))
	f.Add(uint8(0), []byte("message Broken {"))
	f.Add(uint8(1), []byte("module: github.com/acme/foo\n# note\ndeps:\n  github.com/acme/bar: v1.0.0\n"))
	f.Add(uint8(2), []byte("celEnv: 1\nrules:\n  - id: R\n    kind: lint\n    target: message\n    severity: error\n    cel: \"true\"\n    message: ok\n"))
	f.Add(uint8(3), []byte("use:\n  - b\n  - a\n"))
	f.Add(uint8(4), []byte("cases:\n  - name: ok\n    rules:\n      - R\n    files:\n      a.proto: \"syntax = \\\"proto3\\\";\\nmessage A {}\\n\"\n"))
	f.Add(uint8(5), []byte("runner: native\nplugin_pull: if-not-present\n"))

	f.Fuzz(func(t *testing.T, kind uint8, data []byte) {
		if len(data) > 16<<10 {
			return
		}
		var name string
		switch kind % 6 {
		case 0:
			name = "acme/v1/test.proto"
		case 1:
			name = "pb.yaml"
		case 2:
			name = "style.rules.yaml"
		case 3:
			name = "pb.work"
		case 4:
			name = "suite.test.yaml"
		case 5:
			name = "pb/config.yaml"
		}
		out1, err := FormatFile(name, data)
		if err != nil {
			return
		}
		out2, err := FormatFile(name, out1)
		if err != nil {
			t.Fatalf("second FormatFile(%s) failed: %v\nout1:\n%s", name, err, out1)
		}
		if !bytes.Equal(out1, out2) {
			t.Fatalf("FormatFile(%s) not idempotent:\nfirst:\n%s\nsecond:\n%s", name, out1, out2)
		}
	})
}
