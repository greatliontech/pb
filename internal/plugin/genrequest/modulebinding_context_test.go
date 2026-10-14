package genrequest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/module/version"
	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"
)

func TestModuleBindingForkDeclarationRelationship(t *testing.T) {
	for _, declared := range []string{"upstream", "fork", "unrelated"} {
		t.Run(declared, func(t *testing.T) {
			a := memoryModule(filepath.Join(t.TempDir(), "a"), "a", "a.proto")
			a.Manifest.Dependencies = map[string]string{"upstream": "v1.0.0"}
			a.Manifest.Replacements = map[string]ModuleReplacement{"upstream": {Path: "fork", Version: "v2.0.0"}}
			const identity = "fork-origin/accepted-commit/subtree"
			acquired := AcceptedModule{Identity: identity, Manifest: &ModuleManifest{Path: declared}, Sources: []SourceFile{{Path: "fork.proto", Data: []byte(`syntax="proto3"; message Fork {}`)}}}
			var calls []string
			c := LocalModuleContext{Identity: "ctx", Main: []string{a.Directory}, Trees: []ModuleTree{a}, Authority: moduleAuthorityFunc(func(_ context.Context, p string, v version.Version) (AcceptedModule, error) {
				calls = append(calls, p+"@"+v.String())
				return acquired, nil
			})}
			binding, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "ctx", Module: "upstream"}}, nil)
			if !slices.Equal(calls, []string{"fork@v2.0.0"}) || acquired.Identity != identity || acquired.Manifest.Path != declared {
				t.Fatalf("source authority was relabeled: %v %#v", calls, acquired)
			}
			if declared == "unrelated" {
				if err == nil || binding != nil || !strings.Contains(err.Error(), "unrelated identity") {
					t.Fatalf("unrelated declaration: %v %v", binding, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(binding.contexts[0].Roots[1].Identity, identity) {
				t.Fatal("accepted fork identity not retained")
			}
			r, err := binding.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
			if err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"fork.proto"}) {
				t.Fatalf("%v %v", r, err)
			}
		})
	}
}

func TestModuleBindingCachedForkRevalidatesEachUse(t *testing.T) {
	a := memoryModule(filepath.Join(t.TempDir(), "a"), "main", "a.proto")
	a.Manifest.Dependencies = map[string]string{"a": "v1.0.0", "b": "v1.0.0"}
	a.Manifest.Replacements = map[string]ModuleReplacement{"a": {Path: "fork", Version: "v1.0.0"}, "b": {Path: "fork", Version: "v1.0.0"}}
	calls := 0
	c := LocalModuleContext{Identity: "ctx", Main: []string{a.Directory}, Trees: []ModuleTree{a}, Authority: moduleAuthorityFunc(func(_ context.Context, p string, v version.Version) (AcceptedModule, error) {
		calls++
		if p != "fork" {
			t.Fatalf("wrong source %q", p)
		}
		return AcceptedModule{Identity: "fork-origin", Manifest: &ModuleManifest{Path: "a"}}, nil
	})}
	if b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "ctx", Module: "main"}}, nil); err == nil || b != nil || !strings.Contains(err.Error(), "unrelated identity") {
		t.Fatalf("cached relationship bypass: %v %v", b, err)
	}
	if calls != 1 {
		t.Fatalf("actual source pair acquired %d times", calls)
	}
	delete(a.Manifest.Replacements, "a")
	delete(a.Manifest.Dependencies, "b")
	c.Authority = moduleAuthorityFunc(func(context.Context, string, version.Version) (AcceptedModule, error) {
		return AcceptedModule{Identity: "other", Manifest: &ModuleManifest{Path: "fork"}}, nil
	})
	if _, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "ctx", Module: "main"}}, nil); err == nil {
		t.Fatal("unreplaced mismatch admitted")
	}
}

func TestModuleBindingDirectoryReplacementReachability(t *testing.T) {
	for _, workfile := range []bool{false, true} {
		for _, transitive := range []bool{false, true} {
			t.Run(fmt.Sprintf("workspace=%v/transitive=%v", workfile, transitive), func(t *testing.T) {
				base := t.TempDir()
				a := memoryModule(filepath.Join(base, "main"), "main", "a.proto")
				target := filepath.Join(base, "absent")
				replacement := map[string]ModuleReplacement{"dep": {Directory: target}}
				c := LocalModuleContext{Identity: "ctx", Main: []string{a.Directory}, Trees: []ModuleTree{a}}
				if workfile {
					c.Workspace, c.Replacements = filepath.Join(base, "pb.work"), replacement
					a.Manifest.Replacements = map[string]ModuleReplacement{"dep": {Directory: filepath.Join(base, "suppressed")}}
				} else {
					a.Manifest.Replacements = replacement
				}
				inputs := []LocalModuleInput{{Context: "ctx", Module: "main"}}
				binding, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, inputs, nil)
				if err != nil {
					t.Fatalf("unused target required: %v", err)
				}
				if _, err := binding.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil {
					t.Fatal(err)
				}
				a.Manifest.Dependencies = map[string]string{"dep": "v1.0.0"}
				calls := 0
				if transitive {
					a.Manifest.Dependencies = map[string]string{"bridge": "v1.0.0"}
					c.Authority = moduleAuthorityFunc(func(_ context.Context, p string, _ version.Version) (AcceptedModule, error) {
						calls++
						if p != "bridge" {
							t.Fatalf("local replacement acquired: %s", p)
						}
						return AcceptedModule{Identity: "bridge-origin", Manifest: &ModuleManifest{Path: "bridge", Dependencies: map[string]string{"dep": "v1.0.0"}}}, nil
					})
				}
				if b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, inputs, nil); b != nil || err == nil || !strings.Contains(err.Error(), "missing local manifest") || !strings.Contains(err.Error(), target) {
					t.Fatalf("reachable missing target: %v %v", b, err)
				}
				local := memoryModule(target, "local-fork", "dep.proto")
				c.Trees = append(c.Trees, local)
				binding, err = BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "ctx", Module: "dep"}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				r, err := binding.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
				if err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"dep.proto"}) {
					t.Fatalf("%v %v", r, err)
				}
				if transitive && calls != 2 {
					t.Fatalf("transitive manifests not acquired once per binding: %d", calls)
				}
			})
		}
	}
}

func TestModuleBindingUnusedNativeReplacement(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "pb.yaml", "module: example.com/main\nreplace:\n  example.com/unused: ./absent\n")
	putLocal(t, dir, "a.proto", `syntax="proto3";`)
	tree := captureFixtureModule(t, dir)
	c := LocalModuleContext{Identity: "native", Main: []string{tree.Directory}, Trees: []ModuleTree{tree}}
	b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "native", Module: "example.com/main"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil {
		t.Fatal(err)
	}
	tree.Manifest.Replacements["example.com/unused"] = ModuleReplacement{Directory: filepath.Join(dir, "absent"), Path: "invalid-mixed-pair", Version: "v1.0.0"}
	if _, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "native", Module: "example.com/main"}}, nil); err == nil || !strings.Contains(err.Error(), "mixes directory and pair") {
		t.Fatalf("unused invalid declaration admitted: %v", err)
	}
}

func TestModuleBindingNonProtoNativeMemoryParity(t *testing.T) {
	base := t.TempDir()
	aDir, bDir := filepath.Join(base, "a"), filepath.Join(base, "b")
	main := `syntax="proto3"; import "types.inc"; message A { Types t=1; }`
	fragment := `syntax="proto3"; message Types {}`
	for name, data := range map[string]string{"pb.yaml": "module: example.com/a\n", "a.proto": main, "types.inc": fragment, "ambiguous.inc": fragment, "pb.gen.yaml": "invalid author config", "nested/pb.yaml": "invalid nested manifest", "nested/hidden.inc": fragment} {
		putLocal(t, aDir, name, data)
	}
	for name, data := range map[string]string{"pb.yaml": "module: example.com/b\n", "b.proto": `syntax="proto3"; message B {}`, "ambiguous.inc": fragment, "pb.gen.yaml": "other invalid author config"} {
		putLocal(t, bDir, name, data)
	}
	native := []ModuleTree{captureFixtureModule(t, aDir), captureFixtureModule(t, bDir)}
	memory := []ModuleTree{memoryModule(native[0].Directory, "example.com/a", "a.proto"), memoryModule(native[1].Directory, "example.com/b", "b.proto")}
	memory[0].Sources = []SourceFile{{Path: "a.proto", Data: []byte(main)}, {Path: "types.inc", Data: []byte(fragment)}, {Path: "pb.yaml", Data: []byte("module: example.com/a\n")}, {Path: "pb.gen.yaml", Data: []byte("invalid author config")}}
	memory[1].Sources = []SourceFile{{Path: "b.proto", Data: []byte(`syntax="proto3"; message B {}`)}, {Path: "pb.yaml", Data: []byte("module: example.com/b\n")}, {Path: "pb.gen.yaml", Data: []byte("other invalid author config")}}
	for i := range memory {
		memory[i].Sources = append(memory[i].Sources, SourceFile{Path: "ambiguous.inc", Data: []byte(fragment)})
	}
	var bindings []*ModuleBinding
	for _, trees := range [][]ModuleTree{native, memory} {
		c := LocalModuleContext{Identity: "workspace", Workspace: filepath.Join(base, "pb.work"), Main: []string{trees[0].Directory, trees[1].Directory}, Trees: trees}
		b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "workspace", Scope: "workspace"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		bindings = append(bindings, b)
	}
	jobs := map[string]SourceJob{"job": {}}
	n, err := bindings[0].Prepare(t.Context(), jobs, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := bindings[1].Prepare(t.Context(), jobs, nil)
	if err != nil || !proto.Equal(n["job"], m["job"]) {
		t.Fatalf("native/memory mismatch: %v", err)
	}
	if !slices.Equal(n["job"].FileToGenerate, []string{"a.proto", "b.proto"}) || !slices.Contains(descriptorNames(n["job"].ProtoFile), "types.inc") {
		t.Fatal(n)
	}
	// Independent origins still have independent schema providers, but merely
	// co-listing their ordinary configuration files does not consume those files
	// as schemas. This must hold before and after native snapshot adaptation.
	for _, trees := range [][]ModuleTree{native, memory} {
		var contexts []LocalModuleContext
		var inputs []LocalModuleInput
		for i, tree := range trees {
			id := fmt.Sprintf("origin%d", i)
			contexts = append(contexts, LocalModuleContext{Identity: id, Main: []string{tree.Directory}, Trees: []ModuleTree{tree}})
			inputs = append(inputs, LocalModuleInput{Context: id, Module: tree.Manifest.Path})
		}
		b, err := BindLocalModules(t.Context(), contexts, inputs, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := b.Prepare(t.Context(), jobs, nil)
		if err != nil || !proto.Equal(r["job"], n["job"]) {
			t.Fatalf("independent unused candidates became providers: %v", err)
		}
		for i := range contexts {
			tree := contexts[i].Trees[0]
			tree.Sources = cloneSources(tree.Sources)
			for j := range tree.Sources {
				if strings.HasSuffix(tree.Sources[j].Path, ".proto") {
					tree.Sources[j].Data = []byte(`syntax="proto3"; import "ambiguous.inc";`)
				}
			}
			contexts[i].Trees = []ModuleTree{tree}
		}
		b, err = BindLocalModules(t.Context(), contexts, inputs, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := b.Prepare(t.Context(), jobs, nil); err == nil || r != nil || !strings.Contains(err.Error(), `path "ambiguous.inc" provided by`) {
			t.Fatalf("independent consumed candidates coalesced: %v %v", r, err)
		}
	}
	for _, importPath := range []string{"nested/hidden.inc", "ambiguous.inc"} {
		putLocal(t, aDir, "a.proto", `syntax="proto3"; import "`+importPath+`";`)
		c := LocalModuleContext{Identity: "workspace", Workspace: filepath.Join(base, "pb.work"), Main: []string{native[0].Directory, native[1].Directory}, Trees: []ModuleTree{captureFixtureModule(t, aDir), native[1]}}
		b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "workspace", Module: "example.com/a"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := b.Prepare(t.Context(), jobs, nil); err == nil || r != nil || !strings.Contains(err.Error(), importPath) || importPath == "ambiguous.inc" && !strings.Contains(err.Error(), "provided by") {
			t.Fatalf("import %q: %v %v", importPath, r, err)
		}
	}
	t.Run("linked import", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(aDir, "types.inc"), filepath.Join(aDir, "linked.inc")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		putLocal(t, aDir, "a.proto", `syntax="proto3"; import "linked.inc";`)
		tree := captureFixtureModule(t, aDir)
		c := LocalModuleContext{Identity: "local", Main: []string{tree.Directory}, Trees: []ModuleTree{tree}}
		b, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "local", Module: "example.com/a"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := b.Prepare(t.Context(), jobs, nil); err == nil || r != nil || !strings.Contains(err.Error(), "linked.inc") {
			t.Fatalf("linked import admitted: %v %v", r, err)
		}
	})
}

func TestModuleBindingReplacementReachabilityProperty(t *testing.T) {
	base := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		a := memoryModule(filepath.Join(base, "main"), "main", "a.proto")
		a.Manifest.Dependencies = map[string]string{}
		a.Manifest.Replacements = map[string]ModuleReplacement{}
		c := LocalModuleContext{Identity: "ctx", Main: []string{a.Directory}, Trees: []ModuleTree{a}}
		missing := false
		for i := range rapid.IntRange(1, 8).Draw(t, "replacements") {
			name := fmt.Sprintf("dep%d", i)
			dir := filepath.Join(base, name)
			a.Manifest.Replacements[name] = ModuleReplacement{Directory: dir}
			reached := rapid.Bool().Draw(t, "reached")
			present := rapid.Bool().Draw(t, "present")
			if reached {
				a.Manifest.Dependencies[name] = "v1.0.0"
			}
			if present {
				c.Trees = append(c.Trees, memoryModule(dir, name, name+".proto"))
			}
			missing = missing || reached && !present
		}
		b, err := BindLocalModules(context.Background(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "ctx", Module: "main"}}, nil)
		if missing {
			if err == nil || b != nil {
				t.Fatal("missing reachable replacement accepted")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.Prepare(context.Background(), map[string]SourceJob{"job": {}}, nil); err != nil {
			t.Fatal(err)
		}
	})
}
