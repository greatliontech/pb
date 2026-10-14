package genrequest

import (
	"bytes"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Registration is confined to a fresh child process: no global registry reset or
// registration can interfere with another test, including repeated suite runs.
func TestPrepareDescriptorsIsolatedDecode(t *testing.T) {
	const child = "PB_DESCRIPTOR_DECODE_ISOLATION_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPrepareDescriptorsIsolatedDecode$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated registry process: %v\n%s", err, out)
		}
		return
	}
	const number = 500123
	ambient := descriptor("pb_descriptor_decode_isolation.proto", "google/protobuf/descriptor.proto")
	ambient.Syntax = proto.String("proto2")
	ambient.Package = proto.String("pb_descriptor_decode_isolation")
	ambient.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("Payload")}}
	ambient.Extension = []*descriptorpb.FieldDescriptorProto{{
		Name: proto.String("payload"), Number: proto.Int32(number), Extendee: proto.String(".google.protobuf.FileOptions"),
		Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
		TypeName: proto.String(".pb_descriptor_decode_isolation.Payload"),
	}}
	fd, err := protodesc.NewFile(ambient, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := protoregistry.GlobalTypes.RegisterExtension(dynamicpb.NewExtensionType(fd.Extensions().Get(0))); err != nil {
		t.Fatal(err)
	}

	// The explicit pool declares bytes where the process has a message extension
	// with the same number. FF is valid bytes, but invalid embedded-message wire.
	supplied := proto.Clone(ambient).(*descriptorpb.FileDescriptorProto)
	supplied.Extension[0].Type = descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum()
	supplied.Extension[0].TypeName = nil
	root := descriptor("root.proto", supplied.GetName())
	raw := protowire.AppendBytes(protowire.AppendTag(nil, number, protowire.BytesType), []byte{0xff})
	root.Options = new(descriptorpb.FileOptions)
	root.Options.ProtoReflect().SetUnknown(raw)
	input := artifact(t, "explicit", root, supplied, protodesc.ToFileDescriptorProto(descriptorpb.File_google_protobuf_descriptor_proto))
	if err := proto.Unmarshal(input.Data, new(descriptorpb.FileDescriptorSet)); err == nil {
		t.Fatal("fixture did not expose the ambient decoder conflict")
	}
	got, err := PrepareDescriptors([]Artifact{input}, map[string]DescriptorJob{"isolated": {Targets: []string{"root.proto"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	options := got["isolated"].SourceFileDescriptors[0].GetOptions()
	if !bytes.Equal(options.ProtoReflect().GetUnknown(), raw) {
		t.Fatalf("supplied option wire changed: %x want %x", options.ProtoReflect().GetUnknown(), raw)
	}
	wire, err := proto.Marshal(options)
	if err != nil || !bytes.Equal(wire, raw) {
		t.Fatalf("option round trip: %x, %v", wire, err)
	}
}

func TestPrepareDescriptorsOptionClosure(t *testing.T) {
	root := descriptor("root.proto", "z.proto", "a.proto")
	root.OptionDependency = []string{"options.proto"}
	options := descriptor("options.proto", "ordinary.proto")
	options.OptionDependency = []string{"google/protobuf/empty.proto"}
	standard := descriptor("google/protobuf/empty.proto")
	standard.OptionDependency = []string{"last.proto"}
	inputs := []Artifact{
		artifact(t, "root", root, descriptor("z.proto"), descriptor("a.proto")),
		artifact(t, "options", options, descriptor("ordinary.proto")),
		artifact(t, "standard", standard, descriptor("last.proto")),
	}
	wantOrder := []string{"z.proto", "a.proto", "ordinary.proto", "last.proto", "google/protobuf/empty.proto", "options.proto", "root.proto"}
	jobs := map[string]DescriptorJob{
		"all":      {Targets: []string{"root.proto"}, Imports: AllImports()},
		"filtered": {Targets: []string{"root.proto"}, Imports: MatchingImports("last.proto")},
		"none":     {Targets: []string{"root.proto"}},
	}
	got, err := PrepareDescriptors(inputs, jobs, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, req := range got {
		if !slices.Equal(descriptorNames(req.ProtoFile), wantOrder) {
			t.Fatalf("%s order: %v", name, descriptorNames(req.ProtoFile))
		}
	}
	if want := append([]string{"root.proto"}, wantOrder[:len(wantOrder)-1]...); !slices.Equal(got["all"].FileToGenerate, want) {
		t.Fatalf("all targets: %v", got["all"].FileToGenerate)
	}
	if !slices.Equal(got["filtered"].FileToGenerate, []string{"root.proto", "last.proto"}) || !slices.Equal(got["none"].FileToGenerate, []string{"root.proto"}) {
		t.Fatal("option expansion ignored selection")
	}
	for _, tc := range []struct {
		name  string
		files []*descriptorpb.FileDescriptorProto
		text  string
	}{
		{"missing direct", []*descriptorpb.FileDescriptorProto{root, descriptor("z.proto"), descriptor("a.proto")}, "options.proto"},
		{"missing transitive", []*descriptorpb.FileDescriptorProto{root, descriptor("z.proto"), descriptor("a.proto"), options, descriptor("ordinary.proto"), standard}, "last.proto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PrepareDescriptors([]Artifact{artifact(t, "missing", tc.files...)}, jobs, []string{"none"})
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("missing option dependency: %v %v", got, err)
			}
		})
	}
	cycle := descriptor("cycle.proto")
	cycle.OptionDependency = []string{"cycle.proto"}
	if got, err := PrepareDescriptors([]Artifact{artifact(t, "cycle", cycle)}, map[string]DescriptorJob{"cycle": {Targets: []string{"cycle.proto"}}}, nil); got != nil || err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("option cycle: %v %v", got, err)
	}
}

func TestPrepareDescriptorsWeakImports(t *testing.T) {
	for _, tc := range []struct {
		name      string
		index     int32
		include   bool
		wantError string
	}{
		{"valid", 0, true, ""},
		{"negative", -1, true, "invalid weak import index -1"},
		{"out of range", 1, true, "invalid weak import index 1"},
		{"missing", 0, false, `missing descriptor "weak.proto"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := descriptor("root.proto", "weak.proto")
			root.WeakDependency = []int32{tc.index}
			files := []*descriptorpb.FileDescriptorProto{root}
			if tc.include {
				files = append(files, descriptor("weak.proto"))
			}
			got, err := PrepareDescriptors([]Artifact{artifact(t, "weak", files...)}, map[string]DescriptorJob{"job": {Targets: []string{"root.proto"}, Imports: AllImports()}}, nil)
			if tc.wantError != "" {
				if got != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), `job "job"`) {
					t.Fatalf("got %v %v; want %s", got, err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got["job"].FileToGenerate, []string{"root.proto", "weak.proto"}) || !slices.Equal(got["job"].SourceFileDescriptors[0].GetWeakDependency(), []int32{0}) {
				t.Fatal("weak import lost")
			}
		})
	}
}
