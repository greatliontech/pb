package genrequest

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestPrepareDescriptorsExtensionIdentity(t *testing.T) {
	for _, tc := range []struct {
		name             string
		nested           bool
		differentMessage bool
	}{
		{name: "separate files"},
		{name: "nested declaration", nested: true},
		{name: "different extendees", differentMessage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := descriptor("base.proto")
			base.Syntax = proto.String("proto2")
			base.Package = proto.String("types")
			for _, name := range []string{"A", "B"} {
				base.MessageType = append(base.MessageType, &descriptorpb.DescriptorProto{
					Name: proto.String(name), ExtensionRange: []*descriptorpb.DescriptorProto_ExtensionRange{{Start: proto.Int32(100), End: proto.Int32(200)}},
				})
			}
			extension := func(name, extendee string) *descriptorpb.FieldDescriptorProto {
				return &descriptorpb.FieldDescriptorProto{
					Name: proto.String(name), Number: proto.Int32(100), Extendee: proto.String(extendee),
					Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				}
			}
			a, b := descriptor("a.proto", "base.proto"), descriptor("b.proto", "base.proto")
			a.Syntax, b.Syntax = proto.String("proto2"), proto.String("proto2")
			a.Extension = []*descriptorpb.FieldDescriptorProto{extension("alpha", ".types.A")}
			extendee := ".types.A"
			if tc.differentMessage {
				extendee = ".types.B"
			}
			b.Extension = []*descriptorpb.FieldDescriptorProto{extension("beta", extendee)}
			if tc.nested {
				b.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("Outer"), NestedType: []*descriptorpb.DescriptorProto{{Name: proto.String("Inner"), Extension: b.Extension}}}}
				b.Extension = nil
			}
			inputs := []Artifact{
				artifact(t, "base", base), artifact(t, "first", a), artifact(t, "second", b),
				artifact(t, "roots", descriptor("root.proto", "a.proto", "b.proto"), descriptor("safe.proto")),
			}
			jobs := map[string]DescriptorJob{
				"a-good": {Targets: []string{"safe.proto"}},
				"only-a": {Targets: []string{"a.proto"}},
				"only-b": {Targets: []string{"b.proto"}},
				"z-bad":  {Targets: []string{"root.proto"}},
			}
			// Neither unrelated pool declarations nor a sibling's independent
			// extension registry may poison the requested job's closure.
			separate, err := PrepareDescriptors(inputs, jobs, []string{"a-good", "only-a", "only-b"})
			if err != nil || len(separate) != 3 {
				t.Fatalf("independent closures rejected: %v, %v", separate, err)
			}
			got, err := PrepareDescriptors(inputs, jobs, []string{"a-good", "z-bad"})
			if tc.differentMessage {
				if err != nil || len(got) != 2 {
					t.Fatalf("same number on different extendees rejected: %v, %v", got, err)
				}
				return
			}
			if got != nil || err == nil || !strings.Contains(err.Error(), `job "z-bad"`) || !strings.Contains(err.Error(), "100") || !strings.Contains(err.Error(), "types.A") {
				t.Fatalf("want job-attributed extension conflict and no partial results, got %v, %v", got, err)
			}
		})
	}
}
