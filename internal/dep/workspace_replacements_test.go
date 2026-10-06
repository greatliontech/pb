package dep

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/greatliontech/pb/internal/localtree"
	"github.com/greatliontech/pb/internal/proto/compile"
	"github.com/greatliontech/pb/internal/testing/scratchtest"
)

func TestWorkspaceComposesAbsoluteAndRelativeMemberReplacements(t *testing.T) {
	for _, order := range []string{"a, nested/b", "nested/b, a"} {
		t.Run(order, func(t *testing.T) {
			parent := scratchtest.Dir(t)
			absolute := filepath.ToSlash(filepath.Join(parent, "common"))
			fx := newDepOn(t, osfs.New(parent), map[string]string{
				"pb.work":             "use: [" + order + "]\n",
				"a/pb.yaml":           "module: example.com/a\ndeps:\n  example.com/common: v1.4.0\nreplace:\n  example.com/common: ../common\n",
				"a/a.proto":           "syntax = \"proto3\"; import \"common.proto\"; message A { Common value = 1; }",
				"nested/b/pb.yaml":    fmt.Sprintf("module: example.com/b\ndeps:\n  example.com/common: v1.1.0\nreplace:\n  example.com/common: %q\n", absolute),
				"common/pb.yaml":      "module: example.com/common\ndeps:\n  example.com/units: v2.0.0\nreplace:\n  example.com/units: ../absent\n",
				"common/common.proto": "syntax = \"proto3\"; import \"units.proto\"; message Common { Units value = 1; }",
			})
			fx.serve(t, "example.com/units", "v2.0.0", map[string]string{"pb.yaml": ws("example.com/units", ""), "units.proto": "syntax = \"proto3\"; message Units {}"})
			s, err := Load(Config{WS: fx.ws, Dir: "a", Client: fx.client("proxy"), SameDirectory: localtree.SameHostDirectory, OpenDirectory: func(dir string) localtree.FS { return localtree.New(osfs.New(filepath.FromSlash(dir))) }})
			if err != nil {
				t.Fatal(err)
			}
			list, mods, err := s.Modules(ctx)
			if err != nil {
				t.Fatal(err)
			}
			selected := map[string]string{}
			for _, r := range list {
				selected[r.Path] = r.Version.String()
			}
			if selected["example.com/common"] != "v1.4.0" || selected["example.com/units"] != "v2.0.0" || s.Root.Replaced("example.com/units") {
				t.Fatalf("wrong graph or inherited directive: %v", selected)
			}
			if _, pinned := s.Lock.Module("example.com/common", "v1.4.0"); pinned {
				t.Fatal("working copy was fetched/pinned")
			}
			if _, err := compile.Compile(ctx, mods); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(fx.read(t, "a/pb.yaml"), "../common") || !strings.Contains(fx.read(t, "nested/b/pb.yaml"), absolute) {
				t.Fatal("member declarations were rewritten")
			}
		})
	}
}

func TestWorkspaceReplacementConflictUsesDeclaredPathIdentity(t *testing.T) {
	parent := scratchtest.Dir(t)
	fx := newDepOn(t, osfs.New(parent), map[string]string{
		"pb.work":        "use: [a, b]\n",
		"a/pb.yaml":      "module: example.com/a\nreplace:\n  example.com/common: ../common\n",
		"b/pb.yaml":      "module: example.com/b\nreplace:\n  example.com/common: ../alias\n",
		"common/pb.yaml": ws("example.com/common", ""),
	})
	if err := os.Symlink("common", filepath.Join(parent, "alias")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Fatal(err)
	}
	_, err := Load(Config{WS: fx.ws, Dir: "a", Client: fx.client("proxy"), SameDirectory: localtree.SameHostDirectory})
	if err == nil || !strings.Contains(err.Error(), "conflicting replacements") {
		t.Fatalf("symlink aliases silently reconciled: %v", err)
	}
}
