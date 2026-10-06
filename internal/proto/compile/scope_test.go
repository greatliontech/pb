package compile

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/pb/internal/proto/modfiles"
	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"
)

// Adding arbitrary invalid source outside the import closure cannot change a
// compiled schema. Every reached dependency remains necessary, including deep
// imports and imports that are not independently selected entries.
func TestSourceScopeProperty(t *testing.T) {
	compilers := map[string]func(context.Context, []modfiles.Module) (*Result, error){
		"fail-fast": Compile,
		"collect":   CompileAll,
		"selected": func(ctx context.Context, mods []modfiles.Module) (*Result, error) {
			return CompileFiles(ctx, mods, []string{"entry.proto"})
		},
	}
	for name, compile := range compilers {
		t.Run(name, func(t *testing.T) {
			rapid.Check(t, func(rt *rapid.T) {
				n := rapid.IntRange(1, 6).Draw(rt, "depth")
				dep := map[string]string{}
				for i := 0; i < n; i++ {
					text := "syntax = \"proto3\";\n"
					if i+1 < n {
						text += fmt.Sprintf("import \"dep/%d.proto\";\n", i+1)
					}
					dep[fmt.Sprintf("dep/%d.proto", i)] = text
				}
				mods := []modfiles.Module{
					mod("example.com/api", "", true, map[string]string{"entry.proto": "syntax = \"proto3\";\nimport \"dep/0.proto\";\n"}),
					mod("example.com/dep", "v1.0.0", false, dep),
				}
				before, err := compile(ctx, mods)
				if err != nil {
					rt.Fatal(err)
				}
				if len(before.DescriptorSet().File) != n+1 {
					rt.Fatalf("closure omitted a reached import: %v", before.DescriptorSet())
				}
				bad := rapid.SampledFrom([]string{
					"syntax = \"proto3\";\nmessage {",
					"syntax = \"proto3\";\nimport \"missing.proto\";\n",
					"syntax = \"proto3\";\nmessage Bad { Missing field = 1; }\n",
				}).Draw(rt, "invalid source")
				mods[1].Files["unrelated.proto"] = []byte(bad)
				if name == "selected" {
					mods[0].Files["unselected.proto"] = []byte(bad)
				}
				after, err := compile(ctx, mods)
				if err != nil {
					rt.Fatalf("unreachable source blocked compilation: %v", err)
				}
				if !proto.Equal(before.DescriptorSet(), after.DescriptorSet()) {
					rt.Fatal("unreachable source changed descriptors")
				}
				poison := rapid.IntRange(0, n-1).Draw(rt, "reached source")
				mods[1].Files[fmt.Sprintf("dep/%d.proto", poison)] = []byte(bad)
				if _, err := compile(ctx, mods); err == nil {
					rt.Fatal("invalid reachable source was ignored")
				}
			})
		})
	}
}

func TestScopeCancellationAndMissingEntry(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	mods := []modfiles.Module{mod("example.com/api", "", true, map[string]string{"entry.proto": "syntax = \"proto3\";\n"})}
	if _, err := Compile(cancelled, mods); err != context.Canceled {
		t.Fatalf("cancelled compile: %v", err)
	}
	if _, err := CompileFiles(ctx, mods, []string{"absent.proto"}); err == nil {
		t.Fatal("missing explicit entry accepted")
	}
}

func TestScopeKeepsOnlyReachableSource(t *testing.T) {
	mods := []modfiles.Module{
		mod("example.com/api", "", true, map[string]string{"entry.proto": "syntax = \"proto3\";\nimport \"dep.proto\";\nmessage A { D value = 1; }\n"}),
		mod("example.com/dep", "v1.0.0", false, map[string]string{
			"dep.proto":       "syntax = \"proto3\";\nmessage D {}\n",
			"unrelated.proto": "syntax = \"proto3\";\nimport \"missing.proto\";\n",
		}),
	}
	for _, compile := range []func(context.Context, []modfiles.Module) (*Result, error){Compile, CompileAll} {
		res, err := compile(ctx, mods)
		if err != nil {
			t.Fatal(err)
		}
		files := res.DescriptorSet().File
		if len(files) != 2 || files[0].GetName() != "dep.proto" || files[1].GetName() != "entry.proto" {
			t.Fatalf("wrong closure: %v", files)
		}
	}
}
