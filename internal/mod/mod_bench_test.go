package mod_test

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
)

func BenchmarkMVSBuildList(b *testing.B) {
	const numMods = 24
	graph := make(map[string][]mod.Requirement, numMods*2)
	var rootReqs []mod.Requirement
	v1 := mustVer(b, "v1.0.0")
	v2 := mustVer(b, "v1.2.0")
	for i := range numMods {
		modPath := fmt.Sprintf("example.com/mod/m%02d", i)
		if i < 6 {
			rootReqs = append(rootReqs, mod.Requirement{Path: modPath, Version: v1})
		}
		var deps1, deps2 []mod.Requirement
		if i+1 < numMods {
			nextA := fmt.Sprintf("example.com/mod/m%02d", i+1)
			deps1 = append(deps1, mod.Requirement{Path: nextA, Version: v1})
			deps2 = append(deps2, mod.Requirement{Path: nextA, Version: v2})
		}
		if i+2 < numMods {
			nextB := fmt.Sprintf("example.com/mod/m%02d", i+2)
			deps1 = append(deps1, mod.Requirement{Path: nextB, Version: v2})
			deps2 = append(deps2, mod.Requirement{Path: nextB, Version: v2})
		}
		graph[modPath+"@v1.0.0"] = deps1
		graph[modPath+"@v1.2.0"] = deps2
	}
	roots := []mod.RootModule{{Name: "example.com/root/app", Requirements: rootReqs}}
	owned := map[string]bool{"example.com/root/app": true}
	loader := func(p string, v mod.Version) ([]mod.Requirement, error) {
		return graph[p+"@"+v.String()], nil
	}

	b.ReportAllocs()
	for b.Loop() {
		list, edges, err := mod.BuildList(roots, owned, loader)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(list)
		runtime.KeepAlive(edges)
	}
}

func BenchmarkWriteAndDigestZip(b *testing.B) {
	files := []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: []byte("module: example.com/acme/bench\nroot: proto\n")},
	}
	for i := range 12 {
		files = append(files, mod.ArchiveFile{
			Path: fmt.Sprintf("proto/acme/v1/file_%02d.proto", i),
			Kind: mod.KindFile,
			Data: fmt.Appendf(nil, "edition = \"2024\";\npackage acme.v1;\nexport message Msg%02d { string id = 1; int64 seq = 2; }\n", i),
		})
	}
	var buf bytes.Buffer

	b.ReportAllocs()
	for b.Loop() {
		buf.Reset()
		dig, err := mod.WriteZip(&buf, files, "proto")
		if err != nil {
			b.Fatal(err)
		}
		raw := buf.Bytes()
		gotDig, infos, _, _, err := mod.DigestZip(bytes.NewReader(raw), int64(len(raw)))
		if err != nil || gotDig != dig {
			b.Fatalf("DigestZip = (%q, %v), want %q", gotDig, err, dig)
		}
		runtime.KeepAlive(infos)
	}
}

func BenchmarkVerifyGitTreeBinding(b *testing.B) {
	ctx := context.Background()
	pbYAML := []byte("module: example.com/acme/payments\nroot: proto\n")
	payProto := []byte("edition = \"2024\";\npackage pay.v1;\nexport message Charge { string id = 1; }\n")
	custProto := []byte("edition = \"2024\";\npackage pay.v1;\nexport message Customer { string id = 1; }\n")

	repo := gittest.NewRepo(b, object.SHA1)
	rootTree := repo.BuildTree(b, []gittest.File{
		{Path: "apis/payments/pb.yaml", Data: pbYAML},
		{Path: "apis/payments/proto/pay/v1/payment.proto", Data: payProto},
		{Path: "apis/payments/proto/pay/v1/customer.proto", Data: custProto},
	})
	commitRaw := repo.UnsignedCommitBytes(b, rootTree, nil, time.Time{}, "release")

	mustSubtree := func(parent object.Tree, name string) object.Tree {
		ent, err := parent.Entry(ctx, name)
		if err != nil {
			b.Fatalf("missing tree entry %q: %v", name, err)
		}
		obj, ok := ent.Object()
		if !ok {
			obj, err = repo.Store().Object(ctx, ent.TargetID())
			if err != nil {
				b.Fatal(err)
			}
		}
		return obj.(object.Tree)
	}
	mustRaw := func(tr object.Tree) []byte {
		raw, err := object.ReadAll(ctx, tr)
		if err != nil {
			b.Fatal(err)
		}
		return raw
	}

	apisTree := mustSubtree(rootTree, "apis")
	payTree := mustSubtree(apisTree, "payments")
	treePath := [][]byte{
		mustRaw(rootTree),
		mustRaw(apisTree),
		mustRaw(payTree),
	}

	var zipBuf bytes.Buffer
	if _, err := mod.WriteZip(&zipBuf, []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: pbYAML},
		{Path: "proto/pay/v1/customer.proto", Kind: mod.KindFile, Data: custProto},
		{Path: "proto/pay/v1/payment.proto", Kind: mod.KindFile, Data: payProto},
	}, "proto"); err != nil {
		b.Fatal(err)
	}
	zipRaw := zipBuf.Bytes()
	reader := bytes.NewReader(zipRaw)

	b.ReportAllocs()
	for b.Loop() {
		if err := mod.VerifyTreeBinding(mod.ObjectSHA1, commitRaw, "apis/payments", "proto", treePath, reader, int64(len(zipRaw))); err != nil {
			b.Fatal(err)
		}
	}
}
