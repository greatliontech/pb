package genrequest

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOrdinarySnapshotExplicitStart(t *testing.T) {
	c := sourceContext("ordinary",
		source("types.inc", `syntax="proto3"; import "helper.inc"; message Types { Helper h=1; }`),
		source("helper.inc", `syntax="proto3"; message Helper {}`),
		source("unrelated.proto", `invalid unselected schema`))
	c.OrdinaryFiles = true
	input := SourceInput{Context: c.Identity, Paths: []string{"types.inc", "types.inc"}}
	r, err := PrepareSources(t.Context(), []SourceContext{c}, []SourceInput{input, input}, nil, map[string]SourceJob{"job": {}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r["job"].FileToGenerate, []string{"types.inc"}) || !slices.Equal(descriptorNames(r["job"].ProtoFile), []string{"helper.inc", "types.inc"}) {
		t.Fatalf("explicit candidate was not promoted with its retained closure: %v", r)
	}
}

func TestOrdinarySnapshotExplicitStartAmbiguity(t *testing.T) {
	c := sourceContext("ordinary", source("a.proto", `syntax="proto3";`), source("types.inc", `syntax="proto3"; message First {}`))
	c.OrdinaryFiles = true
	c.Roots = append(c.Roots, SourceRoot{Identity: "other", Files: []SourceFile{source("types.inc", `invalid shadowed source`)}})
	inputs := []SourceInput{{Context: c.Identity, Paths: []string{"a.proto", "types.inc"}}}
	jobs := map[string]SourceJob{"selected": {Targets: []string{"a.proto"}}, "unselected": {Targets: []string{"types.inc"}}}
	if r, err := PrepareSources(t.Context(), []SourceContext{c}, inputs, nil, jobs, []string{"selected"}); err == nil || r != nil || !strings.Contains(err.Error(), `path "types.inc" provided by`) {
		t.Fatalf("unselected explicit candidate ambiguity waived: %v %v", r, err)
	}
	// Promotion does not replace ordered include-root lookup with unordered
	// module resolution. Only the first root supplies the explicit occurrence.
	c.OrderedRoots = true
	r, err := PrepareSources(t.Context(), []SourceContext{c}, inputs, nil, jobs, []string{"unselected"})
	if err != nil {
		t.Fatal(err)
	}
	if r["unselected"].ProtoFile[0].MessageType[0].GetName() != "First" {
		t.Fatal("explicit promotion lost ordered lookup")
	}
}

func TestOrdinarySnapshotExplicitStartCollisions(t *testing.T) {
	jobs := map[string]SourceJob{"selected": {Targets: []string{"a.proto"}}, "unselected": {Targets: []string{"types.inc"}}}
	for _, secondOrdinary := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			a := sourceContext("one", source("a.proto", `syntax="proto3";`), source("types.inc", `syntax="proto3";`))
			b := sourceContext("two", source("b.proto", `syntax="proto3";`), source("types.inc", `syntax="proto3";`))
			a.OrdinaryFiles, b.OrdinaryFiles = true, secondOrdinary
			inputs := []SourceInput{{Context: "one", Paths: []string{"a.proto", "types.inc", "types.inc"}}, {Context: "two", Paths: []string{"b.proto", "types.inc"}}}
			if reverse {
				slices.Reverse(inputs)
			}
			if r, err := PrepareSources(t.Context(), []SourceContext{a, b}, inputs, nil, jobs, []string{"selected"}); err == nil || r != nil || !strings.Contains(err.Error(), `path "types.inc" provided by`) {
				t.Fatalf("explicit conflict waived (ordinary=%v reverse=%v): %v %v", secondOrdinary, reverse, r, err)
			}
		}
	}
}

func TestOrdinarySnapshotExplicitStartDescriptorCollision(t *testing.T) {
	jobs := map[string]SourceJob{"selected": {Targets: []string{"a.proto"}}, "unselected": {Targets: []string{"types.inc"}}}
	a := sourceContext("ordinary", source("a.proto", `syntax="proto3";`), source("types.inc", `syntax="proto3";`))
	a.OrdinaryFiles = true
	inputs := []SourceInput{{Context: a.Identity, Paths: []string{"a.proto", "types.inc"}}}
	artifacts := []Artifact{artifact(t, "binary", descriptor("types.inc"))}
	if r, err := PrepareSources(t.Context(), []SourceContext{a}, inputs, artifacts, jobs, []string{"selected"}); err == nil || r != nil || !strings.Contains(err.Error(), `path "types.inc" provided by`) || !strings.Contains(err.Error(), "descriptor artifact") {
		t.Fatalf("unselected explicit start/descriptor conflict waived: %v %v", r, err)
	}
}

func TestExplicitSchemaCollisionsRemainPoolWide(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		ordinary   bool
		collision  bool
	}{
		{"explicit nonproto", "shared.inc", false, true},
		{"incidental nonproto", "shared.inc", true, false},
		{"ordinary proto", "shared.proto", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := sourceContext("one", source("a.proto", `syntax="proto3";`), source(tc.path, `syntax="proto3";`))
			b := sourceContext("two", source("b.proto", `syntax="proto3";`), source(tc.path, `syntax="proto3";`))
			a.OrdinaryFiles, b.OrdinaryFiles = tc.ordinary, tc.ordinary
			r, err := PrepareSources(t.Context(), []SourceContext{a, b}, []SourceInput{{Context: "one", Paths: []string{"a.proto"}}, {Context: "two", Paths: []string{"b.proto"}}}, nil, map[string]SourceJob{"only": {Targets: []string{"a.proto"}}}, nil)
			if tc.collision {
				if err == nil || r != nil || !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), "provided by") {
					t.Fatalf("unselected explicit schema conflict waived: %v %v", r, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	a := sourceContext("source", source("a.proto", `syntax="proto3";`), source("unused.inc", `syntax="proto3";`))
	inputs := []SourceInput{{Context: "source", Paths: []string{"a.proto"}}}
	jobs := map[string]SourceJob{"only": {Targets: []string{"a.proto"}}}
	for _, artifacts := range [][]Artifact{
		{artifact(t, "first", descriptor("unused.inc"))},
		{artifact(t, "first", descriptor("other.inc")), artifact(t, "second", descriptor("other.inc"))},
	} {
		if r, err := PrepareSources(t.Context(), []SourceContext{a}, inputs, artifacts, jobs, nil); err == nil || r != nil {
			t.Fatalf("unselected descriptor-pool conflict waived: %v %v", r, err)
		}
	}
}

func TestLooseIncidentalCandidatesAndModuleComposition(t *testing.T) {
	base := t.TempDir()
	looseDir, moduleDir, second := filepath.Join(base, "loose"), filepath.Join(base, "module"), filepath.Join(base, "second")
	putLocal(t, looseDir, "a.proto", `syntax="proto3"; import "types.inc"; message A { Chosen c=1; }`)
	putLocal(t, looseDir, "types.inc", `syntax="proto3"; message Chosen { string first=1; }`)
	putLocal(t, second, "types.inc", `invalid shadowed import`)
	putLocal(t, looseDir, "README", `incidental loose metadata`)
	putLocal(t, moduleDir, "README", `syntax="proto3"; message ModuleInfo {}`)
	putLocal(t, moduleDir, "pb.yaml", "module: example.com/member\n")
	putLocal(t, moduleDir, "b.proto", `syntax="proto3"; import "README"; message B { ModuleInfo info=1; }`)
	loose, err := CaptureLocalFiles(t.Context(), base, []LocalFileInput{{Source: "loose/a.proto"}}, []string{"loose", "second"})
	if err != nil {
		t.Fatal(err)
	}
	tree := captureFixtureModule(t, moduleDir)
	c := LocalModuleContext{Identity: "module", Main: []string{tree.Directory}, Trees: []ModuleTree{tree}}
	module, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "module", Module: "example.com/member"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	contexts := append(loose.contexts, module.contexts...)
	inputs := append(loose.inputs, module.inputs...)
	r, err := PrepareSources(t.Context(), contexts, inputs, nil, map[string]SourceJob{"only": {}}, nil)
	if err != nil {
		t.Fatalf("incidental loose members became schema declarations: %v", err)
	}
	found := false
	for _, file := range r["only"].ProtoFile {
		if file.GetName() == "types.inc" {
			found = true
			if file.MessageType[0].Field[0].GetName() != "first" {
				t.Fatal("nonproto import lost ordered include lookup")
			}
		}
	}
	if !found {
		t.Fatal("nonproto import missing")
	}
}
