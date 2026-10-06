package dep

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/greatliontech/pb/internal/localtree"
	"github.com/greatliontech/pb/internal/module/modfile"
	"github.com/greatliontech/pb/internal/plugin"
	"github.com/greatliontech/pb/internal/plugin/runner"
	"github.com/greatliontech/pb/internal/proto/compile"
	"github.com/greatliontech/pb/internal/testing/scratchtest"
)

func TestModuleReplacementKeepsSourceAndAuthoringContext(t *testing.T) {
	fx := newDep(t, map[string]string{
		"weather/pb.yaml":           "module: example.com/weather\ndeps:\n  example.com/common: v1.4.0\n  example.com/unused: v1.0.0\nreplace:\n  example.com/common: ../common\n",
		"weather/api.proto":         "syntax = \"proto3\";\nimport \"common/types.proto\";\nmessage API { common.C value = 1; }\n",
		"weather/pb.lint.yaml":      "rulesets:\n  - path: example.com/weather\n    alias: own\n",
		"weather/own.rules.yaml":    "celEnv: 1\nrules:\n  - id: OWN\n    kind: lint\n    target: file\n    severity: error\n    cel: 'false'\n    message: own policy retained\n",
		"weather/pb.gen.yaml":       "plugins:\n  - ref: ghcr.io/o/p:v1\n    out: gen\n",
		"common/pb.yaml":            "module: example.com/common\ndeps:\n  example.com/units: v2.0.0\nreplace:\n  example.com/units: ../absent\n",
		"common/common/types.proto": "syntax = \"proto3\";\npackage common;\nimport \"units.proto\";\nmessage C { Units value = 1; }\n",
		"common/pb.lint.yaml":       "this is not valid lint configuration",
		"common/pb.gen.yaml":        "this is not valid generation configuration",
		"common/pb.lock":            "this is not a consumer acceptance record",
	})
	fx.serve(t, "example.com/units", "v2.0.0", map[string]string{"pb.yaml": ws("example.com/units", ""), "units.proto": "syntax = \"proto3\";\nmessage Units {}\n"})
	fx.serve(t, "example.com/unused", "v1.0.0", map[string]string{"pb.yaml": ws("example.com/unused", "")})
	s := fx.session(t, "weather")
	list, mods, err := s.Modules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	selected := map[string]string{}
	for _, r := range list {
		selected[r.Path] = r.Version.String()
	}
	if selected["example.com/common"] != "v1.4.0" || selected["example.com/units"] != "v2.0.0" {
		t.Fatalf("wrong dependency declarations selected: %v", selected)
	}
	if s.Root.Dir != "weather" || s.Root.File != nil || len(s.Root.Modules) != 1 {
		t.Fatalf("root/ownership changed: %+v", s.Root)
	}
	for _, m := range mods {
		if m.Path == "example.com/common" && (m.Local || m.Dir != "../common" || m.Label() != "example.com/common@v1.4.0 => ../common") {
			t.Fatalf("wrong replacement role: %+v", m)
		}
	}
	if _, ok := s.Lock.Module("example.com/common", "v1.4.0"); ok {
		t.Fatal("local common was fetched/pinned")
	}
	if _, ok := s.Lock.Module("example.com/units", "v2.0.0"); !ok {
		t.Fatal("the replacement's external dependency was not accepted")
	}
	if _, err := compile.Compile(ctx, mods); err != nil {
		t.Fatal(err)
	}
	var findings strings.Builder
	if err := Lint(ctx, s, &findings, io.Discard); !errors.Is(err, ErrFindings) || !strings.Contains(findings.String(), "own policy retained") {
		t.Fatalf("own checking policy not retained: %v %s", err, findings.String())
	}
	run := &recordingRunner{res: &runner.Result{Stdout: respBytes(t, nil), Tier: plugin.TierStrong, Bounds: runner.BoundsCgroups}}
	acq := &stubAcquirer{acq: &plugin.Acquired{Image: &plugin.Export{Rootfs: "/r"}, Process: plugin.Process{Argv: []string{"/plugin"}}}}
	if err := Gen(ctx, s, GenDeps{Acquirer: acq, Runner: one(run)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(run.whole) != 1 || !slices.Equal(run.whole[0].FileToGenerate, []string{"api.proto"}) {
		t.Fatal("replacement activated generation or became a primary target")
	}
	if err := Tidy(ctx, s, io.Discard); err != nil {
		t.Fatal(err)
	}
	f, err := modfile.Parse([]byte(fx.read(t, "weather/pb.yaml")))
	if err != nil || f.Replace["example.com/common"] != "../common" || f.Deps["example.com/common"] != "v1.4.0" || len(f.Deps) != 1 {
		t.Fatalf("tidy lost root intent: %+v %v", f, err)
	}
	var why strings.Builder
	if err := Why(ctx, s, &why, "example.com/common"); err != nil || !strings.Contains(why.String(), "=> ../common") {
		t.Fatalf("replacement not reported: %v %s", err, why.String())
	}
}

func TestDependencyModuleReplacementsAreNotInherited(t *testing.T) {
	fx := newDep(t, map[string]string{
		"pb.yaml":        ws("example.com/consumer", "  example.com/weather: v1.0.0\n"),
		"consumer.proto": "syntax = \"proto3\";\nimport \"weather.proto\";\n",
	})
	fx.serve(t, "example.com/weather", "v1.0.0", map[string]string{
		"pb.yaml":       "module: example.com/weather\ndeps:\n  example.com/common: v1.4.0\nreplace:\n  example.com/common: ../absent\n",
		"weather.proto": "syntax = \"proto3\";\nimport \"common/types.proto\";\n",
	})
	fx.serve(t, "example.com/common", "v1.4.0", map[string]string{
		"pb.yaml":            ws("example.com/common", ""),
		"common/types.proto": "syntax = \"proto3\";\n// published source\n",
	})
	s := fx.session(t, ".")
	_, mods, err := s.Modules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.Root.Replaced("example.com/common") {
		t.Fatal("dependency replacement acquired root authority")
	}
	if _, ok := s.Lock.Module("example.com/common", "v1.4.0"); !ok {
		t.Fatal("consumer did not acquire the published requirement")
	}
	if _, err := compile.Compile(ctx, mods); err != nil {
		t.Fatal(err)
	}
}

func TestUnusedModuleReplacementDoesNotSelectDependency(t *testing.T) {
	fx := newDep(t, map[string]string{
		"weather/pb.yaml": "module: example.com/weather\nreplace:\n  example.com/common: ../common\n",
		"common/pb.yaml":  ws("example.com/common", "  example.com/unrequested: v1.0.0\n"),
		"common/x.proto":  "not valid protobuf",
	})
	s := fx.session(t, "weather")
	list, mods, err := s.Modules(ctx)
	if err != nil || len(list) != 0 || len(mods) != 1 {
		t.Fatalf("replacement introduced input: %v %v %v", list, mods, err)
	}
	if _, _, ok := s.FileOf(mods, "../common/x.proto"); ok {
		t.Fatal("unrequested replacement source became owned by the root")
	}
}

func TestAbsoluteModuleReplacement(t *testing.T) {
	project := scratchtest.Dir(t)
	absolute := filepath.ToSlash(scratchtest.Dir(t))
	source := osfs.New(filepath.FromSlash(absolute))
	for name, body := range map[string]string{
		"pb.yaml":           ws("example.com/common", ""),
		"common.proto":      "syntax = \"proto3\";\nmessage Common {}\n",
		"common.rules.yaml": "celEnv: 1\nrules:\n  - id: COMMON\n    kind: lint\n    target: file\n    severity: error\n    cel: 'true'\n    message: explicitly adopted\n",
	} {
		if err := util.WriteFile(source, name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fx := newDepOn(t, osfs.New(project), map[string]string{
		"weather/pb.yaml":      fmt.Sprintf("module: example.com/weather\ndeps:\n  example.com/common: v1.4.0\nreplace:\n  example.com/common: %q\n", absolute),
		"weather/api.proto":    "syntax = \"proto3\";\nimport \"common.proto\";\nmessage API { Common value = 1; }\n",
		"weather/pb.lint.yaml": "rulesets:\n  - path: example.com/common\n    alias: common\n",
	})
	cfg := Config{WS: fx.ws, Dir: "weather", Client: fx.client("proxy"), OpenDirectory: func(dir string) localtree.FS {
		if dir != absolute {
			t.Fatalf("absolute directory was rebased: %q", dir)
		}
		return localtree.New(osfs.New(filepath.FromSlash(dir)))
	}}
	s, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, mods, err := s.Modules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(mods) != 2 || mods[1].Tree == nil || mods[1].Dir != absolute || mods[1].TreePath(s.Root.Dir, "common.proto") != filepath.ToSlash(filepath.Join(filepath.FromSlash(absolute), "common.proto")) {
		t.Fatalf("absolute source binding lost: %+v", mods)
	}
	if err := Lint(ctx, s, io.Discard, io.Discard); err != nil {
		t.Fatalf("absolute source/rules did not load: %v", err)
	}
	if err := Tidy(ctx, s, io.Discard); err != nil {
		t.Fatal(err)
	}
	f, err := modfile.Parse([]byte(fx.read(t, "weather/pb.yaml")))
	if err != nil || f.Replace["example.com/common"] != absolute {
		t.Fatalf("absolute declaration changed: %+v %v", f, err)
	}
	// The default filesystem cannot silently reinterpret an absolute source
	// as a path beneath its own root when no absolute-directory provider exists.
	cfg.OpenDirectory = nil
	if _, err := Load(cfg); err == nil || !strings.Contains(err.Error(), "absolute directory access") {
		t.Fatalf("missing absolute-directory capability was not reported: %v", err)
	}
}

func TestModuleReplacementRefusesActiveDirectoryAlias(t *testing.T) {
	parent := scratchtest.Dir(t)
	fx := newDepOn(t, osfs.New(parent), map[string]string{"weather/pb.yaml": ws("example.com/weather", "")})
	alias := filepath.Join(parent, "weather-alias")
	if err := os.Symlink("weather", alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		t.Fatal(err)
	}
	for _, dir := range []string{"../weather-alias", filepath.ToSlash(alias)} {
		fx.write(t, "weather/pb.yaml", fmt.Sprintf("module: example.com/weather\nreplace:\n  example.com/common: %q\n", dir))
		_, err := Load(Config{WS: fx.ws, Dir: "weather", Client: fx.client("proxy"), SameDirectory: localtree.SameHostDirectory, OpenDirectory: func(dir string) localtree.FS { return localtree.New(osfs.New(filepath.FromSlash(dir))) }})
		if err == nil || !strings.Contains(err.Error(), "active module's directory") {
			t.Fatalf("directory alias %q accepted: %v", dir, err)
		}
	}
}

func TestGenProtectsAbsoluteReplacementDuringCleanup(t *testing.T) {
	parent := scratchtest.Dir(t)
	absolute := filepath.ToSlash(filepath.Join(parent, "weather", "gen", "common"))
	fx := newDepOn(t, osfs.New(parent), map[string]string{
		"weather/pb.yaml":                 fmt.Sprintf("module: example.com/weather\ndeps:\n  example.com/common: v1.4.0\nreplace:\n  example.com/common: %q\n", absolute),
		"weather/api.proto":               "syntax = \"proto3\"; import \"common.proto\"; message API { Common value = 1; }",
		"weather/pb.gen.yaml":             "plugins:\n  - ref: ghcr.io/o/p:v1\n    out: gen\n    clean: true\n",
		"weather/gen/common/pb.yaml":      ws("example.com/common", ""),
		"weather/gen/common/common.proto": "syntax = \"proto3\"; message Common {}",
	})
	s, err := Load(Config{WS: fx.ws, Dir: "weather", Client: fx.client("proxy"), OpenDirectory: func(dir string) localtree.FS { return localtree.New(osfs.New(filepath.FromSlash(dir))) }})
	if err != nil {
		t.Fatal(err)
	}
	run := &recordingRunner{res: &runner.Result{Stdout: respBytes(t, nil), Tier: plugin.TierStrong, Bounds: runner.BoundsCgroups}}
	acq := &stubAcquirer{acq: &plugin.Acquired{Image: &plugin.Export{Rootfs: "/r"}, Process: plugin.Process{Argv: []string{"/plugin"}}}}
	err = Gen(ctx, s, GenDeps{Acquirer: acq, Runner: one(run)}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "holds the module") || len(run.whole) != 0 {
		t.Fatalf("absolute source not protected: %v", err)
	}
	if !fx.exists(t, "weather/gen/common/common.proto") {
		t.Fatal("cleanup deleted replacement source")
	}
}

func TestWorkspaceRootCanRemainAReplacementDirectory(t *testing.T) {
	parent := scratchtest.Dir(t)
	fx := newDepOn(t, osfs.New(parent), map[string]string{
		"pb.work":         "use: [weather]\nreplace:\n  example.com/common: .\n",
		"pb.yaml":         ws("example.com/common", ""),
		"weather/pb.yaml": ws("example.com/weather", "  example.com/common: v1.0.0\n"),
	})
	s, err := Load(Config{WS: fx.ws, Dir: "weather", Client: fx.client("proxy"), SameDirectory: localtree.SameHostDirectory})
	if err != nil || !s.Root.Replaced("example.com/common") {
		t.Fatalf("standalone guard changed workspace behavior: %v", err)
	}
}

type opaqueMetadataFS struct{ billy.Filesystem }
type opaqueMetadataInfo struct{ fs.FileInfo }

func (opaqueMetadataInfo) Sys() any { return struct{}{} }
func (f opaqueMetadataFS) Stat(p string) (fs.FileInfo, error) {
	info, err := f.Filesystem.Stat(p)
	if err != nil {
		return nil, err
	}
	return opaqueMetadataInfo{info}, nil
}

func TestReplacementIdentityRequiresExplicitCapability(t *testing.T) {
	fx := newDepOn(t, opaqueMetadataFS{memfs.New()}, map[string]string{
		"weather/pb.yaml": "module: example.com/weather\nreplace:\n  example.com/common: ../common\n",
		"common/pb.yaml":  ws("example.com/common", ""),
	})
	_, err := Load(Config{WS: fx.ws, Dir: "weather", HostRoot: "/nonexistent-pb-virtual-filesystem", Client: fx.client("proxy")})
	if err != nil {
		t.Fatalf("virtual filesystem metadata caused a host read: %v", err)
	}
}
