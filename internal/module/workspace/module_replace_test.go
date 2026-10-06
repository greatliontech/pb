package workspace

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/greatliontech/pb/internal/module/version"
)

func TestStandaloneModuleDirectoryReplacement(t *testing.T) {
	fsys := fstest.MapFS{
		"weather/pb.yaml": {Data: []byte("module: example.com/weather\ndeps:\n  example.com/common: v1.4.0\nreplace:\n  example.com/common: ../common\n")},
		"common/pb.yaml":  {Data: []byte("module: example.com/common\ndeps:\n  example.com/units: v2.0.0\nreplace:\n  example.com/units: ../absent\n")},
	}
	r, err := LoadFor(fsys, "weather/subdir")
	if err != nil {
		t.Fatal(err)
	}
	v, _ := version.Parse("v1.4.0")
	src := r.Source("example.com/common", v)
	if r.File != nil || r.Dir != "weather" || len(r.Modules) != 1 || src.Module == nil || src.Module.Dir != "../common" || src.Module.File.Deps["example.com/units"] != "v2.0.0" {
		t.Fatalf("wrong source/context: root=%+v source=%+v", r, src)
	}
	if !r.Replaced("example.com/common") || r.Replaced("example.com/units") || src.String() != "../common" {
		t.Fatal("replacement missing, misreported or inherited from dependency")
	}
	if _, local := r.IsLocal("example.com/common"); local {
		t.Fatal("replacement became an owned module")
	}
	reqs, err := r.Requirements()
	if err != nil || len(reqs) != 1 || reqs[0].Version.String() != "v1.4.0" {
		t.Fatalf("published requirement changed: %v %v", reqs, err)
	}
	for file, want := range map[string]string{"weather/a.proto": "a.proto", "common/types.proto": "../common/types.proto"} {
		if got, ok := r.RelativePath(file); !ok || got != want {
			t.Fatalf("RelativePath(%q) = %q, %v", file, got, ok)
		}
	}
	if _, ok := r.RelativePath("common-other/types.proto"); ok {
		t.Fatal("unselected sibling became part of the context")
	}
}

func TestWorkfileOverrideSuppressesMemberReplacement(t *testing.T) {
	fsys := fstest.MapFS{
		"pb.work":         {Data: []byte("use: [weather]\nreplace:\n  example.com/common: ./common\n")},
		"weather/pb.yaml": {Data: []byte("module: example.com/weather\nreplace:\n  example.com/common: ../absent\n")},
		"common/pb.yaml":  {Data: []byte("module: example.com/common\n")},
	}
	r, err := Load(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Replaced("example.com/common") || r.dirs["example.com/common"].Dir != "common" {
		t.Fatal("workfile override did not suppress the unavailable member target")
	}
}

func TestStandaloneReplacementRefusals(t *testing.T) {
	for name, replacement := range map[string]string{
		"active identity":   "example.com/weather: ../common",
		"active directory":  "example.com/common: .",
		"missing directory": "example.com/common: ../missing",
		"filesystem escape": "example.com/common: ../../outside",
	} {
		t.Run(name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"weather/pb.yaml": {Data: []byte("module: example.com/weather\nreplace:\n  " + replacement + "\n")},
				"common/pb.yaml":  {Data: []byte("module: example.com/common\n")},
			}
			if _, err := Load(fsys, "weather"); err == nil || !strings.Contains(err.Error(), "replace") {
				t.Fatalf("replacement not refused with context: %v", err)
			}
		})
	}
}
