package lsp

import (
	"testing"

	"github.com/greatliontech/lsp/protocol"
)

func TestWKTBundleProtoFilesCache(t *testing.T) {
	b, err := materializeWKTs(t.TempDir())
	if err != nil {
		t.Fatalf("materializeWKTs: %v", err)
	}
	u16a := b.protoFiles(protocol.PositionEncodingKindUTF16)
	u16b := b.protoFiles(protocol.PositionEncodingKindUTF16)
	u8 := b.protoFiles(protocol.PositionEncodingKindUTF8)

	if len(u16a) != len(b.byPath) || len(u16a) == 0 {
		t.Fatalf("protoFiles count = %d, want %d (>0)", len(u16a), len(b.byPath))
	}
	if len(u16b) != len(u16a) || len(u8) != len(u16a) {
		t.Fatalf("mismatched lengths: u16a=%d u16b=%d u8=%d", len(u16a), len(u16b), len(u8))
	}
	for i := range u16a {
		if u16a[i] != u16b[i] || u16a[i].mapper != u16b[i].mapper {
			t.Fatalf("expected cached *protoFile and *protocol.Mapper at %d (%s)", i, u16a[i].importPath)
		}
		if u16a[i] == u8[i] || u16a[i].mapper == u8[i].mapper {
			t.Fatalf("UTF-16 and UTF-8 must not share cached *protoFile/*protocol.Mapper at %d (%s)", i, u16a[i].importPath)
		}
		if !u16a[i].isWKT || u16a[i].sha256 != u8[i].sha256 {
			t.Fatalf("invalid WKT entry metadata at %d (%s)", i, u16a[i].importPath)
		}
	}
}
