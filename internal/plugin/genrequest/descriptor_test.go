package genrequest

import (
	"slices"
	"testing"

	"github.com/greatliontech/pb/internal/plugin/genfile"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
	"pgregory.net/rapid"
)

// The pool is standard descriptor input, without a source compiler. A imports
// B and C; both import D. E is independent. B is also an explicit root, so
// target order must remain independent of dependency-first context order.
func descriptorRoots(t testing.TB, reverse bool) map[string]protoreflect.FileDescriptor {
	t.Helper()
	imports := []string{"b.proto", "c.proto"}
	if reverse {
		slices.Reverse(imports)
	}
	set := &descriptorpb.FileDescriptorSet{}
	for _, name := range []string{"e.proto", "a.proto", "c.proto", "d.proto", "b.proto"} {
		fd := &descriptorpb.FileDescriptorProto{Name: proto.String(name), Syntax: proto.String("proto3")}
		switch name {
		case "a.proto":
			fd.Dependency = imports
		case "b.proto", "c.proto":
			fd.Dependency = []string{"d.proto"}
		}
		set.File = append(set.File, fd)
	}
	pool, err := protodesc.NewFiles(set)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]protoreflect.FileDescriptor{}
	pool.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		files[fd.Path()] = fd
		return true
	})
	return files
}

func TestStandardDescriptorRequest(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		files := descriptorRoots(t, reverse)
		// Cover the importing root first, the imported root first, and
		// repeated references to the very same descriptor.
		for _, roots := range [][]string{
			{"a.proto", "b.proto", "e.proto"},
			{"e.proto", "b.proto", "a.proto"},
			{"a.proto", "a.proto", "b.proto"},
			nil,
		} {
			checkDescriptorRequest(t, files, reverse, roots)
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		reverse := rapid.Bool().Draw(rt, "reverse imports")
		files := descriptorRoots(t, reverse)
		roots := rapid.Permutation([]string{"a.proto", "b.proto", "e.proto"}).Draw(rt, "root order")
		// Extend the grammar beyond root permutations: subsets and repeated
		// roots exercise closure boundaries and path deduplication separately.
		roots = roots[:rapid.IntRange(0, len(roots)).Draw(rt, "root count")]
		if len(roots) > 0 && rapid.Bool().Draw(rt, "repeat root") {
			at := rapid.IntRange(0, len(roots)-1).Draw(rt, "repeated root")
			roots = append(roots, roots[at])
		}
		checkDescriptorRequest(rt, files, reverse, roots)
	})
}

func checkDescriptorRequest(t interface {
	Helper()
	Fatal(...any)
	Fatalf(string, ...any)
}, files map[string]protoreflect.FileDescriptor, reverse bool, names []string) {
	t.Helper()
	var roots []protoreflect.FileDescriptor
	for _, name := range names {
		roots = append(roots, files[name])
	}
	// Independently enumerated closures; no production traversal in the oracle.
	a := []string{"d.proto", "b.proto", "c.proto", "a.proto"}
	if reverse {
		a = []string{"d.proto", "c.proto", "b.proto", "a.proto"}
	}
	closures := map[string][]string{
		"a.proto": a, "b.proto": {"d.proto", "b.proto"}, "e.proto": {"e.proto"},
	}
	var want []string
	for _, name := range names {
		for _, path := range closures[name] {
			if !slices.Contains(want, path) {
				want = append(want, path)
			}
		}
	}
	modules := Modules{Of: func(string) string { return "example.com/schema" }}
	build := func(ov []genfile.Override, entry genfile.Plugin) *pluginpb.CodeGeneratorRequest {
		t.Helper()
		req, err := Build(roots, ov, entry, func(string) bool { return false }, modules)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	namesOf := func(fds []*descriptorpb.FileDescriptorProto) []string {
		var got []string
		for _, fd := range fds {
			got = append(got, fd.GetName())
		}
		return got
	}
	plain := build(nil, genfile.Plugin{Opt: "opaque,opaque"})
	if got := namesOf(plain.ProtoFile); !slices.Equal(got, want) {
		t.Fatalf("roots %v reverse=%v: context %v, want %v", names, reverse, got, want)
	}
	// Repeated root targets retain the existing policy; only the context is
	// deduplicated here. Canonical selection policy is a separate concern.
	if !slices.Equal(plain.FileToGenerate, names) || !slices.Equal(namesOf(plain.SourceFileDescriptors), names) {
		t.Fatalf("target order: %v / %v, want %v", plain.FileToGenerate, namesOf(plain.SourceFileDescriptors), names)
	}
	withImports := build(nil, genfile.Plugin{IncludeImports: true})
	wantTargets := slices.Clone(names)
	for _, name := range want {
		if !slices.Contains(names, name) {
			wantTargets = append(wantTargets, name)
		}
	}
	if !slices.Equal(withImports.FileToGenerate, wantTargets) || !slices.Equal(namesOf(withImports.SourceFileDescriptors), wantTargets) {
		t.Fatalf("expanded targets: %v, want %v", withImports.FileToGenerate, wantTargets)
	}
	changed := build([]genfile.Override{{Files: "**", Option: "java_package", Value: "changed"}}, genfile.Plugin{})
	for _, fd := range changed.ProtoFile {
		if fd.GetOptions().GetJavaPackage() != "changed" {
			t.Fatalf("override missing from %s", fd.GetName())
		}
		fd.Name = proto.String("caller mutation")
	}
	again := build(nil, genfile.Plugin{Opt: "opaque,opaque"})
	marshal := func(req *pluginpb.CodeGeneratorRequest) []byte {
		b, err := (proto.MarshalOptions{Deterministic: true}).Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if !slices.Equal(marshal(plain), marshal(again)) {
		t.Fatal("request bytes changed after another request's override/mutation")
	}
	for _, fd := range files {
		if fd.Options().(*descriptorpb.FileOptions).GetJavaPackage() != "" {
			t.Fatal("override mutated original schema")
		}
	}
}
