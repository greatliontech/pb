package env1

import (
	"fmt"
	"testing"

	"github.com/greatliontech/pb/internal/testing/prototest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"pgregory.net/rapid"
)

func TestRuntimeFamilyUsesSelectedSchema(t *testing.T) {
	const name = "pb_runtime_family_collision.proto"
	if _, err := protoregistry.GlobalFiles.FindFileByPath(name); err != nil {
		ambient, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
			Name: proto.String(name), Syntax: proto.String("proto3"), Package: proto.String("runtime_collision"),
			MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("Message"), Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("ambient"), Number: proto.Int32(1), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			}}}},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := protoregistry.GlobalFiles.RegisterFile(ambient); err != nil {
			t.Fatal(err)
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		number := rapid.IntRange(2, 8192).Draw(rt, "selected field number")
		files := prototest.Compile(t, map[string]string{
			name:             fmt.Sprintf("syntax = \"proto3\"; package runtime_collision; message Message { int32 selected = %d; }", number),
			"consumer.proto": "syntax = \"proto3\"; import \"" + name + "\"; message Consumer { runtime_collision.Message value = 1; }",
		})
		rebuilt, err := runtimeFamilyFiles(NewSet(files))
		if err != nil {
			rt.Fatal(err)
		}
		for _, fd := range rebuilt {
			if fd.Path() == "consumer.proto" {
				message := fd.Messages().ByName("Consumer").Fields().ByName("value").Message()
				imported := fd.Imports().Get(0).Messages().ByName("Message")
				selected := message.Fields().ByName("selected")
				if selected == nil || int(selected.Number()) != number || message.Fields().ByName("ambient") != nil || imported.Fields().ByName("selected") == nil {
					rt.Fatal("an ambient registered descriptor replaced the selected schema")
				}
				return
			}
		}
		rt.Fatal("consumer descriptor missing")
	})
}
