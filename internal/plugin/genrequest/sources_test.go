package genrequest

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"pgregory.net/rapid"
)

func source(path, body string) SourceFile { return SourceFile{path, []byte(body)} }
func sourceContext(id string, files ...SourceFile) SourceContext {
	return SourceContext{Identity: id, Roots: []SourceRoot{{Identity: "tree", Files: files}}}
}

func TestPrepareSourcesClosureAndIsolation(t *testing.T) {
	c := sourceContext("archive/subtree",
		source("a.proto", `syntax="proto3"; import "z.proto"; import "b.proto"; option go_package="original"; message A { Z z=1; B b=2; }`),
		source("z.proto", `syntax="proto3"; import "google/protobuf/empty.proto"; message Z { google.protobuf.Empty e=1; }`),
		source("b.proto", `syntax="proto3"; message B {}`),
		source("unused.proto", `invalid source`))
	inputs := []SourceInput{{c.Identity, []string{"a.proto", "unused.proto", "a.proto"}}}
	jobs := map[string]SourceJob{
		"all":      {Targets: []string{"a.proto", "absent*", "a*"}, Imports: AllImports(), Options: []string{"x", "", "x"}},
		"filtered": {Targets: []string{"a.proto"}, Imports: MatchingImports("google/**")},
		"only":     {Targets: []string{"b.proto", "a.proto"}},
		"bad":      {Targets: []string{}},
	}
	r, err := PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, jobs, []string{"filtered", "all", "only", "all"})
	if err != nil {
		t.Fatal(err)
	}
	order := []string{"google/protobuf/empty.proto", "z.proto", "b.proto", "a.proto"}
	if len(r) != 3 || !slices.Equal(descriptorNames(r["all"].ProtoFile), order) {
		t.Fatalf("closure: %v", r)
	}
	if !slices.Equal(r["all"].FileToGenerate, []string{"a.proto", "google/protobuf/empty.proto", "z.proto", "b.proto"}) {
		t.Fatal(r["all"])
	}
	if !slices.Equal(r["filtered"].FileToGenerate, []string{"a.proto", "google/protobuf/empty.proto"}) {
		t.Fatal(r["filtered"])
	}
	if r["all"].GetParameter() != "x,,x" || r["filtered"].Parameter != nil || r["all"].CompilerVersion != nil {
		t.Fatal("request metadata")
	}
	if !slices.Equal(descriptorNames(r["all"].SourceFileDescriptors), r["all"].FileToGenerate) {
		t.Fatal("target descriptors")
	}
	if len(r["all"].ProtoFile[3].GetSourceCodeInfo().GetLocation()) == 0 {
		t.Fatal("source information lost")
	}
	r["all"].ProtoFile[3].Options.GoPackage = proto.String("changed")
	if r["filtered"].ProtoFile[3].GetOptions().GetGoPackage() != "original" {
		t.Fatal("sibling mutation")
	}
	again, err := PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, jobs, []string{"filtered"})
	if err != nil || !proto.Equal(again["filtered"], r["filtered"]) {
		t.Fatalf("job selection changes request: %v", err)
	}
}

func TestPrepareSourcesDefaultsAndFailures(t *testing.T) {
	c := sourceContext("local", source("a.proto", `syntax="proto3"; message A {}`), source("bad.proto", `invalid`))
	inputs := []SourceInput{{"local", []string{"a.proto", "a.proto"}}}
	r, err := PrepareSources(context.Background(), []SourceContext{c, c}, append(inputs, inputs...), nil, map[string]SourceJob{"j": {}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"a.proto"}) || len(r["j"].ProtoFile) != 1 {
		t.Fatalf("default: %v %v", r, err)
	}
	for _, job := range []SourceJob{{Targets: []string{}}, {Targets: []string{"absent"}}, {Targets: []string{"["}}, {Imports: MatchingImports("[")}} {
		r, err := PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, map[string]SourceJob{"a-good": {}, "z-bad": job}, nil)
		if err == nil || r != nil || !strings.Contains(err.Error(), `job "z-bad"`) {
			t.Fatalf("partial/error attribution: %v %v", r, err)
		}
	}
}

func TestPrepareSourcesOrderedRootsAndStandards(t *testing.T) {
	const standard = "google/protobuf/empty.proto"
	root := source("a.proto", `syntax="proto3"; import "google/protobuf/empty.proto"; message A { google.protobuf.Empty e=1; }`)
	explicit := source(standard, `syntax="proto3"; package google.protobuf; message Empty { string explicit_copy=1; }`)
	c := sourceContext("loose", root, explicit)
	c.OrderedRoots = true
	c.Roots = append(c.Roots, SourceRoot{Identity: "later", Files: []SourceFile{source(standard, "invalid")}})
	inputs := []SourceInput{{"loose", []string{"a.proto"}}}
	r, err := PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, map[string]SourceJob{"j": {Imports: AllImports()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fields := r["j"].ProtoFile[0].MessageType[0].Field; len(fields) != 1 || fields[0].GetName() != "explicit_copy" {
		t.Fatal("explicit standard masked")
	}
	c.Roots[0].Files[1].Data = []byte("invalid")
	r, err = PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, map[string]SourceJob{"j": {}}, nil)
	if err == nil || r != nil {
		t.Fatal("invalid selected root fell through")
	}
	c.Roots = c.Roots[:1]
	c.Roots[0].Files = c.Roots[0].Files[:1]
	r, err = PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, map[string]SourceJob{"j": {Imports: AllImports()}}, nil)
	if err != nil || len(r["j"].ProtoFile[0].MessageType[0].Field) != 0 {
		t.Fatalf("builtin fallback: %v", err)
	}
	// A second context's explicit standard is not equivalent to the fallback.
	d := sourceContext("independent", explicit)
	r, err = PrepareSources(context.Background(), []SourceContext{c, d}, append(inputs, SourceInput{"independent", []string{standard}}), nil, map[string]SourceJob{"j": {}}, nil)
	if err == nil || r != nil || !strings.Contains(err.Error(), standard) {
		t.Fatalf("builtin/provider collision: %v", err)
	}
}

func TestPrepareSourcesContextAndDescriptorSeparation(t *testing.T) {
	c := sourceContext("one", source("a.proto", `syntax="proto3"; import "missing.proto";`))
	d := sourceContext("two", source("missing.proto", `syntax="proto3";`))
	for _, bindSecond := range []bool{false, true} {
		inputs := []SourceInput{{"one", []string{"a.proto"}}}
		if bindSecond {
			inputs = append(inputs, SourceInput{"two", []string{"missing.proto"}})
		}
		r, err := PrepareSources(context.Background(), []SourceContext{c, d}, inputs, nil, map[string]SourceJob{"j": {}}, nil)
		if err == nil || r != nil || !strings.Contains(err.Error(), "missing.proto") {
			t.Fatalf("cross-context repair: %v", err)
		}
	}
	good := sourceContext("one", source("source.proto", `syntax="proto3";`))
	inputs := []SourceInput{{"one", []string{"source.proto"}}}
	a := artifact(t, "binary", descriptor("binary.proto"))
	r, err := PrepareSources(context.Background(), []SourceContext{good}, inputs, []Artifact{a}, map[string]SourceJob{"j": {}}, nil)
	if err == nil || r != nil || !strings.Contains(err.Error(), "explicit targets") {
		t.Fatalf("mixed defaults: %v", err)
	}
	r, err = PrepareSources(context.Background(), []SourceContext{good}, inputs, []Artifact{a}, map[string]SourceJob{"j": {Targets: []string{"**"}}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"binary.proto", "source.proto"}) {
		t.Fatalf("mixed targets: %v %v", r, err)
	}
	for _, a := range []Artifact{artifact(t, "binary", descriptor("binary.proto", "source.proto")), artifact(t, "binary", descriptor("binary.proto", "google/protobuf/empty.proto"))} {
		r, err = PrepareSources(context.Background(), []SourceContext{good}, inputs, []Artifact{a}, map[string]SourceJob{"j": {Targets: []string{"**"}}}, nil)
		if err == nil || r != nil {
			t.Fatal("descriptor closure repaired")
		}
	}
	r, err = PrepareSources(context.Background(), []SourceContext{c}, []SourceInput{{"one", []string{"a.proto"}}}, []Artifact{artifact(t, "binary", descriptor("missing.proto"))}, map[string]SourceJob{"j": {Targets: []string{"**"}}}, nil)
	if err == nil || r != nil {
		t.Fatal("source closure repaired from descriptor pool")
	}
}

func TestPrepareSourcesProviderIdentityProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		path := fmt.Sprintf("dir%d/file%d.proto", rapid.IntRange(0, 9).Draw(t, "dir"), rapid.IntRange(0, 9).Draw(t, "file"))
		f := source(path, `syntax="proto3"; message M {}`)
		c := sourceContext("one", f)
		inputs := []SourceInput{{"one", []string{path}}}
		contexts := []SourceContext{c}
		mode := rapid.IntRange(0, 5).Draw(t, "occurrence")
		switch mode {
		case 0:
			inputs = append(inputs, inputs[0])
		case 1:
			c.Roots = append(c.Roots, c.Roots[0])
			contexts[0] = c
		case 2:
			contexts = append(contexts, sourceContext("two", f))
			inputs = append(inputs, SourceInput{"two", []string{path}})
		case 3:
			c.Roots = append(c.Roots, SourceRoot{"other", []SourceFile{f}})
			contexts[0] = c
		case 4:
			c.Roots[0].Files = append(c.Roots[0].Files, f)
			contexts[0] = c
		case 5:
			c.Roots = append(c.Roots, SourceRoot{"tree", []SourceFile{source(path, "invalid")}})
			contexts[0] = c
		}
		r, err := PrepareSources(context.Background(), contexts, inputs, nil, map[string]SourceJob{"j": {}}, nil)
		if mode < 2 {
			if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{path}) {
				t.Fatalf("same provider: %v", err)
			}
		} else if err == nil || r != nil || !strings.Contains(err.Error(), path) && mode != 5 {
			t.Fatalf("collision mode %d: %v %v", mode, r, err)
		}
	})
}

func TestPrepareSourcesGraphProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 8).Draw(t, "depth")
		var files []SourceFile
		var order []string
		for i := 0; i < n; i++ {
			path := fmt.Sprintf("p%d.proto", i)
			text := `syntax="proto3";`
			if i > 0 {
				text += fmt.Sprintf(` import "p%d.proto";`, i-1)
			}
			files = append(files, source(path, text))
			order = append(order, path)
		}
		descriptorMode := rapid.IntRange(0, 4).Draw(t, "descriptor source: absent, unused invalid, unused valid, imported invalid, imported valid")
		if descriptorMode != 0 {
			body := `syntax="proto2"; package google.protobuf; message FileOptions { extensions 1000 to max; }`
			if descriptorMode == 1 || descriptorMode == 3 {
				body = "invalid"
			}
			if descriptorMode >= 3 {
				files[0].Data = append(files[0].Data, []byte(` import "google/protobuf/descriptor.proto";`)...)
				order = append([]string{"google/protobuf/descriptor.proto"}, order...)
			}
			if descriptorMode == 4 && rapid.Bool().Draw(t, "descriptor imports helper") {
				body += ` import "helper.proto";`
				files = append(files, source("helper.proto", `syntax="proto2";`))
				order = append([]string{"helper.proto"}, order...)
			}
			files = append(files, source("google/protobuf/descriptor.proto", body))
		}
		if rapid.Bool().Draw(t, "reverse provider listing") {
			slices.Reverse(files)
		}
		files = append(files, source("broken.proto", "invalid"))
		c := sourceContext("captured", files...)
		root := fmt.Sprintf("p%d.proto", n-1)
		inputs := []SourceInput{{"captured", []string{root, root}}}
		job := SourceJob{}
		if rapid.Bool().Draw(t, "explicit targets") {
			job.Targets = []string{"unmatched*", root, root}
		}
		var artifacts []Artifact
		if rapid.Bool().Draw(t, "descriptor binding") {
			artifacts = []Artifact{artifact(t, "binary", descriptor("zz.proto"))}
			if job.Targets != nil {
				job.Targets = append(job.Targets, "zz.proto")
			}
		}
		mode := rapid.IntRange(0, 2).Draw(t, "import selection")
		want := []string{root}
		if len(artifacts) != 0 {
			want = append(want, "zz.proto")
		}
		switch mode {
		case 1:
			job.Imports = AllImports()
			want = append(want, order[:len(order)-1]...)
		case 2:
			job.Imports = MatchingImports("p0.proto")
			if n > 1 {
				want = append(want, "p0.proto")
			}
		}
		r, err := PrepareSources(context.Background(), []SourceContext{c}, inputs, artifacts, map[string]SourceJob{"j": job}, nil)
		if len(artifacts) != 0 && job.Targets == nil {
			if err == nil || r != nil || !strings.Contains(err.Error(), "explicit targets") {
				t.Fatalf("mixed default: %v", err)
			}
			return
		}
		if descriptorMode == 3 {
			if err == nil || r != nil || !strings.Contains(err.Error(), "google/protobuf/descriptor.proto") {
				t.Fatalf("invalid imported override: %v", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(artifacts) != 0 {
			order = append(order, "zz.proto")
		}
		if !slices.Equal(descriptorNames(r["j"].ProtoFile), order) || !slices.Equal(r["j"].FileToGenerate, want) {
			t.Fatalf("closure/targets: %v", r["j"])
		}
	})
}

func TestPrepareSourcesSharedBuiltinAndUnusedRegistry(t *testing.T) {
	a := sourceContext("one", source("a.proto", `syntax="proto3"; import "google/protobuf/empty.proto"; message A { google.protobuf.Empty e=1; }`))
	b := sourceContext("two", source("b.proto", `syntax="proto3"; import "google/protobuf/empty.proto"; message B { google.protobuf.Empty e=1; }`))
	unused := sourceContext("unused", source("a.proto", "invalid"))
	r, err := PrepareSources(context.Background(), []SourceContext{a, b, unused}, []SourceInput{{"one", []string{"a.proto"}}, {"two", []string{"b.proto"}}}, nil, map[string]SourceJob{"a": {Targets: []string{"a.proto"}}, "b": {Targets: []string{"b.proto"}}, "both": {}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r["both"].ProtoFile) != 3 || !slices.Equal(descriptorNames(r["a"].ProtoFile), []string{"google/protobuf/empty.proto", "a.proto"}) || !slices.Equal(descriptorNames(r["b"].ProtoFile), []string{"google/protobuf/empty.proto", "b.proto"}) {
		t.Fatal("shared builtin or job-local closure lost")
	}
}

func TestPrepareSourcesMixedCollisionNamesProviders(t *testing.T) {
	c := sourceContext("local", source("a.proto", `syntax="proto3";`), source("unused.proto", "invalid"))
	r, err := PrepareSources(context.Background(), []SourceContext{c}, []SourceInput{{"local", []string{"a.proto"}}}, []Artifact{artifact(t, "explicit.binpb", descriptor("unused.proto"))}, map[string]SourceJob{"j": {Targets: []string{"a.proto"}}}, nil)
	if err == nil || r != nil {
		t.Fatal("unused mixed collision accepted")
	}
	for _, fragment := range []string{"unused.proto", "local", "tree", "explicit.binpb"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("missing provider detail %q: %v", fragment, err)
		}
	}
}

func TestPrepareSourcesUnimportedDescriptorOverride(t *testing.T) {
	c := sourceContext("captured", source("a.proto", `syntax="proto3"; option go_package="example/a"; message A {}`), source("google/protobuf/descriptor.proto", "invalid"))
	inputs := []SourceInput{{"captured", []string{"a.proto"}}}
	r, err := PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, map[string]SourceJob{"j": {}}, nil)
	if err != nil {
		t.Fatalf("unimported descriptor override broke selected closure: %v", err)
	}
	if !slices.Equal(descriptorNames(r["j"].ProtoFile), []string{"a.proto"}) || r["j"].ProtoFile[0].GetOptions().GetGoPackage() != "example/a" {
		t.Fatal("closure or builtin option semantics changed")
	}
	c.Roots[0].Files[0].Data = []byte(`syntax="proto3"; import "google/protobuf/descriptor.proto"; message A {}`)
	r, err = PrepareSources(context.Background(), []SourceContext{c}, inputs, nil, map[string]SourceJob{"j": {}}, nil)
	if err == nil || r != nil || !strings.Contains(err.Error(), "google/protobuf/descriptor.proto") {
		t.Fatalf("declared invalid descriptor override ignored: %v", err)
	}
}

func TestPrepareSourcesDeclaredDescriptorOverrideOptions(t *testing.T) {
	const descriptorPath = "google/protobuf/descriptor.proto"
	const override = `syntax="proto2"; package google.protobuf; message FileOptions { optional string go_package=11; extensions 1000 to max; } message ExplicitMarker {}`
	for _, transitive := range []bool{false, true} {
		t.Run(fmt.Sprintf("transitive=%v", transitive), func(t *testing.T) {
			body := `syntax="proto3"; import "google/protobuf/descriptor.proto"; option go_package="example/a"; message A {}`
			files := []SourceFile{source(descriptorPath, override)}
			if transitive {
				body = `syntax="proto3"; import "options.proto"; option go_package="example/a"; option (custom)= "retained"; message A {}`
				files = append(files, source("options.proto", `syntax="proto2"; import "google/protobuf/descriptor.proto"; extend google.protobuf.FileOptions { optional string custom=12345; }`))
			}
			files = append(files, source("a.proto", body))
			c := sourceContext("captured", files...)
			r, err := PrepareSources(context.Background(), []SourceContext{c}, []SourceInput{{"captured", []string{"a.proto"}}}, nil, map[string]SourceJob{"j": {}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if r["j"].ProtoFile[0].GetName() != descriptorPath || len(r["j"].ProtoFile[0].MessageType) != 2 || r["j"].ProtoFile[0].MessageType[1].GetName() != "ExplicitMarker" {
				t.Fatal("explicit descriptor replaced by builtin")
			}
			options := r["j"].SourceFileDescriptors[0].GetOptions()
			if options.GetGoPackage() != "example/a" {
				t.Fatal("builtin option lost")
			}
			if transitive {
				data, err := proto.Marshal(options)
				if err != nil || !strings.Contains(string(data), "retained") {
					t.Fatalf("custom option lost: %v", err)
				}
			}
		})
	}
}

func TestPrepareSourcesUnimportedDescriptorDoesNotChangeOptions(t *testing.T) {
	// This is valid schema but intentionally disagrees with the standard option
	// type. It has no authority over a source that does not import it.
	c := sourceContext("one", source("a.proto", `syntax="proto3"; option go_package="example/a";`), source("google/protobuf/descriptor.proto", `syntax="proto2"; package google.protobuf; message FileOptions { optional int32 go_package=11; }`))
	d := sourceContext("two", source("b.proto", `syntax="proto3"; option go_package="example/b";`))
	r, err := PrepareSources(context.Background(), []SourceContext{c, d}, []SourceInput{{"one", []string{"a.proto"}}, {"two", []string{"b.proto"}}}, nil, map[string]SourceJob{"j": {}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(descriptorNames(r["j"].ProtoFile), []string{"a.proto", "b.proto"}) || r["j"].ProtoFile[0].GetOptions().GetGoPackage() != "example/a" || r["j"].ProtoFile[1].GetOptions().GetGoPackage() != "example/b" {
		t.Fatal("unimported override affected context-local builtin options")
	}
}

func TestPrepareSourcesDescriptorOverrideImportsHelper(t *testing.T) {
	c := sourceContext("captured",
		source("google/protobuf/descriptor.proto", `syntax="proto2"; package google.protobuf; import "helper.proto"; message FileOptions { extensions 1000 to max; }`),
		source("helper.proto", `syntax="proto2";`),
		source("a.proto", `syntax="proto2"; import "google/protobuf/descriptor.proto"; message A {}`))
	for _, root := range []string{"google/protobuf/descriptor.proto", "a.proto"} {
		t.Run(root, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			r, err := PrepareSources(ctx, []SourceContext{c}, []SourceInput{{"captured", []string{root}}}, nil, map[string]SourceJob{"j": {}}, nil)
			if err != nil {
				t.Fatalf("declared acyclic descriptor import failed: %v", err)
			}
			want := []string{"helper.proto", "google/protobuf/descriptor.proto"}
			if root == "a.proto" {
				want = append(want, root)
			}
			if !slices.Equal(descriptorNames(r["j"].ProtoFile), want) {
				t.Fatal("declared closure changed")
			}
		})
	}
}

func TestPrepareSourcesDescriptorHelperOptionSemantics(t *testing.T) {
	const descriptorPath = "google/protobuf/descriptor.proto"
	c := sourceContext("captured",
		source("a.proto", `syntax="proto2"; import "options.proto"; option (custom)="root-value"; message A {}`),
		source("options.proto", `syntax="proto2"; import "google/protobuf/descriptor.proto"; extend google.protobuf.FileOptions { optional string custom=12345; }`),
		source(descriptorPath, `syntax="proto2"; package google.protobuf; import "helper.proto"; message FileOptions { optional string helper_setting=1234; extensions 10000 to max; }`),
		source("helper.proto", "syntax=\"proto2\";\n// helper documentation\noption helper_setting=\"helper-value\";\nmessage Helper {}"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r, err := PrepareSources(ctx, []SourceContext{c}, []SourceInput{{"captured", []string{"a.proto"}}}, nil, map[string]SourceJob{"j": {Imports: AllImports()}}, nil)
	if err != nil {
		t.Fatalf("override lookup must not become an import: %v", err)
	}
	if !slices.Equal(descriptorNames(r["j"].ProtoFile), []string{"helper.proto", descriptorPath, "options.proto", "a.proto"}) {
		t.Fatal("declared order changed")
	}
	helper := r["j"].ProtoFile[0]
	want := protowire.AppendString(protowire.AppendTag(nil, 1234, protowire.BytesType), "helper-value")
	if !bytes.Equal(helper.GetOptions().ProtoReflect().GetUnknown(), want) {
		t.Fatalf("override-defined helper option lost: %v", helper.GetOptions())
	}
	if len(helper.Dependency) != 0 || !strings.Contains(helper.GetSourceCodeInfo().String(), "helper documentation") {
		t.Fatal("helper imports or source info changed")
	}
	data, err := proto.Marshal(r["j"].ProtoFile[3].GetOptions())
	if err != nil || !bytes.Contains(data, []byte("root-value")) {
		t.Fatalf("root custom option lost: %v", err)
	}
}

func TestPrepareSourcesDeclaredCyclesFailWithoutDeadline(t *testing.T) {
	for _, descriptorRoot := range []bool{false, true} {
		t.Run(fmt.Sprintf("descriptor=%v", descriptorRoot), func(t *testing.T) {
			path := "a.proto"
			if descriptorRoot {
				path = "google/protobuf/descriptor.proto"
			}
			c := sourceContext("captured", source(path, `syntax="proto2"; import "helper.proto";`), source("helper.proto", fmt.Sprintf(`syntax="proto2"; import %q;`, path)))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			r, err := PrepareSources(ctx, []SourceContext{c}, []SourceInput{{"captured", []string{path}}}, nil, map[string]SourceJob{"j": {}}, nil)
			if err == nil || r != nil || !strings.Contains(err.Error(), "cycle") || ctx.Err() != nil {
				t.Fatalf("declared cycle not promptly rejected: %v", err)
			}
		})
	}
}

func TestPrepareSourcesOverrideOptionTargets(t *testing.T) {
	for _, target := range []string{"TARGET_TYPE_MESSAGE", "TARGET_TYPE_FILE"} {
		t.Run(target, func(t *testing.T) {
			definition := fmt.Sprintf(`syntax="proto2"; package google.protobuf; import "helper.proto";
message FileOptions { optional string helper_setting=1234 [targets=%s]; }
message FieldOptions { enum OptionTargetType { TARGET_TYPE_UNKNOWN=0; TARGET_TYPE_FILE=1; TARGET_TYPE_MESSAGE=3; } repeated OptionTargetType targets=19; }`, target)
			c := sourceContext("captured", source("google/protobuf/descriptor.proto", definition), source("helper.proto", `syntax="proto2"; option helper_setting="must-not-escape-target-check";`))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			r, err := PrepareSources(ctx, []SourceContext{c}, []SourceInput{{"captured", []string{"google/protobuf/descriptor.proto"}}}, nil, map[string]SourceJob{"j": {}}, nil)
			if target == "TARGET_TYPE_MESSAGE" {
				if err == nil || r != nil || !strings.Contains(err.Error(), "not on file") {
					t.Fatalf("illegal helper option accepted: %v %v", r, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				want := protowire.AppendString(protowire.AppendTag(nil, 1234, protowire.BytesType), "must-not-escape-target-check")
				if !bytes.Equal(r["j"].ProtoFile[0].GetOptions().ProtoReflect().GetUnknown(), want) {
					t.Fatal("valid helper option lost")
				}
			}
		})
	}
}

func TestPrepareSourcesRecursiveOptionMetadata(t *testing.T) {
	t.Run("self-defined descriptor option", func(t *testing.T) {
		for _, target := range []string{"TARGET_TYPE_MESSAGE", "TARGET_TYPE_FILE"} {
			t.Run(target, func(t *testing.T) {
				body := fmt.Sprintf(`syntax="proto2"; package google.protobuf;
option helper_setting={value:"retained"};
message FileOptions { optional Payload helper_setting=1234; }
message Payload { optional string value=1 [targets=%s]; }
message FieldOptions { enum OptionTargetType { TARGET_TYPE_UNKNOWN=0; TARGET_TYPE_FILE=1; TARGET_TYPE_MESSAGE=3; } repeated OptionTargetType targets=19; }`, target)
				c := sourceContext("captured", source("google/protobuf/descriptor.proto", body))
				r, err := PrepareSources(context.Background(), []SourceContext{c}, []SourceInput{{"captured", []string{"google/protobuf/descriptor.proto"}}}, nil, map[string]SourceJob{"j": {}}, nil)
				if target == "TARGET_TYPE_MESSAGE" {
					if err == nil || r != nil || !strings.Contains(err.Error(), "not on file") {
						t.Fatalf("self-defined recursive restriction lost: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(r["j"].ProtoFile[0].GetOptions().ProtoReflect().GetUnknown(), []byte("retained")) {
					t.Fatal("self-defined option lost")
				}
			})
		}
	})
	for _, imported := range []bool{false, true} {
		for _, allowed := range []bool{false, true} {
			for _, reverse := range []bool{false, true} {
				t.Run(fmt.Sprintf("imported=%v/allowed=%v/reverse=%v", imported, allowed, reverse), func(t *testing.T) {
					target := "TARGET_TYPE_MESSAGE"
					if allowed {
						target = "TARGET_TYPE_FILE"
					}
					declarations := fmt.Sprintf(`import "google/protobuf/descriptor.proto";
message Payload { optional string value=1 [targets=%s, retention=RETENTION_SOURCE]; }
extend google.protobuf.FileOptions { optional Payload setting=12345 [targets=TARGET_TYPE_FILE]; }`, target)
					body := `syntax="proto2"; option (setting)={value:"retained"};`
					var files []SourceFile
					if imported {
						body += ` import "options.proto";`
						files = append(files, source("options.proto", `syntax="proto2"; `+declarations))
					} else {
						body += declarations
					}
					files = append(files, source("a.proto", body))
					if reverse {
						slices.Reverse(files)
					}
					c := sourceContext("captured", files...)
					r, err := PrepareSources(context.Background(), []SourceContext{c}, []SourceInput{{"captured", []string{"a.proto"}}}, nil, map[string]SourceJob{"j": {}}, nil)
					if !allowed {
						if err == nil || r != nil || !strings.Contains(err.Error(), "not on file") {
							t.Fatalf("recursive target restriction lost: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					data, err := proto.Marshal(r["j"].SourceFileDescriptors[0].GetOptions())
					if err != nil || !bytes.Contains(data, []byte("retained")) {
						t.Fatal("source-retention option value lost")
					}
					var payload *descriptorpb.DescriptorProto
					for _, file := range r["j"].ProtoFile {
						for _, message := range file.MessageType {
							if message.GetName() == "Payload" {
								payload = message
							}
						}
					}
					if payload == nil || payload.Field[0].GetOptions().GetRetention() != descriptorpb.FieldOptions_RETENTION_SOURCE || !slices.Equal(payload.Field[0].GetOptions().GetTargets(), []descriptorpb.FieldOptions_OptionTargetType{descriptorpb.FieldOptions_TARGET_TYPE_FILE}) {
						t.Fatal("definition metadata lost")
					}
				})
			}
		}
	}
}

func TestPrepareSourcesCustomFeatureMetadata(t *testing.T) {
	for _, imported := range []bool{false, true} {
		for _, edition := range []string{"EDITION_2023", "EDITION_2024"} {
			t.Run(fmt.Sprintf("imported=%v/%s", imported, edition), func(t *testing.T) {
				base := source("features.proto", `syntax="proto2"; package google.protobuf; message FileOptions { optional FeatureSet features=50; } message FeatureSet { extensions 1000; }`)
				declarations := fmt.Sprintf(`import "features.proto"; extend google.protobuf.FeatureSet { Custom custom=1000; } message Custom { bool enabled=1 [feature_support={edition_introduced:%s}]; }`, edition)
				body := `edition="2023"; option features.(custom).enabled=true;`
				files := []SourceFile{base}
				if imported {
					files = append(files, source("custom.proto", `edition="2023"; `+declarations))
					body += ` import "features.proto"; import "custom.proto";`
				} else {
					body += declarations
				}
				files = append(files, source("a.proto", body))
				c := sourceContext("captured", files...)
				r, err := PrepareSources(context.Background(), []SourceContext{c}, []SourceInput{{"captured", []string{"a.proto"}}}, nil, map[string]SourceJob{"j": {}}, nil)
				if !imported {
					if err == nil || r != nil || !strings.Contains(err.Error(), "cannot be used from the same file") {
						t.Fatalf("same-file feature declaration must be rejected: %v", err)
					}
					return
				}
				if edition == "EDITION_2024" {
					if err == nil || r != nil || !strings.Contains(err.Error(), "2024") {
						t.Fatalf("feature lifetime restriction lost: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				data, err := proto.Marshal(r["j"].SourceFileDescriptors[0].GetOptions().GetFeatures())
				want := protowire.AppendBytes(protowire.AppendTag(nil, 1000, protowire.BytesType), protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1))
				if err != nil || !bytes.Contains(data, want) {
					t.Fatal("custom feature lost")
				}
			})
		}
	}
}
