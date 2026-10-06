package dep

import (
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/plugin"
	"github.com/greatliontech/pb/internal/plugin/runner"
)

func TestGenSelectsSchemaBeforeCompilation(t *testing.T) {
	fx := newDep(t, map[string]string{
		"pb.yaml":            ws("example.com/api", ""),
		"pb.gen.yaml":        "plugins:\n  - ref: ghcr.io/o/p:v1\n    out: gen/a\n    files: [a.proto]\n  - ref: ghcr.io/o/p:v1\n    out: gen/b\n    files: [b.proto]\n",
		"a.proto":            "syntax = \"proto3\";\nimport \"shared.proto\";\nmessage A { Shared value = 1; }\n",
		"b.proto":            "syntax = \"proto3\";\nmessage B {}\n",
		"shared.proto":       "syntax = \"proto3\";\nmessage Shared {}\n",
		"experimental.proto": "syntax = \"proto3\";\nimport \"missing.proto\";\n",
	})
	run := &recordingRunner{res: &runner.Result{Stdout: respBytes(t, map[string]string{"out.txt": "generated"}), Tier: plugin.TierStrong, Bounds: runner.BoundsCgroups}}
	acq := &stubAcquirer{acq: &plugin.Acquired{Image: &plugin.Export{Rootfs: "/r"}, Process: plugin.Process{Argv: []string{"/plugin"}}}}
	deps := GenDeps{Acquirer: acq, Runner: one(run)}
	if err := Gen(ctx, fx.session(t, "."), deps, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if len(run.whole) != 2 {
		t.Fatalf("requests = %d, want 2", len(run.whole))
	}
	for i, want := range [][]string{{"shared.proto", "a.proto"}, {"b.proto"}} {
		var got []string
		for _, f := range run.whole[i].ProtoFile {
			got = append(got, f.GetName())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("request %d descriptors = %v, want %v", i, got, want)
		}
	}
	if !slices.Equal(run.whole[0].FileToGenerate, []string{"a.proto"}) || !slices.Equal(run.whole[1].FileToGenerate, []string{"b.proto"}) {
		t.Fatal("import context became a generation target")
	}
	// Tidy still validates the persistent source set, not the generator's subset.
	before := fx.read(t, "pb.yaml")
	if err := Tidy(ctx, fx.session(t, "."), &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "missing.proto") {
		t.Fatalf("tidy missed the unselected source's requirement: %v", err)
	}
	if fx.read(t, "pb.yaml") != before {
		t.Fatal("tidy rewrote declarations after incomplete source validation")
	}
	// A reached error still fails before plugin acquisition or output cleanup.
	fx.write(t, "shared.proto", "syntax = \"proto3\";\nimport \"missing.proto\";\nmessage Shared {}\n")
	fx.write(t, "pb.gen.yaml", "plugins:\n  - ref: ghcr.io/o/p:v1\n    out: gen/a\n    files: [a.proto]\n    clean: true\n")
	acq.got = nil
	run.whole = nil
	if err := Gen(ctx, fx.session(t, "."), deps, &strings.Builder{}); err == nil {
		t.Fatal("reachable missing import accepted")
	}
	if len(acq.got) != 0 || len(run.whole) != 0 || fx.read(t, "gen/a/out.txt") != "generated" {
		t.Fatal("failed compilation acquired/executed a plugin or removed output")
	}
}
