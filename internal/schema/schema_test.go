package schema

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

func storeExternalModuleInCache(
	t testing.TB,
	cache *fetch.Cache,
	modPath, verStr, root string,
	deps map[string]string,
	synthesized bool,
	extraFiles []mod.ArchiveFile,
) config.ModulePin {
	t.Helper()
	return pbtest.StoreCachedModule(t, cache, pbtest.ModuleSpec{
		Path:         modPath,
		Version:      verStr,
		Root:         root,
		Deps:         deps,
		Synthesized:  synthesized,
		ExtraArchive: extraFiles,
	})
}

func TestWorldsAndSnapshotOverlays(t *testing.T) {
	ctx := context.Background()

	t.Run("manifest-free mode uses -I or target directory with zero upward or downward guessing", func(t *testing.T) {
		base := t.TempDir()
		// Put a broken .proto in a parent AND in a child subdirectory when -I is omitted;
		// targeting `sub` directly must NOT walk up into `base` (and does not synthesize pb.yaml).
		if err := os.WriteFile(filepath.Join(base, "parent_only.proto"), []byte(`syntax = "proto3"; package parent; message ParentMsg {}`), 0o644); err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(base, "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// `child.proto` tries to import `parent_only.proto`: without `-I base`, manifest-free mode rooted at `subDir`
		// must NOT guess upward into `base`!
		if err := os.WriteFile(filepath.Join(subDir, "child.proto"), []byte(`syntax = "proto3"; import "parent_only.proto"; message Child {}`), 0o644); err != nil {
			t.Fatal(err)
		}

		wNoI, err := LoadWorld(ctx, WorldOptions{WorkingDir: subDir})
		if err != nil {
			t.Fatalf("LoadWorld(no -I): %v", err)
		}
		if wNoI.Mode != ModeManifestFree {
			t.Fatalf("Mode = %v, want ModeManifestFree", wNoI.Mode)
		}
		_, err = wNoI.Compile(ctx)
		var unsat *UnsatisfiedImportError
		if !errors.As(err, &unsat) || len(unsat.Imports) != 1 || unsat.Imports[0].Import != "parent_only.proto" {
			t.Fatalf("expected UnsatisfiedImportError for parent_only.proto without upward guessing, got %v", err)
		}

		// Passing explicit `-I` roots (`-I .` and `-I ..`) resolves `parent_only.proto` cleanly!
		wWithI, err := LoadWorld(ctx, WorldOptions{
			WorkingDir:  subDir,
			IncludeDirs: []string{".", ".."},
		})
		if err != nil {
			t.Fatalf("LoadWorld(-I): %v", err)
		}
		res, err := wWithI.Compile(ctx, "child.proto")
		if err != nil {
			t.Fatalf("Compile(child.proto with -I): %v", err)
		}
		if got := res.Closure(); !slices.Equal(got, []string{"child.proto", "parent_only.proto"}) {
			t.Fatalf("Closure = %v, want [child.proto parent_only.proto]", got)
		}
	})

	t.Run("standalone module (root subdir + deps + replace) and pb.work workspace + immutable snapshot overlays", func(t *testing.T) {
		tmp := t.TempDir()
		cache, err := fetch.NewCache(filepath.Join(tmp, "cache"))
		if err != nil {
			t.Fatal(err)
		}

		// Store external dep `github.com/acme/types@v1.0.0` with `root: proto` AND an unimported broken file + symlink!
		typesPin := storeExternalModuleInCache(t, cache, "github.com/acme/types", "v1.0.0", "proto", nil, false, []mod.ArchiveFile{
			{
				Path: "proto/acme/types/v1/money.proto",
				Kind: mod.KindFile,
				Data: []byte("syntax = \"proto3\";\npackage acme.types.v1;\nmessage Money { int64 units = 1; }\n"),
			},
			{
				Path: "proto/acme/types/v1/unimported_broken.proto",
				Kind: mod.KindFile,
				Data: []byte("syntax = \"proto3\"; {{{ BROKEN"),
			},
			{
				Path: "proto/acme/types/v1/link.proto",
				Kind: mod.KindSymlink,
				Data: []byte("money.proto"),
			},
		})
		// Store fork replacement `github.com/acme/fork-audit@v1.2.0` replacing `github.com/acme/audit@v1.0.0`.
		auditForkPin := storeExternalModuleInCache(t, cache, "github.com/acme/fork-audit", "v1.2.0", ".", nil, false, []mod.ArchiveFile{
			{
				Path: "acme/audit/v1/event.proto",
				Kind: mod.KindFile,
				Data: []byte("syntax = \"proto3\";\npackage acme.audit.v1;\nmessage AuditEvent { string actor = 1; }\n"),
			},
		})

		// Create local directory replacement `local-common` with `root: idl`.
		localCommon := filepath.Join(tmp, "local-common")
		if err := os.MkdirAll(filepath.Join(localCommon, "idl", "acme", "common", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCommon, "pb.yaml"), []byte("module: github.com/acme/common\nroot: idl\nlint:\n  disallow_comment_ignores: true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCommon, "idl", "acme", "common", "v1", "id.proto"), []byte("syntax = \"proto3\";\npackage acme.common.v1;\nmessage ResourceId { string value = 1; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Create workspace with two members: `services/orders` (with `root: proto`) and `consumers/sdk` (module-less consumer!).
		wsRoot := filepath.Join(tmp, "ws")
		ordersDir := filepath.Join(wsRoot, "services", "orders")
		sdkDir := filepath.Join(wsRoot, "consumers", "sdk")
		if err := os.MkdirAll(filepath.Join(ordersDir, "proto", "acme", "orders", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sdkDir, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(wsRoot, "pb.work"), []byte(
			"use:\n  - consumers/sdk\n  - services/orders\nreplace:\n  github.com/acme/common: ../local-common\n  github.com/acme/audit: github.com/acme/fork-audit@v1.2.0\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ordersDir, "pb.yaml"), []byte(
			"module: github.com/acme/orders\nroot: proto\ndeps:\n  github.com/acme/audit: v1.0.0\n  github.com/acme/common: v1.0.0\n  github.com/acme/types: v1.0.0\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		orderProtoPath := filepath.Join(ordersDir, "proto", "acme", "orders", "v1", "order.proto")
		if err := os.WriteFile(orderProtoPath, []byte(`syntax = "proto3";
package acme.orders.v1;

import "acme/audit/v1/event.proto";
import "acme/common/v1/id.proto";
import "acme/types/v1/money.proto";
import "google/protobuf/timestamp.proto";

message Order {
  acme.common.v1.ResourceId id = 1;
  acme.types.v1.Money total = 2;
  acme.audit.v1.AuditEvent audit = 3;
  google.protobuf.Timestamp created_at = 4;
}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		staleProtoPath := filepath.Join(ordersDir, "proto", "acme", "orders", "v1", "stale_broken.proto")
		if err := os.WriteFile(staleProtoPath, []byte("syntax = \"proto3\"; BROKEN ON DISK"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sdkDir, "pb.yaml"), []byte(
			"deps:\n  github.com/acme/orders: v0.1.0\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		pbtest.WriteLockFile(t, filepath.Join(wsRoot, "pb.lock"), typesPin, auditForkPin)

		// Layer an immutable snapshot overlay:
		// 1. Delete `stale_broken.proto` (without modifying disk!)
		// 2. Rename `order.proto` -> `order_v2.proto`
		// 3. Create unsaved `unsaved_extra.proto` importing `order_v2.proto`
		ov, err := NewOverlay().WithDeleted(staleProtoPath)
		if err != nil {
			t.Fatal(err)
		}
		renamedOrderPath := filepath.Join(ordersDir, "proto", "acme", "orders", "v1", "order_v2.proto")
		ov, err = ov.WithRenamed(orderProtoPath, renamedOrderPath)
		if err != nil {
			t.Fatal(err)
		}
		unsavedPath := filepath.Join(ordersDir, "proto", "acme", "orders", "v1", "unsaved_extra.proto")
		ov, err = ov.WithFile(unsavedPath, []byte(`syntax = "proto3";
package acme.orders.v1;
import "acme/orders/v1/order_v2.proto";
message OrderBatch { repeated Order orders = 1; }
`))
		if err != nil {
			t.Fatal(err)
		}

		world, err := LoadWorld(ctx, WorldOptions{
			WorkingDir:  wsRoot,
			Overlay:     ov,
			Cache:       cache,
			Locked:      true,
			OfflineOnly: true,
		})
		if err != nil {
			t.Fatalf("LoadWorld(workspace + overlay): %v", err)
		}
		if world.Mode != ModeWorkspace {
			t.Fatalf("Mode = %v, want ModeWorkspace", world.Mode)
		}
		if len(world.Unpinned) != 0 {
			t.Fatalf("unexpected Unpinned modules: %v", world.Unpinned)
		}

		compiled, err := world.Compile(ctx)
		if err != nil {
			t.Fatalf("Compile(workspace + overlay): %v", err)
		}
		wantClosure := []string{
			"acme/audit/v1/event.proto",
			"acme/common/v1/id.proto",
			"acme/orders/v1/order_v2.proto",
			"acme/orders/v1/unsaved_extra.proto",
			"acme/types/v1/money.proto",
		}
		if got := compiled.Closure(); !slices.Equal(got, wantClosure) {
			t.Fatalf("Closure = %v, want %v", got, wantClosure)
		}

		// Verify disk was completely untouched by the overlay!
		if _, err := os.Stat(staleProtoPath); err != nil {
			t.Fatalf("disk stale_broken.proto vanished: %v", err)
		}
		if _, err := os.Stat(unsavedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unsaved_extra.proto should not exist on disk")
		}

		// Standalone mode check on a standalone root:
		standaloneDir := filepath.Join(tmp, "standalone")
		if err := os.MkdirAll(filepath.Join(standaloneDir, "apis", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(standaloneDir, "pb.yaml"), []byte(
			"module: github.com/acme/standalone\nroot: apis\ndeps:\n  github.com/acme/types: v1.0.0\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(standaloneDir, "apis", "v1", "invoice.proto"), []byte(
			"syntax = \"proto3\";\npackage v1;\nimport \"acme/types/v1/money.proto\";\nmessage Invoice { acme.types.v1.Money amount = 1; }\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		pbtest.WriteLockFile(t, filepath.Join(standaloneDir, "pb.lock"), typesPin)

		sw, err := LoadWorld(ctx, WorldOptions{
			WorkingDir: standaloneDir,
			Cache:      cache,
			Locked:     true,
		})
		if err != nil {
			t.Fatalf("LoadWorld(standalone): %v", err)
		}
		if sw.Mode != ModeStandalone {
			t.Fatalf("Mode = %v, want ModeStandalone", sw.Mode)
		}
		sres, err := sw.Compile(ctx)
		if err != nil {
			t.Fatalf("Compile(standalone): %v", err)
		}
		if got := sres.Closure(); !slices.Equal(got, []string{"acme/types/v1/money.proto", "v1/invoice.proto"}) {
			t.Fatalf("standalone Closure = %v", got)
		}
	})

	t.Run("snapshot overlay canonicalizes symlinked ancestor directories consistently", func(t *testing.T) {
		tmp := t.TempDir()
		realParent := filepath.Join(tmp, "real-parent")
		realWS := filepath.Join(realParent, "proj")
		if err := os.MkdirAll(filepath.Join(realWS, "proto", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		symParent := filepath.Join(tmp, "sym-parent")
		if err := os.Symlink(realParent, symParent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		symWS := filepath.Join(symParent, "proj")

		if err := os.WriteFile(filepath.Join(realWS, "pb.yaml"), []byte("module: github.com/acme/symproj\nroot: proto\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWS, "proto", "v1", "orig.proto"), []byte("syntax = \"proto3\";\npackage v1;\nmessage Orig { string x = 1; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWS, "proto", "v1", "broken.proto"), []byte("syntax = \"proto3\"; {{{ BROKEN"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Mix `symWS` and `realWS` paths in the overlay while setting WorkingDir = symWS.
		ov, err := NewOverlay().WithDeleted(filepath.Join(symWS, "proto", "v1", "broken.proto"))
		if err != nil {
			t.Fatal(err)
		}
		ov, err = ov.WithRenamed(
			filepath.Join(realWS, "proto", "v1", "orig.proto"),
			filepath.Join(symWS, "proto", "v1", "renamed.proto"),
		)
		if err != nil {
			t.Fatal(err)
		}
		ov, err = ov.WithFile(
			filepath.Join(symWS, "proto", "v1", "unsaved.proto"),
			[]byte("syntax = \"proto3\";\npackage v1;\nimport \"v1/renamed.proto\";\nmessage Unsaved { Orig o = 1; }\n"),
		)
		if err != nil {
			t.Fatal(err)
		}

		w, err := LoadWorld(ctx, WorldOptions{
			WorkingDir: symWS,
			Overlay:    ov,
		})
		if err != nil {
			t.Fatalf("LoadWorld(symlinked ancestor + overlay): %v", err)
		}
		res, err := w.Compile(ctx)
		if err != nil {
			t.Fatalf("Compile(symlinked ancestor + overlay): %v", err)
		}
		if got := res.Closure(); !slices.Equal(got, []string{"v1/renamed.proto", "v1/unsaved.proto"}) {
			t.Fatalf("Closure = %v, want [v1/renamed.proto v1/unsaved.proto]", got)
		}
	})

	t.Run("--locked rejects missing pb.lock even when module has zero external deps", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte("module: github.com/acme/nodeps\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ping.proto"), []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage Ping {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		_, err := LoadWorld(ctx, WorldOptions{
			WorkingDir: dir,
			Locked:     true,
		})
		if !errors.Is(err, fetch.ErrLockedDrift) {
			t.Fatalf("expected fetch.ErrLockedDrift when pb.lock is missing under --locked, got %v", err)
		}
	})

	t.Run("-I default dot target, overlapping -I roots, host-first target matching, and ListFiles owned-only isolation", func(t *testing.T) {
		base := t.TempDir()
		work := filepath.Join(base, "work")
		vendor := filepath.Join(base, "vendor")
		if err := os.MkdirAll(work, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(vendor, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vendor, "dep.proto"), []byte("syntax = \"proto3\";\npackage dep;\nmessage Dep {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vendor, "unimported_broken.proto"), []byte("syntax = \"proto3\"; {{{ BROKEN VENDOR"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "main.proto"), []byte("syntax = \"proto3\";\npackage work;\nimport \"dep.proto\";\nmessage Main { dep.Dep d = 1; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. `-I . -I ../vendor` with empty Targets compiles `.` (`main.proto` + imported `dep.proto`), ignoring `vendor/unimported_broken.proto`.
		wVendor, err := LoadWorld(ctx, WorldOptions{
			WorkingDir:  work,
			IncludeDirs: []string{".", vendor},
		})
		if err != nil {
			t.Fatalf("LoadWorld(-I . -I vendor): %v", err)
		}
		resVendor, err := wVendor.Compile(ctx)
		if err != nil {
			t.Fatalf("Compile(-I . -I vendor default target): %v", err)
		}
		if got := resVendor.Closure(); !slices.Equal(got, []string{"dep.proto", "main.proto"}) {
			t.Fatalf("Closure = %v, want [dep.proto main.proto]", got)
		}

		// 2. Overlapping `-I . -I ..` with empty Targets deduplicates physical host files cleanly.
		overlapChild := filepath.Join(base, "overlap", "sub")
		if err := os.MkdirAll(overlapChild, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(overlapChild, "leaf.proto"), []byte("syntax = \"proto3\";\npackage leaf;\nmessage Leaf {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		wOverlap, err := LoadWorld(ctx, WorldOptions{
			WorkingDir:  overlapChild,
			IncludeDirs: []string{".", ".."},
		})
		if err != nil {
			t.Fatalf("LoadWorld(overlapping -I): %v", err)
		}
		if _, err := wOverlap.Compile(ctx); err != nil {
			t.Fatalf("Compile(overlapping -I): %v", err)
		}

		// 3. `ListFiles` on `r1` with `IncludeDirs: [r1, r2]` having duplicate `shared/dup.proto` lists ONLY `r1`'s owned file.
		r1 := filepath.Join(base, "r1")
		r2 := filepath.Join(base, "r2")
		for _, r := range []string{r1, r2} {
			if err := os.MkdirAll(filepath.Join(r, "shared"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(r, "shared", "dup.proto"), []byte("syntax = \"proto3\"; message Dup {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		gotList, err := ListFiles(ctx, ListFilesOptions{
			World: WorldOptions{
				WorkingDir:  r1,
				IncludeDirs: []string{r1, r2},
			},
		}, nil)
		if err != nil {
			t.Fatalf("ListFiles(r1 with r2 duplicate): %v", err)
		}
		if !slices.Equal(gotList, []string{"shared/dup.proto"}) {
			t.Fatalf("ListFiles = %v, want [shared/dup.proto]", gotList)
		}

		// 4. `root: proto` standalone module: targeting `"proto/foo.proto"` selects the local host file (`foo.proto` import path)
		// rather than an external dependency file whose import path happens to be `"proto/foo.proto"`.
		cache, err := fetch.NewCache(filepath.Join(base, "cache"))
		if err != nil {
			t.Fatal(err)
		}
		extPin := storeExternalModuleInCache(t, cache, "github.com/acme/ext", "v1.0.0", ".", nil, false, []mod.ArchiveFile{
			{
				Path: "proto/foo.proto",
				Kind: mod.KindFile,
				Data: []byte("syntax = \"proto3\";\npackage ext;\nmessage ExtFoo {}\n"),
			},
		})
		modDir := filepath.Join(base, "hostfirst")
		if err := os.MkdirAll(filepath.Join(modDir, "proto"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "pb.yaml"), []byte("module: github.com/acme/hostfirst\nroot: proto\ndeps:\n  github.com/acme/ext: v1.0.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pbtest.WriteLockFile(t, filepath.Join(modDir, "pb.lock"), extPin)
		if err := os.WriteFile(filepath.Join(modDir, "proto", "foo.proto"), []byte("syntax = \"proto3\";\npackage local;\nmessage LocalFoo {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		wHost, err := LoadWorld(ctx, WorldOptions{
			WorkingDir: modDir,
			Cache:      cache,
			Locked:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		resHost, err := wHost.Compile(ctx, "proto/foo.proto")
		if err != nil {
			t.Fatalf("Compile(proto/foo.proto): %v", err)
		}
		if got := resHost.EntryFiles; !slices.Equal(got, []string{"foo.proto"}) {
			t.Fatalf("EntryFiles = %v, want [foo.proto] (local host file)", got)
		}

		// 5. Logical import-path target (`v1/sub.proto`) under `root: proto` resolves via Step 3,
		// non-existent targets (`does_not_exist.proto`, `bogus_dir`) fail closed instead of returning 0 files,
		// and existing sibling directories outside `root: proto` (`./cmd`) fail closed.
		if err := os.MkdirAll(filepath.Join(modDir, "proto", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "proto", "v1", "sub.proto"), []byte("syntax = \"proto3\";\npackage local.v1;\nmessage Sub {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(modDir, "cmd"), 0o755); err != nil {
			t.Fatal(err)
		}
		wSub, err := LoadWorld(ctx, WorldOptions{
			WorkingDir: modDir,
			Cache:      cache,
			Locked:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		resLogical, err := wSub.Compile(ctx, "v1/sub.proto")
		if err != nil {
			t.Fatalf("Compile(logical import path v1/sub.proto under root: proto): %v", err)
		}
		if !slices.Equal(resLogical.EntryFiles, []string{"v1/sub.proto"}) {
			t.Fatalf("EntryFiles = %v, want [v1/sub.proto]", resLogical.EntryFiles)
		}
		for _, badTarget := range []string{"does_not_exist.proto", "bogus_dir", "proto/does_not_exist.proto", "proto/bogus_dir", "./cmd"} {
			if _, err := wSub.Compile(ctx, badTarget); err == nil {
				t.Fatalf("Compile(%q) unexpectedly succeeded with 0 files instead of failing", badTarget)
			}
			if _, err := ListFiles(ctx, ListFilesOptions{
				World:   WorldOptions{WorkingDir: modDir},
				Targets: []string{badTarget},
			}, nil); err == nil {
				t.Fatalf("ListFiles(%q) unexpectedly succeeded instead of failing", badTarget)
			}
		}
	})
}

func TestWellKnownAuthorityInvariant(t *testing.T) {
	ctx := context.Background()
	wktPaths := WellKnownPaths()
	if len(wktPaths) != 20 {
		t.Fatalf("WellKnownPaths length = %d, want 20", len(wktPaths))
	}
	for _, mustWKT := range []string{
		"google/protobuf/go_features.proto",
		"google/protobuf/c_sharp_features.proto",
		"google/protobuf/cpp_features.proto",
		"google/protobuf/java_features.proto",
	} {
		if !IsWellKnownImport(mustWKT) {
			t.Fatalf("%s must be in the embedded 20-WKT set", mustWKT)
		}
	}
	if IsWellKnownImport("google/protobuf/custom_non_wkt.proto") {
		t.Fatal("google/protobuf/custom_non_wkt.proto must NOT be in the embedded 20-WKT set")
	}

	rapid.Check(t, func(rt *rapid.T) {
		wktPath := rapid.SampledFrom(wktPaths).Draw(rt, "wktPath")
		shadowInRoot1 := rapid.Bool().Draw(rt, "shadowRoot1")
		shadowInRoot2 := rapid.Bool().Draw(rt, "shadowRoot2")
		provideCustom := rapid.Bool().Draw(rt, "provideCustom")

		root1 := filepath.Join(t.TempDir(), "r1")
		root2 := filepath.Join(t.TempDir(), "r2")
		if err := os.MkdirAll(root1, 0o755); err != nil {
			rt.Fatal(err)
		}
		if err := os.MkdirAll(root2, 0o755); err != nil {
			rt.Fatal(err)
		}

		// Attempt to shadow or corrupt `wktPath` AND `go_features.proto` in one or BOTH `-I` roots!
		corruptedWKT := []byte("THIS IS NOT VALID PROTOBUF {{{ SHADOW ATTEMPT")
		if shadowInRoot1 {
			for _, sp := range []string{wktPath, "google/protobuf/go_features.proto"} {
				p := filepath.Join(root1, filepath.FromSlash(sp))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					rt.Fatal(err)
				}
				if err := os.WriteFile(p, corruptedWKT, 0o644); err != nil {
					rt.Fatal(err)
				}
			}
		}
		if shadowInRoot2 {
			for _, sp := range []string{wktPath, "google/protobuf/go_features.proto"} {
				p := filepath.Join(root2, filepath.FromSlash(sp))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					rt.Fatal(err)
				}
				if err := os.WriteFile(p, corruptedWKT, 0o644); err != nil {
					rt.Fatal(err)
				}
			}
		}

		// Non-WKT file under `google/protobuf/` (`google/protobuf/custom_non_wkt.proto`) is NOT in the 20 WKTs,
		// so it MUST resolve through explicit `-I` roots when provided and fail as unsatisfied when omitted!
		if provideCustom {
			cp := filepath.Join(root2, "google", "protobuf", "custom_non_wkt.proto")
			if err := os.MkdirAll(filepath.Dir(cp), 0o755); err != nil {
				rt.Fatal(err)
			}
			customSrc := []byte("syntax = \"proto3\";\npackage acme.custom;\nmessage Extra { string v = 1; }\n")
			if err := os.WriteFile(cp, customSrc, 0o644); err != nil {
				rt.Fatal(err)
			}
		}

		var importsBuf strings.Builder
		importsBuf.WriteString("import \"" + wktPath + "\";\n")
		if wktPath != "google/protobuf/go_features.proto" {
			importsBuf.WriteString("import \"google/protobuf/go_features.proto\";\n")
		}
		importsBuf.WriteString("import \"google/protobuf/custom_non_wkt.proto\";\n")
		entrySrc := "edition = \"2023\";\npackage test.v1;\n" + importsBuf.String() + "message Probe { string x = 1; }\n"
		if err := os.WriteFile(filepath.Join(root1, "probe.proto"), []byte(entrySrc), 0o644); err != nil {
			rt.Fatal(err)
		}

		world, err := LoadWorld(ctx, WorldOptions{
			WorkingDir:  root1,
			IncludeDirs: []string{root1, root2},
		})
		if err != nil {
			rt.Fatalf("LoadWorld: %v", err)
		}
		res, err := world.Compile(ctx, "probe.proto")
		if !provideCustom {
			var unsat *UnsatisfiedImportError
			if !errors.As(err, &unsat) || len(unsat.Imports) != 1 || unsat.Imports[0].Import != "google/protobuf/custom_non_wkt.proto" {
				rt.Fatalf("expected missing custom_non_wkt.proto error, got %v", err)
			}
			return
		}
		if err != nil {
			rt.Fatalf("Compile failed despite embedded 20-WKT authority and provided custom_non_wkt.proto: %v", err)
		}
		// Prove `wktPath` and `go_features.proto` came from embedded WKT bundle (never in non-WKT Closure()).
		closure := res.Closure()
		if slices.Contains(closure, wktPath) || slices.Contains(closure, "google/protobuf/go_features.proto") {
			rt.Fatalf("embedded WKT leaked into non-WKT closure %v", closure)
		}
		if !slices.Contains(closure, "google/protobuf/custom_non_wkt.proto") {
			rt.Fatalf("non-WKT file missing from closure %v", closure)
		}
	})

	// Also prove `IsolatedRegistryFromDescriptorSet` refuses to let caller-supplied WKT entries
	// shadow or corrupt embedded 20-file WKTs (`REQ-schema-wkt-authority`).
	tamperedFDS := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    proto.String("google/protobuf/timestamp.proto"),
				Package: proto.String("google.protobuf"),
				Syntax:  proto.String("proto3"),
				// Deliberately omit `Timestamp` message to prove canonical WKT wins!
			},
			{
				Name:       proto.String("app/v1/use_ts.proto"),
				Package:    proto.String("app.v1"),
				Syntax:     proto.String("proto3"),
				Dependency: []string{"google/protobuf/timestamp.proto"},
				MessageType: []*descriptorpb.DescriptorProto{
					{
						Name: proto.String("UseTS"),
						Field: []*descriptorpb.FieldDescriptorProto{
							{
								Name:     proto.String("ts"),
								Number:   proto.Int32(1),
								Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
								Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
								TypeName: proto.String(".google.protobuf.Timestamp"),
							},
						},
					},
				},
			},
		},
	}
	filesReg, typesReg, err := IsolatedRegistryFromDescriptorSet(tamperedFDS)
	if err != nil {
		t.Fatalf("IsolatedRegistryFromDescriptorSet(tampered WKT) failed instead of using canonical embedded WKT: %v", err)
	}
	tsFD, err := filesReg.FindFileByPath("google/protobuf/timestamp.proto")
	if err != nil || tsFD.Messages().ByName("Timestamp") == nil {
		t.Fatalf("canonical Timestamp message missing from IsolatedRegistryFromDescriptorSet: %v", err)
	}
	if _, err := typesReg.FindMessageByName("google.protobuf.Timestamp"); err != nil {
		t.Fatalf("FindMessageByName(google.protobuf.Timestamp) failed: %v", err)
	}
}

func TestClosureCompileProto2Proto3EditionsAndDiagnostics(t *testing.T) {
	ctx := context.Background()

	t.Run("compiles proto2, proto3, and editions 2023 preserving SourceCodeInfo and RETENTION_SOURCE while ignoring broken unimported files", func(t *testing.T) {
		dir := t.TempDir()
		files := map[string]string{
			"opts.proto": `syntax = "proto3";
package acme.v1;
import "google/protobuf/descriptor.proto";

extend google.protobuf.MessageOptions {
  string internal_doc = 51001 [retention = RETENTION_SOURCE];
  string runtime_tag = 51002;
}
`,
			"legacy_p2.proto": `syntax = "proto2";
package acme.v1;

message LegacyRecord {
  required string key = 1 [default = "k0"];
  optional group Details = 2 {
    optional int32 code = 1;
  }
}
`,
			"editions_2023.proto": `edition = "2023";
package acme.v1;

import "legacy_p2.proto";
import "opts.proto";

// Leading comment preserved in SourceCodeInfo.
message ModernOrder {
  option (acme.v1.internal_doc) = "retained in source descriptor";
  option (acme.v1.runtime_tag) = "v1";

  string id = 1 [features.field_presence = EXPLICIT];
  LegacyRecord legacy = 2;
}
`,
			"editions_2024.proto": `edition = "2024";
package acme.v1;

import "editions_2023.proto";
import option "opts.proto";

export message ModernOrder2024 {
  option (acme.v1.internal_doc) = "ed2024_src";
  ModernOrder order = 1;
}
`,
			"editions_2026.proto": `edition = "2026";
package acme.v1;

import "editions_2024.proto";

export message ModernOrder2026 {
  ModernOrder2024 next = 1;
}
`,
			"broken_outside_closure.proto": `syntax = "proto3"; {{{ COMPLETELY INVALID UNIMPORTED FILE`,
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		w, err := LoadWorld(ctx, WorldOptions{
			WorkingDir: dir,
			Targets:    []string{"editions_2026.proto"},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := w.Compile(ctx, "editions_2026.proto")
		if err != nil {
			t.Fatalf("Compile(editions_2026.proto): %v", err)
		}
		fds := res.DescriptorSet(DescriptorSetOptions{RetainOptions: true})
		var modernFDP *descriptorpb.FileDescriptorProto
		for _, f := range fds.File {
			if f.GetName() == "editions_2023.proto" {
				modernFDP = f
				break
			}
		}
		if modernFDP == nil {
			t.Fatal("editions_2023.proto missing from FileDescriptorSet")
		}
		if modernFDP.GetSourceCodeInfo() == nil || len(modernFDP.GetSourceCodeInfo().GetLocation()) == 0 {
			t.Fatal("SourceCodeInfo was not preserved")
		}
		// Verify source-retention custom option `(acme.v1.internal_doc)` (tag 51001) is retained when RetainOptions is true
		// and stripped by default when RetainOptions is false!
		_, typesReg, err := res.IsolatedRegistry()
		if err != nil {
			t.Fatal(err)
		}
		extType, err := typesReg.FindExtensionByName("acme.v1.internal_doc")
		if err != nil {
			t.Fatalf("FindExtensionByName(acme.v1.internal_doc): %v", err)
		}
		rtExtType, err := typesReg.FindExtensionByName("acme.v1.runtime_tag")
		if err != nil {
			t.Fatalf("FindExtensionByName(acme.v1.runtime_tag): %v", err)
		}
		msgOpts := proto.Clone(modernFDP.MessageType[0].GetOptions()).(*descriptorpb.MessageOptions)
		rawOpts, err := proto.Marshal(msgOpts)
		if err != nil {
			t.Fatal(err)
		}
		decodedOpts := &descriptorpb.MessageOptions{}
		if err := (proto.UnmarshalOptions{Resolver: typesReg}).Unmarshal(rawOpts, decodedOpts); err != nil {
			t.Fatal(err)
		}
		gotDoc := decodedOpts.ProtoReflect().Get(extType.TypeDescriptor()).String()
		if gotDoc != "retained in source descriptor" {
			t.Fatalf("RETENTION_SOURCE option = %q, want %q", gotDoc, "retained in source descriptor")
		}

		defaultFDS := res.DescriptorSet(DescriptorSetOptions{})
		var defaultModern *descriptorpb.FileDescriptorProto
		for _, f := range defaultFDS.File {
			if f.GetName() == "editions_2023.proto" {
				defaultModern = f
				break
			}
		}
		if defaultModern == nil {
			t.Fatal("editions_2023.proto missing from default FileDescriptorSet")
		}
		rawDefOpts, err := proto.Marshal(defaultModern.MessageType[0].GetOptions())
		if err != nil {
			t.Fatal(err)
		}
		decodedDefOpts := &descriptorpb.MessageOptions{}
		if err := (proto.UnmarshalOptions{Resolver: typesReg}).Unmarshal(rawDefOpts, decodedDefOpts); err != nil {
			t.Fatal(err)
		}
		if decodedDefOpts.ProtoReflect().Has(extType.TypeDescriptor()) {
			t.Fatalf("default DescriptorSet should strip RETENTION_SOURCE internal_doc")
		}
		if gotRT := decodedDefOpts.ProtoReflect().Get(rtExtType.TypeDescriptor()).String(); gotRT != "v1" {
			t.Fatalf("default DescriptorSet runtime_tag = %q, want \"v1\"", gotRT)
		}
	})

	t.Run("reports all unsatisfied imports deterministically and rejects ambiguous non-WKT providers", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte("module: github.com/acme/missing\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "b.proto"), []byte(
			"syntax = \"proto3\";\nimport \"z_missing.proto\";\nimport \"a_missing.proto\";\nmessage B {}\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.proto"), []byte(
			"syntax = \"proto3\";\nimport \"b.proto\";\nimport \"m_missing.proto\";\nmessage A {}\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}

		w, err := LoadWorld(ctx, WorldOptions{WorkingDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		_, err = w.Compile(ctx)
		var unsat *UnsatisfiedImportError
		if !errors.As(err, &unsat) {
			t.Fatalf("expected UnsatisfiedImportError, got %v", err)
		}
		wantUnsat := []UnsatisfiedImport{
			{Module: "github.com/acme/missing", File: "a.proto", Import: "m_missing.proto"},
			{Module: "github.com/acme/missing", File: "b.proto", Import: "a_missing.proto"},
			{Module: "github.com/acme/missing", File: "b.proto", Import: "z_missing.proto"},
		}
		if !slices.Equal(unsat.Imports, wantUnsat) {
			t.Fatalf("Unsatisfied = %+v, want %+v", unsat.Imports, wantUnsat)
		}

		// Ambiguous non-WKT import across two `-I` roots:
		r1 := filepath.Join(t.TempDir(), "inc1")
		r2 := filepath.Join(t.TempDir(), "inc2")
		for _, r := range []string{r1, r2} {
			if err := os.MkdirAll(filepath.Join(r, "shared"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(r, "shared", "dup.proto"), []byte("syntax = \"proto3\"; message Dup {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ambW, err := LoadWorld(ctx, WorldOptions{
			WorkingDir:  r1,
			IncludeDirs: []string{r1, r2},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ambW.Compile(ctx)
		var ambErr *AmbiguousImportError
		if !errors.As(err, &ambErr) || len(ambErr.Paths) != 1 || ambErr.Paths[0].Path != "shared/dup.proto" || len(ambErr.Paths[0].Providers) != 2 {
			t.Fatalf("expected AmbiguousImportError naming both providers, got %v", err)
		}

		// Unsatisfied imports MUST still be reported deterministically even when the importing file
		// also has a downstream syntax error, and syntax diagnostics must use 1-based line:col!
		synUnsatDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(synUnsatDir, "pb.yaml"), []byte("module: github.com/acme/synunsat\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(synUnsatDir, "bad.proto"), []byte(
			"syntax = \"proto3\";\nimport \"missing_dep.proto\";\nmessage Broken {\n  string x =\n}\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		synUnsatW, err := LoadWorld(ctx, WorldOptions{WorkingDir: synUnsatDir})
		if err != nil {
			t.Fatal(err)
		}
		_, err = synUnsatW.Compile(ctx)
		if !errors.As(err, &unsat) || len(unsat.Imports) != 1 || unsat.Imports[0].Import != "missing_dep.proto" {
			t.Fatalf("expected UnsatisfiedImportError before downstream syntax error, got %v", err)
		}

		// Pure syntax error on line 1 must format 1-based `bad_line1.proto:1:` (not 0-based `0:`).
		synOnlyDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(synOnlyDir, "bad_line1.proto"), []byte("{{{ invalid"), 0o644); err != nil {
			t.Fatal(err)
		}
		synOnlyW, err := LoadWorld(ctx, WorldOptions{WorkingDir: synOnlyDir, IncludeDirs: []string{synOnlyDir}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := synOnlyW.Compile(ctx, "bad_line1.proto"); err == nil || !strings.Contains(err.Error(), "bad_line1.proto:1:") {
			t.Fatalf("expected 1-based line location bad_line1.proto:1:, got %v", err)
		}
	})
}

func ensureGlobalPoisonRegistered(t testing.TB) {
	t.Helper()
	if _, err := protoregistry.GlobalFiles.FindFileByPath("poison/v1/global_canary.proto"); err == nil {
		return
	}
	canaryFDP := &descriptorpb.FileDescriptorProto{
		Syntax:  proto.String("proto2"),
		Name:    proto.String("poison/v1/global_canary.proto"),
		Package: proto.String("poison.v1"),
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("GlobalCanary"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:   proto.String("secret"),
						Number: proto.Int32(1),
						Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:   descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
					},
				},
				ExtensionRange: []*descriptorpb.DescriptorProto_ExtensionRange{
					{Start: proto.Int32(100), End: proto.Int32(1000)},
				},
			},
		},
		Extension: []*descriptorpb.FieldDescriptorProto{
			{
				Name:     proto.String("global_poison_ext"),
				Extendee: proto.String(".poison.v1.GlobalCanary"),
				Number:   proto.Int32(777),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			},
		},
	}
	canaryFD, err := protodesc.NewFile(canaryFDP, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatalf("protodesc.NewFile(canary): %v", err)
	}
	if err := protoregistry.GlobalFiles.RegisterFile(canaryFD); err != nil {
		t.Fatalf("GlobalFiles.RegisterFile: %v", err)
	}
	if err := protoregistry.GlobalTypes.RegisterMessage(dynamicpb.NewMessageType(canaryFD.Messages().Get(0))); err != nil {
		t.Fatalf("GlobalTypes.RegisterMessage: %v", err)
	}
	if err := protoregistry.GlobalTypes.RegisterExtension(dynamicpb.NewExtensionType(canaryFD.Extensions().Get(0))); err != nil {
		t.Fatalf("GlobalTypes.RegisterExtension: %v", err)
	}
}

func TestRegistryIsolationInvariant(t *testing.T) {
	ensureGlobalPoisonRegistered(t)
	ctx := context.Background()

	beforeFiles := protoregistry.GlobalFiles.NumFiles()

	rapid.Check(t, func(rt *rapid.T) {
		pkgSuffix := rapid.SampledFrom([]string{"alpha", "beta", "gamma"}).Draw(rt, "pkg")
		extTag := rapid.IntRange(200, 500).Draw(rt, "extTag")
		dir := t.TempDir()

		protoSrc := `syntax = "proto2";
package iso.` + pkgSuffix + `;
import "google/protobuf/any.proto";

message Box {
  optional google.protobuf.Any item = 1;
  extensions 100 to 900;
}

extend Box {
  optional string local_ext = ` + strings.TrimSpace(protoStringInt(extTag)) + `;
}
`
		if err := os.WriteFile(filepath.Join(dir, "box.proto"), []byte(protoSrc), 0o644); err != nil {
			rt.Fatal(err)
		}
		//Also create a second schema defining `poison.v1.GlobalCanary` WITHOUT extension 777 so we prove
		// `Convert` NEVER reads `global_poison_ext` (777) from `protoregistry.GlobalTypes`!
		localCanarySrc := `syntax = "proto2";
package poison.v1;
message GlobalCanary {
  optional string secret = 1;
  extensions 100 to 1000;
}
`
		if err := os.WriteFile(filepath.Join(dir, "local_canary.proto"), []byte(localCanarySrc), 0o644); err != nil {
			rt.Fatal(err)
		}

		w, err := LoadWorld(ctx, WorldOptions{WorkingDir: dir})
		if err != nil {
			rt.Fatal(err)
		}
		res, err := w.Compile(ctx, "box.proto")
		if err != nil {
			rt.Fatal(err)
		}
		_, isoTypes, err := res.IsolatedRegistry()
		if err != nil {
			rt.Fatal(err)
		}
		if _, err := isoTypes.FindMessageByName("poison.v1.GlobalCanary"); !errors.Is(err, protoregistry.NotFound) {
			rt.Fatalf("isolated registry resolved poison.v1.GlobalCanary")
		}

		// 1. `GlobalFiles` count MUST NOT change after compiling dynamic schemas!
		if gotFiles := protoregistry.GlobalFiles.NumFiles(); gotFiles != beforeFiles {
			rt.Fatalf("GlobalFiles mutated: count %d != %d", gotFiles, beforeFiles)
		}
		if _, err := protoregistry.GlobalTypes.FindExtensionByName(protoreflect.FullName("iso." + pkgSuffix + ".local_ext")); !errors.Is(err, protoregistry.NotFound) {
			rt.Fatalf("local extension leaked into GlobalTypes")
		}

		// 2. Attempting to convert `iso.<pkg>.Box` containing an `Any` with `@type: type.googleapis.com/poison.v1.GlobalCanary`
		// MUST FAIL CLOSED because `local_canary.proto` was NOT in `box.proto`'s compiled closure (even though `poison.v1.GlobalCanary` IS in `GlobalTypes`!).
		poisonJSON := []byte(`{"item": {"@type": "type.googleapis.com/poison.v1.GlobalCanary", "secret": "leak"}}`)
		var out bytes.Buffer
		err = Convert(ctx, ConvertOptions{
			World:   WorldOptions{WorkingDir: dir},
			Targets: []string{"box.proto"},
			Type:    "iso." + pkgSuffix + ".Box",
			From:    EncodingJSON,
			To:      EncodingBin,
			Stdin:   bytes.NewReader(poisonJSON),
			Stdout:  &out,
		})
		if err == nil {
			rt.Fatalf("Convert resolved GlobalCanary from protoregistry.GlobalTypes instead of isolated registry!")
		}

		// 3. Attempting to decode `poison.v1.GlobalCanary` JSON or textproto using `[poison.v1.global_poison_ext]`
		// against `local_canary.proto` MUST FAIL CLOSED because extension 777 exists only in `GlobalTypes`, not `local_canary.proto`!
		err = Convert(ctx, ConvertOptions{
			World:   WorldOptions{WorkingDir: dir},
			Targets: []string{"local_canary.proto"},
			Type:    "poison.v1.GlobalCanary",
			From:    EncodingJSON,
			To:      EncodingBin,
			Stdin:   bytes.NewReader([]byte(`{"[poison.v1.global_poison_ext]": "leak"}`)),
			Stdout:  &out,
		})
		if err == nil {
			rt.Fatalf("Convert(JSON) resolved global_poison_ext from protoregistry.GlobalTypes!")
		}
		err = Convert(ctx, ConvertOptions{
			World:   WorldOptions{WorkingDir: dir},
			Targets: []string{"local_canary.proto"},
			Type:    "poison.v1.GlobalCanary",
			From:    EncodingTextproto,
			To:      EncodingBin,
			Stdin:   bytes.NewReader([]byte(`[poison.v1.global_poison_ext]: "leak"`)),
			Stdout:  &out,
		})
		if err == nil {
			rt.Fatalf("Convert(textproto) resolved global_poison_ext from protoregistry.GlobalTypes!")
		}
	})
}

func protoStringInt(n int) string {
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestBuildExportConvertAndListFiles(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cache, err := fetch.NewCache(filepath.Join(tmp, "cache"))
	if err != nil {
		t.Fatal(err)
	}

	// External dep 1 (`github.com/acme/base@v1.0.0`, `root: proto`, with executable bit, symlink, and rules file in zip!)
	basePin := storeExternalModuleInCache(t, cache, "github.com/acme/base", "v1.0.0", "proto", nil, false, []mod.ArchiveFile{
		{
			Path: "proto/acme/base/v1/base.proto",
			Kind: mod.KindFile,
			Exec: true, // executable bit in archive must materialize as 0644 on export!
			Data: []byte("syntax = \"proto3\";\npackage acme.base.v1;\nmessage BaseId { string id = 1; }\n"),
		},
		{
			Path: "proto/acme/base/v1/extra_unused.proto",
			Kind: mod.KindFile,
			Data: []byte("syntax = \"proto3\";\npackage acme.base.v1;\nmessage ExtraUnused { int32 v = 1; }\n"),
		},
		{
			Path: "proto/acme/base/v1/style.rules.yaml",
			Kind: mod.KindFile,
			Data: []byte("celEnv: 1\nrules: []\n"),
		},
		{
			Path: "proto/acme/base/v1/sym.proto",
			Kind: mod.KindSymlink,
			Data: []byte("base.proto"),
		},
	})

	// External dep 2 (`github.com/acme/mid@v1.0.0`) importing `github.com/acme/base@v1.0.0`.
	midPin := storeExternalModuleInCache(t, cache, "github.com/acme/mid", "v1.0.0", ".", map[string]string{
		"github.com/acme/base": "v1.0.0",
	}, false, []mod.ArchiveFile{
		{
			Path: "acme/mid/v1/mid.proto",
			Kind: mod.KindFile,
			Data: []byte("syntax = \"proto3\";\npackage acme.mid.v1;\nimport \"acme/base/v1/base.proto\";\nmessage Mid { acme.base.v1.BaseId base = 1; }\n"),
		},
	})

	// Local directory replacement (`github.com/acme/localdep`).
	localDepDir := filepath.Join(tmp, "localdep")
	if err := os.MkdirAll(filepath.Join(localDepDir, "acme", "local", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDepDir, "acme", "local", "v1", "local.proto"), []byte(
		"syntax = \"proto3\";\npackage acme.local.v1;\nmessage LocalNote { string text = 1; }\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	// Main standalone module (`github.com/acme/app`, `root: proto`).
	appDir := filepath.Join(tmp, "app")
	if err := os.MkdirAll(filepath.Join(appDir, "proto", "acme", "app", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "pb.yaml"), []byte(`module: github.com/acme/app
root: proto
deps:
  github.com/acme/localdep: v1.0.0
  github.com/acme/mid: v1.0.0
replace:
  github.com/acme/localdep: ../localdep
`), 0o644); err != nil {
		t.Fatal(err)
	}
	pbtest.WriteLockFile(t, filepath.Join(appDir, "pb.lock"), basePin, midPin)

	if err := os.WriteFile(filepath.Join(appDir, "proto", "acme", "app", "v1", "app.proto"), []byte(`syntax = "proto2";
package acme.app.v1;

import "acme/local/v1/local.proto";
import "acme/mid/v1/mid.proto";
import "google/protobuf/any.proto";

// AppEnvelope comment.
message AppEnvelope {
  optional string id = 1;
  optional acme.mid.v1.Mid mid = 2;
  optional acme.local.v1.LocalNote note = 3;
  optional google.protobuf.Any payload = 4;
  extensions 100 to 200;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "proto", "acme", "app", "v1", "ext.proto"), []byte(`syntax = "proto2";
package acme.app.v1;

import "acme/app/v1/app.proto";
import "google/protobuf/descriptor.proto";

extend google.protobuf.MessageOptions {
  optional string build_src_note = 50077 [retention = RETENTION_SOURCE];
}

message EmbeddedDetail {
  option (acme.app.v1.build_src_note) = "secret_build_note";
  optional int64 count = 1;
}

extend AppEnvelope {
  optional string trace_id = 105;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("ListFiles outputs deterministic lexical forward-slash owned paths without compiling", func(t *testing.T) {
		var buf bytes.Buffer
		got, err := ListFiles(ctx, ListFilesOptions{
			World: WorldOptions{WorkingDir: appDir}, // Note: no Cache needed because ListFiles skips external deps!
		}, &buf)
		if err != nil {
			t.Fatalf("ListFiles: %v", err)
		}
		want := []string{
			"proto/acme/app/v1/app.proto",
			"proto/acme/app/v1/ext.proto",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("ListFiles = %v, want %v", got, want)
		}
		if buf.String() != "proto/acme/app/v1/app.proto\nproto/acme/app/v1/ext.proto\n" {
			t.Fatalf("ListFiles output = %q", buf.String())
		}
	})

	var builtBinpbPath string
	t.Run("Build emits deterministic topological FileDescriptorSet with --exclude-imports and --exclude-source-info", func(t *testing.T) {
		// Reject overwriting a `.proto` file, trailing-slash directory output, or symlink output.
		if _, err := Build(ctx, BuildOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache},
			Output: "bad.proto",
		}); !errors.Is(err, ErrOutputTarget) {
			t.Fatalf("expected ErrOutputTarget on .proto output, got %v", err)
		}
		if _, err := Build(ctx, BuildOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache},
			Output: filepath.Join(tmp, "dir-out") + string(filepath.Separator),
		}); !errors.Is(err, ErrOutputTarget) {
			t.Fatalf("expected ErrOutputTarget on trailing-slash directory output, got %v", err)
		}
		realTarget := filepath.Join(tmp, "real-target.binpb")
		if err := os.WriteFile(realTarget, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		symOut := filepath.Join(tmp, "sym-out.binpb")
		if err := os.Symlink(realTarget, symOut); err == nil {
			if _, bErr := Build(ctx, BuildOptions{
				World:  WorldOptions{WorkingDir: appDir, Cache: cache},
				Output: symOut,
			}); !errors.Is(bErr, ErrOutputTarget) {
				t.Fatalf("expected ErrOutputTarget on symlink output, got %v", bErr)
			}
			afterReal, rErr := os.ReadFile(realTarget)
			if rErr != nil || string(afterReal) != "keep" {
				t.Fatalf("symlink output target was unexpectedly modified")
			}
		}

		builtBinpbPath = filepath.Join(tmp, "app.binpb")
		fdsFile, err := Build(ctx, BuildOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Output: builtBinpbPath,
		})
		if err != nil {
			t.Fatalf("Build(-o file): %v", err)
		}

		// Build to `-` (stdout) and verify byte-identical deterministic wire output!
		var stdoutBuf bytes.Buffer
		_, err = Build(ctx, BuildOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Output: "-",
			Stdout: &stdoutBuf,
		})
		if err != nil {
			t.Fatalf("Build(-o -): %v", err)
		}
		diskBytes, err := os.ReadFile(builtBinpbPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(diskBytes, stdoutBuf.Bytes()) {
			t.Fatal("Build(-o file) and Build(-o -) are not byte-identical")
		}

		// Verify strict topological order: every dependency appears strictly before its importer!
		pos := make(map[string]int, len(fdsFile.File))
		for i, f := range fdsFile.File {
			pos[f.GetName()] = i
			if f.GetSourceCodeInfo() == nil {
				t.Fatalf("expected SourceCodeInfo on %s by default", f.GetName())
			}
			for _, dep := range f.GetDependency() {
				depIdx, seen := pos[dep]
				if !seen || depIdx >= i {
					t.Fatalf("file %s at index %d appeared before its dependency %s", f.GetName(), i, dep)
				}
			}
		}

		// Verify --exclude-imports and --exclude-source-info:
		var strippedBuf bytes.Buffer
		fdsStripped, err := Build(ctx, BuildOptions{
			World:             WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Output:            "-",
			Stdout:            &strippedBuf,
			ExcludeImports:    true,
			ExcludeSourceInfo: true,
		})
		if err != nil {
			t.Fatalf("Build(exclude flags): %v", err)
		}
		var names []string
		for _, f := range fdsStripped.File {
			names = append(names, f.GetName())
			if f.GetSourceCodeInfo() != nil {
				t.Fatalf("SourceCodeInfo not stripped on %s", f.GetName())
			}
		}
		// `app.proto` must precede `ext.proto` because `ext.proto` imports `app.proto`!
		if !slices.Equal(names, []string{"acme/app/v1/app.proto", "acme/app/v1/ext.proto"}) {
			t.Fatalf("ExcludeImports files = %v, want [acme/app/v1/app.proto acme/app/v1/ext.proto]", names)
		}
		// Default Build must strip RETENTION_SOURCE `build_src_note` ("secret_build_note"),
		// while `RetainOptions: true` preserves it!
		if bytes.Contains(strippedBuf.Bytes(), []byte("secret_build_note")) {
			t.Fatalf("Build without RetainOptions leaked RETENTION_SOURCE option bytes")
		}
		var retainedBuf bytes.Buffer
		if _, err := Build(ctx, BuildOptions{
			World:          WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Output:         "-",
			Stdout:         &retainedBuf,
			ExcludeImports: true,
			RetainOptions:  true,
		}); err != nil {
			t.Fatalf("Build(RetainOptions: true): %v", err)
		}
		if !bytes.Contains(retainedBuf.Bytes(), []byte("secret_build_note")) {
			t.Fatalf("Build(RetainOptions: true) did not preserve RETENTION_SOURCE option bytes")
		}
	})

	t.Run("Export enforces containment, --all, --exclude, and regular 0644 atomic materialization", func(t *testing.T) {
		// 1. Reject output path inside owned module directory.
		if _, err := Export(ctx, ExportOptions{
			World:     WorldOptions{WorkingDir: appDir, Cache: cache},
			OutputDir: filepath.Join(appDir, "exported"),
		}); !errors.Is(err, ErrExportPolicy) {
			t.Fatalf("expected ErrExportPolicy exporting inside owned module dir, got %v", err)
		}

		// 2. Reject --exclude on owned module or replaced module.
		if _, err := Export(ctx, ExportOptions{
			World:     WorldOptions{WorkingDir: appDir, Cache: cache},
			OutputDir: filepath.Join(tmp, "exp-bad1"),
			Exclude:   []string{"github.com/acme/app"},
		}); !errors.Is(err, ErrExportPolicy) {
			t.Fatalf("expected ErrExportPolicy excluding owned module, got %v", err)
		}
		if _, err := Export(ctx, ExportOptions{
			World:     WorldOptions{WorkingDir: appDir, Cache: cache},
			OutputDir: filepath.Join(tmp, "exp-bad2"),
			Exclude:   []string{"github.com/acme/localdep"},
		}); !errors.Is(err, ErrExportPolicy) {
			t.Fatalf("expected ErrExportPolicy excluding replaced module, got %v", err)
		}

		// 3. Default closure export excluding `github.com/acme/mid` (note: transitive `acme/base/v1/base.proto`
		// imported by `mid` MUST still be exported because `github.com/acme/base` was NOT excluded, while
		// unimported `extra_unused.proto`, WKTs, `pb.yaml`, `*.rules.yaml`, and symlinks are omitted!).
		expClosureDir := filepath.Join(tmp, "exp-closure")
		resClosure, err := Export(ctx, ExportOptions{
			World:     WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			OutputDir: expClosureDir,
			Exclude:   []string{"github.com/acme/mid"},
		})
		if err != nil {
			t.Fatalf("Export(closure -exclude mid): %v", err)
		}
		wantClosureExport := []string{
			"acme/app/v1/app.proto",
			"acme/app/v1/ext.proto",
			"acme/base/v1/base.proto",
			"acme/local/v1/local.proto",
		}
		if !slices.Equal(resClosure.Files, wantClosureExport) {
			t.Fatalf("Export(closure) files = %v, want %v", resClosure.Files, wantClosureExport)
		}
		// Check 0644 non-executable regular file mode even though `base.proto` had `100755` in archive!
		baseExported := filepath.Join(expClosureDir, "acme", "base", "v1", "base.proto")
		st, err := os.Lstat(baseExported)
		if err != nil {
			t.Fatal(err)
		}
		if !st.Mode().IsRegular() {
			t.Fatalf("exported base.proto is not regular: %v", st.Mode())
		}
		if runtime.GOOS != "windows" && st.Mode().Perm() != 0o644 {
			t.Fatalf("exported base.proto mode = %04o, want 0644", st.Mode().Perm())
		}

		// 4. `--all` includes `acme/base/v1/extra_unused.proto` and `acme/mid/v1/mid.proto`, still never writing WKTs/rules/pb.yaml/symlinks.
		expAllDir := filepath.Join(tmp, "exp-all")
		resAll, err := Export(ctx, ExportOptions{
			World:     WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			OutputDir: expAllDir,
			All:       true,
		})
		if err != nil {
			t.Fatalf("Export(--all): %v", err)
		}
		wantAllExport := []string{
			"acme/app/v1/app.proto",
			"acme/app/v1/ext.proto",
			"acme/base/v1/base.proto",
			"acme/base/v1/extra_unused.proto",
			"acme/local/v1/local.proto",
			"acme/mid/v1/mid.proto",
		}
		if !slices.Equal(resAll.Files, wantAllExport) {
			t.Fatalf("Export(--all) files = %v, want %v", resAll.Files, wantAllExport)
		}

		// 5. Trailing slash on OutputDir succeeds cleanly.
		expSlashDir := filepath.Join(tmp, "exp-slash") + string(filepath.Separator)
		resSlash, err := Export(ctx, ExportOptions{
			World:     WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			OutputDir: expSlashDir,
		})
		if err != nil {
			t.Fatalf("Export(trailing slash OutputDir): %v", err)
		}
		if len(resSlash.Files) == 0 {
			t.Fatal("Export(trailing slash OutputDir) wrote zero files")
		}
	})

	t.Run("Convert round-trips bin, json, and textproto with Any, custom extensions, --descriptor-set, and unknown-field enforcement", func(t *testing.T) {
		inputJSON := []byte(`{
  "id": "env-42",
  "mid": {
    "base": {
      "id": "base-7"
    }
  },
  "note": {
    "text": "hello"
  },
  "payload": {
    "@type": "type.googleapis.com/acme.app.v1.EmbeddedDetail",
    "count": "99"
  },
  "[acme.app.v1.trace_id]": "trace-xyz"
}`)

		// 1. json -> bin (compiling source closure)
		var binBuf bytes.Buffer
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Type:   "acme.app.v1.AppEnvelope",
			From:   EncodingJSON,
			To:     EncodingBin,
			Stdin:  bytes.NewReader(inputJSON),
			Stdout: &binBuf,
		}); err != nil {
			t.Fatalf("Convert(json->bin): %v", err)
		}

		// 2. bin -> textproto (using prebuilt --descriptor-set from Build!)
		var textBuf1, textBuf2 bytes.Buffer
		for _, tb := range []*bytes.Buffer{&textBuf1, &textBuf2} {
			if err := Convert(ctx, ConvertOptions{
				World:         WorldOptions{WorkingDir: tmp},
				DescriptorSet: builtBinpbPath,
				Type:          ".acme.app.v1.AppEnvelope",
				From:          EncodingBin,
				To:            EncodingTextproto,
				Stdin:         bytes.NewReader(binBuf.Bytes()),
				Stdout:        tb,
			}); err != nil {
				t.Fatalf("Convert(bin->textproto --descriptor-set): %v", err)
			}
		}
		if !bytes.Equal(textBuf1.Bytes(), textBuf2.Bytes()) {
			t.Fatalf("textproto output is not deterministic:\n1:\n%s\n2:\n%s", textBuf1.String(), textBuf2.String())
		}
		if !strings.Contains(textBuf1.String(), "[acme.app.v1.trace_id]: \"trace-xyz\"") ||
			!strings.Contains(textBuf1.String(), "[type.googleapis.com/acme.app.v1.EmbeddedDetail]") {
			t.Fatalf("textproto missing custom extension or expanded Any:\n%s", textBuf1.String())
		}

		// 3. textproto -> json -> bin round-trip produces byte-identical deterministic binary!
		var jsonOutBuf bytes.Buffer
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Type:   "acme.app.v1.AppEnvelope",
			From:   EncodingTextproto,
			To:     EncodingJSON,
			Stdin:  bytes.NewReader(textBuf1.Bytes()),
			Stdout: &jsonOutBuf,
		}); err != nil {
			t.Fatalf("Convert(textproto->json): %v", err)
		}
		var binBuf2 bytes.Buffer
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Type:   "acme.app.v1.AppEnvelope",
			From:   EncodingJSON,
			To:     EncodingBin,
			Stdin:  bytes.NewReader(jsonOutBuf.Bytes()),
			Stdout: &binBuf2,
		}); err != nil {
			t.Fatalf("Convert(json->bin round2): %v", err)
		}
		if !bytes.Equal(binBuf.Bytes(), binBuf2.Bytes()) {
			t.Fatal("round-tripped binary payload differs")
		}

		// 4. Unknown fields MUST fail closed across JSON, textproto, AND binary wire format unless `--allow-unknown` is passed!
		unknownJSON := []byte(`{"id": "env-42", "no_such_field": 123}`)
		var sink bytes.Buffer
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Type:   "acme.app.v1.AppEnvelope",
			From:   EncodingJSON,
			To:     EncodingBin,
			Stdin:  bytes.NewReader(unknownJSON),
			Stdout: &sink,
		}); !errors.Is(err, ErrUnknownField) {
			t.Fatalf("expected ErrUnknownField on unknown JSON field, got %v", err)
		}

		// Append unknown wire tag 555 (varint 1) directly to `binBuf`:
		binWithUnknown := slices.Clone(binBuf.Bytes())
		binWithUnknown = protowire.AppendTag(binWithUnknown, 555, protowire.VarintType)
		binWithUnknown = protowire.AppendVarint(binWithUnknown, 1)

		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Type:   "acme.app.v1.AppEnvelope",
			From:   EncodingBin,
			To:     EncodingJSON,
			Stdin:  bytes.NewReader(binWithUnknown),
			Stdout: &sink,
		}); !errors.Is(err, ErrUnknownField) {
			t.Fatalf("expected ErrUnknownField on unknown binary wire tag, got %v", err)
		}

		// With `AllowUnknown: true`, both unknown JSON and unknown binary wire tags succeed and emit clean canonical output!
		sink.Reset()
		if err := Convert(ctx, ConvertOptions{
			World:        WorldOptions{WorkingDir: appDir, Cache: cache, Locked: true},
			Type:         "acme.app.v1.AppEnvelope",
			From:         EncodingBin,
			To:           EncodingTextproto,
			Stdin:        bytes.NewReader(binWithUnknown),
			Stdout:       &sink,
			AllowUnknown: true,
		}); err != nil {
			t.Fatalf("Convert(AllowUnknown=true on binary): %v", err)
		}
		if strings.Contains(sink.String(), "555:") {
			t.Fatalf("unknown wire tag 555 leaked into canonical textproto under AllowUnknown:\n%s", sink.String())
		}

		// 5. Unimported syntactically valid sibling `.proto` with a linker/type error does not block Convert on a valid target message,
		// empty-payload `google.protobuf.Any` round-trips cleanly, and unknown `Any` type URLs return ErrUnknownField.
		convDir := filepath.Join(tmp, "conv-sibling")
		if err := os.MkdirAll(convDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(convDir, "good.proto"), []byte(`syntax = "proto3";
package acme.conv.v1;
import "google/protobuf/any.proto";
message Target {
  google.protobuf.Any detail = 1;
}
message EmptyDetail {}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(convDir, "unimported_broken_type.proto"), []byte(`syntax = "proto3";
package acme.conv.v1;
message BrokenSibling {
  NoSuchMessage broken = 1;
}
`), 0o644); err != nil {
			t.Fatal(err)
		}

		emptyAnyJSON := []byte(`{"detail": {"@type": "type.googleapis.com/acme.conv.v1.EmptyDetail"}}`)
		var emptyAnyBin, emptyAnyTxt, emptyAnyJSON2 bytes.Buffer
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: convDir},
			Type:   "acme.conv.v1.Target",
			From:   EncodingJSON,
			To:     EncodingBin,
			Stdin:  bytes.NewReader(emptyAnyJSON),
			Stdout: &emptyAnyBin,
		}); err != nil {
			t.Fatalf("Convert(empty Any with broken sibling, json->bin): %v", err)
		}
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: convDir},
			Type:   "acme.conv.v1.Target",
			From:   EncodingBin,
			To:     EncodingTextproto,
			Stdin:  bytes.NewReader(emptyAnyBin.Bytes()),
			Stdout: &emptyAnyTxt,
		}); err != nil {
			t.Fatalf("Convert(empty Any, bin->textproto): %v", err)
		}
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: convDir},
			Type:   "acme.conv.v1.Target",
			From:   EncodingTextproto,
			To:     EncodingJSON,
			Stdin:  bytes.NewReader(emptyAnyTxt.Bytes()),
			Stdout: &emptyAnyJSON2,
		}); err != nil {
			t.Fatalf("Convert(empty Any, textproto->json): %v", err)
		}

		unknownAnyJSON := []byte(`{"detail": {"@type": "type.googleapis.com/acme.conv.v1.DoesNotExist"}}`)
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: convDir},
			Type:   "acme.conv.v1.Target",
			From:   EncodingJSON,
			To:     EncodingBin,
			Stdin:  bytes.NewReader(unknownAnyJSON),
			Stdout: &sink,
		}); !errors.Is(err, ErrUnknownField) {
			t.Fatalf("expected ErrUnknownField on unknown JSON Any type URL, got %v", err)
		}
		unknownAnyTxt := []byte("detail: {\n  [type.googleapis.com/acme.conv.v1.DoesNotExist]: {}\n}\n")
		if err := Convert(ctx, ConvertOptions{
			World:  WorldOptions{WorkingDir: convDir},
			Type:   "acme.conv.v1.Target",
			From:   EncodingTextproto,
			To:     EncodingBin,
			Stdin:  bytes.NewReader(unknownAnyTxt),
			Stdout: &sink,
		}); !errors.Is(err, ErrUnknownField) {
			t.Fatalf("expected ErrUnknownField on unknown textproto Any type URL, got %v", err)
		}
	})
}

func TestCompileEmbeddedWellKnownFilesMapIsolation(t *testing.T) {
	m1, err := CompileEmbeddedWellKnownFiles()
	if err != nil {
		t.Fatalf("CompileEmbeddedWellKnownFiles: %v", err)
	}
	wantLen := len(WellKnownPaths())
	if len(m1) != wantLen {
		t.Fatalf("got %d WKTs, want %d", len(m1), wantLen)
	}
	delete(m1, "google/protobuf/timestamp.proto")
	m1["poison.proto"] = nil

	m2, err := CompileEmbeddedWellKnownFiles()
	if err != nil {
		t.Fatalf("second CompileEmbeddedWellKnownFiles: %v", err)
	}
	if len(m2) != wantLen {
		t.Fatalf("mutating returned map poisoned memoized cache: got %d entries, want %d", len(m2), wantLen)
	}
	if m2["google/protobuf/timestamp.proto"] == nil {
		t.Fatal("google/protobuf/timestamp.proto missing after caller map mutation")
	}
	if _, poisoned := m2["poison.proto"]; poisoned {
		t.Fatal("poison.proto leaked across CompileEmbeddedWellKnownFiles calls")
	}
}

func TestLocalReplaceRejectsMiscasedManifest(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)
	repDir := filepath.Join(sb.BaseDir, "local_rep")
	pbtest.WriteFilesIn(t, repDir, map[string]string{
		"PB.YAML":   "module: example.com/ext/rep\n",
		"rep.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage Rep {}\n",
	})
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": "module: example.com/acme/app\ndeps:\n  example.com/ext/rep: v1.0.0\nreplace:\n  example.com/ext/rep: ../local_rep\n",
		"a.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"rep.proto\";\nmessage A { ext.v1.Rep r = 1; }\n",
	})
	_, err := LoadWorld(ctx, WorldOptions{
		WorkingDir: sb.WorkDir,
		Cache:      sb.Cache,
		Getenv:     sb.Getenv,
	})
	if !errors.Is(err, mod.ErrArchiveEntry) {
		t.Fatalf("expected LoadWorld to reject PB.YAML in local replace dir with mod.ErrArchiveEntry, got %v", err)
	}
}

func TestWorldCompileWorkspaceManifestDescriptorSetFallback(t *testing.T) {
	ctx := context.Background()

	// 1. Build a slim `--exclude-imports` descriptor_set (`audit/v1/ext.proto`) that itself imports
	//    a workspace `.proto` file (`shared/v1/meta.proto`) so transitive descriptor -> source chaining is exercised!
	dsSrcDir := t.TempDir()
	pbtest.WriteFilesIn(t, dsSrcDir, map[string]string{
		"pb.yaml": "module: example.com/acme/audit\n",
		"shared/v1/meta.proto": `edition = "2024";
package shared.v1;

export message AuditMeta {
  string region = 1;
}
`,
		"audit/v1/ext.proto": `edition = "2024";
package audit.v1;

import "google/protobuf/descriptor.proto";
import "shared/v1/meta.proto";

extend google.protobuf.MessageOptions {
  shared.v1.AuditMeta meta = 53210;
}
`,
	})
	dsWorld, err := LoadWorld(ctx, WorldOptions{WorkingDir: dsSrcDir})
	if err != nil {
		t.Fatal(err)
	}
	dsRes, err := dsWorld.CompileEntries(ctx, []string{"audit/v1/ext.proto"})
	if err != nil {
		t.Fatal(err)
	}
	slimBinpb, err := proto.Marshal(dsRes.DescriptorSet(DescriptorSetOptions{
		ExcludeImports: true,
		RetainOptions:  true,
	}))
	if err != nil {
		t.Fatal(err)
	}

	// 2. Create a 3-member workspace where `apis/ledger` declares `descriptor_set: descriptors/audit_v1.binpb`,
	//    `apis/shared` provides `shared/v1/meta.proto` as `.proto` source, and `apis/catalog` (with NO `inputs`!)
	//    imports `acme/ledger/v1/ledger.proto`.
	wsDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work":             "use:\n  - apis/shared\n  - apis/ledger\n  - apis/catalog\n",
		"apis/shared/pb.yaml": "module: example.com/acme/shared\n",
		"apis/shared/shared/v1/meta.proto": `edition = "2024";
package shared.v1;

export message AuditMeta {
  string region = 1;
}
`,
		"apis/ledger/pb.yaml": `module: example.com/acme/ledger
lint:
  inputs:
    - path: .
    - descriptor_set: descriptors/audit_v1.binpb
`,
		"apis/ledger/acme/ledger/v1/ledger.proto": `edition = "2024";
package acme.ledger.v1;

import option "audit/v1/ext.proto";

export message LedgerEntry {
  option (audit.v1.meta) = { region: "eu-central" };
  string entry_id = 1;
}
`,
		"apis/catalog/pb.yaml": "module: example.com/acme/catalog\n",
		"apis/catalog/acme/catalog/v1/catalog.proto": `edition = "2024";
package acme.catalog.v1;

import "acme/ledger/v1/ledger.proto";

export message CatalogItem {
  acme.ledger.v1.LedgerEntry entry = 1;
}
`,
	})
	dsDest := filepath.Join(wsDir, "apis", "ledger", "descriptors", "audit_v1.binpb")
	if err := os.MkdirAll(filepath.Dir(dsDest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dsDest, slimBinpb, 0o644); err != nil {
		t.Fatal(err)
	}

	wsWorld, err := LoadWorld(ctx, WorldOptions{WorkingDir: wsDir})
	if err != nil {
		t.Fatalf("LoadWorld(ws): %v", err)
	}

	// `Compile` across the whole workspace AND compiling `apis/catalog` alone MUST both succeed!
	catRes, err := wsWorld.CompileEntries(ctx, []string{"acme/catalog/v1/catalog.proto"})
	if err != nil {
		t.Fatalf("CompileEntries(catalog -> ledger -> slim descriptor_set -> shared): %v", err)
	}
	if fd, fErr := catRes.Set.FindFileByPath("audit/v1/ext.proto"); fErr != nil || fd == nil {
		t.Fatalf("expected audit/v1/ext.proto in compiled Set, err=%v", fErr)
	}

	var buildOut bytes.Buffer
	if _, err := Build(ctx, BuildOptions{
		World:  WorldOptions{WorkingDir: wsDir},
		Output: "-",
		Stdout: &buildOut,
	}); err != nil {
		t.Fatalf("Build(workspace with member descriptor_set): %v", err)
	}
	if buildOut.Len() == 0 {
		t.Fatal("expected non-empty FileDescriptorSet from Build")
	}

	// Unsatisfied import NOT in any descriptor_set MUST still fail closed with `ErrUnsatisfiedImport`!
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"apis/catalog/acme/catalog/v1/catalog.proto": `edition = "2024";
package acme.catalog.v1;

import "missing/v1/nope.proto";

export message CatalogItem {}
`,
	})
	wsWorldBad, err := LoadWorld(ctx, WorldOptions{WorkingDir: wsDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wsWorldBad.CompileEntries(ctx, []string{"acme/catalog/v1/catalog.proto"}); !errors.Is(err, ErrUnsatisfiedImport) {
		t.Fatalf("expected ErrUnsatisfiedImport when import is absent from sources and descriptor_sets, got %v", err)
	}
}

func TestCompileEntriesManifestDescriptorSetIsolationAndChaining(t *testing.T) {
	ctx := context.Background()

	// Build two `.binpb` files forming a 3-hop chain:
	//   `app/v1/app.proto` (.proto) -> `hopa/v1/a.proto` (a.binpb) -> `mid/v1/s.proto` (.proto) -> `hopb/v1/b.proto` (b.binpb)
	// plus a broken `.binpb` (`broken/v1/leaf.proto` -> missing `absent/v1/missing.proto`).
	chainBuild := t.TempDir()
	pbtest.WriteFilesIn(t, chainBuild, map[string]string{
		"pb.yaml":              "module: example.com/acme/chainbuild\n",
		"hopb/v1/b.proto":      "syntax = \"proto3\";\npackage hopb.v1;\nmessage HopB { string code = 1; }\n",
		"mid/v1/s.proto":       "syntax = \"proto3\";\npackage mid.v1;\nimport \"hopb/v1/b.proto\";\nmessage MidS { hopb.v1.HopB b = 1; }\n",
		"hopa/v1/a.proto":      "syntax = \"proto3\";\npackage hopa.v1;\nimport \"mid/v1/s.proto\";\nmessage HopA { mid.v1.MidS s = 1; }\n",
		"absent/v1/m.proto":    "syntax = \"proto3\";\npackage absent.v1;\nmessage M {}\n",
		"broken/v1/leaf.proto": "syntax = \"proto3\";\npackage broken.v1;\nimport \"absent/v1/m.proto\";\nmessage Leaf { absent.v1.M m = 1; }\n",
	})
	cbW, err := LoadWorld(ctx, WorldOptions{WorkingDir: chainBuild})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := cbW.CompileEntries(ctx, []string{"hopb/v1/b.proto"})
	if err != nil {
		t.Fatal(err)
	}
	binB, err := proto.Marshal(resB.DescriptorSet(DescriptorSetOptions{ExcludeImports: true}))
	if err != nil {
		t.Fatal(err)
	}
	resBNoSrc, err := proto.Marshal(resB.DescriptorSet(DescriptorSetOptions{ExcludeImports: true, ExcludeSourceInfo: true}))
	if err != nil {
		t.Fatal(err)
	}
	resA, err := cbW.CompileEntries(ctx, []string{"hopa/v1/a.proto"})
	if err != nil {
		t.Fatal(err)
	}
	binA, err := proto.Marshal(resA.DescriptorSet(DescriptorSetOptions{ExcludeImports: true}))
	if err != nil {
		t.Fatal(err)
	}
	resBroken, err := cbW.CompileEntries(ctx, []string{"broken/v1/leaf.proto"})
	if err != nil {
		t.Fatal(err)
	}
	binBroken, err := proto.Marshal(resBroken.DescriptorSet(DescriptorSetOptions{ExcludeImports: true}))
	if err != nil {
		t.Fatal(err)
	}

	// Workspace with:
	// - `apis/app`: imports `hopa/v1/a.proto` (from `a.binpb`), owns `mid/v1/s.proto` (which imports `hopb/v1/b.proto` from `b.binpb`).
	// - `apis/unrel`: declares `broken.binpb` (missing `absent/v1/m.proto`) AND `b_nosrc.binpb` (same schema as `b.binpb` without SourceCodeInfo).
	wsDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work": "use:\n  - apis/app\n  - apis/unrel\n",
		"apis/app/pb.yaml": `module: example.com/acme/app
lint:
  inputs:
    - descriptor_set: a.binpb
    - descriptor_set: b.binpb
`,
		"apis/app/mid/v1/s.proto":   "syntax = \"proto3\";\npackage mid.v1;\nimport \"hopb/v1/b.proto\";\nmessage MidS { hopb.v1.HopB b = 1; }\n",
		"apis/app/app/v1/app.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"hopa/v1/a.proto\";\nmessage App { hopa.v1.HopA a = 1; }\n",
		"apis/unrel/pb.yaml": `module: example.com/acme/unrel
lint:
  inputs:
    - descriptor_set: broken.binpb
    - descriptor_set: b_nosrc.binpb
`,
	})
	if err := os.WriteFile(filepath.Join(wsDir, "apis", "app", "a.binpb"), binA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "apis", "app", "b.binpb"), binB, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "apis", "unrel", "broken.binpb"), binBroken, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "apis", "unrel", "b_nosrc.binpb"), resBNoSrc, 0o644); err != nil {
		t.Fatal(err)
	}

	wsW, err := LoadWorld(ctx, WorldOptions{WorkingDir: wsDir})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Compiling `app/v1/app.proto` MUST succeed across the 3-hop `.proto -> .binpb -> .proto -> .binpb` chain,
	//    ignoring `apis/unrel/broken.binpb` and tolerating `SourceCodeInfo`-only differences on `hopb/v1/b.proto`!
	appRes, err := wsW.CompileEntries(ctx, []string{"app/v1/app.proto"})
	if err != nil {
		t.Fatalf("CompileEntries(3-hop .proto/.binpb chain with unrelated broken .binpb): %v", err)
	}
	gotOrder := appRes.Closure()
	wantClosure := []string{"app/v1/app.proto", "hopa/v1/a.proto", "hopb/v1/b.proto", "mid/v1/s.proto"}
	if !slices.Equal(gotOrder, wantClosure) {
		t.Fatalf("Closure() = %v, want %v", gotOrder, wantClosure)
	}

	// 2. Directly importing `broken/v1/leaf.proto` MUST report `ErrUnsatisfiedImport` naming `absent/v1/m.proto`!
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"apis/unrel/unrel/v1/u.proto": "syntax = \"proto3\";\npackage unrel.v1;\nimport \"broken/v1/leaf.proto\";\nmessage U { broken.v1.Leaf l = 1; }\n",
	})
	wsW2, err := LoadWorld(ctx, WorldOptions{WorkingDir: wsDir})
	if err != nil {
		t.Fatal(err)
	}
	_, brkErr := wsW2.CompileEntries(ctx, []string{"unrel/v1/u.proto"})
	var unsatErr *UnsatisfiedImportError
	if !errors.As(brkErr, &unsatErr) || len(unsatErr.Imports) != 1 ||
		unsatErr.Imports[0].File != "broken/v1/leaf.proto" || unsatErr.Imports[0].Import != "absent/v1/m.proto" {
		t.Fatalf("expected UnsatisfiedImportError for broken/v1/leaf.proto -> absent/v1/m.proto, got %v", brkErr)
	}

	// 3. Stale conflicting schema in a used `.binpb` overlapping `.proto` source in `providers` MUST fail closed,
	//    even when an alphabetically earlier slim `.binpb` (`apis/a_slim/a.binpb`) also defines `hopa/v1/a.proto`!
	if err := os.MkdirAll(filepath.Join(wsDir, "apis", "a_slim"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "apis", "a_slim", "a.binpb"), binA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "apis", "a_slim", "b.binpb"), binB, 0o644); err != nil {
		t.Fatal(err)
	}
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work": "use:\n  - apis/a_slim\n  - apis/app\n  - apis/unrel\n",
		"apis/a_slim/pb.yaml": `module: example.com/acme/aslim
lint:
  inputs:
    - descriptor_set: a.binpb
    - descriptor_set: b.binpb
`,
	})
	staleDir := t.TempDir()
	pbtest.WriteFilesIn(t, staleDir, map[string]string{
		"pb.yaml":         "module: example.com/acme/stale\n",
		"hopb/v1/b.proto": "syntax = \"proto3\";\npackage hopb.v1;\nmessage HopB { string code = 1; }\n",
		"mid/v1/s.proto":  "syntax = \"proto3\";\npackage mid.v1;\nimport \"hopb/v1/b.proto\";\nmessage MidS { int32 incompatible_change = 9; }\n",
		"hopa/v1/a.proto": "syntax = \"proto3\";\npackage hopa.v1;\nimport \"mid/v1/s.proto\";\nmessage HopA { mid.v1.MidS s = 1; }\n",
	})
	stW, err := LoadWorld(ctx, WorldOptions{WorkingDir: staleDir})
	if err != nil {
		t.Fatal(err)
	}
	stR, err := stW.CompileEntries(ctx, []string{"hopa/v1/a.proto"})
	if err != nil {
		t.Fatal(err)
	}
	staleFullBinA, err := proto.Marshal(stR.DescriptorSet(DescriptorSetOptions{ExcludeImports: false}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "apis", "app", "a.binpb"), staleFullBinA, 0o644); err != nil {
		t.Fatal(err)
	}
	wsW3, err := LoadWorld(ctx, WorldOptions{WorkingDir: wsDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wsW3.CompileEntries(ctx, []string{"app/v1/app.proto"}); err == nil || !strings.Contains(err.Error(), "conflicting schema definitions") {
		t.Fatalf("expected conflicting schema error between .proto source and stale a.binpb, got %v", err)
	}
}

func TestLinkCombinedInputsReportsStructuredUnsatisfiedImports(t *testing.T) {
	ctx := t.Context()
	sources := map[string][]byte{
		"a/v1/a.proto": []byte("edition = \"2024\";\npackage a.v1;\nimport \"b/v1/b.proto\";\nimport option \"missing/opt.proto\";\nmessage A {}\n"),
		"b/v1/b.proto": []byte("syntax = \"proto3\";\npackage b.v1;\nimport \"missing/dep.proto\";\nimport \"google/protobuf/timestamp.proto\";\nmessage B {}\n"),
		// Unimported broken file outside the reachable closure must not be reported.
		"unused/broken.proto": []byte("syntax = \"proto3\";\nimport \"missing/unused.proto\";\nmessage Unused {}\n"),
	}
	fileMod := map[string]string{
		"a/v1/a.proto": "github.com/acme/mod-a",
		"b/v1/b.proto": "github.com/acme/mod-b",
	}

	_, err := LinkCombinedInputs(ctx, sources, []string{"a/v1/a.proto"}, nil, []string{"a/v1/a.proto"}, fileMod, nil)
	if !errors.Is(err, ErrUnsatisfiedImport) {
		t.Fatalf("expected ErrUnsatisfiedImport, got %v", err)
	}
	var uErr *UnsatisfiedImportError
	if !errors.As(err, &uErr) {
		t.Fatalf("expected *UnsatisfiedImportError, got %T: %v", err, err)
	}
	want := []UnsatisfiedImport{
		{Module: "github.com/acme/mod-a", File: "a/v1/a.proto", Import: "missing/opt.proto"},
		{Module: "github.com/acme/mod-b", File: "b/v1/b.proto", Import: "missing/dep.proto"},
	}
	if !slices.Equal(uErr.Imports, want) {
		t.Fatalf("unsatisfied imports = %+v, want %+v", uErr.Imports, want)
	}
	if strings.Contains(err.Error(), "..") {
		t.Fatalf("expected structured error without raw byte-offset span, got %q", err.Error())
	}

	// Empty fileModule omits the empty `module :` prefix cleanly.
	_, errNoMod := LinkCombinedInputs(ctx, sources, []string{"b/v1/b.proto"}, nil, []string{"b/v1/b.proto"}, nil, nil)
	if !errors.Is(errNoMod, ErrUnsatisfiedImport) || strings.Contains(errNoMod.Error(), "module :") {
		t.Fatalf("unexpected error without fileModule: %v", errNoMod)
	}

	// Syntax error combined with a missing import still reports *UnsatisfiedImportError (matching World.CompileEntries).
	synAndMiss := map[string][]byte{
		"both/v1/both.proto": []byte("syntax = \"proto3\";\nimport \"missing/from_broken.proto\";\nmessage Broken { string = 1; }\n"),
	}
	_, bothErr := LinkCombinedInputs(ctx, synAndMiss, []string{"both/v1/both.proto"}, nil, []string{"both/v1/both.proto"}, map[string]string{"both/v1/both.proto": "github.com/acme/both"}, nil)
	if !errors.Is(bothErr, ErrUnsatisfiedImport) || !strings.Contains(bothErr.Error(), "missing/from_broken.proto") {
		t.Fatalf("expected ErrUnsatisfiedImport on file with syntax error + missing import, got %v", bothErr)
	}

	// Syntax errors still pass through to protoc-go compilation with line:col diagnostics.
	badSrc := map[string][]byte{
		"bad/v1/bad.proto": []byte("syntax = \"proto3\";\nmessage Broken { string = 1; }\n"),
	}
	_, synErr := LinkCombinedInputs(ctx, badSrc, []string{"bad/v1/bad.proto"}, nil, []string{"bad/v1/bad.proto"}, nil, nil)
	if synErr == nil || errors.Is(synErr, ErrUnsatisfiedImport) {
		t.Fatalf("expected syntax error (not ErrUnsatisfiedImport), got %v", synErr)
	}

	// Mixed `.proto` + `.binpb` inputs also collect every missing import into *UnsatisfiedImportError.
	mixedDesc := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:       proto.String("desc/v1/d.proto"),
				Package:    proto.String("desc.v1"),
				Syntax:     proto.String("proto3"),
				Dependency: []string{"missing/from_desc.proto"},
			},
		},
	}
	mixedSrc := map[string][]byte{
		"src/v1/s.proto": []byte("syntax = \"proto3\";\nimport \"desc/v1/d.proto\";\nimport \"missing/from_src.proto\";\nmessage S {}\n"),
	}
	_, mixedErr := LinkCombinedInputs(
		ctx,
		mixedSrc,
		[]string{"src/v1/s.proto"},
		[]*descriptorpb.FileDescriptorSet{mixedDesc},
		[]string{"src/v1/s.proto"},
		map[string]string{"src/v1/s.proto": "github.com/acme/src", "desc/v1/d.proto": "github.com/acme/desc"},
		nil,
	)
	var mixedUErr *UnsatisfiedImportError
	if !errors.As(mixedErr, &mixedUErr) {
		t.Fatalf("expected *UnsatisfiedImportError for mixed inputs, got %v", mixedErr)
	}
	wantMixed := []UnsatisfiedImport{
		{Module: "github.com/acme/desc", File: "desc/v1/d.proto", Import: "missing/from_desc.proto"},
		{Module: "github.com/acme/src", File: "src/v1/s.proto", Import: "missing/from_src.proto"},
	}
	if !slices.Equal(mixedUErr.Imports, wantMixed) {
		t.Fatalf("mixed unsatisfied imports = %+v, want %+v", mixedUErr.Imports, wantMixed)
	}
}

func TestUnsatisfiedImportWellKnownHints(t *testing.T) {
	cases := []struct {
		imp     string
		wantMod string
	}{
		{"google/type/money.proto", "github.com/googleapis/googleapis"},
		{"google/api/annotations.proto", "github.com/googleapis/googleapis"},
		{"google/rpc/status.proto", "github.com/googleapis/googleapis"},
		{"google/longrunning/operations.proto", "github.com/googleapis/googleapis"},
		{"buf/validate/validate.proto", "github.com/bufbuild/protovalidate/proto/protovalidate"},
		{"validate/validate.proto", "github.com/bufbuild/protoc-gen-validate"},
		{"cel/expr/syntax.proto", "github.com/google/cel-spec/proto"},
		{"protoc-gen-openapiv2/options/annotations.proto", "github.com/grpc-ecosystem/grpc-gateway"},
		{"grpc/health/v1/health.proto", "github.com/grpc/grpc-proto"},
		{"opentelemetry/proto/trace/v1/trace.proto", "github.com/open-telemetry/opentelemetry-proto"},
		{"opencensus/proto/trace/v1/trace.proto", "github.com/census-instrumentation/opencensus-proto/src"},
		{"io/prometheus/client/metrics.proto", "github.com/prometheus/client_model"},
		{"xds/core/v3/resource.proto", "github.com/cncf/xds"},
		{"udpa/annotations/status.proto", "github.com/cncf/xds"},
		{"envoy/api/v2/core/base.proto", "github.com/envoyproxy/envoy/api"},
		// Negative controls: embedded WKTs, boundary non-matches, custom paths.
		{"", ""},
		{"google/protobuf/timestamp.proto", ""},
		{"google/apix/foo.proto", ""},
		{"validate/other.proto", ""},
		{"acme/v1/foo.proto", ""},
	}
	for _, tc := range cases {
		got, ok := SuggestModuleForImport(tc.imp)
		if (tc.wantMod != "") != ok || got != tc.wantMod {
			t.Errorf("SuggestModuleForImport(%q) = (%q, %v), want (%q, %v)", tc.imp, got, ok, tc.wantMod, tc.wantMod != "")
		}
		for _, modName := range []string{"", "github.com/acme/mod"} {
			errMsg := (&UnsatisfiedImportError{
				Imports: []UnsatisfiedImport{{Module: modName, File: "a.proto", Import: tc.imp}},
			}).Error()
			wantHint := "try: pb dep get " + tc.wantMod + "@latest"
			if tc.wantMod != "" && !strings.Contains(errMsg, wantHint) {
				t.Errorf("UnsatisfiedImportError(mod=%q, imp=%q) missing hint %q: %s", modName, tc.imp, wantHint, errMsg)
			}
			if tc.wantMod == "" && strings.Contains(errMsg, "try: pb dep get") {
				t.Errorf("UnsatisfiedImportError(mod=%q, imp=%q) unexpectedly included hint: %s", modName, tc.imp, errMsg)
			}
		}
	}

	// Verify wellKnownImportPrefixes entries are pairwise prefix-free so lookup order cannot shadow.
	for i := range wellKnownImportPrefixes {
		for j := range wellKnownImportPrefixes {
			if i == j {
				continue
			}
			a, b := wellKnownImportPrefixes[i], wellKnownImportPrefixes[j]
			if a.isDir && strings.HasPrefix(b.prefix, a.prefix) {
				t.Errorf("wellKnownImportPrefixes[%d] (%q) shadows [%d] (%q)", i, a.prefix, j, b.prefix)
			}
			if !a.isDir && !b.isDir && a.prefix == b.prefix {
				t.Errorf("duplicate exact wellKnownImportPrefixes entry %q", a.prefix)
			}
		}
	}
}

func TestSchemaHardeningConvertSiblingExportDSEmptyTargetsAndClosureWalker(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. `pb convert` inside workspace member `a/` finds messages AND `Any` payloads
	//    declared in non-active owned workspace sibling `b/`.
	wsDir := filepath.Join(tmp, "ws")
	for rel, content := range map[string]string{
		"pb.work":   "use:\n  - a\n  - b\n",
		"a/pb.yaml": "module: github.com/acme/a\n",
		"a/a/v1/env.proto": `syntax = "proto3";
package acme.a.v1;
import "google/protobuf/any.proto";
message Envelope {
  google.protobuf.Any detail = 1;
}
`,
		"b/pb.yaml": "module: github.com/acme/b\n",
		"b/b/v1/sib.proto": `syntax = "proto3";
package acme.b.v1;
message SibDetail {
  string label = 1;
}
`,
	} {
		p := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	aDir := filepath.Join(wsDir, "a")
	var sibOut bytes.Buffer
	if err := Convert(ctx, ConvertOptions{
		World:  WorldOptions{WorkingDir: aDir},
		Type:   "acme.b.v1.SibDetail",
		From:   EncodingJSON,
		To:     EncodingTextproto,
		Stdin:  strings.NewReader(`{"label":"hello-sibling"}`),
		Stdout: &sibOut,
	}); err != nil {
		t.Fatalf("Convert(sibling type from member a/): %v", err)
	}
	if !strings.Contains(sibOut.String(), `label: "hello-sibling"`) {
		t.Fatalf("unexpected sibling convert output:\n%s", sibOut.String())
	}
	var anyOut bytes.Buffer
	if err := Convert(ctx, ConvertOptions{
		World:  WorldOptions{WorkingDir: aDir},
		Type:   "acme.a.v1.Envelope",
		From:   EncodingJSON,
		To:     EncodingTextproto,
		Stdin:  strings.NewReader(`{"detail":{"@type":"type.googleapis.com/acme.b.v1.SibDetail","label":"via-any"}}`),
		Stdout: &anyOut,
	}); err != nil {
		t.Fatalf("Convert(Envelope carrying sibling Any from member a/): %v", err)
	}
	if !strings.Contains(anyOut.String(), `via-any`) {
		t.Fatalf("unexpected sibling Any convert output:\n%s", anyOut.String())
	}

	// 2. `Convert` with `--descriptor-set` rejects `--config`, `--locked`, and target arguments.
	dsFile := filepath.Join(tmp, "b.binpb")
	if _, err := Build(ctx, BuildOptions{
		World:  WorldOptions{WorkingDir: filepath.Join(wsDir, "b")},
		Output: dsFile,
	}); err != nil {
		t.Fatalf("Build(b.binpb): %v", err)
	}
	for _, tc := range []struct {
		name string
		wo   WorldOptions
	}{
		{"with_config_override", WorldOptions{WorkingDir: tmp, ConfigOverride: &config.Manifest{Module: "github.com/acme/x"}}},
		{"with_config_dir", WorldOptions{WorkingDir: tmp, ConfigDir: tmp}},
		{"with_locked", WorldOptions{WorkingDir: tmp, Locked: true}},
		{"with_world_targets", WorldOptions{WorkingDir: tmp, Targets: []string{"b/v1/sib.proto"}}},
	} {
		if err := Convert(ctx, ConvertOptions{
			World:         tc.wo,
			DescriptorSet: dsFile,
			Type:          "acme.b.v1.SibDetail",
			From:          EncodingJSON,
			To:            EncodingBin,
			Stdin:         strings.NewReader(`{"label":"x"}`),
			Stdout:        &bytes.Buffer{},
		}); err == nil || !strings.Contains(err.Error(), "--descriptor-set cannot be combined") {
			t.Fatalf("Convert(--descriptor-set %s) = %v, want incompatible flag error", tc.name, err)
		}
	}

	// 3. `Export` emits actionable `ErrExportPolicy` when closure depends on manifest `descriptor_set`.
	dsConsumerDir := filepath.Join(tmp, "ds-consumer")
	if err := os.MkdirAll(dsConsumerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dsBytes, err := os.ReadFile(dsFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dsConsumerDir, "b.binpb"), dsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dsConsumerDir, "pb.yaml"), []byte("module: github.com/acme/dsconsumer\nlint:\n  inputs:\n    - descriptor_set: b.binpb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dsConsumerDir, "use.proto"), []byte("syntax = \"proto3\";\npackage acme.use.v1;\nimport \"b/v1/sib.proto\";\nmessage Use { acme.b.v1.SibDetail d = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, allFlag := range []bool{false, true} {
		_, expErr := Export(ctx, ExportOptions{
			World:     WorldOptions{WorkingDir: dsConsumerDir},
			OutputDir: filepath.Join(tmp, "exported-ds"),
			All:       allFlag,
		})
		if !errors.Is(expErr, ErrExportPolicy) || !strings.Contains(expErr.Error(), "descriptor_set") {
			t.Fatalf("Export(All=%v) depending on descriptor_set = %v, want ErrExportPolicy citing descriptor_set", allFlag, expErr)
		}
	}

	// 4. Empty target arg `""` (or whitespace) fails closed across LoadWorld (all modes),
	//    preloaded World selection (`selectTargets`), NarrowInputTargets, ListFiles, Build, and Export.
	loadedA, err := LoadWorld(ctx, WorldOptions{WorkingDir: aDir})
	if err != nil {
		t.Fatalf("LoadWorld(aDir): %v", err)
	}
	for _, emptyT := range []string{"", "   "} {
		if _, err := LoadWorld(ctx, WorldOptions{WorkingDir: tmp, Targets: []string{emptyT}}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("LoadWorld(manifest-free target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := LoadWorld(ctx, WorldOptions{WorkingDir: aDir, Targets: []string{emptyT}}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("LoadWorld(workspace target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := LoadWorld(ctx, WorldOptions{WorkingDir: tmp, IncludeDirs: []string{aDir}, Targets: []string{emptyT}}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("LoadWorld(-I target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := loadedA.SelectEntries([]string{emptyT}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("World.SelectEntries(target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := loadedA.SelectOwnedHostPaths([]string{emptyT}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("World.SelectOwnedHostPaths(target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := ListFiles(ctx, ListFilesOptions{World: WorldOptions{WorkingDir: tmp, IncludeDirs: []string{aDir}}, Targets: []string{emptyT}}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("ListFiles(-I target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, _, err := NarrowInputTargets([]string{"a/v1/envelope.proto"}, map[string]string{"a/v1/envelope.proto": filepath.Join(aDir, "a/v1/envelope.proto")}, aDir, aDir, nil, []string{emptyT}, false, false, errors.New("cfg")); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("NarrowInputTargets(target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := ListFiles(ctx, ListFilesOptions{World: WorldOptions{WorkingDir: aDir}, Targets: []string{emptyT}}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("ListFiles(target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := Build(ctx, BuildOptions{World: WorldOptions{WorkingDir: aDir}, Targets: []string{emptyT}, Output: "-", Stdout: &bytes.Buffer{}}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("Build(target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := Export(ctx, ExportOptions{World: WorldOptions{WorkingDir: aDir}, Targets: []string{emptyT}, OutputDir: filepath.Join(tmp, "exp-empty")}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("Export(target=%q) = %v, want empty target error", emptyT, err)
		}
	}

	// 5. Root-path containment in Overlay handles `/` cleanly (without `"//"` prefix bug).
	if filepath.Separator == '/' {
		ov, err := NewOverlay().WithFile(filepath.Join(tmp, "ov.proto"), []byte("syntax = \"proto3\";\n"))
		if err != nil {
			t.Fatal(err)
		}
		if !ov.HasOverlayFilesUnder("/") {
			t.Fatal("HasOverlayFilesUnder('/') returned false for file beneath /")
		}
		if _, diff := ov.DiffersFromDiskUnder("/"); !diff {
			t.Fatal("DiffersFromDiskUnder('/') returned false for overlay-only file beneath /")
		}
	}

	// 6. LinkCombinedInputs mixed topological path preserves `%w` unwrapping on `configErr`,
	//    includes module label, and joins multiple parse errors instead of dropping later ones.
	sentinelCfg := errors.New("sentinel config error")
	fds, err := UnmarshalIsolatedDescriptorSet(dsBytes)
	if err != nil {
		t.Fatal(err)
	}
	_, linkErr := LinkCombinedInputs(
		ctx,
		map[string][]byte{
			"bad1.proto": []byte("syntax = \"proto3\";\nmessage Broken1 { ??? }\n"),
			"bad2.proto": []byte("syntax = \"proto3\";\nmessage Broken2 { ??? }\n"),
		},
		[]string{"bad1.proto", "bad2.proto"},
		[]*descriptorpb.FileDescriptorSet{fds},
		[]string{"bad1.proto", "bad2.proto", "b/v1/sib.proto"},
		map[string]string{
			"bad1.proto": "mod/one",
			"bad2.proto": "mod/two",
		},
		sentinelCfg,
	)
	if !errors.Is(linkErr, sentinelCfg) {
		t.Fatalf("LinkCombinedInputs mixed parse error did not wrap configErr: %v", linkErr)
	}
	if !strings.Contains(linkErr.Error(), "mod/one") || !strings.Contains(linkErr.Error(), "mod/two") {
		t.Fatalf("LinkCombinedInputs mixed parse error dropped module label or second parse error: %v", linkErr)
	}

	// 7. Mixed batch compilation (`a.proto` [src batch 1] <- `mid.proto` [.binpb importing a WKT] <- `b.proto` [src batch 2 importing a WKT])
	//    must scope `Trees` to the active batch and adopt `prebuiltSet` WKTs so later batches reuse
	//    canonical descriptor pointers across WKTs, `.binpb`, and `.proto` batches in `linked.Set`.
	mixDir := filepath.Join(tmp, "mix-graph")
	aSrc := "syntax = \"proto3\";\npackage mix.v1;\nmessage A { string id = 1; }\n"
	midSrc := "syntax = \"proto3\";\npackage mix.v1;\nimport \"google/protobuf/timestamp.proto\";\nimport \"mix/v1/a.proto\";\nmessage Mid { A a = 1; google.protobuf.Timestamp at = 2; }\n"
	bSrc := "syntax = \"proto3\";\npackage mix.v1;\nimport \"google/protobuf/timestamp.proto\";\nimport \"mix/v1/mid.proto\";\nmessage B { Mid m = 1; google.protobuf.Timestamp created_at = 2; }\n"
	pbtest.WriteFilesIn(t, mixDir, map[string]string{
		"pb.yaml":          "module: github.com/acme/mix\n",
		"mix/v1/a.proto":   aSrc,
		"mix/v1/mid.proto": midSrc,
	})
	var midBuf bytes.Buffer
	if _, err := Build(ctx, BuildOptions{
		World:  WorldOptions{WorkingDir: mixDir},
		Output: "-",
		Stdout: &midBuf,
	}); err != nil {
		t.Fatalf("Build(mix mid.binpb): %v", err)
	}
	fullMidFDS, err := UnmarshalIsolatedDescriptorSet(midBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	midOnlyFDS := &descriptorpb.FileDescriptorSet{}
	for _, f := range fullMidFDS.GetFile() {
		if f.GetName() == "mix/v1/mid.proto" {
			midOnlyFDS.File = append(midOnlyFDS.File, f)
		}
	}
	if len(midOnlyFDS.File) != 1 {
		t.Fatalf("expected 1 mid.proto descriptor in FDS, got %d", len(midOnlyFDS.File))
	}
	linked, err := LinkCombinedInputs(
		ctx,
		map[string][]byte{
			"mix/v1/a.proto": []byte(aSrc),
			"mix/v1/b.proto": []byte(bSrc),
		},
		[]string{"mix/v1/b.proto"},
		[]*descriptorpb.FileDescriptorSet{midOnlyFDS},
		[]string{"mix/v1/b.proto"},
		nil,
		sentinelCfg,
	)
	if err != nil {
		t.Fatalf("LinkCombinedInputs(src->binpb->src): %v", err)
	}
	tsFD, err := linked.Set.FindFileByPath("google/protobuf/timestamp.proto")
	if err != nil {
		t.Fatal(err)
	}
	aFD, err := linked.Set.FindFileByPath("mix/v1/a.proto")
	if err != nil {
		t.Fatal(err)
	}
	midFD, err := linked.Set.FindFileByPath("mix/v1/mid.proto")
	if err != nil {
		t.Fatal(err)
	}
	bFD, err := linked.Set.FindFileByPath("mix/v1/b.proto")
	if err != nil {
		t.Fatal(err)
	}
	if gotImp := bFD.Imports().Get(0).FileDescriptor; gotImp != tsFD {
		t.Fatalf("b.proto WKT import descriptor pointer mismatch: got %p, want canonical %p", gotImp, tsFD)
	}
	if gotImp := bFD.Imports().Get(1).FileDescriptor; gotImp != midFD {
		t.Fatalf("b.proto import descriptor pointer mismatch: got %p, want canonical %p", gotImp, midFD)
	}
	if gotImp := midFD.Imports().Get(0).FileDescriptor; gotImp != tsFD {
		t.Fatalf("mid.proto WKT import descriptor pointer mismatch: got %p, want canonical %p", gotImp, tsFD)
	}
	if gotImp := midFD.Imports().Get(1).FileDescriptor; gotImp != aFD {
		t.Fatalf("mid.proto import descriptor pointer mismatch: got %p, want canonical %p", gotImp, aFD)
	}
	bMsg := bFD.Messages().ByName("B")
	midMsg := midFD.Messages().ByName("Mid")
	aMsg := aFD.Messages().ByName("A")
	tsMsg := tsFD.Messages().ByName("Timestamp")
	if gotMid := bMsg.Fields().ByName("m").Message(); gotMid != midMsg {
		t.Fatalf("B.m field descriptor pointer mismatch: got %p, want canonical %p", gotMid, midMsg)
	}
	if gotTS := bMsg.Fields().ByName("created_at").Message(); gotTS != tsMsg {
		t.Fatalf("B.created_at WKT descriptor pointer mismatch: got %p, want canonical %p", gotTS, tsMsg)
	}
	if gotA := bMsg.Fields().ByName("m").Message().Fields().ByName("a").Message(); gotA != aMsg {
		t.Fatalf("B.m.a field descriptor pointer mismatch: got %p, want canonical %p", gotA, aMsg)
	}
	// Verify dynamicpb accepts canonical sibling and WKT message instances without descriptor mismatch panics.
	dynB := dynamicpb.NewMessage(bMsg)
	dynMid := dynamicpb.NewMessage(midMsg)
	dynA := dynamicpb.NewMessage(aMsg)
	dynTS := dynamicpb.NewMessage(tsMsg)
	dynA.Set(aMsg.Fields().ByName("id"), protoreflect.ValueOfString("ok"))
	dynMid.Set(midMsg.Fields().ByName("a"), protoreflect.ValueOfMessage(dynA))
	dynMid.Set(midMsg.Fields().ByName("at"), protoreflect.ValueOfMessage(dynTS))
	dynB.Set(bMsg.Fields().ByName("m"), protoreflect.ValueOfMessage(dynMid))
	dynB.Set(bMsg.Fields().ByName("created_at"), protoreflect.ValueOfMessage(dynTS))

	// 8. Mixed Editions `.proto` + `.binpb` graph with a custom `google.protobuf.FeatureSet` extension
	//    and `import option "google/protobuf/go_features.proto"` forces `protoc-go/compile` off its
	//    fast prebuilt-reuse path; `LinkCombinedInputs` must relink the batch descriptor against `protoReg`
	//    so canonical pointer identity, `dynamicpb` compatibility, and custom features all hold.
	featSrc := `edition = "2023";
package mix.feat.v1;
import "google/protobuf/descriptor.proto";

message CustomFeatures {
  enum Mode {
    MODE_UNKNOWN = 0;
    MODE_STRICT = 1;
  }
  Mode mode = 1 [
    retention = RETENTION_RUNTIME,
    targets = TARGET_TYPE_FILE,
    feature_support = { edition_introduced: EDITION_2023 },
    edition_defaults = { edition: EDITION_LEGACY, value: "MODE_UNKNOWN" },
    edition_defaults = { edition: EDITION_2023, value: "MODE_STRICT" }
  ];
}

extend google.protobuf.FeatureSet {
  CustomFeatures custom = 9999;
}
`
	edBSrc := `edition = "2024";
package mix.v1;
import "google/protobuf/timestamp.proto";
import "mix/v1/mid.proto";
import option "google/protobuf/go_features.proto";
import option "mix/feat/v1/feat.proto";

option features.(pb.go).api_level = API_OPAQUE;
option features.(mix.feat.v1.custom).mode = MODE_STRICT;

message EdB {
  Mid m = 1;
  google.protobuf.Timestamp at = 2;
}
`
	edLinked, err := LinkCombinedInputs(
		ctx,
		map[string][]byte{
			"mix/feat/v1/feat.proto": []byte(featSrc),
			"mix/v1/a.proto":         []byte(aSrc),
			"mix/v1/edb.proto":       []byte(edBSrc),
		},
		[]string{"mix/v1/edb.proto"},
		[]*descriptorpb.FileDescriptorSet{midOnlyFDS},
		[]string{"mix/v1/edb.proto"},
		nil,
		sentinelCfg,
	)
	if err != nil {
		t.Fatalf("LinkCombinedInputs(Editions custom FeatureSet + binpb): %v", err)
	}
	edTSFD, err := edLinked.Set.FindFileByPath("google/protobuf/timestamp.proto")
	if err != nil {
		t.Fatal(err)
	}
	edGoFeatFD, err := edLinked.Set.FindFileByPath("google/protobuf/go_features.proto")
	if err != nil {
		t.Fatal(err)
	}
	edFeatFD, err := edLinked.Set.FindFileByPath("mix/feat/v1/feat.proto")
	if err != nil {
		t.Fatal(err)
	}
	edMidFD, err := edLinked.Set.FindFileByPath("mix/v1/mid.proto")
	if err != nil {
		t.Fatal(err)
	}
	edBFD, err := edLinked.Set.FindFileByPath("mix/v1/edb.proto")
	if err != nil {
		t.Fatal(err)
	}
	edBFile, ok := edLinked.Set.FileByPath("mix/v1/edb.proto")
	if !ok {
		t.Fatal("FileByPath(mix/v1/edb.proto) missing")
	}
	if got := edBFD.Imports().Get(0).FileDescriptor; got != edTSFD {
		t.Fatalf("edb.proto WKT import pointer mismatch: got %p, want canonical %p", got, edTSFD)
	}
	if got := edBFD.Imports().Get(1).FileDescriptor; got != edMidFD {
		t.Fatalf("edb.proto mid.proto import pointer mismatch: got %p, want canonical %p", got, edMidFD)
	}
	if got := edBFile.OptionImports().Get(0).FileDescriptor; got != edGoFeatFD {
		t.Fatalf("edb.proto go_features option import pointer mismatch: got %p, want canonical %p", got, edGoFeatFD)
	}
	if got := edBFile.OptionImports().Get(1).FileDescriptor; got != edFeatFD {
		t.Fatalf("edb.proto custom feat option import pointer mismatch: got %p, want canonical %p", got, edFeatFD)
	}
	edBMsg := edBFD.Messages().ByName("EdB")
	edMidMsg := edMidFD.Messages().ByName("Mid")
	edTSMsg := edTSFD.Messages().ByName("Timestamp")
	if got := edBMsg.Fields().ByName("m").Message(); got != edMidMsg {
		t.Fatalf("EdB.m field descriptor pointer mismatch: got %p, want canonical %p", got, edMidMsg)
	}
	dynEdB := dynamicpb.NewMessage(edBMsg)
	dynEdMid := dynamicpb.NewMessage(edMidMsg)
	dynEdTS := dynamicpb.NewMessage(edTSMsg)
	dynEdB.Set(edBMsg.Fields().ByName("m"), protoreflect.ValueOfMessage(dynEdMid))
	dynEdB.Set(edBMsg.Fields().ByName("at"), protoreflect.ValueOfMessage(dynEdTS))
}
