package workspace

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/greatliontech/pb/internal/module/version"
	"pgregory.net/rapid"
)

func TestMemberReplacementComposition(t *testing.T) {
	for _, c := range []struct{ name, a, b, override, want, failure string }{
		{"same directory", "../common", "../../common", "", "./common", ""},
		{"same text different directories", "../common", "../common", "", "", "conflicting replacements"},
		{"work directory wins", "../absent-a", "../absent-b", "replace:\n  example.com/common: ./chosen\n", "./chosen", ""},
		{"work pair wins", "../absent-a", "../absent-b", "replace:\n  example.com/common: example.com/published@v2.0.0\n", "example.com/published@v2.0.0", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"ws/pb.work":          {Data: []byte("use: [a, nested/b]\n" + c.override)},
				"ws/a/pb.yaml":        {Data: []byte("module: example.com/a\nreplace:\n  example.com/common: " + c.a + "\n")},
				"ws/nested/b/pb.yaml": {Data: []byte("module: example.com/b\nreplace:\n  example.com/common: " + c.b + "\n")},
				"ws/common/pb.yaml":   {Data: []byte("module: example.com/common\n")},
				"ws/chosen/pb.yaml":   {Data: []byte("module: example.com/common\n")},
			}
			before := string(fsys["ws/a/pb.yaml"].Data)
			r, err := Load(fsys, "ws")
			if c.failure != "" {
				if err == nil || !strings.Contains(err.Error(), c.failure) || !strings.Contains(err.Error(), "a/pb.yaml") || !strings.Contains(err.Error(), "nested/b/pb.yaml") {
					t.Fatalf("conflict did not name both declarations: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			v, _ := version.Parse("v1.0.0")
			if got := r.Source("example.com/common", v).String(); got != c.want || !r.Replaced("example.com/common") {
				t.Fatalf("selected %q, want %q", got, c.want)
			}
			if string(fsys["ws/a/pb.yaml"].Data) != before {
				t.Fatal("composition rewrote a module declaration")
			}
		})
	}
}

func TestMemberReplacementDoesNotDisplaceMembership(t *testing.T) {
	for _, directory := range []string{"../absent", "C:/unused"} {
		fsys := fstest.MapFS{
			"pb.work":        {Data: []byte("use: [a, common]\n")},
			"a/pb.yaml":      {Data: []byte("module: example.com/a\nreplace:\n  example.com/common: " + directory + "\n")},
			"common/pb.yaml": {Data: []byte("module: example.com/common\n")},
		}
		r, err := Load(fsys, ".")
		if err != nil {
			t.Fatal(err)
		}
		if _, local := r.IsLocal("example.com/common"); !local || r.Replaced("example.com/common") {
			t.Fatal("member replacement displaced a selected working copy")
		}
	}
}

func TestConflictingMemberIdentityReplacementsStillFail(t *testing.T) {
	fsys := fstest.MapFS{
		"pb.work":        {Data: []byte("use: [a, b, common]\n")},
		"a/pb.yaml":      {Data: []byte("module: example.com/a\nreplace:\n  example.com/common: C:/first\n")},
		"b/pb.yaml":      {Data: []byte("module: example.com/b\nreplace:\n  example.com/common: C:/second\n")},
		"common/pb.yaml": {Data: []byte("module: example.com/common\n")},
	}
	if _, err := Load(fsys, "."); err == nil || !strings.Contains(err.Error(), "conflicting replacements") {
		t.Fatalf("membership hid conflicting declarations: %v", err)
	}
}

type accessCheckingFS struct {
	fs.FS
	forbidden int
}

func (f *accessCheckingFS) Open(name string) (fs.File, error) {
	if strings.Contains(name, "absent") {
		f.forbidden++
		return nil, fs.ErrNotExist
	}
	return f.FS.Open(name)
}

func TestWorkOverrideDoesNotAccessMemberTargets(t *testing.T) {
	fsys := &accessCheckingFS{FS: fstest.MapFS{
		"pb.work":   {Data: []byte("use: [a]\nreplace:\n  example.com/common: example.com/published@v1.0.0\n")},
		"a/pb.yaml": {Data: []byte("module: example.com/a\nreplace:\n  example.com/common: ../absent\n")},
	}}
	if _, err := Load(fsys, "."); err != nil {
		t.Fatal(err)
	}
	if fsys.forbidden != 0 {
		t.Fatal("overridden target was accessed")
	}
}

func TestMemberDirectoryAnchorsProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		depth := rapid.IntRange(1, 6).Draw(rt, "member depth")
		member := strings.Repeat("nested/", depth) + "member"
		rel := strings.Repeat("../", depth+1) + "common"
		fsys := fstest.MapFS{
			"ws/pb.work":                {Data: []byte(fmt.Sprintf("use: [%s]\n", member))},
			"ws/" + member + "/pb.yaml": {Data: []byte("module: example.com/member\nreplace:\n  example.com/common: " + rel + "\n")},
			"ws/common/pb.yaml":         {Data: []byte("module: example.com/common\n")},
		}
		r, err := Load(fsys, "ws")
		if err != nil {
			rt.Fatal(err)
		}
		if got := r.dirs["example.com/common"].Dir; got != "common" {
			rt.Fatalf("wrong anchor at depth %d: %s", depth, got)
		}
	})
}
