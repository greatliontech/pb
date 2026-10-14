package genrequest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/module/modfile"
	"github.com/greatliontech/pb/internal/module/mvs"
	"github.com/greatliontech/pb/internal/module/version"
	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"
)

type moduleAuthorityFunc func(context.Context, string, version.Version) (AcceptedModule, error)

func (f moduleAuthorityFunc) AcquireModule(ctx context.Context, p string, v version.Version) (AcceptedModule, error) {
	return f(ctx, p, v)
}

// The fixture decoder projects the existing manifest format only. Production
// configuration selection supplies its own decoder; the binder has no wire schema.
func fixtureModule(data []byte, dir string) (*ModuleManifest, error) {
	m, err := modfile.Parse(data)
	if err != nil {
		return nil, err
	}
	out := &ModuleManifest{Path: m.Module, Dependencies: m.Deps, Replacements: map[string]ModuleReplacement{}}
	for name, replacement := range m.Replace {
		if !filepath.IsAbs(replacement) {
			replacement = filepath.Join(dir, filepath.FromSlash(replacement))
		}
		out.Replacements[name] = ModuleReplacement{Directory: filepath.Clean(replacement)}
	}
	return out, nil
}

func captureFixtureModule(t *testing.T, dir string) ModuleTree {
	t.Helper()
	tree, err := CaptureModuleTree(t.Context(), dir, fixtureModule)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestModuleBindingNativeReplacementClosure(t *testing.T) {
	base := t.TempDir()
	main, replacement := filepath.Join(base, "main"), filepath.Join(base, "replacement")
	putLocal(t, replacement, "pb.yaml", "module: example.com/fork\ndeps:\n  example.com/transitive: v1.0.0\n")
	putLocal(t, replacement, "b.proto", `syntax="proto3"; import "c.proto"; message B { C c=1; }`)
	putLocal(t, main, "pb.yaml", "module: example.com/main\ndeps:\n  example.com/dep: v1.0.0\nreplace:\n  example.com/dep: ../replacement\n")
	putLocal(t, main, "a.proto", `syntax="proto3"; import "b.proto"; message A { B b=1; }`)
	putLocal(t, main, "unused.proto", "invalid unselected source")
	putLocal(t, main, "pb.gen.yaml", "malformed author generation")
	putLocal(t, main, "nested/pb.yaml", "module: example.com/nested\n")
	putLocal(t, main, "nested/not-owned.proto", "invalid nested module source")
	trees := []ModuleTree{captureFixtureModule(t, main), captureFixtureModule(t, replacement)}
	var calls []string
	authority := moduleAuthorityFunc(func(_ context.Context, name string, v version.Version) (AcceptedModule, error) {
		calls = append(calls, name+"@"+v.String())
		if name != "example.com/transitive" {
			return AcceptedModule{}, fmt.Errorf("unexpected acquisition: %s", name)
		}
		return AcceptedModule{Identity: "origin/commit/subtree", Sources: []SourceFile{{Path: "c.proto", Data: []byte(`syntax="proto3"; message C { string captured=1; }`)}}}, nil
	})
	c := LocalModuleContext{Identity: "native-main", Main: []string{trees[0].Directory}, Trees: trees, Authority: authority}
	input := LocalModuleInput{Context: c.Identity, Directory: filepath.Join(trees[0].Directory, "subdirectory"), Files: []string{"a.proto"}}
	b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{input, input}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"example.com/transitive@v1.0.0"}) {
		t.Fatal(calls)
	}
	putLocal(t, main, "a.proto", "invalid later edit")
	trees[1].Sources[0].Data[0] = '!'
	r, err := b.Prepare(t.Context(), map[string]SourceJob{"client": {}, "expanded": {Imports: AllImports()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r["client"].FileToGenerate, []string{"a.proto"}) || !slices.Equal(descriptorNames(r["client"].ProtoFile), []string{"c.proto", "b.proto", "a.proto"}) {
		t.Fatal(r)
	}
	if !slices.Equal(slices.Sorted(slices.Values(r["expanded"].FileToGenerate)), []string{"a.proto", "b.proto", "c.proto"}) {
		t.Fatal(r)
	}
}

func memoryModule(dir, name, file string) ModuleTree {
	return ModuleTree{Directory: dir, Manifest: &ModuleManifest{Path: name}, Sources: []SourceFile{{Path: file, Data: []byte(`syntax="proto3";`)}}}
}

func TestModuleBindingWorkspaceSelectionAndStandaloneMode(t *testing.T) {
	base := t.TempDir()
	a := memoryModule(filepath.Join(base, "outside", "a"), "example.com/a", "a.proto")
	b := memoryModule(filepath.Join(base, "elsewhere", "b"), "example.com/b", "b.proto")
	a.Manifest.Dependencies = map[string]string{b.Manifest.Path: "v1.0.0"}
	a.Sources[0].Data = []byte(`syntax="proto3"; import "b.proto"; message A { B b=1; }`)
	b.Sources[0].Data = []byte(`syntax="proto3"; message B {}`)
	c := LocalModuleContext{Identity: "workspace", Workspace: filepath.Join(base, "work", "pb.work"), Main: []string{a.Directory, b.Directory}, Trees: []ModuleTree{a, b}}
	for _, tc := range []struct {
		name    string
		input   LocalModuleInput
		targets []string
	}{
		{"default member", LocalModuleInput{Directory: filepath.Join(a.Directory, "child")}, []string{"a.proto"}},
		{"named member", LocalModuleInput{Module: b.Manifest.Path}, []string{"b.proto"}},
		{"whole workspace", LocalModuleInput{Scope: "workspace"}, []string{"a.proto", "b.proto"}},
		{"workspace files", LocalModuleInput{Scope: "workspace", Files: []string{"b*", "*.proto"}}, []string{"a.proto", "b.proto"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.input.Context = c.Identity
			binding, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{tc.input}, nil)
			if err != nil {
				t.Fatal(err)
			}
			r, err := binding.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
			if err != nil || !slices.Equal(r["job"].FileToGenerate, tc.targets) {
				t.Fatalf("%v: %v", r, err)
			}
		})
	}
	c.Workspace, c.Main = "", []string{a.Directory}
	if _, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: c.Identity, Directory: a.Directory}}, nil); err == nil || !strings.Contains(err.Error(), "acceptance authority") {
		t.Fatalf("standalone borrowed workspace member: %v", err)
	}
}

func TestModuleBindingAuthorityTransitiveSelection(t *testing.T) {
	a := memoryModule(filepath.Join(t.TempDir(), "a"), "a", "a.proto")
	a.Manifest.Dependencies = map[string]string{"b": "v1.0.0", "c": "v1.0.0"}
	var calls []string
	c := LocalModuleContext{Identity: "isolated", Main: []string{a.Directory}, Trees: []ModuleTree{a}}
	c.Authority = moduleAuthorityFunc(func(_ context.Context, name string, v version.Version) (AcceptedModule, error) {
		calls = append(calls, name+"@"+v.String())
		m := &ModuleManifest{Path: name}
		if name == "c" {
			m.Dependencies = map[string]string{"b": "v2.0.0"}
		}
		if name == "b" && v.String() == "v1.0.0" {
			m.Dependencies = map[string]string{"d": "v1.0.0"}
		}
		// A dependency's replacement must never enter the active mapping.
		m.Replacements = map[string]ModuleReplacement{"d": {Directory: "unavailable"}}
		field := "version_one"
		if v.String() == "v2.0.0" {
			field = "version_two"
		}
		return AcceptedModule{Identity: name + v.String(), Manifest: m, Sources: []SourceFile{{Path: name + ".proto", Data: []byte(`syntax="proto3"; message Selected { string ` + field + `=1; }`)}}}, nil
	})
	b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: c.Identity, Module: "b"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(calls)
	if !slices.Equal(calls, []string{"b@v1.0.0", "b@v2.0.0", "c@v1.0.0", "d@v1.0.0"}) {
		t.Fatal(calls)
	}
	r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
	if err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"b.proto"}) {
		t.Fatalf("%v %v", r, err)
	}
	if r["job"].ProtoFile[0].MessageType[0].Field[0].GetName() != "version_two" {
		t.Fatal("did not select the transitive higher major")
	}
	for _, refusal := range []string{"frozen: missing member/workspace acceptance", "current policy rejected accepted identity", "conflicting member records", "acceptance persistence failed"} {
		c.Authority = moduleAuthorityFunc(func(context.Context, string, version.Version) (AcceptedModule, error) {
			return AcceptedModule{}, fmt.Errorf("%s", refusal)
		})
		binding, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: c.Identity, Directory: a.Directory}}, nil)
		if binding != nil || err == nil || !strings.Contains(err.Error(), refusal) {
			t.Fatalf("authority refusal lost: %v %v", binding, err)
		}
	}
}

func TestModuleBindingInputRefusals(t *testing.T) {
	a := memoryModule(filepath.Join(t.TempDir(), "a"), "a", "a.proto")
	c := LocalModuleContext{Identity: "ctx", Main: []string{a.Directory}, Trees: []ModuleTree{a}}
	for _, input := range []LocalModuleInput{
		{Context: "missing"}, {Context: "ctx", Module: "missing"}, {Context: "ctx", Scope: "workspace"},
		{Context: "ctx", Scope: "all"}, {Context: "ctx", Scope: "workspace", Module: "a"},
		{Context: "ctx", Directory: a.Directory, Files: []string{}},
		{Context: "ctx", Directory: a.Directory, Files: []string{"a.proto", "absent"}},
		{Context: "ctx", Directory: a.Directory, Files: []string{"["}},
		{Context: "ctx", Directory: filepath.Dir(a.Directory)},
	} {
		binding, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{input}, nil)
		if err == nil || binding != nil {
			t.Fatalf("accepted %#v", input)
		}
	}
	if _, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "ctx", Module: "a"}}, []string{"."}); err == nil {
		t.Fatal("module include roots accepted")
	}
	c.Trees[0].Manifest = nil
	if _, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "ctx", Module: "a"}}, nil); err == nil {
		t.Fatal("missing local manifest accepted")
	}
}

func TestModuleBindingDoesNotSuppressAuthorityCrossingFailure(t *testing.T) {
	a := memoryModule(filepath.Join(t.TempDir(), "a"), "a", "a.proto")
	a.Manifest.Dependencies = map[string]string{"b": "v1.0.0"}
	c := LocalModuleContext{Identity: "ctx", Main: []string{a.Directory}, Trees: []ModuleTree{a}, Authority: moduleAuthorityFunc(func(context.Context, string, version.Version) (AcceptedModule, error) {
		return AcceptedModule{}, &mvs.CrossingError{}
	})}
	binding, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: c.Identity, Module: "a"}}, nil)
	if err == nil || binding != nil {
		t.Fatal("acquisition refusal was mistaken for informational selection result")
	}
}

func TestModuleBindingWorkspaceReplacementAuthority(t *testing.T) {
	base := t.TempDir()
	a := memoryModule(filepath.Join(base, "a"), "a", "a.proto")
	b := memoryModule(filepath.Join(base, "b"), "b", "b.proto")
	x := memoryModule(filepath.Join(base, "x"), "fork", "x.proto")
	a.Manifest.Dependencies = map[string]string{"x": "v1.0.0"}
	a.Manifest.Replacements = map[string]ModuleReplacement{"x": {Directory: filepath.Join(base, "missing-a")}}
	b.Manifest.Replacements = map[string]ModuleReplacement{"x": {Directory: filepath.Join(base, "missing-b")}}
	c := LocalModuleContext{Identity: "work", Workspace: filepath.Join(base, "pb.work"), Main: []string{a.Directory, b.Directory}, Trees: []ModuleTree{a, b, x}}
	input := []LocalModuleInput{{Context: "work", Module: "x"}}
	if _, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, input, nil); err == nil || !strings.Contains(err.Error(), "conflicting main replacements") {
		t.Fatalf("conflicting member directives: %v", err)
	}
	c.Replacements = map[string]ModuleReplacement{"x": {Directory: x.Directory}}
	binding, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := binding.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
	if err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"x.proto"}) {
		t.Fatalf("%v %v", r, err)
	}
	// Pair substitution uses the replacement's own identity and declaration,
	// never the originally required pair or a dependency's substitutions.
	c.Replacements["x"] = ModuleReplacement{Path: "fork", Version: "v3.0.0"}
	c.Authority = moduleAuthorityFunc(func(_ context.Context, name string, v version.Version) (AcceptedModule, error) {
		if name != "fork" || v.String() != "v3.0.0" {
			return AcceptedModule{}, fmt.Errorf("wrong acquired pair %s@%s", name, v)
		}
		return AcceptedModule{Identity: "published-fork", Manifest: x.Manifest, Sources: x.Sources}, nil
	})
	binding, err = BindLocalModules(t.Context(), []LocalModuleContext{c}, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := binding.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestModuleBindingProviderOriginsAndExplicitStandard(t *testing.T) {
	a := memoryModule(filepath.Join(t.TempDir(), "a"), "a", "google/protobuf/empty.proto")
	a.Sources[0].Data = []byte(`syntax="proto3"; package explicit; message UserCopy {}`)
	c := LocalModuleContext{Identity: "one-origin", Main: []string{a.Directory}, Trees: []ModuleTree{a}}
	other := c
	other.Identity = "independent-origin"
	inputs := []LocalModuleInput{{Context: c.Identity, Module: "a"}, {Context: other.Identity, Module: "a"}}
	b, err := BindLocalModules(t.Context(), []LocalModuleContext{c, other}, inputs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err == nil || r != nil {
		t.Fatal("independent identical providers coalesced")
	}
	b, err = BindLocalModules(t.Context(), []LocalModuleContext{c}, inputs[:1], nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
	if err != nil || r["job"].ProtoFile[0].GetPackage() != "explicit" {
		t.Fatalf("explicit standard provider lost: %v %v", r, err)
	}
}

func TestModuleBindingRejectsOverlappingMemberProviders(t *testing.T) {
	base := t.TempDir()
	a := memoryModule(filepath.Join(base, "a"), "a", "same.proto")
	b := memoryModule(filepath.Join(base, "b"), "b", "same.proto")
	c := LocalModuleContext{Identity: "work", Workspace: filepath.Join(base, "pb.work"), Main: []string{a.Directory, b.Directory}, Trees: []ModuleTree{a, b}}
	if result, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "work", Module: "a"}}, nil); err == nil || result != nil || !strings.Contains(err.Error(), "provided by") {
		t.Fatalf("overlap accepted: %v %v", result, err)
	}
}

func TestModuleTreeOrdinaryMembersAndManifest(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "module/pb.yaml", "module: example.com/a\n")
	putLocal(t, base, "module/a.proto", `syntax="proto3";`)
	putLocal(t, base, "module/nested/pb.yaml", "invalid nested manifest")
	putLocal(t, base, "module/nested/b.proto", "invalid nested source")
	dir := filepath.Join(base, "module")
	if err := os.Symlink(filepath.Join(dir, "a.proto"), filepath.Join(dir, "linked.proto")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(dir, filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	tree := captureFixtureModule(t, filepath.Join(base, "alias"))
	if tree.Directory != dir || len(tree.Sources) != 2 || tree.Sources[0].Path != "a.proto" || tree.Sources[1].Path != "pb.yaml" {
		t.Fatal(tree)
	}
	if _, err := CaptureModuleTree(t.Context(), base, fixtureModule); err == nil {
		t.Fatal("manifest-free local directory accepted")
	}
	if err := os.Remove(filepath.Join(dir, "pb.yaml")); err != nil {
		t.Fatal(err)
	}
	putLocal(t, base, "manifest", "module: example.com/a\n")
	if err := os.Symlink(filepath.Join(base, "manifest"), filepath.Join(dir, "pb.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := CaptureModuleTree(t.Context(), dir, fixtureModule); err == nil {
		t.Fatal("linked configuration accepted")
	}
}

func TestModuleBindingSelectionUnionProperty(t *testing.T) {
	base := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 12).Draw(t, "files")
		a := memoryModule(filepath.Join(base, "a"), "a", "unused")
		a.Sources = nil
		var selected []string
		for i := range n {
			name := fmt.Sprintf("f%d.proto", i)
			a.Sources = append(a.Sources, SourceFile{Path: name, Data: []byte(`syntax="proto3";`)})
			selected = append(selected, name)
		}
		c := LocalModuleContext{Identity: "memory", Main: []string{a.Directory}, Trees: []ModuleTree{a}}
		var inputs []LocalModuleInput
		union := map[string]bool{}
		for range rapid.IntRange(2, 8).Draw(t, "subsets") {
			subset := rapid.SliceOfN(rapid.SampledFrom(selected), 1, n).Draw(t, "subset")
			for _, file := range subset {
				union[file] = true
			}
			inputs = append(inputs, LocalModuleInput{Context: c.Identity, Module: "a", Files: subset})
		}
		b, err := BindLocalModules(context.Background(), []LocalModuleContext{c}, inputs, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := b.Prepare(context.Background(), map[string]SourceJob{"a": {}, "b": {}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		selected = nil
		for file := range union {
			selected = append(selected, file)
		}
		slices.Sort(selected)
		if !slices.Equal(r["a"].FileToGenerate, selected) || !proto.Equal(r["a"], r["b"]) {
			t.Fatal(r)
		}
	})
}
