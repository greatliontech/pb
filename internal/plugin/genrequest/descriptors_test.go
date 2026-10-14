package genrequest

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
	"pgregory.net/rapid"
)

func descriptor(name string, imports ...string) *descriptorpb.FileDescriptorProto {
	return &descriptorpb.FileDescriptorProto{Name: proto.String(name), Syntax: proto.String("proto3"), Dependency: imports}
}

func artifact(t interface {
	Helper()
	Fatal(...any)
}, identity string, files ...*descriptorpb.FileDescriptorProto) Artifact {
	t.Helper()
	data, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: files})
	if err != nil {
		t.Fatal(err)
	}
	return Artifact{Identity: identity, Data: data}
}

func descriptorNames(files []*descriptorpb.FileDescriptorProto) []string {
	var names []string
	for _, file := range files {
		names = append(names, file.GetName())
	}
	return names
}

func TestPrepareDescriptors(t *testing.T) {
	standard := descriptor("google/protobuf/empty.proto")
	middle := descriptor("middle.proto", standard.GetName())
	root := descriptor("root.proto", middle.GetName())
	root.Options = &descriptorpb.FileOptions{GoPackage: proto.String("original")}
	root.SourceCodeInfo = &descriptorpb.SourceCodeInfo{Location: []*descriptorpb.SourceCodeInfo_Location{{Path: []int32{12}, Span: []int32{0, 0, 18}, LeadingComments: proto.String("supplied")}}}
	a := artifact(t, "roots.binpb", root)
	b := artifact(t, "imports.binpb", middle, standard)
	broken := descriptor("unrelated.proto", "absent.proto")
	broken.Syntax = proto.String("invalid")
	inputs := []Artifact{a, b, a, artifact(t, "unused.binpb", broken)}
	jobs := map[string]DescriptorJob{
		"all":           {Targets: []string{"missing*", "root.proto", "root.proto", "r*.proto"}, Imports: AllImports(), Options: []string{"x=1", "", "x=2", "opaque,a=b"}},
		"filtered":      {Targets: []string{"root.proto"}, Imports: MatchingImports("google/**", "missing*")},
		"none":          {Targets: []string{"root.proto"}},
		"empty-imports": {Targets: []string{"root.proto"}, Imports: MatchingImports()},
		"bad":           {Targets: []string{"unrelated.proto"}},
	}
	requests, err := PrepareDescriptors(inputs, jobs, []string{"none", "all", "filtered", "all", "empty-imports"})
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 4 {
		t.Fatalf("selected requests: %v", requests)
	}
	for name, want := range map[string][]string{
		"all":      {"root.proto", "google/protobuf/empty.proto", "middle.proto"},
		"filtered": {"root.proto", "google/protobuf/empty.proto"},
		"none":     {"root.proto"}, "empty-imports": {"root.proto"},
	} {
		req := requests[name]
		if !slices.Equal(req.FileToGenerate, want) || !slices.Equal(descriptorNames(req.SourceFileDescriptors), want) {
			t.Errorf("%s targets %v / descriptors %v; want %v", name, req.FileToGenerate, descriptorNames(req.SourceFileDescriptors), want)
		}
		if got := descriptorNames(req.ProtoFile); !slices.Equal(got, []string{"google/protobuf/empty.proto", "middle.proto", "root.proto"}) {
			t.Errorf("%s context %v", name, got)
		}
		if !proto.Equal(req.ProtoFile[2], root) {
			t.Errorf("%s lost supplied descriptor information", name)
		}
	}
	if requests["all"].GetParameter() != "x=1,,x=2,opaque,a=b" || requests["none"].Parameter != nil {
		t.Fatal("options not preserved")
	}
	requests["all"].ProtoFile[2].Options.GoPackage = proto.String("changed")
	if requests["none"].ProtoFile[2].GetOptions().GetGoPackage() != "original" {
		t.Fatal("sibling request mutated")
	}
	again, err := PrepareDescriptors(inputs, jobs, []string{"none"})
	if err != nil || !proto.Equal(again["none"], requests["none"]) {
		t.Fatalf("input or selection isolation lost: %v", err)
	}
}

func TestPrepareDescriptorsFailures(t *testing.T) {
	root := descriptor("root.proto", "google/protobuf/empty.proto")
	standard := descriptor("google/protobuf/empty.proto")
	valid := artifact(t, "valid", root, standard)
	job := DescriptorJob{Targets: []string{"root.proto"}}
	cases := []struct {
		name     string
		inputs   []Artifact
		jobs     map[string]DescriptorJob
		selected []string
		contains string
	}{
		{"omitted", []Artifact{valid}, map[string]DescriptorJob{"job": {}}, nil, `job "job": descriptor inputs require explicit targets`},
		{"empty", []Artifact{valid}, map[string]DescriptorJob{"job": {Targets: []string{}}}, nil, "empty list"},
		{"unmatched", []Artifact{valid}, map[string]DescriptorJob{"job": {Targets: []string{"absent*"}}}, nil, "select no descriptor"},
		{"missing standard", []Artifact{artifact(t, "root", root)}, map[string]DescriptorJob{"job": job}, nil, `missing descriptor "google/protobuf/empty.proto"`},
		{"equal providers", []Artifact{valid, artifact(t, "copy", standard)}, map[string]DescriptorJob{"job": job}, nil, `provided by artifacts "valid" and "copy"`},
		{"unused duplicate", []Artifact{valid, artifact(t, "a", descriptor("unused.proto")), artifact(t, "b", descriptor("unused.proto"))}, map[string]DescriptorJob{"job": job}, nil, `"unused.proto" provided`},
		{"within artifact duplicate", []Artifact{artifact(t, "a", root, root)}, map[string]DescriptorJob{"job": job}, nil, "provided by artifacts"},
		{"identity conflict", []Artifact{valid, artifact(t, "valid", standard)}, map[string]DescriptorJob{"job": job}, nil, "different bytes"},
		{"missing identity", []Artifact{artifact(t, "", root)}, map[string]DescriptorJob{"job": job}, nil, "empty artifact identity"},
		{"invalid binary", []Artifact{{Identity: "bad", Data: []byte{0xff}}}, map[string]DescriptorJob{"job": job}, nil, `artifact "bad"`},
		{"unknown job", []Artifact{valid}, map[string]DescriptorJob{"job": job}, []string{"unknown"}, `unknown or empty job "unknown"`},
		{"no jobs", []Artifact{valid}, nil, nil, "no selected jobs"},
		{"no partial result", []Artifact{valid}, map[string]DescriptorJob{"a-good": job, "z-bad": {}}, nil, `job "z-bad"`},
		{"cycle", []Artifact{artifact(t, "cycle", descriptor("root.proto", "root.proto"))}, map[string]DescriptorJob{"job": job}, nil, `job "job"`},
		{"invalid selected schema", []Artifact{artifact(t, "invalid", &descriptorpb.FileDescriptorProto{Name: proto.String("root.proto"), Syntax: proto.String("invalid")})}, map[string]DescriptorJob{"job": job}, nil, `job "job"`},
		{"malformed target", []Artifact{valid}, map[string]DescriptorJob{"job": {Targets: []string{"root.proto", "["}}}, nil, "pattern"},
		{"malformed import", []Artifact{valid}, map[string]DescriptorJob{"job": {Targets: []string{"root.proto"}, Imports: MatchingImports("[")}}, nil, "pattern"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PrepareDescriptors(tc.inputs, tc.jobs, tc.selected)
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("got %v, %v; want nil requests and %q", got, err, tc.contains)
			}
		})
	}
}

func TestPrepareDescriptorsStableRoots(t *testing.T) {
	inputs := []Artifact{artifact(t, "pool", descriptor("z.proto", "a.proto"), descriptor("a.proto"), descriptor("unused.proto"))}
	jobs := map[string]DescriptorJob{
		"selected":   {Targets: []string{"z.proto", "a.proto", "z*"}, Imports: AllImports(), Options: []string{""}},
		"unselected": {Targets: []string{"["}, Imports: MatchingImports("[")},
	}
	got, err := PrepareDescriptors(inputs, jobs, []string{"selected"})
	if err != nil {
		t.Fatal(err)
	}
	req := got["selected"]
	if !slices.Equal(req.FileToGenerate, []string{"a.proto", "z.proto"}) || !slices.Equal(descriptorNames(req.ProtoFile), []string{"a.proto", "z.proto"}) {
		t.Fatalf("roots or context: %v", req)
	}
	if req.Parameter == nil || req.GetParameter() != "" {
		t.Fatal("explicit empty option lost")
	}
}

func TestPrepareDescriptorsSuppliedTypes(t *testing.T) {
	dependency := descriptor("types.proto")
	dependency.Package = proto.String("dep")
	dependency.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("M")}}
	root := descriptor("literal[1].proto", "types.proto")
	root.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("Root"), Field: []*descriptorpb.FieldDescriptorProto{{
		Name: proto.String("value"), Number: proto.Int32(1), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
		Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: proto.String(".dep.M"),
	}}}}
	jobs := map[string]DescriptorJob{"typed": {Targets: []string{`literal\[1\].proto`}}}
	prepare := func() (map[string]*pluginpb.CodeGeneratorRequest, error) {
		return PrepareDescriptors([]Artifact{artifact(t, "root", root), artifact(t, "types", dependency)}, jobs, nil)
	}
	got, err := prepare()
	if err != nil || !slices.Equal(got["typed"].FileToGenerate, []string{"literal[1].proto"}) {
		t.Fatalf("supplied types / escaped selector: %v, %v", got, err)
	}
	root.MessageType[0].Field[0].TypeName = proto.String(".dep.Missing")
	got, err = prepare()
	if got != nil || err == nil || !strings.Contains(err.Error(), `job "typed"`) {
		t.Fatalf("unresolved type accepted: %v, %v", got, err)
	}
}

// Generate DAGs with shuffled artifact declarations, overlapping starting
// selectors, shared imports and standard-path nodes. The independent graph walk
// judges membership and ordering without invoking the production traversal.
func TestPrepareDescriptorsGraphProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(2, 12).Draw(t, "nodes")
		files := make([]*descriptorpb.FileDescriptorProto, n)
		for i := range files {
			name := fmt.Sprintf("node/%02d.proto", i)
			if i == 0 {
				name = "google/protobuf/empty.proto"
			}
			files[i] = descriptor(name)
			var parents []int
			for j := 0; j < i; j++ {
				if rapid.Bool().Draw(t, fmt.Sprintf("edge-%d-%d", i, j)) {
					parents = append(parents, j)
				}
			}
			for j := len(parents) - 1; j > 0; j-- {
				k := rapid.IntRange(0, j).Draw(t, fmt.Sprintf("edge-order-%d-%d", i, j))
				parents[j], parents[k] = parents[k], parents[j]
			}
			for _, j := range parents {
				if rapid.Bool().Draw(t, fmt.Sprintf("option-edge-%d-%d", i, j)) {
					files[i].OptionDependency = append(files[i].OptionDependency, files[j].GetName())
				} else {
					if rapid.Bool().Draw(t, fmt.Sprintf("weak-edge-%d-%d", i, j)) {
						files[i].WeakDependency = append(files[i].WeakDependency, int32(len(files[i].Dependency)))
					}
					files[i].Dependency = append(files[i].Dependency, files[j].GetName())
				}
			}
		}
		start := rapid.IntRange(0, n-1).Draw(t, "start")
		var starts []int
		var startNames []string
		for i := range files {
			if i == start || rapid.Bool().Draw(t, fmt.Sprintf("root-%d", i)) {
				starts = append(starts, i)
				startNames = append(startNames, files[i].GetName())
			}
		}
		var order []string
		seen := map[string]bool{}
		var visit func(int)
		visit = func(i int) {
			if seen[files[i].GetName()] {
				return
			}
			seen[files[i].GetName()] = true
			for _, dep := range append(slices.Clone(files[i].Dependency), files[i].OptionDependency...) {
				for j := 0; j < i; j++ {
					if files[j].GetName() == dep {
						visit(j)
					}
				}
			}
			order = append(order, files[i].GetName())
		}
		for _, i := range starts {
			visit(i)
		}
		imports := ImportSelection{}
		mode := rapid.IntRange(0, 2).Draw(t, "imports")
		if mode == 1 {
			imports = AllImports()
		}
		if mode == 2 {
			imports = MatchingImports("google/**", "absent/**")
		}
		wantTargets := slices.Clone(startNames)
		for _, name := range order {
			if !slices.Contains(startNames, name) && (mode == 1 || mode == 2 && strings.HasPrefix(name, "google/")) {
				wantTargets = append(wantTargets, name)
			}
		}
		var inputs []Artifact
		for _, file := range files {
			inputs = append(inputs, artifact(t, file.GetName(), file))
		}
		if rapid.Bool().Draw(t, "reverse") {
			slices.Reverse(inputs)
		}
		inputs = append(inputs, inputs[0])
		patterns := append([]string{"absent/**", files[start].GetName()}, startNames...)
		slices.Reverse(patterns)
		jobs := map[string]DescriptorJob{"job": {Targets: patterns, Imports: imports}}
		got, err := PrepareDescriptors(inputs, jobs, nil)
		if err != nil {
			t.Fatal(err)
		}
		req := got["job"]
		if !slices.Equal(req.FileToGenerate, wantTargets) || !slices.Equal(descriptorNames(req.ProtoFile), order) {
			t.Fatalf("targets %v want %v; context %v want %v", req.FileToGenerate, wantTargets, descriptorNames(req.ProtoFile), order)
		}
		// Artifact order and repeated selection cannot affect request bytes.
		slices.Reverse(inputs)
		again, err := PrepareDescriptors(inputs, jobs, []string{"job", "job"})
		if err != nil || !proto.Equal(req, again["job"]) {
			t.Fatalf("non-deterministic request: %v", err)
		}
	})
}
