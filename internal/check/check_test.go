package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/workspace"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
	"github.com/greatliontech/pb/internal/schema"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

var loadTestdataPBRulesScope = sync.OnceValues(func() (*RulesetScope, error) {
	base := filepath.Join("testdata", "pb-rules")
	files := make(map[string][]byte)
	for _, sub := range []string{"lint", "breaking"} {
		dir := filepath.Join(base, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("ReadDir(%s): %w", dir, err)
		}
		for _, e := range entries {
			if !e.IsDir() && config.IsRuleFileName(e.Name()) {
				raw, rErr := os.ReadFile(filepath.Join(dir, e.Name()))
				if rErr != nil {
					return nil, fmt.Errorf("ReadFile(%s/%s): %w", sub, e.Name(), rErr)
				}
				files[sub+"/"+e.Name()] = raw
			}
		}
	}
	rs, err := BuildRulesetFromFiles("testdata:pb-rules", "github.com/greatliontech/pb-rules", files, nil)
	if err != nil {
		return nil, fmt.Errorf("BuildRulesetFromFiles(pb-rules): %w", err)
	}
	return rs.Scope, nil
})

func resolveTestdataRulesetImport(imp config.RulesetImport, _ string) (*RulesetScope, error) {
	if imp.Path == "github.com/greatliontech/pb-rules" {
		return loadTestdataPBRulesScope()
	}
	return nil, fmt.Errorf("unexpected testdata ruleset import %q", imp.Path)
}

func mustLoadDirRuleset(t *testing.T, alias, dir string) *ImportedRuleset {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	files := make(map[string][]byte)
	for _, e := range entries {
		if !e.IsDir() && config.IsRuleFileName(e.Name()) {
			raw, rErr := os.ReadFile(filepath.Join(dir, e.Name()))
			if rErr != nil {
				t.Fatalf("ReadFile(%s): %v", e.Name(), rErr)
			}
			files[e.Name()] = raw
		}
	}
	rs, err := BuildRulesetFromFiles("dir:"+dir, alias, files, resolveTestdataRulesetImport)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(%s): %v", dir, err)
	}
	return &ImportedRuleset{Alias: alias, Ruleset: rs}
}

func formatFindingsLines(findings []Finding) string {
	if len(findings) == 0 {
		return ""
	}
	var b strings.Builder
	for _, f := range findings {
		b.WriteString(f.String())
		b.WriteByte('\n')
	}
	return b.String()
}

// Witnesses: REQ-rule-ruleset-loading, REQ-rule-env1-vocabulary, REQ-rule-selection-and-inputs, REQ-rule-breaking-alignment
func TestBufCorpusLintAndBreaking(t *testing.T) {
	ctx := context.Background()

	t.Run("lint_golden_corpus", func(t *testing.T) {
		lintDir := filepath.Join("testdata", "lint")
		world, err := schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:        lintDir,
			ForceManifestFree: true,
		})
		if err != nil {
			t.Fatalf("LoadWorld(lint): %v", err)
		}
		pop, err := ResolveInputPopulation(ctx, world, lintDir, nil, nil, nil)
		if err != nil {
			t.Fatalf("ResolveInputPopulation(lint): %v", err)
		}
		bufLint := mustLoadDirRuleset(t, "buf", filepath.Join("testdata", "buf", "lint"))
		selected, err := SelectRules(KindLint, []*ImportedRuleset{bufLint}, SelectionConfig{})
		if err != nil {
			t.Fatalf("SelectRules(lint): %v", err)
		}
		env, err := NewEnv(pop.Set, nil)
		if err != nil {
			t.Fatalf("NewEnv(lint): %v", err)
		}
		rep, err := EvaluateLint(env, pop.CheckedPaths, pop.SrcLookup, []*ImportedRuleset{bufLint}, selected, SuppressionConfig{})
		if err != nil {
			t.Fatalf("EvaluateLint: %v", err)
		}

		wantBytes, err := os.ReadFile(filepath.Join("testdata", "lint.txt"))
		if err != nil {
			t.Fatalf("ReadFile(lint.txt): %v", err)
		}
		got := formatFindingsLines(rep.Findings)
		want := strings.ReplaceAll(string(wantBytes), "\r\n", "\n")
		if got != want {
			t.Fatalf("lint golden mismatch:\n--- got (%d findings) ---\n%s\n--- want ---\n%s", len(rep.Findings), got, want)
		}
	})

	t.Run("breaking_golden_corpus", func(t *testing.T) {
		newDir := filepath.Join("testdata", "breaking", "new")
		oldDir := filepath.Join("testdata", "breaking", "old")

		newWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:        newDir,
			ForceManifestFree: true,
		})
		if err != nil {
			t.Fatalf("LoadWorld(new): %v", err)
		}
		newPop, err := ResolveInputPopulation(ctx, newWorld, newDir, nil, nil, nil)
		if err != nil {
			t.Fatalf("ResolveInputPopulation(new): %v", err)
		}

		oldWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:        oldDir,
			ForceManifestFree: true,
		})
		if err != nil {
			t.Fatalf("LoadWorld(old): %v", err)
		}
		oldPop, err := ResolveInputPopulation(ctx, oldWorld, oldDir, nil, nil, nil)
		if err != nil {
			t.Fatalf("ResolveInputPopulation(old): %v", err)
		}

		bufBrk := mustLoadDirRuleset(t, "buf", filepath.Join("testdata", "buf", "breaking"))
		selected, err := SelectRules(KindBreaking, []*ImportedRuleset{bufBrk}, SelectionConfig{})
		if err != nil {
			t.Fatalf("SelectRules(breaking): %v", err)
		}
		env, err := NewEnv(newPop.Set, oldPop.Set)
		if err != nil {
			t.Fatalf("NewEnv(breaking): %v", err)
		}
		rep, err := EvaluateBreaking(env, oldPop.CheckedPaths, newPop.CheckedPaths, newPop.SrcLookup, oldPop.SrcLookup, []*ImportedRuleset{bufBrk}, selected, SuppressionConfig{})
		if err != nil {
			t.Fatalf("EvaluateBreaking: %v", err)
		}

		wantBytes, err := os.ReadFile(filepath.Join("testdata", "breaking.txt"))
		if err != nil {
			t.Fatalf("ReadFile(breaking.txt): %v", err)
		}
		got := formatFindingsLines(rep.Findings)
		want := strings.ReplaceAll(string(wantBytes), "\r\n", "\n")
		if got != want {
			t.Fatalf("breaking golden mismatch:\n--- got (%d findings) ---\n%s\n--- want ---\n%s", len(rep.Findings), got, want)
		}
	})
}

// Witnesses: REQ-schema-registry-isolation, REQ-rule-env1-vocabulary
func TestRegistryIsolationAndPoisonGlobalFiles(t *testing.T) {
	ctx := context.Background()
	const sharedPath = "poison/check/v1/shadow.proto"

	// Register a poison FileDescriptor in `protoregistry.GlobalFiles` at the exact same import path
	// AND a poison message in `protoregistry.GlobalTypes` (`poison.check.v1.GlobalOnlySecret`) once.
	if _, err := protoregistry.GlobalFiles.FindFileByPath(sharedPath); errors.Is(err, protoregistry.NotFound) {
		poisonFDP := &descriptorpb.FileDescriptorProto{
			Name:    proto.String(sharedPath),
			Package: proto.String("poison.check.v1"),
			Syntax:  proto.String("proto3"),
			MessageType: []*descriptorpb.DescriptorProto{
				{
					Name: proto.String("ShadowMsg"),
					Field: []*descriptorpb.FieldDescriptorProto{
						{
							Name:   proto.String("poison_only_int"),
							Number: proto.Int32(1),
							Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
							Type:   descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
						},
					},
				},
				{
					Name: proto.String("GlobalOnlySecret"),
					Field: []*descriptorpb.FieldDescriptorProto{
						{
							Name:   proto.String("leaked"),
							Number: proto.Int32(1),
							Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
							Type:   descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
						},
					},
				},
			},
		}
		poisonFD, fErr := protodesc.NewFile(poisonFDP, protoregistry.GlobalFiles)
		if fErr != nil {
			t.Fatalf("NewFile(poison): %v", fErr)
		}
		if rErr := protoregistry.GlobalFiles.RegisterFile(poisonFD); rErr != nil {
			t.Fatalf("GlobalFiles.RegisterFile: %v", rErr)
		}
		globalSecretMD := poisonFD.Messages().ByName("GlobalOnlySecret")
		if rErr := protoregistry.GlobalTypes.RegisterMessage(dynamicpb.NewMessageType(globalSecretMD)); rErr != nil {
			t.Fatalf("GlobalTypes.RegisterMessage: %v", rErr)
		}
	}
	// Poison `GlobalTypes` at `FieldOptions` tag 51234 with a conflicting INT64 wire type so any `.binpb`
	// unmarshal consulting `protoregistry.GlobalTypes` fails or corrupts `(poison.check.v1.tag_label)`.
	if _, err := protoregistry.GlobalTypes.FindExtensionByNumber("google.protobuf.FieldOptions", 51234); errors.Is(err, protoregistry.NotFound) {
		extPoisonFDP := &descriptorpb.FileDescriptorProto{
			Name:       proto.String("poison/check/v1/global_ext_poison.proto"),
			Package:    proto.String("poison.check.v1"),
			Syntax:     proto.String("proto2"),
			Dependency: []string{"google/protobuf/descriptor.proto"},
			Extension: []*descriptorpb.FieldDescriptorProto{
				{
					Name:     proto.String("conflicting_global_ext"),
					Extendee: proto.String(".google.protobuf.FieldOptions"),
					Number:   proto.Int32(51234),
					Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:     descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum(),
				},
			},
		}
		isoReg := new(protoregistry.Files)
		_ = isoReg.RegisterFile(descriptorpb.File_google_protobuf_descriptor_proto)
		extPoisonFD, fErr := protodesc.NewFile(extPoisonFDP, isoReg)
		if fErr != nil {
			t.Fatalf("NewFile(extPoison): %v", fErr)
		}
		if rErr := protoregistry.GlobalTypes.RegisterExtension(dynamicpb.NewExtensionType(extPoisonFD.Extensions().Get(0))); rErr != nil {
			t.Fatalf("GlobalTypes.RegisterExtension: %v", rErr)
		}
	}
	// Poison `GlobalFiles` at `"google/protobuf/cpp_features.proto"` with an empty dummy file to prove
	// `compileEmbeddedLanguageFeatures` + `celDescriptorPath` never let `cel-go` hijack it from `GlobalFiles`.
	if _, err := protoregistry.GlobalFiles.FindFileByPath("google/protobuf/cpp_features.proto"); errors.Is(err, protoregistry.NotFound) {
		cppPoisonFDP := &descriptorpb.FileDescriptorProto{
			Name:    proto.String("google/protobuf/cpp_features.proto"),
			Package: proto.String("pb"),
			Syntax:  proto.String("proto2"),
		}
		cppPoisonFD, fErr := protodesc.NewFile(cppPoisonFDP, new(protoregistry.Files))
		if fErr != nil {
			t.Fatalf("NewFile(cppPoison): %v", fErr)
		}
		if rErr := protoregistry.GlobalFiles.RegisterFile(cppPoisonFD); rErr != nil {
			t.Fatalf("GlobalFiles.RegisterFile(cppPoison): %v", rErr)
		}
	}

	// User schema at the exact same import path `poison/check/v1/shadow.proto` defines a custom
	// field option `(poison.check.v1.tag_label) = "user-schema-wins"` and `ShadowMsg` with `user_text`.
	userProto := `syntax = "proto3";
package poison.check.v1;
import "google/protobuf/descriptor.proto";
import "google/protobuf/any.proto";

extend google.protobuf.FieldOptions {
  string tag_label = 51234;
  google.protobuf.Any extra_any = 51235;
}

message ShadowMsg {
  string user_text = 1 [(poison.check.v1.tag_label) = "user-schema-wins"];
}
`
	linked, err := compileProtoByteMap(ctx, map[string][]byte{sharedPath: []byte(userProto)}, []string{sharedPath})
	if err != nil {
		t.Fatalf("compileProtoByteMap: %v", err)
	}
	userSet := NewSet(linked)

	// Attach a serialized `Any` referencing `GlobalOnlySecret` (registered ONLY in `GlobalTypes`) onto
	// `extra_any` (51235) of `ShadowMsg.user_text` to prove `NewEnv` and `.binpb` redecoding never resolve
	// `Any` payloads or conflicting extensions through `protoregistry.GlobalTypes`.
	fakeAny, err := anypb.New(&emptypb.Empty{})
	if err != nil {
		t.Fatalf("anypb.New: %v", err)
	}
	fakeAny.TypeUrl = "type.googleapis.com/poison.check.v1.GlobalOnlySecret"
	fakeAny.Value = []byte{0x0a, 0x06, 'l', 'e', 'a', 'k', 'e', 'd'}
	fakeAnyWire, err := proto.Marshal(fakeAny)
	if err != nil {
		t.Fatalf("proto.Marshal(fakeAny): %v", err)
	}
	if idx, ok := userSet.byPath[sharedPath]; ok {
		fOpts := userSet.files[idx].rawProto.MessageType[0].Field[0].Options
		var extWire []byte
		extWire = protowire.AppendTag(extWire, 51235, protowire.BytesType)
		extWire = protowire.AppendBytes(extWire, fakeAnyWire)
		prevUnknown := fOpts.ProtoReflect().GetUnknown()
		fOpts.ProtoReflect().SetUnknown(append(slices.Clone(prevUnknown), extWire...))
	}

	env, err := NewEnv(userSet, nil)
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}

	// Rule 1: `file.name` stays the unprefixed `poison/check/v1/shadow.proto`, custom extension
	// `[poison.check.v1.tag_label]` resolves against the user's schema rather than `GlobalFiles`/`GlobalTypes`,
	// and `proto.getExt(features(file), pb.cpp)` resolves despite poisoned `GlobalFiles` `cpp_features.proto`!
	rsYAML := `celEnv: 1
rules:
  - id: USER_SCHEMA_WINS
    kind: lint
    target: field
    severity: error
    cel: |
      file.name == "poison/check/v1/shadow.proto" &&
      field.name == "user_text" &&
      options(field)["(poison.check.v1.tag_label)"] == "user-schema-wins" &&
      proto.getExt(field.options, poison.check.v1.tag_label) == "user-schema-wins" &&
      "poison.check.v1.tag_label" in references(file) &&
      proto.hasExt(features(file), pb.cpp)
    message: user schema must win over GlobalFiles and GlobalTypes
  - id: CONSTRUCT_USER_SHADOW_MSG
    kind: lint
    target: message
    severity: error
    cel: |
      poison.check.v1.ShadowMsg{user_text: "ok"}.user_text == "ok"
    message: CEL type provider must bind user ShadowMsg, not GlobalFiles ShadowMsg
`
	rs, err := BuildRulesetFromFiles("test:iso", "iso", map[string][]byte{"iso.rules.yaml": []byte(rsYAML)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles: %v", err)
	}
	imp := []*ImportedRuleset{{Alias: "iso", Ruleset: rs}}
	sel, err := SelectRules(KindLint, imp, SelectionConfig{})
	if err != nil {
		t.Fatalf("SelectRules: %v", err)
	}
	rep, err := EvaluateLint(env, []string{sharedPath}, func(string) ([]byte, error) { return []byte(userProto), nil }, imp, sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint: %v", err)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("expected 0 findings (user schema isolated from GlobalFiles), got: %v", rep.Findings)
	}

	// Evaluating `extra_any` (which holds `GlobalOnlySecret`, registered ONLY in `protoregistry.GlobalTypes`)
	// MUST fail closed rather than unpacking from `protoregistry.GlobalTypes` (`REQ-schema-registry-isolation`)!
	globalAnyRS, err := BuildRulesetFromFiles("test:iso-any-global", "iso", map[string][]byte{"any.rules.yaml": []byte(`celEnv: 1
rules:
  - id: PROBE_GLOBAL_ANY
    kind: lint
    target: field
    severity: error
    cel: |
      proto.getExt(field.options, poison.check.v1.extra_any) != null
    message: must never unpack GlobalOnlySecret from protoregistry.GlobalTypes
`)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(globalAnyRS): %v", err)
	}
	globalAnyImp := []*ImportedRuleset{{Alias: "iso", Ruleset: globalAnyRS}}
	globalAnySel, _ := SelectRules(KindLint, globalAnyImp, SelectionConfig{})
	if _, err := EvaluateLint(env, []string{sharedPath}, nil, globalAnyImp, globalAnySel, SuppressionConfig{}); !errors.Is(err, ErrEval) {
		t.Fatalf("expected ErrEval when unpacking GlobalTypes-only Any payload, got: %v", err)
	}

	// Conversely, packing the compiled user schema's `ShadowMsg` (absent from `GlobalTypes` / shadowed by
	// incompatible `GlobalFiles` `ShadowMsg`) into `extra_any` MUST unpack cleanly in CEL and support `==`!
	userAnyProto := `syntax = "proto3";
package poison.check.v1;
import "google/protobuf/descriptor.proto";
import "google/protobuf/any.proto";

extend google.protobuf.FieldOptions {
  google.protobuf.Any extra_any = 51235;
}

message ShadowMsg {
  string user_text = 1 [(poison.check.v1.extra_any) = {
    [type.googleapis.com/poison.check.v1.ShadowMsg]: {
      user_text: "unpacked-from-isolated-schema"
    }
  }];
}
`
	userAnyLinked, err := compileProtoByteMap(ctx, map[string][]byte{sharedPath: []byte(userAnyProto)}, []string{sharedPath})
	if err != nil {
		t.Fatalf("compileProtoByteMap(userAnyProto): %v", err)
	}
	userAnyEnv, err := NewEnv(NewSet(userAnyLinked), nil)
	if err != nil {
		t.Fatalf("NewEnv(userAnyEnv): %v", err)
	}
	userAnyRS, err := BuildRulesetFromFiles("test:iso-any-user", "iso", map[string][]byte{"any_ok.rules.yaml": []byte(`celEnv: 1
rules:
  - id: UNPACK_USER_ANY
    kind: lint
    target: field
    severity: error
    cel: |
      field.options == field.options &&
      proto.getExt(field.options, poison.check.v1.extra_any).user_text == "unpacked-from-isolated-schema" &&
      proto.getExt(dyn(field.options), poison.check.v1.extra_any).user_text == "unpacked-from-isolated-schema"
    message: user-schema Any payload must unpack without consulting GlobalTypes
`)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(userAnyRS): %v", err)
	}
	userAnyImp := []*ImportedRuleset{{Alias: "iso", Ruleset: userAnyRS}}
	userAnySel, _ := SelectRules(KindLint, userAnyImp, SelectionConfig{})
	userAnyRep, err := EvaluateLint(userAnyEnv, []string{sharedPath}, nil, userAnyImp, userAnySel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(userAnyEnv): %v", err)
	}
	if len(userAnyRep.Findings) != 0 {
		t.Fatalf("expected 0 findings on userAnyEnv, got: %v", userAnyRep.Findings)
	}

	// Verify `.binpb` loading (both `descriptor_set` input and `.binpb` `--against` baseline) ignores
	// poisoned `GlobalTypes` and preserves custom options on `options(field)` and `references(file)`.
	binpbDir := t.TempDir()
	fds := &descriptorpb.FileDescriptorSet{}
	for _, rf := range userSet.files {
		if !schema.IsWellKnownImport(rf.fd.Path()) {
			fds.File = append(fds.File, proto.Clone(rf.rawProto).(*descriptorpb.FileDescriptorProto))
		}
	}
	binpbRaw, err := proto.Marshal(fds)
	if err != nil {
		t.Fatalf("proto.Marshal(fds): %v", err)
	}
	binpbPath := filepath.Join(binpbDir, "schema.binpb")
	if err := os.WriteFile(binpbPath, binpbRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	emptyWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: binpbDir})
	if err != nil {
		t.Fatalf("LoadWorld(binpbDir): %v", err)
	}
	dsPop, err := ResolveInputPopulation(ctx, emptyWorld, binpbDir, nil, []config.InputSpec{{DescriptorSet: "schema.binpb"}}, nil)
	if err != nil {
		t.Fatalf("ResolveInputPopulation(descriptor_set): %v", err)
	}
	dsEnv, err := NewEnv(dsPop.Set, nil)
	if err != nil {
		t.Fatalf("NewEnv(dsPop): %v", err)
	}
	dsRep, err := EvaluateLint(dsEnv, dsPop.CheckedPaths, dsPop.SrcLookup, imp, sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(dsPop): %v", err)
	}
	if len(dsRep.Findings) != 0 {
		t.Fatalf("expected 0 findings on .binpb descriptor_set with custom options, got: %v", dsRep.Findings)
	}
	basePop, err := MaterializeBaseline(ctx, BaselineOptions{
		Against: "schema.binpb",
		BaseDir: binpbDir,
		NewSet:  dsPop.Set,
	})
	if err != nil {
		t.Fatalf("MaterializeBaseline(schema.binpb): %v", err)
	}
	brkEnv, err := NewEnv(dsPop.Set, basePop.Set)
	if err != nil {
		t.Fatalf("NewEnv(brkEnv): %v", err)
	}
	brkYAML := `celEnv: 1
rules:
  - id: BINPB_BASE_CUSTOM_OPT
    kind: breaking
    target: field
    severity: error
    cel: |
      old == null || (
        options(old)["(poison.check.v1.tag_label)"] == "user-schema-wins" &&
        proto.getExt(old.options, poison.check.v1.tag_label) == "user-schema-wins"
      )
    message: baseline .binpb must preserve custom options
`
	brkRS, err := BuildRulesetFromFiles("test:brk-iso", "iso", map[string][]byte{"brk.rules.yaml": []byte(brkYAML)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	brkImp := []*ImportedRuleset{{Alias: "iso", Ruleset: brkRS}}
	brkSel, _ := SelectRules(KindBreaking, brkImp, SelectionConfig{})
	brkRep, err := EvaluateBreaking(brkEnv, basePop.CheckedPaths, dsPop.CheckedPaths, nil, nil, brkImp, brkSel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateBreaking(.binpb): %v", err)
	}
	if len(brkRep.Findings) != 0 {
		t.Fatalf("expected 0 breaking findings on .binpb baseline custom options, got: %v", brkRep.Findings)
	}

	// Also prove `GlobalOnlySecret` is NOT instantiable in CEL (`NewEnv` never read `GlobalTypes` / `GlobalFiles`).
	badYAML := `celEnv: 1
rules:
  - id: TRY_GLOBAL_SECRET
    kind: lint
    target: file
    severity: error
    cel: 'poison.check.v1.GlobalOnlySecret{leaked: "x"}.leaked == "x"'
    message: should fail to compile
`
	badRS, err := BuildRulesetFromFiles("test:bad", "bad", map[string][]byte{"bad.rules.yaml": []byte(badYAML)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(bad): %v", err)
	}
	badSel, _ := SelectRules(KindLint, []*ImportedRuleset{{Alias: "bad", Ruleset: badRS}}, SelectionConfig{})
	if _, err := env.CompileRule(badSel[0]); !errors.Is(err, ErrCompile) {
		t.Fatalf("expected ErrCompile referencing GlobalOnlySecret, got %v", err)
	}
}

// Witnesses: REQ-rule-env1-vocabulary
func TestEnv1VocabularyAndRapidCaseWordsProperties(t *testing.T) {
	ctx := context.Background()

	// Schema containing map fields (synthesizing map-entry messages) and proto3 `optional` (synthesizing `_opt` oneof)
	// plus Editions features, comments, services, enums, extensions, and cyclic package imports across files.
	files := map[string][]byte{
		"cyc/a/v1/a.proto": []byte(`syntax = "proto3";
package cyc.a.v1;
import "cyc/b/v1/b.proto";

// Leading comment on Item.
message Item {
  map<string, int32> attrs = 1;
  optional string nickname = 2;
  oneof real_choice {
    string left = 3;
    int32 right = 4;
  }
  cyc.b.v1.Other ref = 5;
}
`),
		"cyc/a/v1/a2.proto": []byte(`syntax = "proto3";
package cyc.a.v1;

message Leaf {
  string code = 1;
}
`),
		"cyc/b/v1/b.proto": []byte(`edition = "2023";
package cyc.b.v1;
import "cyc/a/v1/a2.proto";

message Other {
  string id = 1;
}

message Holder {
  cyc.a.v1.Leaf back = 1;
}
`),
	}

	linked, err := compileProtoByteMap(ctx, files, []string{"cyc/a/v1/a.proto", "cyc/a/v1/a2.proto", "cyc/b/v1/b.proto"})
	if err != nil {
		t.Fatalf("compileProtoByteMap: %v", err)
	}
	env, err := NewEnv(NewSet(linked), nil)
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}

	// Verify map-entry messages (`AttrsEntry`) and synthetic oneofs (`_nickname`) are excluded from populations!
	msgActs, err := env.Population(TargetMessage, []string{"cyc/a/v1/a.proto"})
	if err != nil {
		t.Fatalf("Population(message): %v", err)
	}
	if len(msgActs) != 1 || string(msgActs[0].New.Name()) != "Item" {
		t.Fatalf("expected only [Item] in message population (excluding map entry), got %d", len(msgActs))
	}
	oneofActs, err := env.Population(TargetOneof, []string{"cyc/a/v1/a.proto"})
	if err != nil {
		t.Fatalf("Population(oneof): %v", err)
	}
	if len(oneofActs) != 1 || string(oneofActs[0].New.Name()) != "real_choice" {
		t.Fatalf("expected only [real_choice] in oneof population (excluding proto3-optional synthetic oneof), got %d", len(oneofActs))
	}

	// Exercise all CEL extension libraries + helper vocabulary in one rule file.
	vocabYAML := `celEnv: 1
rules:
  - id: VOCAB_LIBRARIES
    kind: lint
    target: set
    severity: error
    cel: |
      "hello".reverse() == "olleh" &&
      [3, 1, 2].sort() == [1, 2, 3] &&
      math.greatest(1, 5, 3) == 5 &&
      base64.encode(b"pb") == "cGI=" &&
      cel.bind(x, 7, x * 6) == 42 &&
      sets.contains([1, 2, 3], [2, 3]) &&
      [10, 20].all(i, v, v > i) &&
      optional.of("ok").orValue("") == "ok" &&
      regex.extract("v123", "[0-9]+").orValue("") == "123" &&
      words("HTTPServerV2") == ["HTTP", "Server", "V2"] &&
      case("http_server", "pascal") == "HttpServer" &&
      case("HTTPServer", "camel") == "httpServer" &&
      case("HTTPServer", "snake") == "http_server" &&
      case("httpServer", "upper-snake") == "HTTP_SERVER" &&
      dir(fileByName("cyc/a/v1/a.proto")) == "cyc/a/v1" &&
      unique([1, 2, 1]).size() == 2 &&
      packageCycles(files).size() == 1 &&
      fileByName("cyc/b/v1/b.proto") != null &&
      syntax(fileByName("cyc/b/v1/b.proto")) == "editions" &&
      features(resolve("cyc.b.v1.Other")).field_presence == google.protobuf.FeatureSet.FieldPresence.EXPLICIT &&
      comments(resolve("cyc.a.v1.Item")).leading.contains("Leading comment") &&
      parent(resolve("cyc.a.v1.Item.real_choice")) == resolve("cyc.a.v1.Item") &&
      fullName(resolve("cyc.a.v1.Item")) == "cyc.a.v1.Item" &&
      imports(fileByName("cyc/a/v1/a.proto")).size() == 1 &&
      visible(fileByName("cyc/a/v1/a.proto")).exists(f, f.name == "cyc/b/v1/b.proto") &&
      ("cyc.b.v1.Other" in references(fileByName("cyc/a/v1/a.proto")))
    message: vocabulary check failed
`
	rs, err := BuildRulesetFromFiles("test:vocab", "vocab", map[string][]byte{"v.rules.yaml": []byte(vocabYAML)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(vocab): %v", err)
	}
	imp := []*ImportedRuleset{{Alias: "v", Ruleset: rs}}
	sel, err := SelectRules(KindLint, imp, SelectionConfig{})
	if err != nil {
		t.Fatalf("SelectRules(vocab): %v", err)
	}
	rep, err := EvaluateLint(env, []string{"cyc/a/v1/a.proto", "cyc/a/v1/a2.proto", "cyc/b/v1/b.proto"}, nil, imp, sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(vocab): %v", err)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("expected VOCAB_LIBRARIES to evaluate true, got findings: %v", rep.Findings)
	}

	// Reject unsupported `celEnv` and non-boolean rule expressions at compile time.
	_, err = env.CompileRule(&ResolvedRule{
		Alias: "x",
		RuleDefinition: RuleDefinition{
			CELEnv:   99,
			ID:       "BAD_ENV",
			Kind:     KindLint,
			Target:   TargetFile,
			Severity: SeverityError,
			CEL:      "true",
			Message:  config.RuleMessage{Text: "bad env"},
		},
	})
	if !errors.Is(err, ErrCompile) {
		t.Fatalf("expected ErrCompile for unsupported celEnv 99, got %v", err)
	}

	_, err = env.CompileRule(&ResolvedRule{
		Alias: "x",
		RuleDefinition: RuleDefinition{
			CELEnv:   1,
			ID:       "NON_BOOL",
			Kind:     KindLint,
			Target:   TargetFile,
			Severity: SeverityError,
			CEL:      `"not a boolean"`,
			Message:  config.RuleMessage{Text: "non bool"},
		},
	})
	if !errors.Is(err, ErrCompile) {
		t.Fatalf("expected ErrCompile for non-boolean rule expression, got %v", err)
	}

	// Property test: `Case(s, style)` is strictly idempotent on all Protobuf identifiers (`[A-Za-z][A-Za-z0-9_]*`)!
	rapid.Check(t, func(rt *rapid.T) {
		ident := rapid.StringMatching(`[A-Za-z][A-Za-z0-9_]{0,31}`).Draw(rt, "ident")
		for _, style := range []string{StylePascal, StyleCamel, StyleSnake, StyleUpperSnake} {
			once, ok := Case(ident, style)
			if !ok {
				rt.Fatalf("Case(%q, %q) returned false", ident, style)
			}
			twice, ok2 := Case(once, style)
			if !ok2 || twice != once {
				rt.Fatalf("Case idempotence violated for %q (%s): once=%q twice=%q", ident, style, once, twice)
			}
		}
		if _, ok := Case(ident, "kebab-case"); ok {
			rt.Fatalf("expected unsupported style kebab-case to return false")
		}
	})
}

// Witnesses: REQ-rule-params-and-fixes
func TestParamsFunctionsCostCeilingAndQuickFix(t *testing.T) {
	ctx := context.Background()

	// 1. Static `params.<name>` typing, `<alias>:<ID>` > `<alias>:<TAG>` > `default` override precedence,
	// non-recursive cross-file topological helper functions, imported scope functions, and dynamic `message.cel`.
	helperFiles := map[string][]byte{
		"lib.rules.yaml": []byte(`celEnv: 1
functions:
  - name: hasSuffixCI
    params:
      - name: s
        type: string
      - name: suf
        type: string
    returns: bool
    cel: s.endsWith(suf)
rules: []
`),
	}
	libRS, err := BuildRulesetFromFiles("dir:lib", "lib", helperFiles, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(lib): %v", err)
	}

	// Note: `a.rules.yaml` calls `localNorm` which is defined in `z.rules.yaml` (lexically later!)
	// to prove topological function ordering across ruleset files.
	mainFiles := map[string][]byte{
		"a.rules.yaml": []byte(`celEnv: 1
imports:
  - path: ./lib
    alias: strlib
functions:
  - name: checkSuffix
    params:
      - name: name
        type: string
      - name: suf
        type: string
    returns: bool
    cel: strlib.hasSuffixCI(localNorm(name), suf)
rules:
  - id: SERVICE_CUSTOM_SUFFIX
    kind: lint
    target: service
    severity: error
    tags: [NAMING, API_STYLE]
    params:
      - name: suffix
        type: string
        default: Service
      - name: allow_empty
        type: bool
        default: false
    cel: (params.allow_empty && service.method.size() == 0) || checkSuffix(service.name, params.suffix)
    message:
      cel: '"service " + service.name + " must end with " + params.suffix'
    fix:
      replacement_cel: 'service.name + params.suffix'
  - id: MESSAGE_CUSTOM_SUFFIX
    kind: lint
    target: message
    severity: error
    tags: [NAMING]
    params:
      - name: suffix
        type: string
        default: Msg
    cel: message.name.endsWith(params.suffix)
    message:
      cel: '"message " + message.name + " must end with " + params.suffix'
`),
		"z.rules.yaml": []byte(`celEnv: 1
functions:
  - name: localNorm
    params:
      - name: s
        type: string
    returns: string
    cel: s.trim()
rules: []
`),
	}
	mainRS, err := BuildRulesetFromFiles("dir:main", "custom", mainFiles, func(imp config.RulesetImport, _ string) (*RulesetScope, error) {
		if imp.Alias == "strlib" {
			return libRS.Scope, nil
		}
		return nil, fmt.Errorf("unexpected import %s", imp.Alias)
	})
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(main): %v", err)
	}
	imported := []*ImportedRuleset{{Alias: "custom", Ruleset: mainRS}}

	// Override tag `custom:NAMING` `suffix = "TagSuffix"` AND exact rule `custom:SERVICE_CUSTOM_SUFFIX` `suffix = "API"`:
	// exact rule-ID key MUST override tag-level key on SERVICE_CUSTOM_SUFFIX, while MESSAGE_CUSTOM_SUFFIX gets `"TagSuffix"`,
	// and `allow_empty` falls back to `default: false`!
	selected, err := SelectRules(KindLint, imported, SelectionConfig{
		Params: map[string]map[string]config.ParamValue{
			"custom:NAMING": {
				"suffix": {Kind: config.ParamString, Str: "TagSuffix"},
			},
			"custom:SERVICE_CUSTOM_SUFFIX": {
				"suffix": {Kind: config.ParamString, Str: "API"},
			},
		},
	})
	if err != nil {
		t.Fatalf("SelectRules(params precedence): %v", err)
	}

	protoDir := t.TempDir()
	protoPath := filepath.Join(protoDir, "acme", "v1", "svc.proto")
	if err := os.MkdirAll(filepath.Dir(protoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	initialProto := `syntax = "proto3";
package acme.v1;

message OrderTagSuffix {
  string id = 1;
}

service Checkout {
  rpc Place(OrderTagSuffix) returns (OrderTagSuffix);
}
`
	if err := os.WriteFile(protoPath, []byte(initialProto), 0o644); err != nil {
		t.Fatal(err)
	}

	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:        protoDir,
		ForceManifestFree: true,
	})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}
	pop, err := ResolveInputPopulation(ctx, world, protoDir, nil, nil, nil)
	if err != nil {
		t.Fatalf("ResolveInputPopulation: %v", err)
	}
	env, err := NewEnv(pop.Set, nil)
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	rep, err := EvaluateLint(env, pop.CheckedPaths, pop.SrcLookup, imported, selected, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint: %v", err)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("expected 1 finding (Checkout missing API suffix; OrderTagSuffix satisfies TagSuffix), got: %v", rep.Findings)
	}
	if rep.Findings[0].Message != "service Checkout must end with API" {
		t.Fatalf("unexpected dynamic message: %q", rep.Findings[0].Message)
	}
	if rep.Findings[0].Fix == nil || rep.Findings[0].Fix.NewText != "CheckoutAPI" {
		t.Fatalf("expected quick-fix NewText=CheckoutAPI, got %+v", rep.Findings[0].Fix)
	}

	// Apply quick-fix atomically to disk and verify `Checkout` became `CheckoutAPI`!
	patched, err := ComputeFixedFiles(rep.Findings, pop.SrcLookup)
	if err != nil {
		t.Fatalf("ComputeFixedFiles: %v", err)
	}
	modified, err := ApplyFixesToDisk(patched, pop.HostByImport)
	if err != nil {
		t.Fatalf("ApplyFixesToDisk: %v", err)
	}
	if len(modified) != 1 {
		t.Fatalf("expected 1 modified host file, got %v", modified)
	}
	afterDisk, err := os.ReadFile(protoPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterDisk), "service CheckoutAPI {") {
		t.Fatalf("expected fixed file to contain `service CheckoutAPI {`, got:\n%s", string(afterDisk))
	}

	// 2. Reject unknown parameter names and ill-typed parameter values BEFORE evaluation!
	_, err = SelectRules(KindLint, imported, SelectionConfig{
		Params: map[string]map[string]config.ParamValue{
			"custom:SERVICE_CUSTOM_SUFFIX": {
				"nonexistent_param": {Kind: config.ParamBool, Bool: true},
			},
		},
	})
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("expected ErrConfig for unknown param, got %v", err)
	}
	_, err = SelectRules(KindLint, imported, SelectionConfig{
		Params: map[string]map[string]config.ParamValue{
			"custom:SERVICE_CUSTOM_SUFFIX": {
				"suffix": {Kind: config.ParamInt, Int: 123},
			},
		},
	})
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("expected ErrConfig for ill-typed param value, got %v", err)
	}

	// 3. Reject static CEL type mismatch on `params.<name>` and undeclared `params.other` at compile time!
	badParamRuleYAML := `celEnv: 1
rules:
  - id: BAD_PARAM_EXPR
    kind: lint
    target: file
    severity: error
    params:
      - name: count
        type: int
        default: 5
    cel: params.count == "five"
    message: type mismatch
`
	badParamRS, err := BuildRulesetFromFiles("test:badparam", "bp", map[string][]byte{"bp.rules.yaml": []byte(badParamRuleYAML)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(badparam): %v", err)
	}
	bpSel, _ := SelectRules(KindLint, []*ImportedRuleset{{Alias: "bp", Ruleset: badParamRS}}, SelectionConfig{})
	if _, err := env.CompileRule(bpSel[0]); !errors.Is(err, ErrCompile) {
		t.Fatalf("expected ErrCompile for static param type mismatch, got %v", err)
	}

	// 4. Reject recursive helper function cycles (`f -> g -> f`) at compile time!
	recYAML := `celEnv: 1
functions:
  - name: ping
    params: [{name: n, type: int}]
    returns: int
    cel: pong(n - 1)
  - name: pong
    params: [{name: n, type: int}]
    returns: int
    cel: ping(n - 1)
rules:
  - id: CALL_CYCLE
    kind: lint
    target: file
    severity: error
    cel: ping(3) == 0
    message: unreachable
`
	recRS, err := BuildRulesetFromFiles("test:rec", "rec", map[string][]byte{"rec.rules.yaml": []byte(recYAML)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(rec): %v", err)
	}
	recSel, _ := SelectRules(KindLint, []*ImportedRuleset{{Alias: "rec", Ruleset: recRS}}, SelectionConfig{})
	if _, err := env.CompileRule(recSel[0]); !errors.Is(err, ErrCompile) || !strings.Contains(err.Error(), "recursive function cycle") {
		t.Fatalf("expected ErrCompile for recursive function cycle, got %v", err)
	}

	// 5. Enforce strict runtime CEL cost ceiling!
	costBombYAML := `celEnv: 1
rules:
  - id: COST_BOMB
    kind: lint
    target: set
    severity: error
    cel: |
      cel.bind(big,
        [0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29],
        big.all(a, big.all(b, big.all(c, big.all(d, a + b + c + d >= 0))))
      )
    message: cost bomb
`
	bombRS, err := BuildRulesetFromFiles("test:bomb", "bomb", map[string][]byte{"b.rules.yaml": []byte(costBombYAML)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(bomb): %v", err)
	}
	bombSel, _ := SelectRules(KindLint, []*ImportedRuleset{{Alias: "bomb", Ruleset: bombRS}}, SelectionConfig{})
	bombCR, err := env.CompileRule(bombSel[0])
	if err != nil {
		t.Fatalf("CompileRule(bomb): %v", err)
	}
	_, err = bombCR.Eval(EntityActivation{Vars: map[string]any{BindFiles: []*descriptorpb.FileDescriptorProto{}}})
	if !errors.Is(err, ErrEval) || !strings.Contains(err.Error(), "cost limit") {
		t.Fatalf("expected ErrEval cost limit exceeded, got %v", err)
	}

	// 6. Reject overlapping conflicting quick-fix edits with `ErrFixConflict`!
	_, err = ComputeFixedFiles([]Finding{
		{
			Rule: "r:ONE", Path: "acme/v1/svc.proto",
			Fix: &TextEdit{Path: "acme/v1/svc.proto", StartLine: 1, StartCol: 1, StartByte: 0, EndByte: 6, NewText: "alpha"},
		},
		{
			Rule: "r:TWO", Path: "acme/v1/svc.proto",
			Fix: &TextEdit{Path: "acme/v1/svc.proto", StartLine: 1, StartCol: 4, StartByte: 3, EndByte: 9, NewText: "beta"},
		},
	}, func(string) ([]byte, error) { return []byte(initialProto), nil })
	if !errors.Is(err, ErrFixConflict) {
		t.Fatalf("expected ErrFixConflict on overlapping edits, got %v", err)
	}

	// 7. End-to-end `Lint(ctx, LintOptions{Fix: true})` over a `pb.yaml` project!
	projDir := t.TempDir()
	rulesDir := filepath.Join(projDir, "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "fix.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: ENUM_PASCAL
    kind: lint
    target: enum
    severity: error
    cel: enum.name == case(enum.name, "pascal")
    message: enum must be PascalCase
    fix:
      replacement_cel: 'case(enum.name, "pascal")'
  - id: UNFIXABLE_WARN
    kind: lint
    target: enum
    severity: warning
    cel: enum.value.size() >= 2
    message: enum should declare at least two values
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte(`module: github.com/acme/fixproj
rulesets:
  local: ./rules
`), 0o644); err != nil {
		t.Fatal(err)
	}
	targetProto := filepath.Join(projDir, "acme", "v1", "status.proto")
	if err := os.MkdirAll(filepath.Dir(targetProto), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetProto, []byte(`syntax = "proto3";
package acme.v1;

enum order_status {
  ORDER_STATUS_UNSPECIFIED = 0;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	fixRep, err := Lint(ctx, LintOptions{WorkingDir: projDir, Fix: true})
	if err != nil {
		t.Fatalf("Lint(Fix: true): %v", err)
	}
	if !slices.Equal(fixRep.FixedFiles, []string{"acme/v1/status.proto"}) {
		t.Fatalf("expected FixedFiles=[acme/v1/status.proto], got %v", fixRep.FixedFiles)
	}
	// After `--fix`, `ENUM_PASCAL` (error) is resolved; only `UNFIXABLE_WARN` (warning) remains (`Failing == false`).
	if Failing(fixRep.Findings) || len(fixRep.Findings) != 1 || fixRep.Findings[0].Rule != "local:UNFIXABLE_WARN" {
		t.Fatalf("expected only warning local:UNFIXABLE_WARN after --fix, got %v", fixRep.Findings)
	}
}

// Witnesses: REQ-rule-ruleset-loading
func TestRulesetLoadingExternalCacheProvenanceAndMVSIndependence(t *testing.T) {
	ctx := context.Background()

	// 1. Cross-file collision and import cycle rejections.
	_, err := BuildRulesetFromFiles("dup-id", "dup", map[string][]byte{
		"a.rules.yaml": []byte("celEnv: 1\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: m\n"),
		"b.rules.yaml": []byte("celEnv: 1\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: m\n"),
	}, nil)
	if !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "duplicate rule ID") {
		t.Fatalf("expected duplicate rule ID error, got %v", err)
	}

	_, err = BuildRulesetFromFiles("dup-tag", "dup", map[string][]byte{
		"a.rules.yaml": []byte("celEnv: 1\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    tags: [STYLE]\n    cel: \"true\"\n    message: m\n"),
		"b.rules.yaml": []byte("celEnv: 1\nrules:\n  - id: STYLE\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: m\n"),
	}, nil)
	if !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "collides with tag") {
		t.Fatalf("expected rule-ID vs tag collision error, got %v", err)
	}

	_, err = BuildRulesetFromFiles("dup-fn", "dup", map[string][]byte{
		"a.rules.yaml": []byte("celEnv: 1\nfunctions:\n  - name: f1\n    returns: bool\n    cel: \"true\"\nrules: []\n"),
		"b.rules.yaml": []byte("celEnv: 1\nfunctions:\n  - name: f1\n    returns: bool\n    cel: \"true\"\nrules: []\n"),
	}, nil)
	if !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "duplicate function") {
		t.Fatalf("expected duplicate function error, got %v", err)
	}

	// Cyclic local ruleset import chain (`dirA -> dirB -> dirA`).
	cycRoot := t.TempDir()
	dirA := filepath.Join(cycRoot, "a")
	dirB := filepath.Join(cycRoot, "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "a.rules.yaml"), []byte("celEnv: 1\nimports:\n  - path: ../b\n    alias: b\nrules: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "b.rules.yaml"), []byte("celEnv: 1\nimports:\n  - path: ../a\n    alias: a\nrules: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = LoadRulesets(ctx, RulesetLoadOptions{BaseDir: cycRoot}, []config.RulesetImport{{Path: "./a", Alias: "a"}})
	if !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "cyclic ruleset import chain") {
		t.Fatalf("expected cyclic ruleset import error, got %v", err)
	}

	// 2. External `path@version` ruleset served over a stateless HTTPS module proxy with `provenance`
	// policy evaluation + `pb.lock` `rulesets` pin, WITHOUT entering `.proto` MVS `BuildList`!
	const extModPath = "example.com/org/style-rules"
	ruleYAML := `celEnv: 1
rules:
  - id: REQUIRE_SYNTAX_PROTO3
    kind: lint
    target: file
    severity: error
    cel: syntax(file) == "proto3"
    message: file must use proto3 syntax
`
	styleSpec := pbtest.ModuleSpec{
		Path:    extModPath,
		Version: "v1.0.0",
		Files: map[string]string{
			"style.rules.yaml": ruleYAML,
		},
	}
	h1Digest := pbtest.BuildModule(t, styleSpec).Digest
	proxySrv := pbtest.NewProxyServer(t, styleSpec)

	cache, err := fetch.NewCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte(`module: github.com/acme/consumer
rulesets:
  style: example.com/org/style-rules@v1.0.0
trust:
  posture: allow-unsigned
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "a.proto"), []byte("syntax = \"proto2\";\npackage acme.v1;\nmessage M {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	clientOpts := proxySrv.ClientOptions(t)
	clientOpts.Cache = cache

	// Under `--locked` before `pb.lock` exists, `Lint` MUST fail closed (`fetch.ErrLockedDrift`)!
	_, err = Lint(ctx, LintOptions{
		WorkingDir:    projDir,
		Cache:         cache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if !errors.Is(err, fetch.ErrLockedDrift) {
		t.Fatalf("expected ErrLockedDrift when pb.lock is missing under --locked, got %v", err)
	}

	// Run `Lint` with `UpdateLock: true`: fetches ruleset into cache, writes `pb.lock` `rulesets` pin,
	// leaves `.proto` MVS `BuildList` empty, and catches the proto2 violation!
	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    projDir,
		Cache:         cache,
		ClientOptions: clientOpts,
	})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}
	if len(world.BuildList) != 0 {
		t.Fatalf("external ruleset MUST NOT enter .proto MVS BuildList, got %v", world.BuildList)
	}

	rep, err := Lint(ctx, LintOptions{
		World:         world,
		Cache:         cache,
		ClientOptions: clientOpts,
		UpdateLock:    true,
	})
	if err != nil {
		t.Fatalf("Lint(external ruleset): %v", err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Rule != "style:REQUIRE_SYNTAX_PROTO3" {
		t.Fatalf("expected style:REQUIRE_SYNTAX_PROTO3 finding, got %v", rep.Findings)
	}

	// Verify `pb.lock` now pins `rulesets` with exact `h1Digest` and zero `modules`, AND `--locked` + `OfflineOnly` succeed!
	lockRaw, err := os.ReadFile(filepath.Join(projDir, "pb.lock"))
	if err != nil {
		t.Fatalf("ReadFile(pb.lock): %v", err)
	}
	lf, err := config.ParseLock(lockRaw)
	if err != nil {
		t.Fatalf("ParseLock: %v", err)
	}
	if len(lf.Modules) != 0 || len(lf.Rulesets) != 1 || lf.Rulesets[0].Digest != h1Digest {
		t.Fatalf("unexpected pb.lock contents: %+v", lf)
	}

	repLocked, err := Lint(ctx, LintOptions{
		WorkingDir:  projDir,
		Cache:       cache,
		Locked:      true,
		OfflineOnly: true,
	})
	if err != nil || len(repLocked.Findings) != 1 {
		t.Fatalf("expected offline --locked Lint to succeed from cache, err=%v findings=%v", err, repLocked)
	}

	// Verify `require-provenance` rejects the unsigned cached ruleset (`fetch.ErrProvenanceRejected`)!
	if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte(`module: github.com/acme/consumer
rulesets:
  style: example.com/org/style-rules@v1.0.0
trust:
  posture: require-provenance
  modules:
    - prefix: example.com/org/style-rules
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/org/style-rules/*
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Lint(ctx, LintOptions{
		WorkingDir:  projDir,
		Cache:       cache,
		OfflineOnly: true,
	})
	if !errors.Is(err, fetch.ErrTrustPolicy) && !errors.Is(err, fetch.ErrProvenanceRejected) {
		t.Fatalf("expected ErrTrustPolicy/ErrProvenanceRejected under require-provenance for unsigned ruleset, got %v", err)
	}
}

// Witnesses: REQ-rule-selection-and-inputs, REQ-rule-suppressions
func TestSelectionInputsAndSuppressions(t *testing.T) {
	ctx := context.Background()

	// 1. Workspace with two modules (`apis` and `consumer`), testing:
	//    - zero rules when no rulesets are imported,
	//    - `lint.inputs` selecting workspace module + descriptor_set + glob filtering (and zero-match glob error),
	//    - `enable` / `exclude` / `severity` overrides,
	//    - `ignore` (`"glob"` and `{paths, rules}`), `// pb:ignore` (ignoring strings & block comments, failing closed on ambiguous bare ID),
	//      and `disallow_comment_ignores: true`,
	//    - `Lint` running with suppressions while `Breaking` fails closed without baseline!
	wsDir := t.TempDir()
	rulesDir := filepath.Join(wsDir, "rules1")
	rulesDir2 := filepath.Join(wsDir, "rules2")
	apisDir := filepath.Join(wsDir, "apis")
	consDir := filepath.Join(wsDir, "consumer")
	for _, d := range []string{rulesDir, rulesDir2, filepath.Join(apisDir, "acme", "v1"), consDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(rulesDir, "r1.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    tags: [STYLE]
    cel: message.name == case(message.name, "pascal")
    message: message must be PascalCase
  - id: FIELD_SNAKE
    kind: lint
    target: field
    severity: error
    tags: [STYLE]
    cel: field.name == case(field.name, "snake")
    message: field must be snake_case
  - id: NO_FILE_DELETE
    kind: breaking
    target: file
    severity: error
    cel: new != null
    message: file was deleted
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir2, "r2.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: message.name == case(message.name, "pascal")
    message: duplicate ID in second ruleset
`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wsDir, "pb.work"), []byte("use:\n  - apis\n  - consumer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// `apis` imports NO rulesets -> zero rules -> exit 0!
	if err := os.WriteFile(filepath.Join(apisDir, "pb.yaml"), []byte("module: github.com/acme/apis\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consDir, "pb.yaml"), []byte("lint: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apisDir, "acme", "v1", "order.proto"), []byte(`syntax = "proto3";
package acme.v1;

// pb:ignore r1:MSG_PASCAL suppressed via leading comment block
message bad_kept_suppressed {
  string BadField = 1; // string literal "// pb:ignore FIELD_SNAKE" inside block /* // pb:ignore FIELD_SNAKE */
}

message bad_ignored_by_only {
  string ok_field = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apisDir, "acme", "v1", "skip.proto"), []byte(`syntax = "proto3";
package acme.v1;
message skipped_entirely {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	zeroRep, err := Lint(ctx, LintOptions{WorkingDir: apisDir})
	if err != nil || zeroRep.Rules != 0 || len(zeroRep.Findings) != 0 {
		t.Fatalf("expected 0 rules and 0 findings when no rulesets imported, err=%v rep=%+v", err, zeroRep)
	}

	// `consumer` selects `apis` via `lint.inputs`, downgrades `FIELD_SNAKE` to `warning`, and ignores `acme/v1/skip.proto`;
	// test `// pb:ignore` first before adding a rule-scoped `{paths, rules}` entry in `ignore`.
	if err := os.WriteFile(filepath.Join(consDir, "pb.yaml"), []byte(`rulesets:
  r1: ../rules1
lint:
  inputs:
    - module: github.com/acme/apis
      files:
        - "acme/v1/*.proto"
  enable:
    - r1:STYLE
  severity:
    r1:FIELD_SNAKE: warning
  ignore:
    - paths:
        - acme/v1/skip.proto
breaking:
  inputs:
    - module: github.com/acme/apis
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// `Lint` evaluates lint rules with comment and path suppressions.
	lintRep, err := Lint(ctx, LintOptions{WorkingDir: consDir})
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	// Expected: `bad_kept_suppressed` suppressed by `// pb:ignore r1:MSG_PASCAL`, `skip.proto` suppressed by `ignore`,
	// `BadField` NOT suppressed by string/block comment (emitted as `warning`), and `bad_ignored_by_only` emitted as `error`!
	if len(lintRep.Findings) != 2 {
		t.Fatalf("expected 2 findings (1 warning BadField, 1 error bad_ignored_by_only), got: %v", lintRep.Findings)
	}
	if !Failing(lintRep.Findings) {
		t.Fatalf("expected Failing=true due to bad_ignored_by_only error")
	}

	// `Breaking` without `--against` or `breaking.against` MUST fail closed (`ErrBaseline`)!
	if _, err := Breaking(ctx, BreakingOptions{WorkingDir: consDir}); !errors.Is(err, ErrBaseline) {
		t.Fatalf("expected Breaking without baseline to fail with ErrBaseline, got %v", err)
	}

	// With rule-scoped `ignore: [{paths: [acme/v1/order.proto], rules: [r1:MSG_PASCAL]}]`, only `warning` `BadField` remains -> `Failing == false`!
	if err := os.WriteFile(filepath.Join(consDir, "pb.yaml"), []byte(`rulesets:
  r1: ../rules1
lint:
  inputs:
    - module: github.com/acme/apis
  severity:
    r1:FIELD_SNAKE: warning
  ignore:
    - paths: [acme/v1/skip.proto]
    - paths: [acme/v1/order.proto]
      rules: [r1:MSG_PASCAL]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	warnOnlyRep, err := Lint(ctx, LintOptions{WorkingDir: consDir})
	if err != nil {
		t.Fatalf("Lint(rule-scoped ignore): %v", err)
	}
	if len(warnOnlyRep.Findings) != 1 || warnOnlyRep.Findings[0].Severity != SeverityWarning || Failing(warnOnlyRep.Findings) {
		t.Fatalf("expected 1 warning finding and Failing=false, got %v", warnOnlyRep.Findings)
	}

	// `disallow_comment_ignores: true` ignores `// pb:ignore` comments!
	if err := os.WriteFile(filepath.Join(consDir, "pb.yaml"), []byte(`rulesets:
  r1: ../rules1
lint:
  inputs:
    - module: github.com/acme/apis
      files: [acme/v1/order.proto]
  enable: [r1:MSG_PASCAL]
  disallow_comment_ignores: true
`), 0o644); err != nil {
		t.Fatal(err)
	}
	noCmtRep, err := Lint(ctx, LintOptions{WorkingDir: consDir})
	if err != nil || len(noCmtRep.Findings) != 2 {
		t.Fatalf("expected both bad messages reported when disallow_comment_ignores=true, err=%v findings=%v", err, noCmtRep)
	}

	// Ambiguous bare `// pb:ignore MSG_PASCAL` across two imported rulesets (`r1:MSG_PASCAL` & `r2:MSG_PASCAL`) MUST fail closed!
	if err := os.WriteFile(filepath.Join(apisDir, "acme", "v1", "ambig.proto"), []byte(`syntax = "proto3";
package acme.v1;
// pb:ignore MSG_PASCAL
message bad_ambig {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consDir, "pb.yaml"), []byte(`rulesets:
  r1: ../rules1
  r2: ../rules2
lint:
  inputs:
    - module: github.com/acme/apis
      files: [acme/v1/ambig.proto]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint(ctx, LintOptions{WorkingDir: consDir}); !errors.Is(err, ErrSuppression) {
		t.Fatalf("expected ErrSuppression on ambiguous bare pb:ignore, got %v", err)
	}

	// Zero-match `inputs.files` glob MUST fail closed (`ErrConfig`)!
	if err := os.WriteFile(filepath.Join(consDir, "pb.yaml"), []byte(`rulesets:
  r1: ../rules1
lint:
  inputs:
    - module: github.com/acme/apis
      files: ["nonexistent/**/*.proto"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint(ctx, LintOptions{WorkingDir: consDir}); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected ErrConfig on zero-match inputs glob, got %v", err)
	}

	// Property test: `ScanProtoLines` never reports a line comment inside string literals or `/* ... */` block comments!
	rapid.Check(t, func(rt *rapid.T) {
		payload := rapid.StringMatching(`[A-Za-z0-9 _:\t]{0,24}`).Draw(rt, "payload")
		quoted := fmt.Sprintf("syntax = \"proto3\";\nstring x = \"// pb:ignore %s\";\n/*\n// pb:ignore %s\n*/\n", payload, payload)
		scanned := ScanProtoLines([]byte(quoted))
		for i, ln := range scanned {
			if ln.Comment >= 0 {
				rt.Fatalf("line %d falsely detected // comment in quoted/block-comment input: %+v", i+1, ln)
			}
		}
	})
}

// commitTreeHelper writes regular files into an on-disk `git-go` repository at `repoDir` and advances `branchRef`.
func commitTreeHelper(
	t *testing.T,
	ctx context.Context,
	repoDir string,
	parentIDs []object.ID,
	branchName string,
	tagName string,
	whenUnix int64,
	files map[string]string,
) object.ID {
	t.Helper()
	repo, err := git.Open(ctx, filepath.Join(repoDir, ".git"), git.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("git.Open: %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	objs := repo.Objects()
	fmtAlg := repo.Format()

	gFiles := make([]gittest.File, 0, len(files))
	for relPath, content := range files {
		gFiles = append(gFiles, gittest.File{
			Path: relPath,
			Mode: object.ModeRegular,
			Data: []byte(content),
		})
	}
	rootTree := gittest.PersistTree(t, objs, fmtAlg, gFiles)
	var parents []object.Commit
	for _, pid := range parentIDs {
		pObj, oErr := objs.Object(ctx, pid)
		if oErr != nil {
			t.Fatalf("Object(parent): %v", oErr)
		}
		parents = append(parents, pObj.(object.Commit))
	}

	ident := object.Identity{
		Name:  "PB Test",
		Email: "pb@example.test",
		When:  object.RecordedTime{Seconds: whenUnix},
	}
	commit, err := object.NewCommit(ctx, fmtAlg, object.CommitSpec{
		Tree:      rootTree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := objs.Persist(ctx, commit); err != nil {
		t.Fatalf("Persist(commit): %v", err)
	}

	refs := repo.RawReferences()
	refFull := reference.MustNewName("refs/heads/" + branchName)
	var oldTarget object.ID
	if len(parentIDs) > 0 {
		oldTarget = parentIDs[len(parentIDs)-1]
	}
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: refFull,
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(commit.ID()),
			},
			{
				Name:    reference.MustNewName("HEAD"),
				Old:     reference.ExpectAny(),
				New:     reference.SetSymbolic(refFull),
				NoDeref: true,
			},
		},
	}); err != nil {
		t.Fatalf("refs.Update: %v", err)
	}
	if app, ok := reference.UnwrapAs[reflog.Appender](refs); ok {
		if err := app.AppendHistory(ctx, reflog.AppendRequest{
			Name:      refFull,
			OldID:     oldTarget,
			NewID:     commit.ID(),
			Committer: ident,
			Message:   "commit",
		}); err != nil {
			t.Fatalf("AppendHistory: %v", err)
		}
	}

	if tagName != "" {
		tagObj, tErr := object.NewTag(ctx, fmtAlg, object.TagSpec{
			Target:  commit,
			Name:    tagName,
			Tagger:  opt.Of(ident),
			Message: object.NewStringContent("release " + tagName + "\n"),
		})
		if tErr != nil {
			t.Fatalf("NewTag: %v", tErr)
		}
		if pErr := objs.Persist(ctx, tagObj); pErr != nil {
			t.Fatalf("Persist(tag): %v", pErr)
		}
		if _, err := refs.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/tags/" + tagName),
					Old:  reference.ExpectAny(),
					New:  reference.SetDirect(tagObj.ID()),
				},
			},
		}); err != nil {
			t.Fatalf("refs.Update(tag): %v", err)
		}
	}

	return commit.ID()
}

// Witnesses: REQ-rule-breaking-alignment
func TestBreakingBaselinesAllFiveFormsAndSemanticAlignment(t *testing.T) {
	ctx := context.Background()

	// Verify deterministic 5-way `ClassifyAgainst` disambiguation!
	cases := []struct {
		raw  string
		want BaselineKind
	}{
		{"./out/baseline.binpb", BaselineDescriptorSet},
		{"pinned", BaselineRemoteModule},
		{"github.com/acme/apis@v1.2.3", BaselineRemoteModule},
		{"./prev", BaselineLocalDir},
		{"../prev", BaselineLocalDir},
		{"/tmp/prev", BaselineLocalDir},
		{`C:\prev`, BaselineLocalDir},
		{"https://github.com/acme/apis.git#main", BaselineRemoteGit},
		{"file:///tmp/repo.git#v1.0.0", BaselineRemoteGit},
		{"HEAD~1", BaselineLocalGitRev},
		{"main", BaselineLocalGitRev},
		{"HEAD@{1}", BaselineLocalGitRev},
		{"v1.0.0^{commit}", BaselineLocalGitRev},
	}
	for _, tc := range cases {
		got, err := ClassifyAgainst(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ClassifyAgainst(%q) = (%v, %v), want %v", tc.raw, got, err, tc.want)
		}
	}
	if _, err := ClassifyAgainst(""); !errors.Is(err, ErrBaseline) {
		t.Fatalf("expected ErrBaseline for empty against, got %v", err)
	}

	// Build a local ruleset testing:
	// - deleted file (`[base]`),
	// - field rename keeping same tag (`#1` paired semantically by tag number!),
	// - enum alias disambiguation (`allow_alias = true`: renaming ONE alias at tag 1 must pair with the remaining alias correctly),
	// - `target: set` evaluated once across `(oldFiles, newFiles)`.
	rulesDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rulesDir, "brk.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: FILE_NO_DELETE
    kind: breaking
    target: file
    severity: error
    cel: new != null
    message: file was deleted
  - id: FIELD_SAME_NAME
    kind: breaking
    target: field
    severity: error
    cel: old == null || new == null || old.name == new.name
    message: field was renamed on same tag
  - id: ENUM_VALUE_NO_DELETE
    kind: breaking
    target: enum-value
    severity: error
    cel: new != null
    message: enum value was deleted
  - id: SET_SINGLE_INVOCATION
    kind: breaking
    target: set
    severity: warning
    cel: oldFiles.size() == newFiles.size()
    message: checked file count changed across set
`), 0o644); err != nil {
		t.Fatal(err)
	}

	oldV1Proto := `syntax = "proto3";
package acme.v1;

enum Status {
  option allow_alias = true;
  STATUS_UNSPECIFIED = 0;
  STATUS_ACTIVE = 1;
  STATUS_RUNNING = 1;
  STATUS_DONE = 2;
  STATUS_FINISHED = 2;
}

message Order {
  string order_id = 1;
}
`
	oldDeletedProto := `syntax = "proto3";
package acme.v1;
message LegacyOnly {}
`
	newV1Proto := `syntax = "proto3";
package acme.v1;

enum Status {
  option allow_alias = true;
  STATUS_UNSPECIFIED = 0;
  STATUS_ACTIVE = 1;
  STATUS_DONE = 2;
  STATUS_FINISHED = 2;
}

message Order {
  string renamed_order_id = 1;
}
`

	// Initialize an in-process `git-go` repository with historical `root: proto` in `pb.yaml`!
	repoDir := filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initRepo, err := git.Init(ctx, repoDir, git.DefaultInitOptions())
	if err != nil {
		t.Fatalf("git.Init: %v", err)
	}
	_ = gitdir.Close(initRepo)

	c1 := commitTreeHelper(t, ctx, repoDir, nil, "main", "v1.0.0", 1700000000, map[string]string{
		"pb.yaml":                    "module: example.com/acme/orders\nroot: proto\n",
		"proto/acme/v1/order.proto":  oldV1Proto,
		"proto/acme/v1/legacy.proto": oldDeletedProto,
	})
	_ = commitTreeHelper(t, ctx, repoDir, []object.ID{c1}, "main", "", 1700000100, map[string]string{
		"pb.yaml":                   "module: example.com/acme/orders\nroot: proto\n",
		"proto/acme/v1/order.proto": newV1Proto,
	})

	// Materialize current working tree in `repoDir` matching commit 2, plus `pb.yaml` importing `rulesDir`.
	if err := os.MkdirAll(filepath.Join(repoDir, "proto", "acme", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "proto", "acme", "v1", "order.proto"), []byte(newV1Proto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pb.yaml"), fmt.Appendf(nil, `module: example.com/acme/orders
root: proto
rulesets:
  brk: %s
breaking:
  against: HEAD~1
`, filepath.ToSlash(rulesDir)), 0o644); err != nil {
		t.Fatal(err)
	}

	assertExpectedBreaking := func(label string, rep *Report) {
		t.Helper()
		// Expected 4 findings:
		// 1. acme/v1/legacy.proto:1:1 FILE_NO_DELETE [base]
		// 2. acme/v1/order.proto:8:3 ENUM_VALUE_NO_DELETE [base] (`STATUS_RUNNING = 1` deleted while `STATUS_ACTIVE = 1` kept!)
		// 3. acme/v1/order.proto:11:3 FIELD_SAME_NAME (`order_id` -> `renamed_order_id` paired by tag #1!)
		// 4. unlocated SET_SINGLE_INVOCATION (evaluated once!)
		if len(rep.Findings) != 4 {
			t.Fatalf("%s: expected 4 findings, got %d:\n%s", label, len(rep.Findings), formatFindingsLines(rep.Findings))
		}
		gotText := formatFindingsLines(rep.Findings)
		for _, sub := range []string{
			"acme/v1/legacy.proto:1:1: error brk:FILE_NO_DELETE: file was deleted [base]",
			"acme/v1/order.proto:8:3: error brk:ENUM_VALUE_NO_DELETE: enum value was deleted [base]",
			"acme/v1/order.proto:13:3: error brk:FIELD_SAME_NAME: field was renamed on same tag",
			"warning brk:SET_SINGLE_INVOCATION: checked file count changed across set",
		} {
			if !strings.Contains(gotText, sub) {
				t.Fatalf("%s: missing expected finding %q in:\n%s", label, sub, gotText)
			}
		}
	}

	// Form 5: Local in-process `git-go` revisions (`HEAD~1`, annotated tag `v1.0.0`, short OID, `HEAD@{1}` reflog)!
	for _, rev := range []string{"HEAD~1", "v1.0.0", c1.String()[:10], "main@{1}"} {
		rep, bErr := Breaking(ctx, BreakingOptions{WorkingDir: repoDir, Against: rev})
		if bErr != nil {
			t.Fatalf("Breaking(local git %q): %v", rev, bErr)
		}
		assertExpectedBreaking("local-git:"+rev, rep)
	}

	// Verify `Breaking` uses `breaking.against: HEAD~1` from `pb.yaml` when `--against` is omitted.
	cfgBrkRep, err := Breaking(ctx, BreakingOptions{WorkingDir: repoDir})
	if err != nil {
		t.Fatalf("Breaking(with breaking.against): %v", err)
	}
	assertExpectedBreaking("Breaking(breaking.against)", cfgBrkRep)

	// Verify `GIT_CEILING_DIRECTORIES` stops upward discovery from a subdirectory and fails closed (`ErrBaseline`)!
	subWorkDir := filepath.Join(repoDir, "proto", "acme")
	_, err = Breaking(ctx, BreakingOptions{
		WorkingDir: subWorkDir,
		Against:    "HEAD~1",
		Getenv: func(k string) string {
			if k == "GIT_CEILING_DIRECTORIES" {
				return repoDir
			}
			return ""
		},
	})
	if !errors.Is(err, ErrBaseline) {
		t.Fatalf("expected ErrBaseline when GIT_CEILING_DIRECTORIES blocks repo discovery, got %v", err)
	}

	// Verify unknown Git revision fails closed (`ErrBaseline`) and NEVER degrades to an empty baseline!
	if _, err := Breaking(ctx, BreakingOptions{WorkingDir: repoDir, Against: "refs/heads/does-not-exist"}); !errors.Is(err, ErrBaseline) {
		t.Fatalf("expected ErrBaseline for unknown Git revision, got %v", err)
	}

	// Form 4: Remote Git ref (`file://<repoDir>#v1.0.0`) via `git-go` selective skeleton + schema-blob fetch!
	remoteGitURL := "file://" + filepath.ToSlash(repoDir) + "#v1.0.0"
	repRemoteGit, err := Breaking(ctx, BreakingOptions{WorkingDir: repoDir, Against: remoteGitURL})
	if err != nil {
		t.Fatalf("Breaking(remote git %s): %v", remoteGitURL, err)
	}
	assertExpectedBreaking("remote-git", repRemoteGit)

	// Form 3: Local directory (`../old_dir`)!
	oldDir := filepath.Join(t.TempDir(), "old_dir")
	if err := os.MkdirAll(filepath.Join(oldDir, "proto", "acme", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "pb.yaml"), []byte("module: example.com/acme/orders\nroot: proto\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "proto", "acme", "v1", "order.proto"), []byte(oldV1Proto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "proto", "acme", "v1", "legacy.proto"), []byte(oldDeletedProto), 0o644); err != nil {
		t.Fatal(err)
	}
	repLocalDir, err := Breaking(ctx, BreakingOptions{WorkingDir: repoDir, Against: oldDir})
	if err != nil {
		t.Fatalf("Breaking(local dir): %v", err)
	}
	assertExpectedBreaking("local-dir", repLocalDir)

	// Form 1: `.binpb` descriptor set (`baseline.binpb`)!
	oldWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: oldDir})
	if err != nil {
		t.Fatal(err)
	}
	oldRes, err := oldWorld.Compile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	binpbPath := filepath.Join(t.TempDir(), "baseline.binpb")
	binpbBytes, err := proto.Marshal(oldRes.DescriptorSet(schema.DescriptorSetOptions{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binpbPath, binpbBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	repBinpb, err := Breaking(ctx, BreakingOptions{WorkingDir: repoDir, Against: binpbPath})
	if err != nil {
		t.Fatalf("Breaking(.binpb): %v", err)
	}
	assertExpectedBreaking("descriptor-set", repBinpb)

	// Form 2: Remote module release (`example.com/acme/orders@v1.0.0` AND `pinned` from `pb.lock`)!
	ordersSpec := pbtest.ModuleSpec{
		Path:    "example.com/acme/orders",
		Version: "v1.0.0",
		Root:    "proto",
		Files: map[string]string{
			"proto/acme/v1/order.proto":  oldV1Proto,
			"proto/acme/v1/legacy.proto": oldDeletedProto,
		},
	}
	builtOrders := pbtest.BuildModule(t, ordersSpec)
	modSrv := pbtest.NewProxyServer(t, ordersSpec)

	cache, err := fetch.NewCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cOpts := modSrv.ClientOptions(t)
	cOpts.Cache = cache
	// Set `trust: allow-unsigned` on `repoDir/pb.yaml` and write `pb.lock` for `pinned` test!
	if err := os.WriteFile(filepath.Join(repoDir, "pb.yaml"), fmt.Appendf(nil, `module: example.com/acme/orders
root: proto
rulesets:
  brk: %s
trust:
  posture: allow-unsigned
`, filepath.ToSlash(rulesDir)), 0o644); err != nil {
		t.Fatal(err)
	}
	pbtest.WriteLockFile(t, filepath.Join(repoDir, "pb.lock"), builtOrders.Pin)

	for _, against := range []string{"example.com/acme/orders@v1.0.0", "pinned"} {
		repMod, mErr := Breaking(ctx, BreakingOptions{
			WorkingDir:    repoDir,
			Against:       against,
			Cache:         cache,
			ClientOptions: cOpts,
		})
		if mErr != nil {
			t.Fatalf("Breaking(%s): %v", against, mErr)
		}
		assertExpectedBreaking("remote-mod:"+against, repMod)
	}
}

// Witnesses: REQ-rule-test-runner
func TestRuleFixtureRunnerPbTest(t *testing.T) {
	ctx := context.Background()

	suiteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(suiteDir, "pb.yaml"), []byte("module: github.com/acme/myrules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suiteDir, "naming.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: MSG_SUFFIX
    kind: lint
    target: message
    severity: error
    params:
      - name: suffix
        type: string
        default: Msg
    cel: message.name.endsWith(params.suffix)
    message:
      cel: '"message " + message.name + " must end in " + params.suffix'
    fix:
      replacement_cel: 'message.name + params.suffix'
  - id: NO_MSG_DELETE
    kind: breaking
    target: message
    severity: error
    cel: new != null
    message: message was deleted
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Paired `naming_test.proto` + `naming_test.proto.golden`!
	if err := os.WriteFile(filepath.Join(suiteDir, "naming_test.proto"), []byte(`syntax = "proto3";
package acme.v1;

message GoodMsg {}

message BadOrder { // want error MSG_SUFFIX@1: message BadOrder must end in Msg
  string id = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suiteDir, "naming_test.proto.golden"), []byte(`syntax = "proto3";
package acme.v1;

message GoodMsg {}

message BadOrderMsg { // want error MSG_SUFFIX@1: message BadOrder must end in Msg
  string id = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Declarative `naming.test.yaml` exercising both parameterized `lint` + `want_fixed` AND `breaking` `[base]`!
	if err := os.WriteFile(filepath.Join(suiteDir, "naming.test.yaml"), []byte(`cases:
  - name: custom_suffix_param_and_fix
    rules: [MSG_SUFFIX]
    params:
      suffix: Record
    files:
      acme/v1/user.proto: |
        syntax = "proto3";
        package acme.v1;
        message User {}
    want:
      - rule: MSG_SUFFIX
        severity: error
        path: acme/v1/user.proto
        line: 3
        column: 1
        message: "message User must end in Record"
    want_fixed:
      acme/v1/user.proto: |
        syntax = "proto3";
        package acme.v1;
        message UserRecord {}
  - name: breaking_deleted_message
    rules: [NO_MSG_DELETE]
    old_files:
      acme/v1/old.proto: |
        syntax = "proto3";
        package acme.v1;
        message Gone {}
    new_files:
      acme/v1/old.proto: |
        syntax = "proto3";
        package acme.v1;
    want:
      - rule: NO_MSG_DELETE
        severity: error
        path: acme/v1/old.proto
        line: 3
        column: 1
        message: "message was deleted"
        base: true
`), 0o644); err != nil {
		t.Fatal(err)
	}

	summary, err := RunTests(ctx, TestOptions{WorkingDir: suiteDir})
	if err != nil {
		t.Fatalf("RunTests(passing suite): %v", err)
	}
	if summary.Passed != 3 || summary.Failed != 0 {
		t.Fatalf("expected 3 passed, 0 failed, got %+v", summary)
	}

	// 3. Failure assertions: unexpected diagnostic, missing diagnostic, mislocated column, wrong golden!
	for _, neg := range []struct {
		name  string
		proto string
	}{
		{
			name: "unexpected_diagnostic",
			proto: `syntax = "proto3";
package acme.v1;
message UnannotatedBad {}
`,
		},
		{
			name: "missing_expected_diagnostic",
			proto: `syntax = "proto3";
package acme.v1;
message CleanMsg {} // want MSG_SUFFIX
`,
		},
		{
			name: "mislocated_column",
			proto: `syntax = "proto3";
package acme.v1;
message WrongCol {} // want MSG_SUFFIX@9: message WrongCol must end in Msg
`,
		},
		{
			name: "wrong_message",
			proto: `syntax = "proto3";
package acme.v1;
message WrongMsg {} // want MSG_SUFFIX@1: wrong text
`,
		},
	} {
		t.Run(neg.name, func(t *testing.T) {
			negDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(negDir, "r.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: MSG_SUFFIX
    kind: lint
    target: message
    severity: error
    cel: message.name.endsWith("Msg")
    message:
      cel: '"message " + message.name + " must end in Msg"'
`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(negDir, "r_test.proto"), []byte(neg.proto), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := RunTests(ctx, TestOptions{WorkingDir: negDir})
			if !errors.Is(err, ErrTestFailure) {
				t.Fatalf("expected ErrTestFailure for %s, got %v", neg.name, err)
			}
		})
	}
}

// Witnesses: REQ-rule-params-and-fixes
func TestUserFunctionCostBombLogicalAbsorptionAndConcurrency(t *testing.T) {
	ctx := context.Background()
	protoSrc := `syntax = "proto3";
package acme.v1;
message Item { string id = 1; }
`
	linked, err := compileProtoByteMap(ctx, map[string][]byte{"acme/v1/item.proto": []byte(protoSrc)}, []string{"acme/v1/item.proto"})
	if err != nil {
		t.Fatal(err)
	}
	env, err := NewEnv(NewSet(linked), nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. A user helper function exceeding `CostLimit` inside `|| true` or `false &&` must NOT be absorbed
	// as a soft CEL error value — it must immediately cancel the outer evaluation with `ErrEval`!
	bombYAML := `celEnv: 1
functions:
  - name: costBomb
    params:
      - name: seed
        type: int
    returns: bool
    cel: |
      [0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,36,37,38,39].all(a,
        [0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,36,37,38,39].all(b,
          [0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,36,37,38,39].all(c,
            a + b + c + seed >= 0)))
rules:
  - id: OR_TRUE_ABSORPTION
    kind: lint
    target: message
    severity: error
    cel: '[1, 2, 3, 4, 5].all(x, costBomb(x) || true)'
    message: must abort on cost ceiling
`
	bombRS, err := BuildRulesetFromFiles("test:bomb", "bomb", map[string][]byte{"bomb.rules.yaml": []byte(bombYAML)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	bombImp := []*ImportedRuleset{{Alias: "bomb", Ruleset: bombRS}}
	bombSel, _ := SelectRules(KindLint, bombImp, SelectionConfig{})
	_, err = EvaluateLint(env, []string{"acme/v1/item.proto"}, nil, bombImp, bombSel, SuppressionConfig{})
	if !errors.Is(err, ErrEval) || !strings.Contains(err.Error(), "cost limit exceeded") {
		t.Fatalf("expected ErrEval cost limit exceeded despite `|| true`, got %v", err)
	}

	// 2. Concurrent `CompileRule` and `CompiledRule.Eval` on a shared `*Env` must be data-race free (`-race`).
	concYAML := `celEnv: 1
functions:
  - name: checkPrefix
    params:
      - name: s
        type: string
    returns: bool
    cel: 's.startsWith("Item")'
rules:
  - id: CONC_RULE
    kind: lint
    target: message
    severity: error
    cel: 'checkPrefix(message.name)'
    message: must start with Item
`
	concRS, err := BuildRulesetFromFiles("test:conc", "conc", map[string][]byte{"conc.rules.yaml": []byte(concYAML)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	concSel, _ := SelectRules(KindLint, []*ImportedRuleset{{Alias: "conc", Ruleset: concRS}}, SelectionConfig{})
	acts, err := env.Population(TargetMessage, []string{"acme/v1/item.proto"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cr, cErr := env.CompileRule(concSel[0])
			if cErr != nil {
				errCh <- cErr
				return
			}
			res, eErr := cr.Eval(acts[0])
			if eErr != nil {
				errCh <- eErr
				return
			}
			if !res.Passed {
				errCh <- errors.New("expected Passed == true")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent CompileRule/Eval error: %v", cErr)
	}
}

// Witnesses: REQ-rule-env1-vocabulary, REQ-schema-registry-isolation
func TestOldOnlyDeletedExtensionsAndPartialEditionDefaults(t *testing.T) {
	ctx := context.Background()

	oldFiles := map[string][]byte{
		"acme/v1/legacy_opts.proto": []byte(`syntax = "proto2";
package acme.v1;
import "google/protobuf/descriptor.proto";

message LegacyFeature {
  enum Mode {
    MODE_UNKNOWN = 0;
    LEGACY_DEFAULT = 1;
    STRICT_V1 = 2;
  }
  optional Mode mode = 1 [
    retention = RETENTION_RUNTIME,
    targets = TARGET_TYPE_MESSAGE,
    feature_support = { edition_introduced: EDITION_2023 },
    edition_defaults = { edition: EDITION_2023, value: "LEGACY_DEFAULT" }
  ];
}

extend google.protobuf.MessageOptions {
  optional string legacy_note = 50081;
}

extend google.protobuf.FeatureSet {
  optional LegacyFeature legacy_feat = 9995;
}
`),
		"acme/v1/order.proto": []byte(`edition = "2023";
package acme.v1;
import "acme/v1/legacy_opts.proto";

message Order {
  option (acme.v1.legacy_note) = "v1-contract";
  option features.(acme.v1.legacy_feat).mode = STRICT_V1;
  string id = 1;
}
`),
	}
	// In `newFiles`, `acme/v1/legacy_opts.proto` was deleted AND `acme/v1/order.proto` uses `proto3`
	// while another custom feature in `newFiles` only declares `edition_defaults` starting at `EDITION_2023`.
	newFiles := map[string][]byte{
		"acme/v1/new_feat.proto": []byte(`syntax = "proto2";
package acme.v1;
import "google/protobuf/descriptor.proto";

message ModernFeature {
  optional bool enabled = 1 [
    retention = RETENTION_RUNTIME,
    targets = TARGET_TYPE_MESSAGE,
    feature_support = { edition_introduced: EDITION_2023 },
    edition_defaults = { edition: EDITION_2023, value: "true" }
  ];
}

extend google.protobuf.FeatureSet {
  optional ModernFeature modern = 9996;
}
`),
		"acme/v1/order.proto": []byte(`syntax = "proto3";
package acme.v1;
import "acme/v1/new_feat.proto";

message Order {
  string id = 1;
}
`),
	}

	oldLinked, err := compileProtoByteMap(ctx, oldFiles, []string{"acme/v1/legacy_opts.proto", "acme/v1/order.proto"})
	if err != nil {
		t.Fatalf("compile oldFiles: %v", err)
	}
	newLinked, err := compileProtoByteMap(ctx, newFiles, []string{"acme/v1/new_feat.proto", "acme/v1/order.proto"})
	if err != nil {
		t.Fatalf("compile newFiles: %v", err)
	}

	env, err := NewEnv(NewSet(newLinked), NewSet(oldLinked))
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}

	brkYAML := `celEnv: 1
rules:
  - id: OLD_DELETED_EXT_AND_PARTIAL_EDITION_DEFAULT
    kind: breaking
    target: message
    severity: error
    cel: |
      old == null || new == null || old.name != "Order" || (
        proto.getExt(old.options, acme.v1.legacy_note) == "v1-contract" &&
        options(old)["(acme.v1.legacy_note)"] == "v1-contract" &&
        proto.getExt(features(old), acme.v1.legacy_feat).mode == acme.v1.LegacyFeature.Mode.STRICT_V1 &&
        !proto.getExt(features(new), acme.v1.modern).enabled
      )
    message: old-only extensions and partial edition_defaults must resolve cleanly
`
	rs, err := BuildRulesetFromFiles("test:old-ext", "brk", map[string][]byte{"brk.rules.yaml": []byte(brkYAML)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	imp := []*ImportedRuleset{{Alias: "brk", Ruleset: rs}}
	sel, err := SelectRules(KindBreaking, imp, SelectionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := EvaluateBreaking(env, []string{"acme/v1/order.proto"}, []string{"acme/v1/order.proto"}, nil, nil, imp, sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateBreaking: %v", err)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("expected 0 findings, got %v", rep.Findings)
	}

	// Verify:
	// 1. Custom `FeatureSet` field changing type (`optional bool` -> `optional Enum`) between `old` and `new`
	//    does NOT panic inside `dynamicpb` when `features(old)` is evaluated.
	// 2. Reusing an option extension tag number (`50082`) under a renamed FQN (`legacy_tag` in `old` ->
	//    `modern_tag` in `new`) preserves `old.options`'s `legacy_tag` without leaking into `modern_tag`.
	// 3. 31-bit MessageSet extension ranges (`536870912 to max`) and extensions (`600000000`) link cleanly.
	oldRetypeFiles := map[string][]byte{
		"acme/v1/evol.proto": []byte(`syntax = "proto2";
package acme.v1;
import "google/protobuf/descriptor.proto";

message EvolFeature {
  optional bool mode = 1 [
    retention = RETENTION_RUNTIME,
    targets = TARGET_TYPE_MESSAGE,
    feature_support = { edition_introduced: EDITION_2023 },
    edition_defaults = { edition: EDITION_2023, value: "true" }
  ];
}

extend google.protobuf.FeatureSet {
  optional EvolFeature evol = 9998;
}

extend google.protobuf.MessageOptions {
  optional string legacy_tag = 50082;
}

message WireContainer {
  option message_set_wire_format = true;
  extensions 536870912 to max;
}

extend WireContainer {
  optional EvolFeature high_ext = 600000000;
}
`),
		"acme/v1/msg.proto": []byte(`edition = "2023";
package acme.v1;
import "acme/v1/evol.proto";

message EvolMsg {
  option (acme.v1.legacy_tag) = "from-old";
  option features.(acme.v1.evol).mode = true;
  string id = 1;
}
`),
	}
	newRetypeFiles := map[string][]byte{
		"acme/v1/evol.proto": []byte(`syntax = "proto2";
package acme.v1;
import "google/protobuf/descriptor.proto";

message EvolFeature {
  enum Kind {
    KIND_UNSPECIFIED = 0;
    KIND_FAST = 1;
  }
  optional Kind mode = 1 [
    retention = RETENTION_RUNTIME,
    targets = TARGET_TYPE_MESSAGE,
    feature_support = { edition_introduced: EDITION_2023 },
    edition_defaults = { edition: EDITION_2023, value: "KIND_FAST" }
  ];
}

extend google.protobuf.FeatureSet {
  optional EvolFeature evol = 9998;
}

extend google.protobuf.MessageOptions {
  optional string modern_tag = 50082;
}
`),
		"acme/v1/msg.proto": []byte(`edition = "2023";
package acme.v1;
import "acme/v1/evol.proto";

message EvolMsg {
  option (acme.v1.modern_tag) = "from-new";
  string id = 1;
}
`),
	}
	oldRetypeLinked, err := compileProtoByteMap(ctx, oldRetypeFiles, []string{"acme/v1/evol.proto", "acme/v1/msg.proto"})
	if err != nil {
		t.Fatalf("compile oldRetypeFiles: %v", err)
	}
	newRetypeLinked, err := compileProtoByteMap(ctx, newRetypeFiles, []string{"acme/v1/evol.proto", "acme/v1/msg.proto"})
	if err != nil {
		t.Fatalf("compile newRetypeFiles: %v", err)
	}
	retypeEnv, err := NewEnv(NewSet(newRetypeLinked), NewSet(oldRetypeLinked))
	if err != nil {
		t.Fatalf("NewEnv(retypeEnv): %v", err)
	}
	retypeRuleYAML := `celEnv: 1
rules:
  - id: RETYPE_AND_TAG_REUSE_SAFE
    kind: breaking
    target: message
    severity: error
    cel: |
      old == null || new == null || old.name != "EvolMsg" || (
        proto.hasExt(features(old), acme.v1.evol) &&
        proto.getExt(features(new), acme.v1.evol).mode == acme.v1.EvolFeature.Kind.KIND_FAST &&
        proto.hasExt(old.options, acme.v1.legacy_tag) &&
        proto.getExt(old.options, acme.v1.legacy_tag) == "from-old" &&
        !proto.hasExt(old.options, acme.v1.modern_tag) &&
        proto.getExt(new.options, acme.v1.modern_tag) == "from-new"
      )
    message: retyped custom features and reused option tags must not panic or cross-pollinate
`
	retypeRS, err := BuildRulesetFromFiles("test:retype", "brk", map[string][]byte{"r.rules.yaml": []byte(retypeRuleYAML)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	retypeImp := []*ImportedRuleset{{Alias: "brk", Ruleset: retypeRS}}
	retypeSel, _ := SelectRules(KindBreaking, retypeImp, SelectionConfig{})
	retypeRep, err := EvaluateBreaking(retypeEnv, []string{"acme/v1/msg.proto"}, []string{"acme/v1/msg.proto"}, nil, nil, retypeImp, retypeSel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateBreaking(retypeEnv): %v", err)
	}
	if len(retypeRep.Findings) != 0 {
		t.Fatalf("expected 0 findings on retypeEnv, got %v", retypeRep.Findings)
	}

	// Verify message-valued custom options whose subfield changes wire type between `old` (`int64` Varint)
	// and `new` (`string` Bytes) never truncate `FileDescriptorProto` declarations or panic `newIndexedSide`,
	// and verify multi-file `.binpb` sets with unimported files sharing an extension tag number with
	// incompatible wire types decode each file's own option cleanly!
	oldMsgOptProto := map[string][]byte{
		"acme/v1/opt_wire.proto": []byte(`syntax = "proto3";
package acme.v1;
import "google/protobuf/descriptor.proto";

message SharedCompare {
  string name = 1;
  double score = 2;
}

message ApiMeta {
  string visibility = 1;
}

message CustomWireOpt {
  int64 version = 1;
  int32 zigzag_val = 2;
  string kept = 3;
}

extend google.protobuf.MessageOptions {
  CustomWireOpt wire_opt = 50001;
  ApiMeta api_meta = 50002;
  SharedCompare old_only_cmp = 50003;
}

message TrailingOrder {
  option (acme.v1.wire_opt) = { version: 2, zigzag_val: 1, kept: "preserved" };
  option (acme.v1.api_meta).visibility = "PUBLIC";
  option (acme.v1.old_only_cmp).name = "same";
  string id = 1;
}
`),
	}
	newMsgOptProto := map[string][]byte{
		"acme/v1/opt_wire.proto": []byte(`syntax = "proto3";
package acme.v1;
import "google/protobuf/descriptor.proto";

message SharedCompare {
  string name = 1;
  double score = 2;
}

message ApiMeta {
  string visibility = 1;
  bool idempotent = 2;
}

message CustomWireOpt {
  string version = 1;
  sint32 zigzag_val = 2;
  string kept = 3;
}

extend google.protobuf.MessageOptions {
  CustomWireOpt wire_opt = 50001;
  ApiMeta api_meta = 50002;
}

message TrailingOrder {
  option (acme.v1.wire_opt) = { version: "v2", zigzag_val: -5, kept: "preserved" };
  option (acme.v1.api_meta) = { visibility: "PUBLIC", idempotent: true };
  string id = 1;
}
`),
	}
	oldMsgOptLinked, err := compileProtoByteMap(ctx, oldMsgOptProto, []string{"acme/v1/opt_wire.proto"})
	if err != nil {
		t.Fatalf("compile oldMsgOptProto: %v", err)
	}
	newMsgOptLinked, err := compileProtoByteMap(ctx, newMsgOptProto, []string{"acme/v1/opt_wire.proto"})
	if err != nil {
		t.Fatalf("compile newMsgOptProto: %v", err)
	}
	msgOptEnv, err := NewEnv(NewSet(newMsgOptLinked), NewSet(oldMsgOptLinked))
	if err != nil {
		t.Fatalf("NewEnv(msgOptEnv): %v", err)
	}
	msgOptRS, err := BuildRulesetFromFiles("test:msgopt", "brk", map[string][]byte{"m.rules.yaml": []byte(`celEnv: 1
rules:
  - id: CHECK_TRAILING_MSG_NOT_TRUNCATED
    kind: breaking
    target: message
    severity: error
    cel: |
      old == null || new == null || new.name != "TrailingOrder" || (
        old.name == "TrailingOrder" &&
        proto.hasExt(old.options, acme.v1.api_meta) &&
        proto.getExt(old.options, acme.v1.api_meta).visibility == "PUBLIC" &&
        proto.getExt(new.options, acme.v1.api_meta).idempotent &&
        proto.hasExt(old.options, acme.v1.wire_opt) &&
        proto.getExt(old.options, acme.v1.wire_opt).kept == "preserved" &&
        proto.getExt(old.options, acme.v1.wire_opt).zigzag_val == 0 &&
        proto.getExt(new.options, acme.v1.wire_opt).version == "v2" &&
        proto.getExt(old.options, acme.v1.old_only_cmp) == acme.v1.SharedCompare{name: "same"} &&
        acme.v1.SharedCompare{score: double("NaN")} != acme.v1.SharedCompare{score: double("NaN")}
      )
    message: composite option evolution, subfield adaptation, cross-side message equality, and NaN!=NaN must hold
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	msgOptImp := []*ImportedRuleset{{Alias: "brk", Ruleset: msgOptRS}}
	msgOptSel, _ := SelectRules(KindBreaking, msgOptImp, SelectionConfig{})
	msgOptRep, err := EvaluateBreaking(msgOptEnv, []string{"acme/v1/opt_wire.proto"}, []string{"acme/v1/opt_wire.proto"}, nil, nil, msgOptImp, msgOptSel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateBreaking(msgOptEnv): %v", err)
	}
	if len(msgOptRep.Findings) != 0 {
		t.Fatalf("expected 0 findings on msgOptEnv, got %v", msgOptRep.Findings)
	}

	unimpALinked, err := compileProtoByteMap(ctx, map[string][]byte{
		"a/v1/a.proto": []byte(`syntax = "proto3";
package a.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions { int64 tag_a = 50099; }
message FirstA {}
message SecondA { option (a.v1.tag_a) = 7; }
`),
	}, []string{"a/v1/a.proto"})
	if err != nil {
		t.Fatal(err)
	}
	unimpBLinked, err := compileProtoByteMap(ctx, map[string][]byte{
		"b/v1/b.proto": []byte(`syntax = "proto3";
package b.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions { string tag_b = 50099; }
message FirstB {}
message SecondB { option (b.v1.tag_b) = "seven"; }
`),
	}, []string{"b/v1/b.proto"})
	if err != nil {
		t.Fatal(err)
	}
	combinedFDS := &descriptorpb.FileDescriptorSet{}
	seenDep := make(map[string]bool)
	for _, s := range []*Set{NewSet(unimpALinked), NewSet(unimpBLinked)} {
		for _, rf := range s.files {
			if !seenDep[rf.fd.Path()] {
				seenDep[rf.fd.Path()] = true
				combinedFDS.File = append(combinedFDS.File, proto.Clone(rf.rawProto).(*descriptorpb.FileDescriptorProto))
			}
		}
	}
	combSet, err := NewSetFromDescriptorSet(combinedFDS)
	if err != nil {
		t.Fatalf("NewSetFromDescriptorSet(combinedFDS): %v", err)
	}
	combEnv, err := NewEnv(combSet, nil)
	if err != nil {
		t.Fatalf("NewEnv(combSet): %v", err)
	}
	combRS, err := BuildRulesetFromFiles("test:comb", "lnt", map[string][]byte{"c.rules.yaml": []byte(`celEnv: 1
rules:
  - id: BOTH_UNIMPORTED_TAG_REUSE_DECODED
    kind: lint
    target: message
    severity: error
    cel: |
      (message.name != "SecondA" || proto.getExt(message.options, a.v1.tag_a) == 7) &&
      (message.name != "SecondB" || proto.getExt(message.options, b.v1.tag_b) == "seven")
    message: unimported files sharing an extension number must decode both options without truncation
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	combImp := []*ImportedRuleset{{Alias: "lnt", Ruleset: combRS}}
	combSel, _ := SelectRules(KindLint, combImp, SelectionConfig{})
	combRep, err := EvaluateLint(combEnv, []string{"a/v1/a.proto", "b/v1/b.proto"}, nil, combImp, combSel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(combEnv): %v", err)
	}
	if len(combRep.Findings) != 0 {
		t.Fatalf("expected 0 findings on combEnv, got %v", combRep.Findings)
	}
}

// Witnesses: REQ-rule-env1-vocabulary
func TestNestedEditionOptionReferencesSyntheticOneofResolveAndPackagelessCycles(t *testing.T) {
	ctx := context.Background()

	files := map[string][]byte{
		"acme/feat/v1/feat.proto": []byte(`syntax = "proto2";
package acme.feat.v1;
import "google/protobuf/descriptor.proto";

message CustomFeat {
  enum Style {
    STYLE_UNKNOWN = 0;
    PLAIN = 1;
    OPAQUE = 2;
  }
  optional Style style = 1 [
    retention = RETENTION_RUNTIME,
    targets = TARGET_TYPE_FILE,
    feature_support = { edition_introduced: EDITION_2023 },
    edition_defaults = { edition: EDITION_2023, value: "PLAIN" }
  ];
}

extend google.protobuf.FeatureSet {
  optional CustomFeat custom = 9997;
}

extend google.protobuf.ExtensionRangeOptions {
  optional string range_owner = 50091;
}
`),
		"acme/v1/editions_use.proto": []byte(`edition = "2023";
package acme.v1;
import "acme/feat/v1/feat.proto";

option features.(acme.feat.v1.custom).style = OPAQUE;

message Extensible {
  extensions 100 to 199 [(acme.feat.v1.range_owner) = "core"];
}
`),
		"acme/v1/opt.proto": []byte(`syntax = "proto3";
package acme.v1;

message WithOpt {
  optional string nick = 1;
  oneof real_choice {
    string a = 2;
  }
}
`),
		"nopkg_a.proto": []byte(`syntax = "proto3";
import "nopkg_b.proto";
message NoPkgA { NoPkgB b = 1; }
`),
		"nopkg_b.proto": []byte(`syntax = "proto3";
message NoPkgB { string x = 1; }
`),
	}

	entries := []string{"acme/feat/v1/feat.proto", "acme/v1/editions_use.proto", "acme/v1/opt.proto", "nopkg_a.proto", "nopkg_b.proto"}
	linked, err := compileProtoByteMap(ctx, files, entries)
	if err != nil {
		t.Fatalf("compileProtoByteMap: %v", err)
	}
	env, err := NewEnv(NewSet(linked), nil)
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}

	rsYAML := `celEnv: 1
rules:
  - id: NESTED_REFS_CHECK
    kind: lint
    target: file
    severity: error
    cel: |
      file.name != "acme/v1/editions_use.proto" || (
        "acme.feat.v1.custom" in references(file) &&
        "acme.feat.v1.range_owner" in references(file)
      )
    message: references(file) must include nested FeatureSet and ExtensionRangeOptions extensions
  - id: SYNTHETIC_ONEOF_EXCLUDED_IN_RESOLVE
    kind: lint
    target: file
    severity: error
    cel: |
      resolve("acme.v1.WithOpt._nick") == null &&
      resolve("acme.v1.WithOpt.real_choice") != null
    message: resolve() must exclude synthetic proto3-optional oneofs
  - id: PACKAGELESS_NO_FALSE_CYCLE
    kind: lint
    target: set
    severity: error
    cel: 'packageCycles(files).size() == 0'
    message: packageless files must not form a phantom "" package cycle
`
	rs, err := BuildRulesetFromFiles("test:refs", "refs", map[string][]byte{"refs.rules.yaml": []byte(rsYAML)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	imp := []*ImportedRuleset{{Alias: "refs", Ruleset: rs}}
	sel, _ := SelectRules(KindLint, imp, SelectionConfig{})
	rep, err := EvaluateLint(env, entries, nil, imp, sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint: %v", err)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("expected 0 findings, got %v", rep.Findings)
	}
}

// Witnesses: REQ-rule-ruleset-loading, REQ-mod-proxy-protocol
func TestLockedRulesetDriftExternalRootAndPinSliceIsolation(t *testing.T) {
	ctx := context.Background()

	const extModPath = "example.com/org/rooted-rules"
	insideRuleYAML := `celEnv: 1
rules:
  - id: INSIDE_ROOT_RULE
    kind: lint
    target: file
    severity: error
    cel: "true"
    message: ok
`
	rootedSpec := pbtest.ModuleSpec{
		Path:    extModPath,
		Version: "v1.0.0",
		Root:    "rules",
		Files: map[string]string{
			"rules/inside.rules.yaml": insideRuleYAML,
		},
	}
	builtRooted := pbtest.BuildModule(t, rootedSpec)
	srv := pbtest.NewProxyServer(t, rootedSpec)

	cache, err := fetch.NewCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clientOpts := srv.ClientOptions(t)
	clientOpts.Cache = cache
	client, err := fetch.NewClient(*clientOpts)
	if err != nil {
		t.Fatal(err)
	}

	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte(`module: example.com/app/api
trust:
  posture: allow-unsigned
rulesets:
  rooted: example.com/org/rooted-rules@v1.0.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "item.proto"), []byte("syntax = \"proto3\";\npackage app.v1;\nmessage Item {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed a stale unreferenced pin in `pb.lock` before calling `LoadRulesets` to prove `LoadRulesets`
	// returns ONLY the resolved pins of the requested imports (`example.com/org/rooted-rules@v1.0.0`).
	staleLock := &config.LockFile{
		Version: 1,
		Rulesets: []config.ModulePin{
			{
				Path:       "example.com/org/stale-unused",
				Version:    "v0.9.0",
				Digest:     "h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
				Modfile:    builtRooted.ModfileHash,
				Provenance: config.ProvenanceRecord{Type: config.ProvNone},
			},
		},
	}
	staleBytes, err := config.FormatLock(staleLock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "pb.lock"), staleBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	world, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: projDir, Cache: cache, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	loaded, pins, err := LoadRulesets(ctx, RulesetLoadOptions{
		World:      world,
		Cache:      cache,
		Client:     client,
		UpdateLock: false,
	}, []config.RulesetImport{{Path: extModPath, Version: "v1.0.0", Alias: "rooted"}})
	if err != nil {
		t.Fatalf("LoadRulesets(rooted): %v", err)
	}
	if len(loaded) != 1 || len(loaded[0].Ruleset.Rules) != 1 || loaded[0].Ruleset.Rules[0].ID != "INSIDE_ROOT_RULE" || loaded[0].Ruleset.Rules[0].File != "inside.rules.yaml" {
		t.Fatalf("unexpected loaded rules from rooted archive: %+v", loaded)
	}
	if len(pins) != 1 || pins[0].Path != extModPath {
		t.Fatalf("expected LoadRulesets to return only resolved pin %s, got %+v", extModPath, pins)
	}

	// Write an exact valid `pb.lock` containing only `pins`, verify `Lint(Locked: true)` succeeds,
	// then remove `rulesets` from `pb.yaml` while leaving `pins` in `pb.lock` and verify `Lint(Locked: true)`
	// fails with `fetch.ErrLockedDrift`!
	exactLockBytes, err := config.FormatLock(&config.LockFile{Version: 1, Rulesets: pins})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "pb.lock"), exactLockBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint(ctx, LintOptions{
		WorkingDir:    projDir,
		Cache:         cache,
		Client:        client,
		ClientOptions: clientOpts,
		Locked:        true,
	}); err != nil {
		t.Fatalf("Lint(Locked: true, clean lock): %v", err)
	}

	if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte("module: example.com/app/api\ntrust:\n  posture: allow-unsigned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Lint(ctx, LintOptions{
		WorkingDir:    projDir,
		Cache:         cache,
		Client:        client,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if !errors.Is(err, fetch.ErrLockedDrift) {
		t.Fatalf("expected fetch.ErrLockedDrift when stale ruleset pin remains in pb.lock, got %v", err)
	}

	// Verify ruleset-authoring module (zero `rulesets` in `pb.yaml`, owned
	// `*.rules.yaml` importing `example.com/org/rooted-rules@v1.0.0`):
	// - `RunTests(Locked: true)` and `Lint(Locked: true)` succeed when `pb.lock` pins `rooted-rules@v1.0.0`.
	// - `Lint(Locked: true)` fails with `fetch.ErrLockedDrift` if `pb.lock` omits `rooted-rules@v1.0.0`.
	// - `LoadRulesets(UpdateLock: true)` propagates disk write errors when `LockPath` cannot be written.
	authorDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(authorDir, "pb.yaml"), []byte("module: example.com/org/my-rules\ntrust:\n  posture: allow-unsigned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authorDir, "my.rules.yaml"), []byte(`celEnv: 1
imports:
  - path: example.com/org/rooted-rules
    version: v1.0.0
    alias: rooted
rules:
  - id: AUTHOR_RULE
    kind: lint
    target: message
    severity: error
    cel: 'message.name != "Forbidden"'
    message: forbidden message name
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authorDir, "my_test.proto"), []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage Allowed {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authorDir, "pb.lock"), exactLockBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RunTests(ctx, TestOptions{
		WorkingDir:    authorDir,
		Cache:         cache,
		Client:        client,
		ClientOptions: clientOpts,
		Locked:        true,
	}); err != nil {
		t.Fatalf("RunTests(Locked: true on ruleset-authoring module): %v", err)
	}
	if _, err := Lint(ctx, LintOptions{
		WorkingDir:    authorDir,
		Cache:         cache,
		Client:        client,
		ClientOptions: clientOpts,
		Locked:        true,
	}); err != nil {
		t.Fatalf("Lint(Locked: true on ruleset-authoring module): %v", err)
	}

	emptyLockBytes, _ := config.FormatLock(&config.LockFile{Version: 1})
	if err := os.WriteFile(filepath.Join(authorDir, "pb.lock"), emptyLockBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint(ctx, LintOptions{
		WorkingDir:    authorDir,
		Cache:         cache,
		Client:        client,
		ClientOptions: clientOpts,
		Locked:        true,
	}); !errors.Is(err, fetch.ErrLockedDrift) {
		t.Fatalf("expected fetch.ErrLockedDrift when owned *.rules.yaml import is unpinned in pb.lock, got %v", err)
	}

	unwritableWorld := *world
	unwritableWorld.LockPath = filepath.Join(authorDir, "nonexistent-dir", "pb.lock")
	if _, _, err := LoadRulesets(ctx, RulesetLoadOptions{
		World:      &unwritableWorld,
		Cache:      cache,
		Client:     client,
		UpdateLock: true,
	}, []config.RulesetImport{{Path: extModPath, Version: "v1.0.0", Alias: "rooted"}}); err == nil {
		t.Fatal("expected LoadRulesets(UpdateLock: true) to propagate lockfile write error")
	}
}

// Witnesses: REQ-rule-selection-and-inputs, REQ-rule-params-and-fixes, REQ-cfg-work-schema
func TestWorkspaceDotMemberScopingMultiUnitFixAndOverlayFixGuard(t *testing.T) {
	ctx := context.Background()

	wsDir := t.TempDir()
	rulesRoot := filepath.Join(wsDir, "rules-root")
	rulesSub := filepath.Join(wsDir, "rules-sub")
	subDir := filepath.Join(wsDir, "sub")
	for _, d := range []string{rulesRoot, rulesSub, subDir, filepath.Join(wsDir, "rootpkg"), filepath.Join(subDir, "subpkg")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Root member requires suffix `Root`; `sub` member requires suffix `Sub`, both with `--fix`!
	if err := os.WriteFile(filepath.Join(rulesRoot, "root.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: NEED_ROOT
    kind: lint
    target: message
    severity: error
    cel: 'message.name.endsWith("Root")'
    message: must end with Root
    fix:
      replacement_cel: 'message.name + "Root"'
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesSub, "sub.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: NEED_SUB
    kind: lint
    target: message
    severity: error
    cel: 'message.name.endsWith("Sub")'
    message: must end with Sub
    fix:
      replacement_cel: 'message.name + "Sub"'
`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wsDir, "pb.work"), []byte("use:\n  - .\n  - sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "pb.yaml"), []byte(`module: example.com/ws/root
root: rootpkg
rulesets:
  r: ./rules-root
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "pb.yaml"), []byte(`module: example.com/ws/sub
rulesets:
  s: ../rules-sub
`), 0o644); err != nil {
		t.Fatal(err)
	}

	rootProtoPath := filepath.Join(wsDir, "rootpkg", "item.proto")
	subProtoPath := filepath.Join(subDir, "subpkg", "item.proto")
	if err := os.WriteFile(rootProtoPath, []byte("syntax = \"proto3\";\npackage rootpkg.v1;\nmessage Order {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subProtoPath, []byte("syntax = \"proto3\";\npackage subpkg.v1;\nmessage Payment {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. `Overlay` + `Fix: true` must fail closed with `ErrConfig`.
	if _, err := Lint(ctx, LintOptions{
		WorkingDir: wsDir,
		Fix:        true,
		Overlay:    schema.NewOverlay(),
	}); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected ErrConfig when combining Fix and Overlay, got %v", err)
	}

	// 2. Without Fix, `use: [".", "./sub"]` must emit exactly 2 findings (1 from `.`, 1 from `./sub`) —
	// never double-checking `sub/subpkg/item.proto` under `.`'s `NEED_ROOT` rule!
	preRep, err := Lint(ctx, LintOptions{WorkingDir: wsDir})
	if err != nil {
		t.Fatalf("Lint(wsDir): %v", err)
	}
	if len(preRep.Findings) != 2 {
		t.Fatalf("expected exactly 2 findings across `.` and `./sub`, got %d: %v", len(preRep.Findings), preRep.Findings)
	}
	dotTargetRep, err := Lint(ctx, LintOptions{WorkingDir: wsDir, Targets: []string{"."}})
	if err != nil {
		t.Fatalf("Lint(wsDir, Targets: ['.']): %v", err)
	}
	if len(dotTargetRep.Findings) != 2 {
		t.Fatalf("expected explicit '.' target to cover both '.' and 'sub' (2 findings), got %d: %v", len(dotTargetRep.Findings), dotTargetRep.Findings)
	}

	// 3. With `Fix: true`, both members apply fixes cleanly without clobbering and post-fix re-evaluation reports 0 findings!
	fixRep, err := Lint(ctx, LintOptions{WorkingDir: wsDir, Fix: true})
	if err != nil {
		t.Fatalf("Lint(wsDir, Fix: true): %v", err)
	}
	if len(fixRep.Findings) != 0 || len(fixRep.ModifiedHost) != 2 {
		t.Fatalf("expected 0 post-fix findings and 2 modified files, got findings=%v modified=%v", fixRep.Findings, fixRep.ModifiedHost)
	}
	gotRoot, _ := os.ReadFile(rootProtoPath)
	gotSub, _ := os.ReadFile(subProtoPath)
	if !strings.Contains(string(gotRoot), "message OrderRoot {}") || !strings.Contains(string(gotSub), "message PaymentSub {}") {
		t.Fatalf("unexpected fixed contents:\nroot=%s\nsub=%s", string(gotRoot), string(gotSub))
	}

	// 4. When root `.` is a module-less consumer `pb.yaml` (`root: .`, so `incDir == modDir == wsDir`)
	// with `lint.inputs: [{path: ./rootpkg}]` (containing `UnfixedOrder`) and member `"sub"` sets `root: subpkg`,
	// targeting member directory `"sub"` directly must evaluate ONLY `"sub"` (0 findings, never routing `"sub"` to `.`)!
	if err := os.WriteFile(filepath.Join(wsDir, "pb.yaml"), []byte(`rulesets:
  r: ./rules-root
lint:
  inputs:
    - path: rootpkg
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "pb.yaml"), []byte(`module: example.com/ws/sub
root: subpkg
rulesets:
  s: ../rules-sub
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootProtoPath, []byte("syntax = \"proto3\";\npackage rootpkg.v1;\nmessage UnfixedOrder {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subOnlyRep, err := Lint(ctx, LintOptions{
		WorkingDir: wsDir,
		Targets:    []string{"sub"},
	})
	if err != nil {
		t.Fatalf("Lint(wsDir, Targets: ['sub']): %v", err)
	}
	if len(subOnlyRep.Findings) != 0 {
		t.Fatalf("expected 0 findings when targeting fixed member 'sub' directly, got %v", subOnlyRep.Findings)
	}
}

// Witnesses: REQ-rule-breaking-alignment, REQ-mod-replacements, REQ-mod-private-transport
func TestBaselineTransitiveReplaceRemoteShortSHAUncommittedRootAndTargetNarrowing(t *testing.T) {
	ctx := context.Background()

	// 1. Form 2 (`<module>@<version>`) honors active `replace` directives on transitive dependencies.
	localTransDepDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localTransDepDir, "pb.yaml"), []byte("module: example.com/common/types\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localTransDepDir, "common.proto"), []byte("syntax = \"proto3\";\npackage common.v1;\nmessage Base { string id = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	apiProto := []byte("syntax = \"proto3\";\npackage service.v1;\nimport \"common.proto\";\nmessage Req { common.v1.Base base = 1; }\n")
	// Proxy serves ONLY `example.com/service/api@v1.0.0` (NOT `example.com/common/types@v1.0.0`, which MUST resolve via local `replace`!).
	srv := pbtest.NewProxyServer(t, pbtest.ModuleSpec{
		Path:    "example.com/service/api",
		Version: "v1.0.0",
		Deps:    map[string]string{"example.com/common/types": "v1.0.0"},
		Files: map[string]string{
			"service.proto": string(apiProto),
		},
	})

	cache, err := fetch.NewCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clientOpts := srv.ClientOptions(t)
	clientOpts.Cache = cache
	client, err := fetch.NewClient(*clientOpts)
	if err != nil {
		t.Fatal(err)
	}

	consumerDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(consumerDir, "pb.yaml"), fmt.Appendf(nil, `module: example.com/service/api
trust:
  posture: allow-unsigned
deps:
  example.com/common/types: v1.0.0
replace:
  example.com/common/types: %s
`, filepath.ToSlash(localTransDepDir)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consumerDir, "service.proto"), apiProto, 0o644); err != nil {
		t.Fatal(err)
	}
	emptyEnv := func(string) string { return "" }
	consWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    consumerDir,
		Cache:         cache,
		Client:        client,
		ClientOptions: clientOpts,
		Getenv:        emptyEnv,
	})
	if err != nil {
		t.Fatalf("LoadWorld(consumerDir): %v", err)
	}
	modBasePop, err := MaterializeBaseline(ctx, BaselineOptions{
		Against:       "example.com/service/api@v1.0.0",
		BaseDir:       consumerDir,
		World:         consWorld,
		Cache:         cache,
		Client:        client,
		ClientOptions: clientOpts,
		Getenv:        emptyEnv,
	})
	if err != nil {
		t.Fatalf("MaterializeBaseline(module@version with transitive replace): %v", err)
	}
	if !slices.Equal(modBasePop.CheckedPaths, []string{"service.proto"}) {
		t.Fatalf("expected CheckedPaths=[service.proto], got %v", modBasePop.CheckedPaths)
	}

	// 2. Git repo testing:
	//    - Form 4 (`.git#<short-non-tip-sha>`) resolving non-tip short commit SHA!
	//    - Form 5 (`HEAD`) with uncommitted `pb.yaml` (`root: proto`) against pre-manifest commit!
	//    - Narrowed single-file CLI `Targets` NOT emitting false `FILE_NO_DELETE [base]` on sibling files,
	//      while directory CLI `Targets` DOES emit `FILE_NO_DELETE [base]` on genuinely deleted files!
	gitRepoDir := t.TempDir()
	initRepo, err := git.Init(ctx, gitRepoDir, git.DefaultInitOptions())
	if err != nil {
		t.Fatalf("git.Init: %v", err)
	}
	_ = gitdir.Close(initRepo)

	// Commit 1 (non-tip): pre-manifest commit with `proto/acme/v1/keep.proto` (`id = 1`) and `proto/acme/v1/other.proto`.
	c1ID := commitTreeHelper(t, ctx, gitRepoDir, nil, "main", "", 1_700_000_000, map[string]string{
		"proto/acme/v1/keep.proto":  "syntax = \"proto3\";\npackage acme.v1;\nmessage Keep { string id = 1; }\n",
		"proto/acme/v1/other.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Other { int32 x = 1; }\n",
	})
	// Commit 2 (`HEAD` / `refs/heads/main`): adds `proto/acme/v1/gone.proto` (still pre-manifest — no `pb.yaml` in Git yet!).
	c2ID := commitTreeHelper(t, ctx, gitRepoDir, []object.ID{c1ID}, "main", "", 1_700_000_100, map[string]string{
		"proto/acme/v1/keep.proto":  "syntax = \"proto3\";\npackage acme.v1;\nmessage Keep { string id = 1; }\n",
		"proto/acme/v1/other.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Other { int32 x = 1; }\n",
		"proto/acme/v1/gone.proto":  "syntax = \"proto3\";\npackage acme.v1;\nmessage Gone { bool ok = 1; }\n",
	})
	_ = c2ID

	// Form 4 short SHA of non-tip `c1ID`:
	shortC1 := c1ID.String()[:8]
	fileRepoURL := "file://" + filepath.ToSlash(gitRepoDir) + "/.git#" + shortC1
	gitTestCache := cache
	shortPop, err := MaterializeBaseline(ctx, BaselineOptions{
		Against: fileRepoURL + ",subdir=proto",
		BaseDir: gitRepoDir,
		Cache:   gitTestCache,
		Getenv:  emptyEnv,
	})
	if err != nil {
		t.Fatalf("MaterializeBaseline(.git#<short-non-tip-sha>): %v", err)
	}
	if !slices.Equal(shortPop.CheckedPaths, []string{"acme/v1/keep.proto", "acme/v1/other.proto"}) {
		t.Fatalf("unexpected CheckedPaths from short SHA baseline: %v", shortPop.CheckedPaths)
	}

	// Working tree now adds uncommitted `pb.yaml` (`root: proto` + `buf-rules` `FILE_NO_DELETE`),
	// keeps `keep.proto` and `other.proto`, and deletes `gone.proto`!
	bufRulesDir := filepath.ToSlash(filepath.Join(mustTestdataDir(t), "buf"))
	pbRulesDir := filepath.ToSlash(filepath.Join(mustTestdataDir(t), "pb-rules"))
	if err := os.MkdirAll(filepath.Join(gitRepoDir, "proto", "acme", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitRepoDir, "pb.yaml"), fmt.Appendf(nil, `module: example.com/acme/api
root: proto
replace:
  github.com/greatliontech/pb-rules: %s
rulesets:
  buf: %s
breaking:
  against: HEAD
  enable:
    - buf:FILE_NO_DELETE
`, pbRulesDir, bufRulesDir), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitRepoDir, "proto", "acme", "v1", "keep.proto"), []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage Keep { string id = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitRepoDir, "proto", "acme", "v1", "other.proto"), []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage Other { int32 x = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Single-file target `proto/acme/v1/keep.proto`: neither untouched `other.proto` nor out-of-target `gone.proto`
	// may trigger a false `FILE_NO_DELETE [base]`!
	narrowRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir: gitRepoDir,
		Targets:    []string{filepath.Join(gitRepoDir, "proto", "acme", "v1", "keep.proto")},
		Cache:      gitTestCache,
		Getenv:     emptyEnv,
	})
	if err != nil {
		t.Fatalf("Breaking(single-file target): %v", err)
	}
	if len(narrowRep.Findings) != 0 {
		t.Fatalf("expected 0 findings on single-file target keep.proto, got %v", narrowRep.Findings)
	}

	// Directory target `proto/acme/v1`: genuinely deleted `acme/v1/gone.proto` MUST trigger `FILE_NO_DELETE [base]`,
	// while surviving `keep.proto` and `other.proto` align 1:1 despite `HEAD` predating `pb.yaml` (`root: proto`)!
	dirRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir: gitRepoDir,
		Targets:    []string{filepath.Join(gitRepoDir, "proto", "acme", "v1")},
		Cache:      gitTestCache,
		Getenv:     emptyEnv,
	})
	if err != nil {
		t.Fatalf("Breaking(dir target): %v", err)
	}
	if len(dirRep.Findings) != 1 || dirRep.Findings[0].Path != "acme/v1/gone.proto" || !dirRep.Findings[0].Base {
		t.Fatalf("expected 1 [base] FILE_NO_DELETE finding on acme/v1/gone.proto, got %v", dirRep.Findings)
	}

	// 3. Multi-module `pb.work` (`use: [".", "sub"]`) breaking checks:
	//    - Moving `moved.proto` out of `.` (`rootpkg`) into `sub` MUST still report `FILE_NO_DELETE [base]` on `.`!
	//    - Directory CLI `Targets` (`sub/subpkg`) where ALL `.proto` files inside `sub/subpkg` were deleted
	//      MUST still evaluate `sub` and report `FILE_NO_DELETE [base]`!
	//    - Historical `use: [".", "sub"]` baseline must NOT leak `sub`'s files into `.`'s baseline!
	wsGitDir := t.TempDir()
	wsInitRepo, err := git.Init(ctx, wsGitDir, git.DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(wsInitRepo)

	wsRootManifest := fmt.Sprintf(`module: example.com/ws/root
root: rootpkg
replace:
  github.com/greatliontech/pb-rules: %s
rulesets:
  buf: %s
breaking:
  against: HEAD
  enable:
    - buf:FILE_NO_DELETE
`, pbRulesDir, bufRulesDir)
	wsSubManifest := fmt.Sprintf(`module: example.com/ws/sub
root: subpkg
replace:
  github.com/greatliontech/pb-rules: %s
rulesets:
  buf: %s
breaking:
  against: HEAD
  enable:
    - buf:FILE_NO_DELETE
`, pbRulesDir, bufRulesDir)

	_ = commitTreeHelper(t, ctx, wsGitDir, nil, "main", "", 1_700_001_000, map[string]string{
		"pb.work":                 "use:\n  - .\n  - sub\n",
		"pb.yaml":                 wsRootManifest,
		"rootpkg/a/keep.proto":    "syntax = \"proto3\";\npackage a.v1;\nmessage Keep {}\n",
		"rootpkg/m/moved.proto":   "syntax = \"proto3\";\npackage m.v1;\nmessage Moved {}\n",
		"sub/pb.yaml":             wsSubManifest,
		"sub/subpkg/b/only.proto": "syntax = \"proto3\";\npackage b.v1;\nmessage Only {}\n",
	})

	// Materialize working tree: `moved.proto` moved out of `rootpkg` into `sub/subpkg`, AND `b/only.proto`
	// kept in Round A (`sub/subpkg/m/moved.proto` + `sub/subpkg/b/only.proto`).
	for _, d := range []string{
		filepath.Join(wsGitDir, "rootpkg", "a"),
		filepath.Join(wsGitDir, "sub", "subpkg", "b"),
		filepath.Join(wsGitDir, "sub", "subpkg", "m"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsGitDir, "pb.work"), []byte("use:\n  - .\n  - sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsGitDir, "pb.yaml"), []byte(wsRootManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsGitDir, "rootpkg", "a", "keep.proto"), []byte("syntax = \"proto3\";\npackage a.v1;\nmessage Keep {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsGitDir, "sub", "pb.yaml"), []byte(wsSubManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsGitDir, "sub", "subpkg", "b", "only.proto"), []byte("syntax = \"proto3\";\npackage b.v1;\nmessage Only {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsGitDir, "sub", "subpkg", "m", "moved.proto"), []byte("syntax = \"proto3\";\npackage m.v1;\nmessage Moved {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wsMoveRep, err := Breaking(ctx, BreakingOptions{WorkingDir: wsGitDir, Cache: gitTestCache, Getenv: emptyEnv})
	if err != nil {
		t.Fatalf("Breaking(wsGitDir cross-member move): %v", err)
	}
	if len(wsMoveRep.Findings) != 1 || wsMoveRep.Findings[0].Path != "m/moved.proto" || !wsMoveRep.Findings[0].Base {
		t.Fatalf("expected exactly 1 [base] FILE_NO_DELETE finding on m/moved.proto (and zero leaked b/only.proto), got %v", wsMoveRep.Findings)
	}

	// Now delete ALL `.proto` files inside `sub/subpkg/b` (leaving the directory `sub/subpkg/b` empty)
	// and run `Breaking` targeting directory `sub/subpkg/b`!
	if err := os.Remove(filepath.Join(wsGitDir, "sub", "subpkg", "b", "only.proto")); err != nil {
		t.Fatal(err)
	}
	wsEmptyDirRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir: wsGitDir,
		Targets:    []string{filepath.Join(wsGitDir, "sub", "subpkg", "b")},
		Cache:      gitTestCache,
		Getenv:     emptyEnv,
	})
	if err != nil {
		t.Fatalf("Breaking(empty deleted member dir target): %v", err)
	}
	if len(wsEmptyDirRep.Findings) != 1 || wsEmptyDirRep.Findings[0].Path != "b/only.proto" || !wsEmptyDirRep.Findings[0].Base {
		t.Fatalf("expected [base] FILE_NO_DELETE on b/only.proto for empty dir target, got %v", wsEmptyDirRep.Findings)
	}

	// Targeting member directory `"sub"` directly (in a `use: [".", "sub"]` workspace where `sub` sets
	// `root: subpkg`) must route to member `"sub"`, reporting `[base] FILE_NO_DELETE` on `b/only.proto`
	// rather than binding `"sub"` solely to root `"."` and evaluating 0 files!
	wsMemberDirRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir: wsGitDir,
		Targets:    []string{"sub"},
		Cache:      gitTestCache,
		Getenv:     emptyEnv,
	})
	if err != nil {
		t.Fatalf("Breaking(member dir target 'sub'): %v", err)
	}
	if len(wsMemberDirRep.Findings) != 1 || wsMemberDirRep.Findings[0].Path != "b/only.proto" || !wsMemberDirRep.Findings[0].Base {
		t.Fatalf("expected [base] FILE_NO_DELETE on b/only.proto for member dir target 'sub', got %v", wsMemberDirRep.Findings)
	}
}

// Witnesses: REQ-rule-suppressions
func TestSuppressionBlockAmbiguityBareTagAndMultiFilePackageIgnore(t *testing.T) {
	ctx := context.Background()

	rsAlpha, err := BuildRulesetFromFiles("a", "alpha", map[string][]byte{"a.rules.yaml": []byte(`celEnv: 1
rules:
  - id: DUP
    kind: lint
    target: message
    severity: error
    tags: [SHARED_TAG, UNIQUE_ALPHA_TAG]
    cel: "false"
    message: alpha dup
  - id: PKG_RULE
    kind: lint
    target: package
    severity: error
    cel: "false"
    message: package issue
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rsBeta, err := BuildRulesetFromFiles("b", "beta", map[string][]byte{"b.rules.yaml": []byte(`celEnv: 1
rules:
  - id: DUP
    kind: lint
    target: message
    severity: error
    tags: [SHARED_TAG]
    cel: "true"
    message: beta dup
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	imported := []*ImportedRuleset{
		{Alias: "alpha", Ruleset: rsAlpha},
		{Alias: "beta", Ruleset: rsBeta},
	}
	sel, err := SelectRules(KindLint, imported, SelectionConfig{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Contiguous comment block with ambiguous `// pb:ignore DUP` ABOVE matching `// pb:ignore alpha:DUP`
	// must NOT short-circuit — it must fail closed with `ErrSuppression`!
	srcBlock := `syntax = "proto3";
package acme.v1;

// pb:ignore DUP
// pb:ignore alpha:DUP
message Item {}
`
	linked1, err := compileProtoByteMap(ctx, map[string][]byte{"acme/v1/a.proto": []byte(srcBlock)}, []string{"acme/v1/a.proto"})
	if err != nil {
		t.Fatal(err)
	}
	env1, _ := NewEnv(NewSet(linked1), nil)
	_, err = EvaluateLint(env1, []string{"acme/v1/a.proto"}, func(string) ([]byte, error) { return []byte(srcBlock), nil }, imported, sel, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"acme/v1/a.proto"}, Rules: []string{"alpha:PKG_RULE"}}},
	})
	if !errors.Is(err, ErrSuppression) {
		t.Fatalf("expected ErrSuppression on sibling ambiguous `pb:ignore DUP`, got %v", err)
	}

	// 2. Ambiguous bare tag `// pb:ignore SHARED_TAG` fails closed with `ErrSuppression`, while unambiguous
	// bare tag `// pb:ignore UNIQUE_ALPHA_TAG` suppresses `alpha:DUP`!
	srcSharedTag := "syntax = \"proto3\";\npackage acme.v1;\n// pb:ignore SHARED_TAG\nmessage Item {}\n"
	linkedShared, err := compileProtoByteMap(ctx, map[string][]byte{"acme/v1/a.proto": []byte(srcSharedTag)}, []string{"acme/v1/a.proto"})
	if err != nil {
		t.Fatal(err)
	}
	envShared, _ := NewEnv(NewSet(linkedShared), nil)
	_, err = EvaluateLint(envShared, []string{"acme/v1/a.proto"}, func(string) ([]byte, error) { return []byte(srcSharedTag), nil }, imported, sel, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"acme/v1/a.proto"}, Rules: []string{"alpha:PKG_RULE"}}},
	})
	if !errors.Is(err, ErrSuppression) {
		t.Fatalf("expected ErrSuppression on ambiguous bare tag SHARED_TAG, got %v", err)
	}

	srcUniqueTag := "syntax = \"proto3\";\npackage acme.v1;\n// pb:ignore UNIQUE_ALPHA_TAG\nmessage Item {}\n"
	linkedUnique, err := compileProtoByteMap(ctx, map[string][]byte{"acme/v1/a.proto": []byte(srcUniqueTag)}, []string{"acme/v1/a.proto"})
	if err != nil {
		t.Fatal(err)
	}
	envUnique, _ := NewEnv(NewSet(linkedUnique), nil)
	repUnique, err := EvaluateLint(envUnique, []string{"acme/v1/a.proto"}, func(string) ([]byte, error) { return []byte(srcUniqueTag), nil }, imported, sel, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"acme/v1/a.proto"}, Rules: []string{"alpha:PKG_RULE"}}},
	})
	if err != nil || len(repUnique.Findings) != 0 {
		t.Fatalf("expected unambiguous bare tag UNIQUE_ALPHA_TAG to suppress finding, err=%v findings=%v", err, repUnique.Findings)
	}

	// 3. Multi-file `TargetPackage` (`[acme/v1/a.proto, acme/v1/b.proto]`): ignoring ONLY `acme/v1/a.proto`
	// must NOT suppress the package rule for `acme/v1/b.proto` (and reports `Path == "acme/v1/b.proto"`),
	// whereas ignoring `acme/v1/` (both files) suppresses it!
	multiFiles := map[string][]byte{
		"acme/v1/a.proto": []byte("syntax = \"proto3\";\npackage acme.v1;\n"),
		"acme/v1/b.proto": []byte("syntax = \"proto3\";\npackage acme.v1;\n"),
	}
	linkedMulti, err := compileProtoByteMap(ctx, multiFiles, []string{"acme/v1/a.proto", "acme/v1/b.proto"})
	if err != nil {
		t.Fatal(err)
	}
	envMulti, _ := NewEnv(NewSet(linkedMulti), nil)
	pkgSel, _ := SelectRules(KindLint, imported, SelectionConfig{Enable: []string{"alpha:PKG_RULE"}, HasEnable: true})

	partialRep, err := EvaluateLint(envMulti, []string{"acme/v1/a.proto", "acme/v1/b.proto"}, nil, imported, pkgSel, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"acme/v1/a.proto"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(partialRep.Findings) != 1 || partialRep.Findings[0].Path != "acme/v1/b.proto" {
		t.Fatalf("expected unsuppressed package finding on acme/v1/b.proto, got %v", partialRep.Findings)
	}

	fullRep, err := EvaluateLint(envMulti, []string{"acme/v1/a.proto", "acme/v1/b.proto"}, nil, imported, pkgSel, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"acme/v1/"}}},
	})
	if err != nil || len(fullRep.Findings) != 0 {
		t.Fatalf("expected 0 findings when all package files are ignored, err=%v findings=%v", err, fullRep.Findings)
	}
}

// Witnesses: REQ-rule-test-runner
func TestPbTestExternalRulesDirMapParamsWantFixedAndEmptyPairedRules(t *testing.T) {
	ctx := context.Background()

	// 1. Project with `root: proto` and local rules/tests in `./rules` + flat `map(string, string)` `params` override
	// + paired `<stem>.rules.yaml` with zero `lint` rules!
	projDir := t.TempDir()
	for _, sub := range []string{"proto/acme/v1", "rules"} {
		if err := os.MkdirAll(filepath.Join(projDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte(`module: example.com/acme/api
root: proto
rulesets:
  local: ./rules
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "proto", "acme", "v1", "item.proto"), []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage Item {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(projDir, "rules", "labels.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: CHECK_MAP_PARAM
    kind: lint
    target: message
    severity: error
    params:
      - name: labels
        type: map(string, string)
        default: {}
    cel: '!("req" in params.labels) || message.name.endsWith(params.labels["req"])'
    message: bad suffix
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "rules", "labels.test.yaml"), []byte(`cases:
  - name: flat_map_param_override
    params:
      labels:
        req: Prod
    files:
      acme/v1/m.proto: |
        syntax = "proto3";
        package acme.v1;
        message OrderProd {}
        message OrderDev {}
    want:
      - rule: CHECK_MAP_PARAM
        path: acme/v1/m.proto
        line: 4
        message: bad suffix
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Paired `brkonly.rules.yaml` has ONLY a `breaking` rule (zero `lint` rules), so `brkonly_test.proto`
	// must run 0 lint rules rather than enabling sibling `CHECK_MAP_PARAM`!
	if err := os.WriteFile(filepath.Join(projDir, "rules", "brkonly.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: NO_MSG_DELETE
    kind: breaking
    target: message
    severity: error
    cel: 'new != null'
    message: deleted
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "rules", "brkonly_test.proto"), []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage AnyName {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sum1, err := RunTests(ctx, TestOptions{WorkingDir: projDir})
	if err != nil || sum1.Passed != 2 {
		t.Fatalf("RunTests(projDir with root: proto + ./rules): sum=%+v err=%v", sum1, err)
	}
	sum2, err := RunTests(ctx, TestOptions{WorkingDir: projDir, Targets: []string{"./rules"}})
	if err != nil || sum2.Passed != 2 {
		t.Fatalf("RunTests(Targets: [./rules]): sum=%+v err=%v", sum2, err)
	}

	// 2. `want_fixed` must reject unknown file keys and fail on unexpected `--fix` edits omitted from `want_fixed`.
	for _, neg := range []struct {
		name      string
		suiteYAML string
	}{
		{
			name: "unknown_want_fixed_key",
			suiteYAML: `cases:
  - name: unknown_key
    files:
      a.proto: |
        syntax = "proto3";
        message Bad {}
    want:
      - rule: FIX_ME
        path: a.proto
        line: 2
        message: fix
    want_fixed:
      typo.proto: |
        syntax = "proto3";
        message BadFixed {}
`,
		},
		{
			name: "extra_modified_file_omitted_from_want_fixed",
			suiteYAML: `cases:
  - name: extra_modified
    files:
      a.proto: |
        syntax = "proto3";
        message BadA {}
      b.proto: |
        syntax = "proto3";
        message BadB {}
    want:
      - rule: FIX_ME
        path: a.proto
        line: 2
        message: fix
      - rule: FIX_ME
        path: b.proto
        line: 2
        message: fix
    want_fixed:
      a.proto: |
        syntax = "proto3";
        message BadAFixed {}
`,
		},
	} {
		t.Run(neg.name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "fix.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: FIX_ME
    kind: lint
    target: message
    severity: error
    cel: 'message.name.endsWith("Fixed")'
    message: fix
    fix:
      replacement_cel: 'message.name + "Fixed"'
`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "fix.test.yaml"), []byte(neg.suiteYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := RunTests(ctx, TestOptions{WorkingDir: d}); !errors.Is(err, ErrTestFailure) {
				t.Fatalf("expected ErrTestFailure for %s, got %v", neg.name, err)
			}
		})
	}
}

// Witnesses: REQ-rule-params-and-fixes
func TestBufRulesParameterizedOptionsEndToEnd(t *testing.T) {
	ctx := context.Background()
	bufCorpusDir := filepath.Join(mustTestdataDir(t), "buf")
	pbCorpusDir := filepath.Join(mustTestdataDir(t), "pb-rules")

	projDir := t.TempDir()
	oldDir := t.TempDir()
	pbYAML := `module: github.com/acme/paramcheck
replace:
  github.com/greatliontech/pb-rules: ` + filepath.ToSlash(pbCorpusDir) + `
rulesets:
  buf: ` + filepath.ToSlash(bufCorpusDir) + `
lint:
  enable:
    - buf:STANDARD
  exclude:
    - buf:PACKAGE_DIRECTORY_MATCH
  params:
    buf:ENUM_ZERO_VALUE_SUFFIX:
      suffix: _UNKNOWN
    buf:SERVICE_SUFFIX:
      suffix: Gateway
    buf:RPC_REQUEST_STANDARD_NAME:
      allow_empty: true
    buf:RPC_RESPONSE_STANDARD_NAME:
      allow_empty: true
    buf:RPC_REQUEST_RESPONSE_UNIQUE:
      allow_same: true
      allow_empty_requests: true
      allow_empty_responses: true
breaking:
  enable:
    - buf:FILE
    - buf:PACKAGE
  params:
    buf:FILE:
      ignore_unstable_packages: true
    buf:PACKAGE:
      ignore_unstable_packages: true
`
	if err := os.WriteFile(filepath.Join(projDir, "pb.yaml"), []byte(pbYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	newProto := `syntax = "proto3";
package acme.v1;

import "google/protobuf/empty.proto";

enum Kind {
  KIND_UNKNOWN = 0;
  KIND_A = 1;
}

service BillingGateway {
  rpc Flush(google.protobuf.Empty) returns (google.protobuf.Empty);
  rpc Reset(google.protobuf.Empty) returns (google.protobuf.Empty);
}
`
	for dir, files := range map[string]map[string]string{
		projDir: {
			"acme/v1/billing.proto": newProto,
		},
		oldDir: {
			"acme/v1/billing.proto":       newProto,
			"acme/v1alpha1/deleted.proto": "syntax = \"proto3\";\npackage acme.v1alpha1;\nmessage Gone {}\n",
			"acme/v2beta2/deleted.proto":  "syntax = \"proto3\";\npackage acme.v2beta2;\nmessage BetaGone {}\n",
		},
	} {
		for rel, content := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	lintRep, err := Lint(ctx, LintOptions{WorkingDir: projDir})
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	if len(lintRep.Findings) != 0 {
		t.Fatalf("expected 0 lint findings with custom buf-rules params, got %v", lintRep.Findings)
	}

	// Deleting entire `acme.v1alpha1` and `acme.v2beta2` unstable files & packages MUST produce 0 findings
	// under `ignore_unstable_packages: true` (covering both `FILE_NO_DELETE` and `PACKAGE_NO_DELETE`)!
	brkRep, err := Breaking(ctx, BreakingOptions{WorkingDir: projDir, Against: oldDir})
	if err != nil {
		t.Fatalf("Breaking: %v", err)
	}
	if len(brkRep.Findings) != 0 {
		t.Fatalf("expected 0 breaking findings for deleted unstable packages/files, got %v", brkRep.Findings)
	}

	// Conversely, changing a STABLE `old` file (`package acme.v1;`) into an UNSTABLE `new` package
	// (`package acme.v1beta1;`) MUST NOT be suppressed by `ignore_unstable_packages: true`!
	downgradedProto := strings.Replace(newProto, "package acme.v1;", "package acme.v1beta1;", 1)
	if err := os.WriteFile(filepath.Join(projDir, "acme", "v1", "billing.proto"), []byte(downgradedProto), 0o644); err != nil {
		t.Fatal(err)
	}
	brkDowngrade, err := Breaking(ctx, BreakingOptions{WorkingDir: projDir, Against: oldDir})
	if err != nil {
		t.Fatalf("Breaking(stable->unstable): %v", err)
	}
	var gotRules []string
	for _, f := range brkDowngrade.Findings {
		gotRules = append(gotRules, f.Rule)
	}
	if !slices.Contains(gotRules, "buf:FILE_SAME_PACKAGE") || !slices.Contains(gotRules, "buf:PACKAGE_NO_DELETE") {
		t.Fatalf("expected buf:FILE_SAME_PACKAGE and buf:PACKAGE_NO_DELETE when renaming stable package to unstable, got %v", brkDowngrade.Findings)
	}
}

func mustTestdataDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func TestRunTestsNoDuplicateForNestedLocalRulesetDir(t *testing.T) {
	dir := t.TempDir()
	rulesDir := filepath.Join(dir, "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte("module: github.com/acme/testdup\nrulesets:\n  local: ./rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "style.rules.yaml"), []byte("celEnv: 1\nrules:\n  - id: NO_FOO\n    kind: lint\n    target: message\n    severity: error\n    cel: message.name != \"Foo\"\n    message: message Foo is forbidden\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "style.test.yaml"), []byte("rules:\n  - NO_FOO\ncases:\n  - name: catches_foo\n    files:\n      a.proto: |\n        syntax = \"proto3\";\n        message Foo {}\n    want:\n      - rule: NO_FOO\n        path: a.proto\n        line: 2\n        message: message Foo is forbidden\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	summary, err := RunTests(context.Background(), TestOptions{WorkingDir: rulesDir})
	if err != nil {
		t.Fatalf("RunTests: %v", err)
	}
	if summary.Passed != 1 || summary.Failed != 0 || len(summary.Cases) != 1 {
		t.Fatalf("expected exactly 1 test case execution, got %+v", summary)
	}
}

func TestEmbeddedGoFeaturesBreakingAndDescriptorSetWKTAuthority(t *testing.T) {
	ctx := context.Background()
	oldDir := t.TempDir()
	newDir := t.TempDir()

	oldProto := `edition = "2023";
package acme.feat.v1;
import "google/protobuf/go_features.proto";
option features.(pb.go).api_level = API_OPEN;
message Item { string id = 1; }
`
	newProto := `edition = "2023";
package acme.feat.v1;
import "google/protobuf/go_features.proto";
option features.(pb.go).api_level = API_OPAQUE;
message Item { string id = 1; }
`
	if err := os.WriteFile(filepath.Join(oldDir, "item.proto"), []byte(oldProto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "item.proto"), []byte(newProto), 0o644); err != nil {
		t.Fatal(err)
	}

	oldW, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: oldDir, IncludeDirs: []string{oldDir}})
	if err != nil {
		t.Fatal(err)
	}
	newW, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: newDir, IncludeDirs: []string{newDir}})
	if err != nil {
		t.Fatal(err)
	}
	oldRes, err := oldW.Compile(ctx, "item.proto")
	if err != nil {
		t.Fatal(err)
	}
	newRes, err := newW.Compile(ctx, "item.proto")
	if err != nil {
		t.Fatal(err)
	}

	env, err := NewEnv(NewSetFromResult(newRes), NewSetFromResult(oldRes))
	if err != nil {
		t.Fatalf("NewEnv(new, old with go_features.proto): %v", err)
	}
	rs, err := BuildRulesetFromFiles("test:gofeat", "gf", map[string][]byte{"gf.rules.yaml": []byte(`celEnv: 1
rules:
  - id: NO_GO_API_LEVEL_CHANGE
    kind: breaking
    target: file
    severity: error
    cel: proto.getExt(features(new), pb.go).api_level == proto.getExt(features(old), pb.go).api_level
    message: pb.go api_level changed between old and new
`)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(pb.go breaking): %v", err)
	}
	imp := []*ImportedRuleset{{Alias: "gf", Ruleset: rs}}
	sel, _ := SelectRules(KindBreaking, imp, SelectionConfig{})
	rep, err := EvaluateBreaking(env, []string{"item.proto"}, []string{"item.proto"}, nil, nil, imp, sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateBreaking(pb.go): %v", err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Rule != "gf:NO_GO_API_LEVEL_CHANGE" {
		t.Fatalf("expected 1 gf:NO_GO_API_LEVEL_CHANGE finding, got %+v", rep.Findings)
	}

	// Verify Edition 2024 `import option` custom options are hydrated into per-file CEL resolvers!
	ed24Dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ed24Dir, "opt.proto"), []byte(`syntax = "proto2";
package acme.opt.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions {
  optional string audit_tag = 50044 [retention = RETENTION_SOURCE];
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ed24Dir, "order.proto"), []byte(`edition = "2024";
package acme.order.v1;
import option "opt.proto";
export message Order {
  option (acme.opt.v1.audit_tag) = "forbidden_tag";
  string id = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	ed24W, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: ed24Dir, IncludeDirs: []string{ed24Dir}})
	if err != nil {
		t.Fatal(err)
	}
	ed24Res, err := ed24W.Compile(ctx, "order.proto")
	if err != nil {
		t.Fatal(err)
	}
	ed24Env, err := NewEnv(NewSetFromResult(ed24Res), nil)
	if err != nil {
		t.Fatalf("NewEnv(Edition 2024 import option): %v", err)
	}
	ed24RS, err := BuildRulesetFromFiles("test:ed24", "ed", map[string][]byte{"ed.rules.yaml": []byte(`celEnv: 1
rules:
  - id: NO_FORBIDDEN_AUDIT_TAG
    kind: lint
    target: message
    severity: error
    cel: '!proto.hasExt(message.options, acme.opt.v1.audit_tag) || proto.getExt(message.options, acme.opt.v1.audit_tag) != "forbidden_tag"'
    message: forbidden audit_tag on message
`)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(ed24): %v", err)
	}
	ed24Imp := []*ImportedRuleset{{Alias: "ed", Ruleset: ed24RS}}
	ed24Sel, _ := SelectRules(KindLint, ed24Imp, SelectionConfig{})
	ed24Rep, err := EvaluateLint(ed24Env, []string{"order.proto"}, nil, ed24Imp, ed24Sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(ed24): %v", err)
	}
	if len(ed24Rep.Findings) != 1 || ed24Rep.Findings[0].Rule != "ed:NO_FORBIDDEN_AUDIT_TAG" {
		t.Fatalf("expected 1 ed:NO_FORBIDDEN_AUDIT_TAG finding via import option, got %+v", ed24Rep.Findings)
	}

	// Verify Edition 2026 (`export`/`local` symbol visibility, `import option`, `features()`, and mixed `.binpb` + `.proto` inputs)!
	ed26Linked, err := compileProtoByteMap(ctx, map[string][]byte{
		"acme/opt/v1/opt.proto": []byte(`edition = "2024";
package acme.opt.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions {
  string policy_id = 50045 [retention = RETENTION_SOURCE];
}
`),
		"acme/pay/v1/payment.proto": []byte(`edition = "2026";
package acme.pay.v1;
import option "acme/opt/v1/opt.proto";
local message InternalDetail {
  string secret = 1;
}
export message Payment {
  option (acme.opt.v1.policy_id) = "pci-dss";
  string id = 1;
}
`),
	}, []string{"acme/pay/v1/payment.proto"})
	if err != nil {
		t.Fatalf("compileProtoByteMap(Edition 2026): %v", err)
	}
	ed26Env, err := NewEnv(NewSet(ed26Linked), nil)
	if err != nil {
		t.Fatalf("NewEnv(Edition 2026): %v", err)
	}
	ed26RS, err := BuildRulesetFromFiles("test:ed26", "ed26", map[string][]byte{"ed26.rules.yaml": []byte(`celEnv: 1
rules:
  - id: ED2026_VISIBILITY_AND_OPT
    kind: lint
    target: message
    severity: error
    cel: |
      syntax(file) == "editions" &&
      features(message).message_encoding == google.protobuf.FeatureSet.MessageEncoding.LENGTH_PREFIXED &&
      (message.name != "Payment" || proto.getExt(message.options, acme.opt.v1.policy_id) == "pci-dss")
    message: Edition 2026 features and import option must resolve cleanly
`)}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(ed26): %v", err)
	}
	ed26Imp := []*ImportedRuleset{{Alias: "ed26", Ruleset: ed26RS}}
	ed26Sel, _ := SelectRules(KindLint, ed26Imp, SelectionConfig{})
	ed26Rep, err := EvaluateLint(ed26Env, []string{"acme/pay/v1/payment.proto"}, nil, ed26Imp, ed26Sel, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(ed26): %v", err)
	}
	if len(ed26Rep.Findings) != 0 {
		t.Fatalf("expected 0 findings on Edition 2026 schema, got %+v", ed26Rep.Findings)
	}
}

func TestMixedDescriptorAndSourceInputsSingleFilePathAndAggregateFixValidation(t *testing.T) {
	ctx := context.Background()

	// 1. `ComputeFixedFiles` rejects quick-fix replacements that corrupt an `{ ... }` aggregate option!
	origAggregateProto := []byte(`syntax = "proto3";
package acme.v1;
import "google/protobuf/descriptor.proto";
message Cfg { string name = 1; }
extend google.protobuf.MessageOptions { Cfg cfg = 50001; }
message Item {
  option (acme.v1.cfg) = { name: "ok" };
  string id = 1;
}
`)
	badStart := bytes.Index(origAggregateProto, []byte(`name: "ok"`))
	badEnd := badStart + len(`name: "ok"`)
	_, fixErr := ComputeFixedFiles(
		[]Finding{{
			Path: "acme/v1/item.proto",
			Fix: &TextEdit{
				Path:      "acme/v1/item.proto",
				StartByte: badStart,
				EndByte:   badEnd,
				NewText:   "name: =",
			},
		}},
		func(p string) ([]byte, error) {
			if p == "acme/v1/item.proto" {
				return origAggregateProto, nil
			}
			return nil, os.ErrNotExist
		},
	)
	if !errors.Is(fixErr, ErrEval) {
		t.Fatalf("expected ComputeFixedFiles to reject broken aggregate quick-fix with ErrEval, got %v", fixErr)
	}

	// 2. Mixed single-file `path` `.proto` + `descriptor_set` `.binpb` where `.binpb` imports `.proto`!
	tmp := t.TempDir()
	typesProto := `syntax = "proto3";
package common.v1;

message Money {
  string currency_code = 1;
}
`
	svcProto := `syntax = "proto3";
package api.v1;

import "common/v1/types.proto";

message ChargeRequest {
  common.v1.Money amount = 1;
}
`
	svcLinked, err := compileProtoByteMap(ctx, map[string][]byte{
		"common/v1/types.proto": []byte(typesProto),
		"api/v1/svc.proto":      []byte(svcProto),
	}, []string{"api/v1/svc.proto"})
	if err != nil {
		t.Fatalf("compileProtoByteMap(svc): %v", err)
	}
	svcFD, ok := svcLinked.FileByPath("api/v1/svc.proto")
	if !ok {
		t.Fatalf("missing api/v1/svc.proto descriptor")
	}
	// Build `svc.binpb` WITHOUT `--include_imports` (`common/v1/types.proto` omitted from `.binpb`).
	svcOnlyFDS := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{svcFD.ToSourceProto()},
	}
	svcBinpb, err := proto.Marshal(svcOnlyFDS)
	if err != nil {
		t.Fatalf("proto.Marshal(svcOnlyFDS): %v", err)
	}

	rulesYAML := `celEnv: 1
rules:
  - id: NO_CHARGE_REQUEST
    kind: lint
    target: message
    severity: error
    cel: message.name != "ChargeRequest"
    message: ChargeRequest is flagged
`
	if err := os.MkdirAll(filepath.Join(tmp, "common/v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "api/v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "common/v1/types.proto"), []byte(typesProto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "api/v1/svc.binpb"), svcBinpb, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "rules/check.rules.yaml"), []byte(rulesYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	pbYAML := `module: github.com/acme/mixed
rulesets:
  rs: ./rules
lint:
  inputs:
    - path: common/v1/types.proto
    - descriptor_set: api/v1/svc.binpb
`
	if err := os.WriteFile(filepath.Join(tmp, "pb.yaml"), []byte(pbYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := Lint(ctx, LintOptions{WorkingDir: tmp})
	if err != nil {
		t.Fatalf("Lint(mixed single-file path + .binpb importing .proto): %v", err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Path != "api/v1/svc.proto" {
		t.Fatalf("expected 1 finding on api/v1/svc.proto, got %+v", rep.Findings)
	}

	// 3. Conflicting schema between `.proto` and `.binpb` MUST fail closed with `ErrConfig`!
	staleTypesLinked, err := compileProtoByteMap(ctx, map[string][]byte{
		"common/v1/types.proto": []byte(`syntax = "proto3"; package common.v1; message Money { int64 units = 1; }`),
	}, []string{"common/v1/types.proto"})
	if err != nil {
		t.Fatalf("compileProtoByteMap(staleTypes): %v", err)
	}
	staleTypesFD, _ := staleTypesLinked.FileByPath("common/v1/types.proto")
	conflictFDS := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{staleTypesFD.ToSourceProto(), svcFD.ToSourceProto()},
	}
	conflictBinpb, err := proto.Marshal(conflictFDS)
	if err != nil {
		t.Fatalf("proto.Marshal(conflictFDS): %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "api/v1/svc.binpb"), conflictBinpb, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint(ctx, LintOptions{WorkingDir: tmp}); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected conflicting .proto vs .binpb schema to fail closed with ErrConfig, got %v", err)
	}
}

func TestScanProtoLinesBOMQuotesAndUTF8QuickFixSpans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. ScanProtoLines strips UTF-8 BOM and prevents an unterminated single-line string literal
	// from poisoning subsequent lines' `// pb:ignore` comments (`token.NewLexer` terminates quotes at `\n`).
	rawProto := []byte("\xEF\xBB\xBFsyntax = \"proto3\"; // pb:ignore SYNTAX_SPECIFIED\nstring broken = \"unterminated\nmessage bad_case {} // pb:ignore MESSAGE_PASCAL_CASE\n")
	lines := ScanProtoLines(rawProto)
	if len(lines) != 3 {
		t.Fatalf("ScanProtoLines len = %d, want 3", len(lines))
	}
	if lines[0].First != 3 {
		t.Fatalf("line 1 First = %d, want 3 (after 3-byte UTF-8 BOM)", lines[0].First)
	}
	if lines[0].Comment < 0 || string(rawProto[lines[0].Comment:lines[0].End]) != "// pb:ignore SYNTAX_SPECIFIED" {
		t.Fatalf("line 1 comment = %d, want // pb:ignore SYNTAX_SPECIFIED", lines[0].Comment)
	}
	if lines[2].Comment < 0 || string(rawProto[lines[2].Comment:lines[2].End]) != "// pb:ignore MESSAGE_PASCAL_CASE" {
		t.Fatalf("line 3 comment after unterminated quote = %d, want // pb:ignore MESSAGE_PASCAL_CASE", lines[2].Comment)
	}

	// 2. Multi-line/commented `package /* c */ bad.Pkg;` quick-fix (`TargetPackage`) and multi-byte UTF-8
	// before a declaration on the same line (`/* Δ€🚀 */ message bad_name {}`).
	dir := t.TempDir()
	rulesDir := filepath.Join(dir, "rules")
	if err := os.MkdirAll(filepath.Join(dir, "acme/v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ruleYAML := `celEnv: 1
rules:
  - id: PKG_LOWER
    kind: lint
    target: package
    severity: error
    cel: pkg == "acme.v1"
    message: package must be acme.v1
    fix:
      span: declaration
      replacement_cel: '"package acme.v1;"'
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: message.name == "GoodName"
    message: message must be GoodName
`
	if err := os.WriteFile(filepath.Join(rulesDir, "r.rules.yaml"), []byte(ruleYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	pbYAML := `module: github.com/acme/utf8fix
rulesets:
  r: ./rules
`
	if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte(pbYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	protoPath := filepath.Join(dir, "acme/v1/svc.proto")
	protoSrc := "syntax = \"proto3\";\npackage /* multi\nline */ bad.Pkg ;\n/* Δ€🚀 */ message bad_name {}\n"
	if err := os.WriteFile(protoPath, []byte(protoSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := Lint(ctx, LintOptions{WorkingDir: dir})
	if err != nil {
		t.Fatalf("Lint(UTF-8 + multi-line package): %v", err)
	}
	if len(rep.Findings) != 2 {
		t.Fatalf("expected 2 findings, got %+v", rep.Findings)
	}
	var pkgFix *TextEdit
	var msgFinding *Finding
	for i := range rep.Findings {
		f := &rep.Findings[i]
		if f.Rule == "r:PKG_LOWER" {
			pkgFix = f.Fix
		}
		if f.Rule == "r:MSG_PASCAL" {
			msgFinding = f
		}
	}
	if pkgFix == nil {
		t.Fatalf("expected Fix on r/PKG_LOWER finding, got %+v", rep.Findings)
	}
	patched := protoSrc[:pkgFix.StartByte] + pkgFix.NewText + protoSrc[pkgFix.EndByte:]
	wantPatched := "syntax = \"proto3\";\npackage acme.v1;\n/* Δ€🚀 */ message bad_name {}\n"
	if patched != wantPatched {
		t.Fatalf("patched package = %q, want %q", patched, wantPatched)
	}
	if msgFinding == nil {
		t.Fatalf("missing r/MSG_PASCAL finding in %+v", rep.Findings)
	}
	// `/* ` (3) + `Δ€🚀` (3 runes) + ` */ ` (4) = 10 runes before `message`, so 1-based Column == 11!
	if msgFinding.Line != 4 || msgFinding.Column != 11 {
		t.Fatalf("UTF-8 line message finding at (%d:%d), want (4:11)", msgFinding.Line, msgFinding.Column)
	}

	// 3. Bare replacement package name starting with `"package"` (e.g. `"packages.v1"`) MUST replace
	// only the package identifier span (`q.Node().Span()`), never stripping `package ` or `;`!
	barePkgRuleYAML := `celEnv: 1
rules:
  - id: PKG_PREFIX
    kind: lint
    target: package
    severity: error
    cel: pkg == "packages.v1"
    message: package must be packages.v1
    fix:
      replacement_cel: '"packages.v1"'
`
	if err := os.WriteFile(filepath.Join(rulesDir, "r.rules.yaml"), []byte(barePkgRuleYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(protoPath, []byte("syntax = \"proto3\";\npackage Packages.V1;\nmessage GoodName {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixRep, err := Lint(ctx, LintOptions{WorkingDir: dir, Fix: true})
	if err != nil {
		t.Fatalf("Lint(--fix with bare 'packages.v1' replacement): %v", err)
	}
	if len(fixRep.Findings) != 0 {
		t.Fatalf("expected 0 remaining findings after --fix, got %+v", fixRep.Findings)
	}
	afterBytes, err := os.ReadFile(protoPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != "syntax = \"proto3\";\npackage packages.v1;\nmessage GoodName {}\n" {
		t.Fatalf("unexpected fixed file:\n%s", string(afterBytes))
	}

	// 4. `fix.span: package` on `target: file` replaces only the package identifier span (not the entire file),
	// and `fix.span: declaration` on `target: message` replaces the full message declaration span.
	spanRuleYAML := `celEnv: 1
rules:
  - id: FILE_PKG_SPAN
    kind: lint
    target: file
    severity: error
    cel: file.package == "acme.v1"
    message: package must be acme.v1
    fix:
      span: package
      replacement_cel: '"acme.v1"'
  - id: MSG_DECL_SPAN
    kind: lint
    target: message
    severity: error
    cel: message.name == "GoodName"
    message: message must be GoodName
    fix:
      span: declaration
      replacement_cel: '"message GoodName {}"'
`
	if err := os.WriteFile(filepath.Join(rulesDir, "r.rules.yaml"), []byte(spanRuleYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(protoPath, []byte("syntax = \"proto3\";\npackage Acme.V1;\nmessage BadName { string keep = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	spanRep, err := Lint(ctx, LintOptions{WorkingDir: dir, Fix: true})
	if err != nil {
		t.Fatalf("Lint(--fix with explicit fix.span): %v", err)
	}
	if len(spanRep.Findings) != 0 {
		t.Fatalf("expected 0 remaining findings after explicit fix.span, got %+v", spanRep.Findings)
	}
	spanAfter, err := os.ReadFile(protoPath)
	if err != nil {
		t.Fatal(err)
	}
	wantSpanAfter := "syntax = \"proto3\";\npackage acme.v1;\nmessage GoodName {}\n"
	if string(spanAfter) != wantSpanAfter {
		t.Fatalf("fix.span result =\n%q\nwant:\n%q", string(spanAfter), wantSpanAfter)
	}

	// 5. `breaking.disallow_comment_ignores: true` must disable inline `// pb:ignore` on breaking rules.
	baseDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(baseDir, "acme/v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "pb.yaml"), []byte("module: github.com/acme/utf8fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "acme/v1/svc.proto"), []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage GoodName {\n  string id = 1;\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	brkRuleYAML := `celEnv: 1
rules:
  - id: FIELD_SAME_TYPE
    kind: breaking
    target: field
    severity: error
    cel: old == null || new == null || old.type == new.type
    message: field type changed
`
	if err := os.WriteFile(filepath.Join(rulesDir, "r.rules.yaml"), []byte(brkRuleYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(protoPath, []byte("syntax = \"proto3\";\npackage acme.v1;\nmessage GoodName {\n  // pb:ignore r:FIELD_SAME_TYPE\n  int32 id = 1;\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Default (disallow_comment_ignores: false): `// pb:ignore` suppresses the breaking finding.
	allowRep, err := Breaking(ctx, BreakingOptions{WorkingDir: dir, Against: baseDir})
	if err != nil {
		t.Fatalf("Breaking(allow comment ignores): %v", err)
	}
	if len(allowRep.Findings) != 0 {
		t.Fatalf("expected 0 breaking findings when comment ignores allowed, got %+v", allowRep.Findings)
	}
	// With `breaking.disallow_comment_ignores: true`: `// pb:ignore` MUST NOT suppress the breaking finding.
	disallowPBYAML := "module: github.com/acme/utf8fix\nrulesets:\n  r: ./rules\nbreaking:\n  disallow_comment_ignores: true\n"
	if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte(disallowPBYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	disallowRep, err := Breaking(ctx, BreakingOptions{WorkingDir: dir, Against: baseDir})
	if err != nil {
		t.Fatalf("Breaking(disallow_comment_ignores: true): %v", err)
	}
	if len(disallowRep.Findings) != 1 || disallowRep.Findings[0].Rule != "r:FIELD_SAME_TYPE" {
		t.Fatalf("expected 1 r:FIELD_SAME_TYPE finding when breaking.disallow_comment_ignores: true, got %+v", disallowRep.Findings)
	}
}

func TestExtraModuleNestedRuleFileRelativeImports(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml":               "module: example.com/acme/api\nroot: proto\n",
		"proto/acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Good {}\n",
		"rules/sub/helper/h.rules.yaml": `celEnv: 1
functions:
  - name: isGoodName
    params:
      - name: s
        type: string
    returns: bool
    cel: s == "Good"
rules: []
`,
		"rules/sub/a.rules.yaml": `celEnv: 1
imports:
  - alias: h
    path: ./helper
rules:
  - id: ONLY_GOOD_MESSAGE
    kind: lint
    target: message
    severity: error
    cel: h.isGoodName(message.name)
    message: message must be named Good
`,
		"rules/sub/a.test.yaml": `cases:
  - name: good_passes
    files:
      x.proto: |
        syntax = "proto3";
        message Good {}
  - name: bad_fails
    files:
      x.proto: |
        syntax = "proto3";
        message Bad {}
    want:
      - rule: ONLY_GOOD_MESSAGE
        path: x.proto
        line: 2
        message: message must be named Good
`,
	})
	summary, err := RunTests(ctx, TestOptions{
		WorkingDir: sb.WorkDir,
		Cache:      sb.Cache,
		Getenv:     sb.Getenv,
	})
	if err != nil {
		t.Fatalf("RunTests failed to resolve ./helper relative to rules/sub: %v", err)
	}
	if summary.Passed != 2 || summary.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
}

func TestLintAndBreakingWithPreloadedWorldAndConfigOverride(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)

	proxy := pbtest.NewProxyServer(t,
		pbtest.ModuleSpec{
			Path:    "example.com/acme/base",
			Version: "v1.0.0",
			Deps: map[string]string{
				"example.com/ext/localdep": "v1.0.0",
			},
			Files: map[string]string{
				"acme/v1/item.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"local/v1/local.proto\";\nmessage Item { local.v1.Loc loc = 1; }\nmessage DeletedInHead {}\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/rules/remote",
			Version: "v1.0.0",
			Files: map[string]string{
				"r.rules.yaml": `celEnv: 1
rules:
  - id: NO_MSG_DEL
    kind: breaking
    target: message
    severity: error
    cel: new != null
    message: message deleted
  - id: NO_ITEM_MSG
    kind: lint
    target: message
    severity: error
    cel: message.name != "Item"
    message: item message forbidden
`,
			},
		},
	)
	clientOpts := pbtest.NewProxyChain(t, true, proxy)

	localDepDir := filepath.Join(sb.BaseDir, "local_dep")
	pbtest.WriteFilesIn(t, localDepDir, map[string]string{
		"pb.yaml":              "module: example.com/ext/localdep\n",
		"local/v1/local.proto": "syntax = \"proto3\";\npackage local.v1;\nmessage Loc { int32 id = 1; }\n",
	})
	pbtest.WriteFilesIn(t, sb.WorkDir, map[string]string{
		"acme/v1/item.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"local/v1/local.proto\";\nmessage Item { local.v1.Loc loc = 1; }\n",
	})

	// Pre-load a manifest-free world WITHOUT `ConfigOverride` (`world.EffectiveTrust == nil`, `world.Replacements == nil`).
	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:        sb.WorkDir,
		IncludeDirs:       []string{sb.WorkDir, localDepDir},
		ForceManifestFree: true,
		Cache:             sb.Cache,
		Getenv:            sb.Getenv,
	})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}

	cfgDir := filepath.Join(sb.BaseDir, "cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	override, err := config.ParseManifest([]byte(`replace:
  example.com/ext/localdep: ../local_dep
  example.com/rules/alias: example.com/rules/remote@v1.0.0
trust:
  posture: allow-unsigned
rulesets:
  r: example.com/rules/alias@v1.0.0
breaking:
  against: example.com/acme/base@v1.0.0
`))
	if err != nil {
		t.Fatal(err)
	}

	lintRep, err := Lint(ctx, LintOptions{
		World:          world,
		ConfigOverride: override,
		ConfigDir:      cfgDir,
		Cache:          sb.Cache,
		ClientOptions:  clientOpts,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Lint with preloaded World + ConfigOverride failed: %v", err)
	}
	if len(lintRep.Findings) != 1 || lintRep.Findings[0].Rule != "r:NO_ITEM_MSG" {
		t.Fatalf("expected 1 r:NO_ITEM_MSG finding, got %+v", lintRep.Findings)
	}

	rep, err := Breaking(ctx, BreakingOptions{
		World:          world,
		IncludeDirs:    []string{sb.WorkDir, localDepDir},
		ConfigOverride: override,
		ConfigDir:      cfgDir,
		Cache:          sb.Cache,
		ClientOptions:  clientOpts,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Breaking with preloaded World + ConfigOverride failed: %v", err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Rule != "r:NO_MSG_DEL" {
		t.Fatalf("expected 1 r:NO_MSG_DEL finding, got %+v", rep.Findings)
	}
}

func TestNewSetFromWorkspaceCompileAndPrecompiledLint(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)

	const aProto = `edition = "2024";
package acme.v1;

import "google/protobuf/timestamp.proto";

export message BadOrder {
  google.protobuf.Timestamp created_at = 1;
}
`
	const bProto = `edition = "2024";
package acme.v1;

export message BadItem {
  string sku = 1;
}
`
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: example.com/acme/app
rulesets:
  r: ./rules
`,
		"rules/style.rules.yaml": `celEnv: 1
rules:
  - id: MSG_GOOD
    kind: lint
    target: message
    severity: error
    cel: message.name == "GoodOrder" || message.name == "GoodItem"
    message: message must be GoodOrder or GoodItem
    fix:
      replacement_cel: 'message.name == "BadOrder" ? "GoodOrder" : "GoodItem"'
`,
		"acme/v1/a.proto": aProto,
		"acme/v1/b.proto": bProto,
	})

	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir: sb.WorkDir,
		Getenv:     sb.Getenv,
	})
	if err != nil {
		t.Fatal(err)
	}

	srcMap, err := source.NewMap(map[string][]byte{
		"acme/v1/a.proto": []byte(aProto),
		"acme/v1/b.proto": []byte(bProto),
	})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.New(workspace.Options{
		Resolver:               srcMap,
		IncludeStandardImports: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	entries := []string{"acme/v1/a.proto", "acme/v1/b.proto"}
	compRes, err := ws.Snapshot().Compile(entries, workspace.CompileOptions{
		IncludeImports:      true,
		IncludeSourceInfo:   true,
		RetainSourceOptions: true,
		Partial:             true,
	})
	if err != nil || compRes.HasErrors() {
		t.Fatalf("workspace compile failed (%v): %+v", err, compRes.Diagnostics())
	}

	wsSet := NewSetFromWorkspaceCompile(entries, compRes)
	if len(wsSet.files) != 3 { // timestamp.proto + a.proto + b.proto
		t.Fatalf("NewSetFromWorkspaceCompile files = %d, want 3", len(wsSet.files))
	}

	// 1. Default lint with PrecompiledSet produces identical findings to fresh compilation.
	freshRep, err := Lint(ctx, LintOptions{World: world, Getenv: sb.Getenv})
	if err != nil {
		t.Fatal(err)
	}
	preRep, err := Lint(ctx, LintOptions{World: world, PrecompiledSet: wsSet, Getenv: sb.Getenv})
	if err != nil {
		t.Fatal(err)
	}
	if len(freshRep.Findings) != 2 || len(preRep.Findings) != 2 {
		t.Fatalf("findings mismatch: fresh=%+v pre=%+v", freshRep.Findings, preRep.Findings)
	}
	for i := range freshRep.Findings {
		a, b := freshRep.Findings[i], preRep.Findings[i]
		if !slices.Equal(a.AllFixes(), b.AllFixes()) {
			t.Fatalf("finding[%d] Fixes mismatch: fresh=%+v pre=%+v", i, a.AllFixes(), b.AllFixes())
		}
		a.Fix, b.Fix = nil, nil
		a.AdditionalFixes, b.AdditionalFixes = nil, nil
		if a.Rule != b.Rule || a.Severity != b.Severity || a.Message != b.Message ||
			a.Path != b.Path || a.Line != b.Line || a.Column != b.Column ||
			a.EndLine != b.EndLine || a.EndColumn != b.EndColumn || a.Base != b.Base {
			t.Fatalf("finding[%d] mismatch: fresh=%+v pre=%+v", i, a, b)
		}
	}

	// Build a second Set (`cleanSet`) over the exact same closure paths (`a.proto`, `b.proto`,
	// `timestamp.proto`) whose descriptors declare `GoodOrder`/`GoodItem`, and a third Set
	// (`extraSet`) that also includes an unimported file `ext/unused.proto`.
	cleanMap, err := source.NewMap(map[string][]byte{
		"acme/v1/a.proto": []byte(strings.Replace(aProto, "BadOrder", "GoodOrder", 1)),
		"acme/v1/b.proto": []byte(strings.Replace(bProto, "BadItem", "GoodItem", 1)),
	})
	if err != nil {
		t.Fatal(err)
	}
	cleanWS, err := workspace.New(workspace.Options{Resolver: cleanMap, IncludeStandardImports: true})
	if err != nil {
		t.Fatal(err)
	}
	cleanComp, err := cleanWS.Snapshot().Compile(entries, workspace.CompileOptions{
		IncludeImports:      true,
		IncludeSourceInfo:   true,
		RetainSourceOptions: true,
		Partial:             true,
	})
	if err != nil || cleanComp.HasErrors() {
		t.Fatalf("clean workspace compile failed (%v): %+v", err, cleanComp.Diagnostics())
	}
	cleanSet := NewSetFromWorkspaceCompile(entries, cleanComp)

	extraMap, err := source.NewMap(map[string][]byte{
		"acme/v1/a.proto":  []byte(strings.Replace(aProto, "BadOrder", "GoodOrder", 1)),
		"acme/v1/b.proto":  []byte(strings.Replace(bProto, "BadItem", "GoodItem", 1)),
		"ext/unused.proto": []byte("edition = \"2024\";\npackage ext.v1;\nexport message Unused {}\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	extraWS, err := workspace.New(workspace.Options{Resolver: extraMap, IncludeStandardImports: true})
	if err != nil {
		t.Fatal(err)
	}
	extraEntries := []string{"acme/v1/a.proto", "acme/v1/b.proto", "ext/unused.proto"}
	extraComp, err := extraWS.Snapshot().Compile(extraEntries, workspace.CompileOptions{
		IncludeImports:      true,
		IncludeSourceInfo:   true,
		RetainSourceOptions: true,
		Partial:             true,
	})
	if err != nil || extraComp.HasErrors() {
		t.Fatalf("extra workspace compile failed (%v): %+v", err, extraComp.Diagnostics())
	}
	extraSet := NewSetFromWorkspaceCompile(extraEntries, extraComp)

	// 2. When `World != nil` and closure matches, default Lint reuses `cleanSet` without recompiling `world`.
	reusedRep, err := Lint(ctx, LintOptions{World: world, PrecompiledSet: cleanSet, Getenv: sb.Getenv})
	if err != nil {
		t.Fatal(err)
	}
	if len(reusedRep.Findings) != 0 {
		t.Fatalf("expected PrecompiledSet reuse to report 0 findings, got %+v", reusedRep.Findings)
	}

	// 3. `matchesEntryClosure` rejects `extraSet` (which contains unimported `ext/unused.proto`)
	// and falls back to compiling `world`, catching the 2 `BadOrder`/`BadItem` violations.
	mismatchRep, err := Lint(ctx, LintOptions{World: world, PrecompiledSet: extraSet, Getenv: sb.Getenv})
	if err != nil {
		t.Fatal(err)
	}
	if len(mismatchRep.Findings) != 2 {
		t.Fatalf("expected mismatched PrecompiledSet to fall back to world compile (2 findings), got %+v", mismatchRep.Findings)
	}

	// 4. Targeted lint (`Targets: ["acme/v1/a.proto"]`) MUST NOT reuse `cleanSet`.
	targetRep, err := Lint(ctx, LintOptions{
		World:          world,
		Targets:        []string{"acme/v1/a.proto"},
		PrecompiledSet: cleanSet,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(targetRep.Findings) != 1 || targetRep.Findings[0].Path != "acme/v1/a.proto" {
		t.Fatalf("Targets with cleanSet returned %+v, want 1 finding in acme/v1/a.proto", targetRep.Findings)
	}

	// 5. Explicit `lint.inputs` MUST NOT reuse `cleanSet` (even when `lint.inputs` selects all owned files!).
	overrideInputs, err := config.ParseManifest([]byte(`rulesets:
  r: ./rules
lint:
  inputs:
    - path: .
      files: ["acme/v1/a.proto", "acme/v1/b.proto"]
`))
	if err != nil {
		t.Fatal(err)
	}
	inputsRep, err := Lint(ctx, LintOptions{
		World:          world,
		ConfigOverride: overrideInputs,
		ConfigDir:      sb.WorkDir,
		PrecompiledSet: cleanSet,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputsRep.Findings) != 2 {
		t.Fatalf("lint.inputs with cleanSet returned %+v, want 2 findings", inputsRep.Findings)
	}

	// 6. `World == nil` MUST NOT reuse a caller-supplied `cleanSet`.
	nilWorldRep, err := Lint(ctx, LintOptions{
		WorkingDir:     sb.WorkDir,
		PrecompiledSet: cleanSet,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(nilWorldRep.Findings) != 2 {
		t.Fatalf("World==nil with cleanSet returned %+v, want 2 findings", nilWorldRep.Findings)
	}

	// 7. `Fix: true` (with `World: world`) MUST bypass `cleanSet` on pass 1 AND bypass `wsSet` on reload pass 2!
	fixCheckWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: sb.WorkDir, Getenv: sb.Getenv})
	if err != nil {
		t.Fatal(err)
	}
	fixRep1, err := Lint(ctx, LintOptions{
		World:          fixCheckWorld,
		PrecompiledSet: cleanSet, // if reused on pass 1, 0 files would be fixed!
		Fix:            true,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fixRep1.Findings) != 0 || len(fixRep1.FixedFiles) != 2 {
		t.Fatalf("Fix pass 1 with cleanSet returned findings=%+v fixed=%+v, want 0 findings and 2 fixed files", fixRep1.Findings, fixRep1.FixedFiles)
	}

	// Restore unfixed files and verify `wsSet` (2 violations) is cleared on pass-2 reload!
	sb.WriteFiles(t, map[string]string{
		"acme/v1/a.proto": aProto,
		"acme/v1/b.proto": bProto,
	})
	fixCheckWorld2, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: sb.WorkDir, Getenv: sb.Getenv})
	if err != nil {
		t.Fatal(err)
	}
	fixRep2, err := Lint(ctx, LintOptions{
		World:          fixCheckWorld2,
		PrecompiledSet: wsSet, // stale pre-fix Set with 2 violations!
		Fix:            true,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fixRep2.Findings) != 0 || len(fixRep2.FixedFiles) != 2 {
		t.Fatalf("Fix pass 2 with stale wsSet returned findings=%+v fixed=%+v, want 0 findings and 2 fixed files", fixRep2.Findings, fixRep2.FixedFiles)
	}
}

func TestExternalPolicyConfigLocalGitBaselineAndMapDelimitedFeature(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)

	// 1. Initialize a Git repository with a baseline commit in a subdirectory (`apis/orders`),
	//    then invoke `Breaking` with an out-of-tree `module`-less policy `--config`!
	repoDir := filepath.Join(sb.BaseDir, "git_repo")
	pbtest.InitGitRepoWithOrigin(t, repoDir, "https://github.com/acme/mono.git")

	v1Proto := `edition = "2023";
package acme.orders.v1;
option features.message_encoding = DELIMITED;

message Sub {
  string id = 1;
}

message Order {
  string order_id = 1;
  map<string, Sub> items = 2;
}
`
	pbtest.WriteFilesIn(t, repoDir, map[string]string{
		"apis/orders/acme/orders/v1/order.proto": v1Proto,
	})
	commitTreeHelper(t, ctx, repoDir, nil, "main", "v1.0.0", 1_700_000_000, map[string]string{
		"apis/orders/acme/orders/v1/order.proto": v1Proto,
	})

	// Delete field `order_id = 1` in working tree so breaking rule fires.
	v2Proto := `edition = "2023";
package acme.orders.v1;
option features.message_encoding = DELIMITED;

message Sub {
  string id = 1;
}

message Order {
  map<string, Sub> items = 2;
}
`
	pbtest.WriteFilesIn(t, repoDir, map[string]string{
		"apis/orders/acme/orders/v1/order.proto": v2Proto,
	})

	// Write policy `--config` + local ruleset in a completely separate non-Git directory!
	extPolicyDir := t.TempDir()
	pbtest.WriteFilesIn(t, extPolicyDir, map[string]string{
		"rules/p.rules.yaml": `celEnv: 1
rules:
  - id: NO_FIELD_DELETE
    kind: breaking
    target: field
    severity: error
    cel: new != null
    message: field deleted
  - id: MAP_ALWAYS_LENGTH_PREFIXED
    kind: lint
    target: field
    severity: error
    cel: "field.name != 'items' || (features(field).message_encoding == google.protobuf.FeatureSet.MessageEncoding.LENGTH_PREFIXED && parent(field).nested_type.all(n, !(has(n.options) && n.options.map_entry) || n.field.all(ef, features(ef).message_encoding == google.protobuf.FeatureSet.MessageEncoding.LENGTH_PREFIXED)))"
    message: map or map_entry field inherited DELIMITED message_encoding
`,
	})
	policyManifest, err := config.ParseManifest([]byte(`rulesets:
  p: ./rules
`))
	if err != nil {
		t.Fatal(err)
	}

	ordersWD := filepath.Join(repoDir, "apis", "orders")
	lintRep, err := Lint(ctx, LintOptions{
		WorkingDir:     ordersWD,
		ConfigOverride: policyManifest,
		ConfigDir:      extPolicyDir,
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Lint with external policy --config failed: %v", err)
	}
	// Expect `p:MAP_ALWAYS_LENGTH_PREFIXED` to run and emit ZERO findings on `map<string, Sub> items` under file-level DELIMITED encoding.
	if lintRep.Rules != 1 || len(lintRep.Findings) != 0 {
		t.Fatalf("unexpected Lint result: rules=%d findings=%+v (want rules=1, 0 findings)", lintRep.Rules, lintRep.Findings)
	}
	brkRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir:     ordersWD,
		ConfigOverride: policyManifest,
		ConfigDir:      extPolicyDir,
		Against:        "HEAD",
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Breaking with external policy --config + local Git --against failed: %v", err)
	}
	// Expect exactly 1 breaking finding (`p:NO_FIELD_DELETE` on deleted `order_id`).
	if len(brkRep.Findings) != 1 || brkRep.Findings[0].Rule != "p:NO_FIELD_DELETE" {
		t.Fatalf("unexpected Breaking findings: %+v (want [p:NO_FIELD_DELETE])", brkRep.Findings)
	}

	// 2. When the external `--config` lives inside its OWN Git repository (`policyGitRepo`),
	//    running `Breaking --against HEAD` in a non-Git directory (or under `GIT_CEILING_DIRECTORIES`)
	//    MUST fail closed with `ErrBaseline` rather than silently comparing against `policyGitRepo/.git`!
	policyGitRepo := filepath.Join(sb.BaseDir, "policy_git_repo")
	pbtest.InitGitRepoWithOrigin(t, policyGitRepo, "https://github.com/acme/dotfiles.git")
	policyRuleYAML := `celEnv: 1
rules:
  - id: NO_FIELD_DELETE
    kind: breaking
    target: field
    severity: error
    cel: new != null
    message: field deleted
`
	pbtest.WriteFilesIn(t, policyGitRepo, map[string]string{
		"rules/p.rules.yaml": policyRuleYAML,
	})
	commitTreeHelper(t, ctx, policyGitRepo, nil, "main", "commit policy", 1_700_000_010, map[string]string{
		"rules/p.rules.yaml": policyRuleYAML,
	})
	nonGitDir := t.TempDir()
	pbtest.WriteFilesIn(t, nonGitDir, map[string]string{
		"acme/orders/v1/order.proto": v2Proto,
	})
	if _, err := Breaking(ctx, BreakingOptions{
		WorkingDir:     nonGitDir,
		ConfigOverride: policyManifest,
		ConfigDir:      policyGitRepo,
		Against:        "HEAD",
		Getenv:         sb.Getenv,
	}); !errors.Is(err, ErrBaseline) {
		t.Fatalf("expected ErrBaseline in non-Git WorkingDir even when ConfigDir is a Git repo, got %v", err)
	}
	if _, err := Breaking(ctx, BreakingOptions{
		WorkingDir:     ordersWD,
		ConfigOverride: policyManifest,
		ConfigDir:      policyGitRepo,
		Against:        "HEAD",
		Getenv: func(k string) string {
			if k == "GIT_CEILING_DIRECTORIES" {
				return repoDir
			}
			return sb.Getenv(k)
		},
	}); !errors.Is(err, ErrBaseline) {
		t.Fatalf("expected ErrBaseline when GIT_CEILING_DIRECTORIES blocks repoDir even when ConfigDir is a Git repo, got %v", err)
	}

	// 3. Explicit CLI target (`Targets: [ordersWD]`) from `nonGitDir` with external `--config`
	//    MUST discover `repoDir/.git` via the target directory and report `p:NO_FIELD_DELETE`!
	targetRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir:     nonGitDir,
		Targets:        []string{ordersWD},
		ConfigOverride: policyManifest,
		ConfigDir:      policyGitRepo,
		Against:        "HEAD",
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Breaking(Targets=[ordersWD] from nonGitDir): %v", err)
	}
	if len(targetRep.Findings) != 1 || targetRep.Findings[0].Rule != "p:NO_FIELD_DELETE" {
		t.Fatalf("unexpected targetRep findings: %+v", targetRep.Findings)
	}

	// 4. External `--config` declaring explicit `breaking.inputs: [{ path: apis/orders }]`
	//    anchored at `ConfigDir: repoDir` MUST discover `repoDir/.git` even when invoked from
	//    an unrelated Git repository (`unrelatedGitRepo`)!
	unrelatedGitRepo := filepath.Join(sb.BaseDir, "unrelated_git_repo")
	pbtest.InitGitRepoWithOrigin(t, unrelatedGitRepo, "https://github.com/acme/unrelated.git")
	pbtest.WriteFilesIn(t, unrelatedGitRepo, map[string]string{
		"README.md": "unrelated\n",
	})
	commitTreeHelper(t, ctx, unrelatedGitRepo, nil, "main", "unrelated init", 1_700_000_020, map[string]string{
		"README.md": "unrelated\n",
	})
	explicitInputsManifest, err := config.ParseManifest(fmt.Appendf(nil, `rulesets:
  p: %s
breaking:
  inputs:
    - path: apis/orders
`, filepath.ToSlash(filepath.Join(extPolicyDir, "rules"))))
	if err != nil {
		t.Fatal(err)
	}
	expRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir:     unrelatedGitRepo,
		ConfigOverride: explicitInputsManifest,
		ConfigDir:      repoDir,
		Against:        "HEAD",
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Breaking(explicit breaking.inputs from unrelatedGitRepo): %v", err)
	}
	if len(expRep.Findings) != 1 || expRep.Findings[0].Rule != "p:NO_FIELD_DELETE" {
		t.Fatalf("unexpected expRep findings: %+v", expRep.Findings)
	}

	// 5. `-I <external-git-repo> -I apis/orders` + explicit CLI `[target]` in `ModeManifestFree`
	//    MUST discover `repoDir/.git` (NEVER `unrelatedGitRepo/.git`, which would mount the live
	//    working-tree `apis/orders` into `oldWorld` and silently produce 0 breaking findings!),
	//    AND multi-target `ModeManifestFree` (`apis/brand_new` + `apis/orders`) MUST still catch
	//    breaking changes in `apis/orders`!
	incTargetRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir:     repoDir,
		IncludeDirs:    []string{unrelatedGitRepo, "apis/orders"},
		Targets:        []string{"acme/orders/v1/order.proto"},
		ConfigOverride: policyManifest,
		ConfigDir:      policyGitRepo,
		Against:        "HEAD",
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Breaking(-I extRepo -I apis/orders + target): %v", err)
	}
	if len(incTargetRep.Findings) != 1 || incTargetRep.Findings[0].Rule != "p:NO_FIELD_DELETE" {
		t.Fatalf("unexpected incTargetRep findings (want [p:NO_FIELD_DELETE]): %+v", incTargetRep.Findings)
	}

	pbtest.WriteFilesIn(t, repoDir, map[string]string{
		"apis/brand_new/acme/newsvc/v1/new.proto": "syntax = \"proto3\";\npackage acme.newsvc.v1;\nmessage NewMsg { string id = 1; }\n",
	})
	multiTargetRep, err := Breaking(ctx, BreakingOptions{
		WorkingDir:     repoDir,
		Targets:        []string{"apis/brand_new", "apis/orders"},
		ConfigOverride: policyManifest,
		ConfigDir:      policyGitRepo,
		Against:        "HEAD",
		Getenv:         sb.Getenv,
	})
	if err != nil {
		t.Fatalf("Breaking(multi-target apis/brand_new + apis/orders): %v", err)
	}
	if len(multiTargetRep.Findings) != 1 || multiTargetRep.Findings[0].Rule != "p:NO_FIELD_DELETE" {
		t.Fatalf("unexpected multiTargetRep findings (want [p:NO_FIELD_DELETE]): %+v", multiTargetRep.Findings)
	}
}

func TestBuildRulesetAndRunTestsRepeatedSameAliasImport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. BuildRulesetFromFiles accepts distinct *RulesetScope pointers with identical non-empty Identity and specKey.
	coreFiles := map[string][]byte{
		"core.rules.yaml": []byte("celEnv: 1\nfunctions:\n  - name: ok\n    returns: bool\n    cel: \"true\"\nrules: []\n"),
	}
	multiFiles := map[string][]byte{
		"a.rules.yaml": []byte("celEnv: 1\nimports:\n  - path: github.com/acme/core\n    version: v0.1.0\n    alias: core\nrules:\n  - id: RULE_A\n    kind: lint\n    target: file\n    severity: error\n    cel: core.ok()\n    message: a\n"),
		"b.rules.yaml": []byte("celEnv: 1\nimports:\n  - path: github.com/acme/core\n    version: v0.1.0\n    alias: core\nrules:\n  - id: RULE_B\n    kind: lint\n    target: file\n    severity: error\n    cel: core.ok()\n    message: b\n"),
	}
	rs, err := BuildRulesetFromFiles("test:multi", "multi", multiFiles, func(imp config.RulesetImport, _ string) (*RulesetScope, error) {
		sub, sErr := BuildRulesetFromFiles("mod:github.com/acme/core@v0.1.0", imp.Path, coreFiles, nil)
		if sErr != nil {
			return nil, sErr
		}
		return sub.Scope, nil
	})
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(same Identity, distinct pointers): %v", err)
	}
	if len(rs.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(rs.Rules))
	}

	// 2. Same specKey with distinct Identity fails closed with distinguishing identities in the error.
	callNum := 0
	_, err = BuildRulesetFromFiles("test:conflict-id", "conflict", multiFiles, func(imp config.RulesetImport, from string) (*RulesetScope, error) {
		callNum++
		id := fmt.Sprintf("dir:/tmp/shared-%d", callNum)
		sub, sErr := BuildRulesetFromFiles(id, imp.Path, coreFiles, nil)
		if sErr != nil {
			return nil, sErr
		}
		return sub.Scope, nil
	})
	if !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "[dir:/tmp/shared-1]") || !strings.Contains(err.Error(), "[dir:/tmp/shared-2]") {
		t.Fatalf("expected ErrRuleset distinguishing both identities, got %v", err)
	}

	// 3. Different specKey sharing the same alias fails closed even when Identity matches.
	diffSpecFiles := map[string][]byte{
		"a.rules.yaml": multiFiles["a.rules.yaml"],
		"b.rules.yaml": []byte("celEnv: 1\nimports:\n  - path: github.com/acme/other\n    version: v0.1.0\n    alias: core\nrules:\n  - id: RULE_B\n    kind: lint\n    target: file\n    severity: error\n    cel: core.ok()\n    message: b\n"),
	}
	sharedSub, err := BuildRulesetFromFiles("dir:/tmp/same", "same", coreFiles, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildRulesetFromFiles("test:conflict-spec", "conflict", diffSpecFiles, func(config.RulesetImport, string) (*RulesetScope, error) {
		return sharedSub.Scope, nil
	}); !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "conflicting imports share alias") {
		t.Fatalf("expected alias-conflict ErrRuleset for different specKey sharing alias, got %v", err)
	}

	// 4. Empty-Identity / nil scopes: distinct pointers, nil vs non-nil, and empty vs non-empty fail closed
	// with distinct bracketed descriptions, while identical empty-Identity pointer passes.
	if _, err := BuildRulesetFromFiles("test:empty-id", "empty", multiFiles, func(config.RulesetImport, string) (*RulesetScope, error) {
		return &RulesetScope{Label: "anon"}, nil
	}); !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "conflicting imports share alias") || !strings.Contains(err.Error(), "[anonymous 0x") {
		t.Fatalf("expected anonymous-pointer conflict ErrRuleset for distinct empty-Identity scopes, got %v", err)
	}
	sharedAnon := &RulesetScope{Label: "anon"}
	if _, err := BuildRulesetFromFiles("test:same-anon", "anon", multiFiles, func(config.RulesetImport, string) (*RulesetScope, error) {
		return sharedAnon, nil
	}); err != nil {
		t.Fatalf("BuildRulesetFromFiles(same empty-Identity pointer): %v", err)
	}
	nilFlip := 0
	if _, err := BuildRulesetFromFiles("test:nil-vs-nonnil", "nil", multiFiles, func(config.RulesetImport, string) (*RulesetScope, error) {
		nilFlip++
		if nilFlip == 1 {
			return nil, nil
		}
		return sharedSub.Scope, nil
	}); !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "conflicting imports share alias") || !strings.Contains(err.Error(), "[nil]") || !strings.Contains(err.Error(), "[dir:/tmp/same]") {
		t.Fatalf("expected nil-vs-identity conflict ErrRuleset, got %v", err)
	}
	emptyFlip := 0
	if _, err := BuildRulesetFromFiles("test:empty-vs-nonempty", "empty", multiFiles, func(config.RulesetImport, string) (*RulesetScope, error) {
		emptyFlip++
		if emptyFlip == 1 {
			return sharedAnon, nil
		}
		return sharedSub.Scope, nil
	}); !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "conflicting imports share alias") || !strings.Contains(err.Error(), "[anonymous 0x") || !strings.Contains(err.Error(), "[dir:/tmp/same]") {
		t.Fatalf("expected empty-vs-identity conflict ErrRuleset, got %v", err)
	}

	// 5. RunTests (`pb test`) succeeds when sibling `*.rules.yaml` files import the same ruleset under one alias.
	tmp := t.TempDir()
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"shared/pb.yaml":         "module: github.com/acme/shared\n",
		"shared/core.rules.yaml": "celEnv: 1\nfunctions:\n  - name: isGood\n    params:\n      - name: s\n        type: string\n    returns: bool\n    cel: s == 'Good'\nrules: []\n",
		"consumer/pb.yaml":       "module: github.com/acme/consumer\nreplace:\n  github.com/acme/shared: ../shared\n",
		"consumer/a.rules.yaml":  "celEnv: 1\nimports:\n  - path: github.com/acme/shared\n    version: v0.1.0\n    alias: core\nrules:\n  - id: MSG_GOOD\n    kind: lint\n    target: message\n    severity: error\n    cel: core.isGood(message.name)\n    message: must be Good\n",
		"consumer/b.rules.yaml":  "celEnv: 1\nimports:\n  - path: github.com/acme/shared\n    version: v0.1.0\n    alias: core\nrules:\n  - id: ENUM_GOOD\n    kind: lint\n    target: enum\n    severity: error\n    cel: core.isGood(enum.name)\n    message: must be Good\n",
		"consumer/a.test.yaml":   "cases:\n  - name: ok\n    files:\n      acme/v1/a.proto: |\n        syntax = \"proto3\";\n        package acme.v1;\n        message Good {}\n",
		"consumer/b.test.yaml":   "cases:\n  - name: fail\n    files:\n      acme/v1/b.proto: |\n        syntax = \"proto3\";\n        package acme.v1;\n        enum Bad { BAD_UNSPECIFIED = 0; }\n    want:\n      - rule: ENUM_GOOD\n        path: acme/v1/b.proto\n        line: 3\n        message: must be Good\n",
	})
	sum, err := RunTests(ctx, TestOptions{WorkingDir: filepath.Join(tmp, "consumer")})
	if err != nil {
		t.Fatalf("RunTests(repeated same-alias import): %v", err)
	}
	if sum.Passed != 2 || sum.Failed != 0 {
		t.Fatalf("RunTests summary = %+v, want 2 passed / 0 failed", sum)
	}

	// 6. Explicit target directory outside IncludeDirs triggers perFileBaseDir=true and rejects
	// two distinct `./shared` dirs sharing the same alias (must fail on alias conflict, not ENOENT).
	emptyDir := t.TempDir()
	mfDir := t.TempDir()
	pbtest.WriteFilesIn(t, mfDir, map[string]string{
		"dir1/shared/pb.yaml":         "module: github.com/acme/shared1\n",
		"dir1/shared/core.rules.yaml": "celEnv: 1\nfunctions:\n  - name: ok\n    returns: bool\n    cel: \"true\"\nrules: []\n",
		"dir2/shared/pb.yaml":         "module: github.com/acme/shared2\n",
		"dir2/shared/core.rules.yaml": "celEnv: 1\nfunctions:\n  - name: ok\n    returns: bool\n    cel: \"false\"\nrules: []\n",
		"dir1/a.rules.yaml":           "celEnv: 1\nimports:\n  - path: ./shared\n    alias: core\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    cel: core.ok()\n    message: r1\n",
		"dir2/b.rules.yaml":           "celEnv: 1\nimports:\n  - path: ./shared\n    alias: core\nrules:\n  - id: R2\n    kind: lint\n    target: file\n    severity: error\n    cel: core.ok()\n    message: r2\n",
		"dir1/a.test.yaml":            "cases:\n  - name: ok\n    files:\n      x.proto: 'syntax = \"proto3\";'\n",
	})
	evalMF, err := config.EvalExistingPath(mfDir)
	if err != nil {
		t.Fatal(err)
	}
	want1 := "[dir:" + filepath.Join(evalMF, "dir1", "shared") + "]"
	want2 := "[dir:" + filepath.Join(evalMF, "dir2", "shared") + "]"
	_, err = RunTests(ctx, TestOptions{
		WorkingDir:        emptyDir,
		IncludeDirs:       []string{emptyDir},
		Targets:           []string{mfDir},
		ForceManifestFree: true,
	})
	if !errors.Is(err, ErrRuleset) || !strings.Contains(err.Error(), "conflicting imports share alias") ||
		!strings.Contains(err.Error(), want1) || !strings.Contains(err.Error(), want2) {
		t.Fatalf("expected alias-conflict ErrRuleset mentioning %q and %q, got %v", want1, want2, err)
	}
}

type forbidIDReader struct {
	base   object.Reader
	forbid map[object.ID]string
}

func (f forbidIDReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if label, blocked := f.forbid[id]; blocked {
		return nil, fmt.Errorf("promised object not held locally: %s (%s)", id, label)
	}
	return f.base.Object(ctx, id)
}

func TestHistoricalGitBaselineScopesSubtrees(t *testing.T) {
	ctx := t.Context()

	// 1. Unit checks for collapseHistoricalRoots and joinHistoricalRepoRel.
	if got := collapseHistoricalRoots([]string{"api/v1", "api", "api2", "api/v2", "shared"}); !slices.Equal(got, []string{"api", "api2", "shared"}) {
		t.Fatalf("collapseHistoricalRoots = %v, want [api api2 shared]", got)
	}
	if got := collapseHistoricalRoots([]string{"api", ".", "shared"}); !slices.Equal(got, []string{"."}) {
		t.Fatalf("collapseHistoricalRoots with dot = %v, want [.]", got)
	}
	if _, ok := joinHistoricalRepoRel("api", "../../outside"); ok {
		t.Fatal("joinHistoricalRepoRel accepted escaping path ../../outside")
	}
	if got, ok := joinHistoricalRepoRel("api/sub", "../shared"); !ok || got != "api/shared" {
		t.Fatalf("joinHistoricalRepoRel = (%q, %v), want (api/shared, true)", got, ok)
	}
	for _, absRaw := range []string{"C:/Users/dev/x", "C:/../../contrib", "c:rel", `\abs\path`} {
		if got, ok := joinHistoricalRepoRel("api", absRaw); ok {
			t.Fatalf("joinHistoricalRepoRel accepted non-relative Windows path %q -> %q", absRaw, got)
		}
	}

	writeTree := func(t *testing.T, base string, files map[string]string) {
		t.Helper()
		for rel, content := range files {
			dst := filepath.Join(base, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	commitFiles := func(t *testing.T, repoDir string, files []gittest.File) object.Tree {
		t.Helper()
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		repo, err := git.Init(ctx, repoDir, git.DefaultInitOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = gitdir.Close(repo) }()
		tr := gittest.PersistTree(t, repo.Objects(), repo.Format(), files)
		ident := object.Identity{Name: "PB", Email: "pb@example.test", When: object.RecordedTime{Seconds: 1700000000}}
		c, err := object.NewCommit(ctx, repo.Format(), object.CommitSpec{Tree: tr, Author: ident, Committer: ident, Message: object.NewStringContent("c\n")})
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.Objects().Persist(ctx, c); err != nil {
			t.Fatal(err)
		}
		mainRef := reference.MustNewName("refs/heads/main")
		if _, err := repo.RawReferences().Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: mainRef, Old: reference.ExpectAny(), New: reference.SetDirect(c.ID())},
				{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef), NoDeref: true},
			},
		}); err != nil {
			t.Fatal(err)
		}
		return tr
	}

	breakingRule := `celEnv: 1
rules:
  - id: FIELD_NO_DELETE
    kind: breaking
    target: field
    severity: error
    cel: "new != null"
    message: "field deleted"
`
	const unrelatedProto = "syntax = \"proto3\";\npackage contrib.v1;\nmessage Unrelated { string secret = 1; }\n"

	// 2. Direct materializeTreeFSBaseline check with a forbidding object.Reader simulating missing
	// promisor tree & blob objects in unrelated `contrib/`.
	mfRepo := filepath.Join(t.TempDir(), "mf")
	mfTree := commitFiles(t, mfRepo, []gittest.File{
		{Path: "api/v1/order.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage api.v1;\nmessage Order { string id = 1; string note = 2; }\n")},
		{Path: "contrib/unrelated.proto", Mode: object.ModeRegular, Data: []byte(unrelatedProto)},
		{Path: "contrib/pb.yaml", Mode: object.ModeSymlink, Data: []byte("../outside.yaml")},
	})
	mfGit, err := git.Open(ctx, filepath.Join(mfRepo, ".git"), git.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(mfGit) }()
	mfRootEntries, err := mfTree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	forbid := make(map[object.ID]string)
	for _, ent := range mfRootEntries {
		if ent.Name() == "contrib" {
			forbid[ent.TargetID()] = "contrib tree"
		}
	}
	unrelBlob, err := object.NewBlob(ctx, mfGit.Format(), object.NewStringContent(unrelatedProto))
	if err != nil {
		t.Fatal(err)
	}
	forbid[unrelBlob.ID()] = "contrib/unrelated.proto"
	if len(forbid) != 2 {
		t.Fatalf("expected 2 forbidden IDs, got %v", forbid)
	}
	// Reload root tree via forbidIDReader so traversing into `contrib/` fails deterministically.
	guardedReader := forbidIDReader{base: mfGit.Objects(), forbid: forbid}
	rootObj, err := guardedReader.Object(ctx, mfTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	guardedTreeFS := object.NewTreeFS(ctx, object.BindReader(rootObj.(object.Tree), guardedReader).(object.Tree))
	apiPop, err := materializeTreeFSBaseline(ctx, guardedTreeFS, "api", mfRepo, "HEAD", BaselineOptions{})
	if err != nil {
		t.Fatalf("materializeTreeFSBaseline(api) touched forbidden contrib object: %v", err)
	}
	if !slices.Equal(apiPop.CheckedPaths, []string{"v1/order.proto"}) {
		t.Fatalf("materializeTreeFSBaseline(api) CheckedPaths = %v, want [v1/order.proto]", apiPop.CheckedPaths)
	}
	// Control check: walking from "." MUST hit the forbidden contrib object so the test cannot pass trivially.
	if _, err := materializeTreeFSBaseline(ctx, guardedTreeFS, ".", mfRepo, "HEAD", BaselineOptions{}); err == nil || !strings.Contains(err.Error(), "promised object not held locally") {
		t.Fatalf("expected root walk to hit promised object error, got %v", err)
	}
	// Scoping from relSubdir = "." with `-I api` (from repo root) and `-I .` (from `api/`, e.g. targeted run)
	// must NOT short-circuit to walking "." or touch `contrib/`.
	incRootPop, err := materializeTreeFSBaseline(ctx, guardedTreeFS, ".", mfRepo, "HEAD", BaselineOptions{
		IncludeDirs: []string{"api"},
		World:       &schema.World{Mode: schema.ModeManifestFree, WorkingDir: mfRepo},
	})
	if err != nil {
		t.Fatalf("materializeTreeFSBaseline(., -I api) touched forbidden contrib object: %v", err)
	}
	if !slices.Equal(incRootPop.CheckedPaths, []string{"v1/order.proto"}) {
		t.Fatalf("materializeTreeFSBaseline(., -I api) CheckedPaths = %v, want [v1/order.proto]", incRootPop.CheckedPaths)
	}
	incSubPop, err := materializeTreeFSBaseline(ctx, guardedTreeFS, ".", mfRepo, "HEAD", BaselineOptions{
		IncludeDirs: []string{"."},
		World:       &schema.World{Mode: schema.ModeManifestFree, WorkingDir: filepath.Join(mfRepo, "api")},
	})
	if err != nil {
		t.Fatalf("materializeTreeFSBaseline(., -I . from api/) touched forbidden contrib object: %v", err)
	}
	if !slices.Equal(incSubPop.CheckedPaths, []string{"v1/order.proto"}) {
		t.Fatalf("materializeTreeFSBaseline(., -I . from api/) CheckedPaths = %v, want [v1/order.proto]", incSubPop.CheckedPaths)
	}
	// Multi-target manifest-free run (anchored at ".") with two subtrees skips `contrib/`.
	mtRepo := filepath.Join(t.TempDir(), "mt")
	mtTree := commitFiles(t, mtRepo, []gittest.File{
		{Path: "api/v1/a.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage api.v1;\nmessage A {}\n")},
		{Path: "api/v2/b.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage api.v2;\nmessage B {}\n")},
		{Path: "contrib/unrelated.proto", Mode: object.ModeRegular, Data: []byte(unrelatedProto)},
	})
	mtGit, err := git.Open(ctx, filepath.Join(mtRepo, ".git"), git.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(mtGit) }()
	mtForbid := map[object.ID]string{unrelBlob.ID(): "contrib/unrelated.proto"}
	mtEntries, err := mtTree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range mtEntries {
		if ent.Name() == "contrib" {
			mtForbid[ent.TargetID()] = "contrib tree"
		}
	}
	mtReader := forbidIDReader{base: mtGit.Objects(), forbid: mtForbid}
	mtRootObj, err := mtReader.Object(ctx, mtTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	mtFS := object.NewTreeFS(ctx, object.BindReader(mtRootObj.(object.Tree), mtReader).(object.Tree))
	mtPop, err := materializeTreeFSBaseline(ctx, mtFS, ".", mtRepo, "HEAD", BaselineOptions{
		World: &schema.World{
			Mode:       schema.ModeManifestFree,
			WorkingDir: mtRepo,
			Sources: []schema.ModuleSource{
				{Kind: schema.SourceOwned, ModuleDir: filepath.Join(mtRepo, "api", "v1")},
				{Kind: schema.SourceOwned, ModuleDir: filepath.Join(mtRepo, "api", "v2")},
			},
		},
	})
	if err != nil {
		t.Fatalf("materializeTreeFSBaseline(., multi-target) touched forbidden contrib object: %v", err)
	}
	if !slices.Equal(mtPop.CheckedPaths, []string{"a.proto", "b.proto"}) {
		t.Fatalf("materializeTreeFSBaseline(., multi-target) CheckedPaths = %v, want [a.proto b.proto]", mtPop.CheckedPaths)
	}

	// Root `pb.yaml` declaring `root: api` scopes strictly to `api/` without walking `contrib/`.
	rootModRepo := filepath.Join(t.TempDir(), "rootmod")
	rootModTree := commitFiles(t, rootModRepo, []gittest.File{
		{Path: "pb.yaml", Mode: object.ModeRegular, Data: []byte("module: github.com/acme/rootmod\nroot: api\n")},
		{Path: "api/v1/r.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage api.v1;\nmessage R {}\n")},
		{Path: "contrib/unrelated.proto", Mode: object.ModeRegular, Data: []byte(unrelatedProto)},
	})
	rmGit, err := git.Open(ctx, filepath.Join(rootModRepo, ".git"), git.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(rmGit) }()
	rmForbid := map[object.ID]string{unrelBlob.ID(): "contrib/unrelated.proto"}
	rmEntries, err := rootModTree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range rmEntries {
		if ent.Name() == "contrib" {
			rmForbid[ent.TargetID()] = "contrib tree"
		}
	}
	rmReader := forbidIDReader{base: rmGit.Objects(), forbid: rmForbid}
	rmRootObj, err := rmReader.Object(ctx, rootModTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	rmFS := object.NewTreeFS(ctx, object.BindReader(rmRootObj.(object.Tree), rmReader).(object.Tree))
	rmPop, err := materializeTreeFSBaseline(ctx, rmFS, ".", rootModRepo, "HEAD", BaselineOptions{})
	if err != nil {
		t.Fatalf("materializeTreeFSBaseline(., root: api) touched forbidden contrib object: %v", err)
	}
	if !slices.Equal(rmPop.CheckedPaths, []string{"v1/r.proto"}) {
		t.Fatalf("materializeTreeFSBaseline(., root: api) CheckedPaths = %v, want [v1/r.proto]", rmPop.CheckedPaths)
	}

	// End-to-end Breaking on `api/` ignores unrelated symlinked `contrib/pb.yaml`.
	writeTree(t, mfRepo, map[string]string{
		"api/pb.yaml":            "module: github.com/acme/repo/api\nrulesets:\n  local: ./rules\nbreaking:\n  enable:\n    - local:FIELD_NO_DELETE\n",
		"api/rules/b.rules.yaml": breakingRule,
		"api/v1/order.proto":     "syntax = \"proto3\";\npackage api.v1;\nmessage Order { string id = 1; }\n",
	})
	res, err := Breaking(ctx, BreakingOptions{
		WorkingDir: filepath.Join(mfRepo, "api"),
		Against:    "HEAD",
	})
	if err != nil {
		t.Fatalf("Breaking on subdir with unrelated contrib/pb.yaml symlink failed: %v", err)
	}
	if len(res.Findings) != 1 || res.Findings[0].Rule != "local:FIELD_NO_DELETE" {
		t.Fatalf("expected 1 FIELD_NO_DELETE finding, got %+v", res.Findings)
	}

	// 3. Workspace `pb.work` at repo root with `use: [common, app]` and member local `replace: ../shared`
	// resolves both `common` and `shared` without reading unrelated `contrib/` (forbidden tree & symlink).
	wsRepo := filepath.Join(t.TempDir(), "ws")
	const wsWork = "use:\n  - common\n  - app\nreplace:\n  github.com/acme/overridden: ./shared\n"
	const commonYAML = "module: github.com/acme/common\n"
	const commonProto = "syntax = \"proto3\";\npackage common.v1;\nmessage Id { string v = 1; }\n"
	const sharedYAML = "module: github.com/acme/shared\n"
	const sharedProto = "syntax = \"proto3\";\npackage shared.v1;\nmessage Tag { string k = 1; }\n"
	// `app/pb.yaml` sets `github.com/acme/overridden` to `../contrib/blocked`, which `pb.work` overrides to `./shared`.
	const appYAML = "module: github.com/acme/app\ndeps:\n  github.com/acme/common: v0.1.0\n  github.com/acme/shared: v0.1.0\nreplace:\n  github.com/acme/overridden: ../contrib/blocked\n  github.com/acme/shared: ../shared\nrulesets:\n  local: ./rules\nbreaking:\n  enable:\n    - local:FIELD_NO_DELETE\n"
	const oldAppProto = "syntax = \"proto3\";\npackage app.v1;\nimport \"common/v1/id.proto\";\nimport \"shared/v1/tag.proto\";\nmessage Item { common.v1.Id id = 1; shared.v1.Tag tag = 2; string removed = 3; }\n"
	const newAppProto = "syntax = \"proto3\";\npackage app.v1;\nimport \"common/v1/id.proto\";\nimport \"shared/v1/tag.proto\";\nmessage Item { common.v1.Id id = 1; shared.v1.Tag tag = 2; }\n"
	wsTree := commitFiles(t, wsRepo, []gittest.File{
		{Path: "pb.work", Mode: object.ModeRegular, Data: []byte(wsWork)},
		{Path: "common/pb.yaml", Mode: object.ModeRegular, Data: []byte(commonYAML)},
		{Path: "common/common/v1/id.proto", Mode: object.ModeRegular, Data: []byte(commonProto)},
		{Path: "shared/pb.yaml", Mode: object.ModeRegular, Data: []byte(sharedYAML)},
		{Path: "shared/shared/v1/tag.proto", Mode: object.ModeRegular, Data: []byte(sharedProto)},
		{Path: "app/pb.yaml", Mode: object.ModeRegular, Data: []byte(appYAML)},
		{Path: "app/app/v1/item.proto", Mode: object.ModeRegular, Data: []byte(oldAppProto)},
		{Path: "contrib/unrelated.proto", Mode: object.ModeRegular, Data: []byte(unrelatedProto)},
		{Path: "contrib/pb.yaml", Mode: object.ModeSymlink, Data: []byte("../outside.yaml")},
	})
	wsGit, err := git.Open(ctx, filepath.Join(wsRepo, ".git"), git.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(wsGit) }()
	wsEntries, err := wsTree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wsForbid := map[object.ID]string{unrelBlob.ID(): "contrib/unrelated.proto"}
	for _, ent := range wsEntries {
		if ent.Name() == "contrib" {
			wsForbid[ent.TargetID()] = "contrib tree"
		}
	}
	wsGuardedReader := forbidIDReader{base: wsGit.Objects(), forbid: wsForbid}
	wsRootObj, err := wsGuardedReader.Object(ctx, wsTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	wsGuardedFS := object.NewTreeFS(ctx, object.BindReader(wsRootObj.(object.Tree), wsGuardedReader).(object.Tree))
	wsPop, err := materializeTreeFSBaseline(ctx, wsGuardedFS, "app", wsRepo, "HEAD", BaselineOptions{})
	if err != nil {
		t.Fatalf("materializeTreeFSBaseline(app workspace) failed: %v", err)
	}
	if !slices.Equal(wsPop.CheckedPaths, []string{"app/v1/item.proto"}) {
		t.Fatalf("materializeTreeFSBaseline(app workspace) CheckedPaths = %v, want [app/v1/item.proto]", wsPop.CheckedPaths)
	}
	writeTree(t, wsRepo, map[string]string{
		"pb.work":                    wsWork,
		"common/pb.yaml":             commonYAML,
		"common/common/v1/id.proto":  commonProto,
		"shared/pb.yaml":             sharedYAML,
		"shared/shared/v1/tag.proto": sharedProto,
		"app/pb.yaml":                appYAML,
		"app/rules/b.rules.yaml":     breakingRule,
		"app/app/v1/item.proto":      newAppProto,
	})
	wsRes, err := Breaking(ctx, BreakingOptions{
		WorkingDir: filepath.Join(wsRepo, "app"),
		Against:    "HEAD",
	})
	if err != nil {
		t.Fatalf("Breaking on workspace member with replace failed: %v", err)
	}
	if len(wsRes.Findings) != 1 || wsRes.Findings[0].Rule != "local:FIELD_NO_DELETE" {
		t.Fatalf("expected 1 FIELD_NO_DELETE finding in workspace, got %+v", wsRes.Findings)
	}

	// 4. Symlinked control manifest in-scope (`api/pb.yaml`) is still rejected.
	symRepo := filepath.Join(t.TempDir(), "sym")
	commitFiles(t, symRepo, []gittest.File{
		{Path: "api/pb.yaml", Mode: object.ModeSymlink, Data: []byte("../other.yaml")},
		{Path: "api/v1/a.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage api.v1;\nmessage A {}\n")},
	})
	writeTree(t, symRepo, map[string]string{
		"api/pb.yaml":            "module: github.com/acme/sym/api\nrulesets:\n  local: ./rules\nbreaking:\n  enable:\n    - local:FIELD_NO_DELETE\n",
		"api/rules/b.rules.yaml": breakingRule,
		"api/v1/a.proto":         "syntax = \"proto3\";\npackage api.v1;\nmessage A {}\n",
	})
	_, symErr := Breaking(ctx, BreakingOptions{
		WorkingDir: filepath.Join(symRepo, "api"),
		Against:    "HEAD",
	})
	if !errors.Is(symErr, ErrBaseline) || !strings.Contains(symErr.Error(), "must not be a symbolic link") {
		t.Fatalf("expected symlink rejection ErrBaseline, got %v", symErr)
	}
}

func TestScopedFunctionPruningComprehensionFixMsgAndErrorOrder(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: github.com/acme/scoped
rulesets:
  local: ./rules
`,
		"core/helpers.rules.yaml": `celEnv: 1
functions:
  - name: formatMsg
    params:
      - name: n
        type: string
    returns: string
    cel: "'rename ' + n"
  - name: upperName
    params:
      - name: n
        type: string
    returns: string
    cel: n.upperAscii()
  - name: okField
    params:
      - name: n
        type: string
    returns: bool
    cel: n != "bad"
rules: []
`,
		"rules/style.rules.yaml": `celEnv: 1
imports:
  - alias: c
    path: ../core
functions:
  - name: localMsg
    params:
      - name: n
        type: string
    returns: string
    cel: c.formatMsg(n)
  - name: localFix
    params:
      - name: n
        type: string
    returns: string
    cel: c.upperName(n)
  - name: allFieldsOK
    params:
      - name: m
        type: google.protobuf.DescriptorProto
    returns: bool
    cel: cel.bind(fs, m.field, fs.all(f, c.okField(f.name)))
rules:
  - id: CHECK_MSG_AND_FIX_HELPERS
    kind: lint
    target: message
    severity: error
    cel: allFieldsOK(message)
    message:
      cel: localMsg(message.name)
    fix:
      replacement_cel: localFix(message.name)
`,
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage Order { string bad = 1; }\n",
	})
	rep, err := Lint(ctx, LintOptions{WorkingDir: sb.WorkDir, Cache: sb.Cache, Getenv: sb.Getenv})
	if err != nil {
		t.Fatalf("Lint with msg/fix/comprehension helpers failed: %v", err)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if f.Message != "rename Order" {
		t.Fatalf("message = %q, want %q", f.Message, "rename Order")
	}
	if f.Fix == nil || f.Fix.NewText != "ORDER" {
		t.Fatalf("fix = %+v, want NewText=ORDER", f.Fix)
	}

	// Eager validation: broken unused helper in imported scope still fails compilation.
	brokenHelperRS, err := BuildRulesetFromFiles("mem:broken", "b", map[string][]byte{
		"b.rules.yaml": []byte(`celEnv: 1
functions:
  - name: unusedBroken
    params: []
    returns: bool
    cel: "123"
rules:
  - id: OK
    kind: lint
    target: message
    severity: error
    cel: "true"
    message: ok
`),
	}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles: %v", err)
	}
	brokenSel, err := SelectRules(KindLint, []*ImportedRuleset{{Alias: "b", Ruleset: brokenHelperRS}}, SelectionConfig{})
	if err != nil {
		t.Fatalf("SelectRules(broken): %v", err)
	}
	env, err := NewEnv(NewSet(nil), nil)
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	if _, err := env.CompileRule(brokenSel[0]); !errors.Is(err, ErrCompile) || !strings.Contains(err.Error(), "unusedBroken") {
		t.Fatalf("expected eager ErrCompile for unusedBroken, got %v", err)
	}

	// Error ordering: predicate return-type mismatch reports before message.cel parse error.
	orderRS, err := BuildRulesetFromFiles("mem:order", "o", map[string][]byte{
		"o.rules.yaml": []byte(`celEnv: 1
rules:
  - id: BAD_ORDER
    kind: lint
    target: message
    severity: error
    cel: "'not-a-bool'"
    message:
      cel: "1 +"
`),
	}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(order): %v", err)
	}
	orderSel, err := SelectRules(KindLint, []*ImportedRuleset{{Alias: "o", Ruleset: orderRS}}, SelectionConfig{})
	if err != nil {
		t.Fatalf("SelectRules(order): %v", err)
	}
	if _, err := env.CompileRule(orderSel[0]); !errors.Is(err, ErrCompile) || !strings.Contains(err.Error(), "must return bool") {
		t.Fatalf("expected predicate return-type ErrCompile ahead of message.cel parse error, got %v", err)
	}

	// Leading-dot root-qualified calls (.localHelper, .alias.importedHelper, forward .laterHelper)
	// resolve cleanly, and .self() recursion is rejected as a forbidden cycle.
	dotSB := pbtest.NewSandbox(t)
	dotSB.WriteFiles(t, map[string]string{
		"pb.yaml": `module: github.com/acme/dot
rulesets:
  local: ./rules
`,
		"core/helpers.rules.yaml": `celEnv: 1
functions:
  - name: tag
    params:
      - name: s
        type: string
    returns: string
    cel: "'dot:' + s"
rules: []
`,
		"rules/dot.rules.yaml": `celEnv: 1
imports:
  - alias: c
    path: ../core
functions:
  - name: earlyCaller
    params:
      - name: s
        type: string
    returns: bool
    cel: .laterHelper(s)
  - name: laterHelper
    params:
      - name: s
        type: string
    returns: bool
    cel: .c.tag(s) == "dot:OK"
rules:
  - id: DOT_QUALIFIED
    kind: lint
    target: message
    severity: error
    cel: .earlyCaller(message.name)
    message:
      cel: .c.tag(message.name)
`,
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage Bad {}\n",
	})
	dotRep, err := Lint(ctx, LintOptions{WorkingDir: dotSB.WorkDir, Cache: dotSB.Cache, Getenv: dotSB.Getenv})
	if err != nil {
		t.Fatalf("Lint with leading-dot root-qualified calls failed: %v", err)
	}
	if len(dotRep.Findings) != 1 || dotRep.Findings[0].Message != "dot:Bad" {
		t.Fatalf("expected 1 finding with message dot:Bad, got %+v", dotRep.Findings)
	}

	cycleRS, err := BuildRulesetFromFiles("mem:dotcycle", "dc", map[string][]byte{
		"dc.rules.yaml": []byte(`celEnv: 1
functions:
  - name: self
    params:
      - name: n
        type: int
    returns: bool
    cel: .self(n)
rules:
  - id: OK
    kind: lint
    target: message
    severity: error
    cel: "true"
    message: ok
`),
	}, nil)
	if err != nil {
		t.Fatalf("BuildRulesetFromFiles(dotcycle): %v", err)
	}
	cycleSel, err := SelectRules(KindLint, []*ImportedRuleset{{Alias: "dc", Ruleset: cycleRS}}, SelectionConfig{})
	if err != nil {
		t.Fatalf("SelectRules(dotcycle): %v", err)
	}
	if _, err := env.CompileRule(cycleSel[0]); !errors.Is(err, ErrCompile) || !strings.Contains(err.Error(), "recursive function cycle") {
		t.Fatalf("expected recursive function cycle ErrCompile for .self(n), got %v", err)
	}

	// Eager overload-collision rejection for imported <alias>.<fn> colliding with built-in
	// namespaced celEnv: 1 function (base64.encode(bytes)), even on an unused rule (`cel: "true"`).
	collSB := pbtest.NewSandbox(t)
	collSB.WriteFiles(t, map[string]string{
		"pb.yaml": `module: github.com/acme/coll
rulesets:
  local: ./rules
`,
		"enc/helpers.rules.yaml": `celEnv: 1
functions:
  - name: encode
    params:
      - name: b
        type: bytes
    returns: string
    cel: "'x'"
rules: []
`,
		"rules/coll.rules.yaml": `celEnv: 1
imports:
  - alias: base64
    path: ../enc
rules:
  - id: UNUSED
    kind: lint
    target: message
    severity: error
    cel: "true"
    message: ok
`,
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage M {}\n",
	})
	if _, err := Lint(ctx, LintOptions{WorkingDir: collSB.WorkDir, Cache: collSB.Cache, Getenv: collSB.Getenv}); !errors.Is(err, ErrCompile) || !strings.Contains(err.Error(), "base64.encode") {
		t.Fatalf("expected eager ErrCompile for colliding base64.encode import, got %v", err)
	}
}

func TestTopLevelRulesetsWithoutLintOrBreakingSections(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)
	oldDir := filepath.Join(t.TempDir(), "old")
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: github.com/acme/sharedrs
rulesets:
  local: ./rules
`,
		"rules/all.rules.yaml": `celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: case(message.name, "pascal") == message.name
    message: "message must be PascalCase"
  - id: NO_MSG_DELETE
    kind: breaking
    target: message
    severity: error
    cel: "new != null"
    message: "message deleted"
`,
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage bad_name {}\n",
	})
	pbtest.WriteFilesIn(t, oldDir, map[string]string{
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage bad_name {}\nmessage Deleted {}\n",
	})

	// `pb lint` with top-level `rulesets:` and omitted `lint:` enables all imported lint rules.
	lintRep, err := Lint(ctx, LintOptions{WorkingDir: sb.WorkDir, Cache: sb.Cache, Getenv: sb.Getenv})
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	if len(lintRep.Findings) != 1 || lintRep.Findings[0].Rule != "local:MSG_PASCAL" {
		t.Fatalf("expected 1 local:MSG_PASCAL finding, got %+v", lintRep.Findings)
	}

	// `pb breaking --against` with top-level `rulesets:` and omitted `breaking:` enables all imported breaking rules.
	brkRep, err := Breaking(ctx, BreakingOptions{WorkingDir: sb.WorkDir, Against: oldDir, Cache: sb.Cache, Getenv: sb.Getenv})
	if err != nil {
		t.Fatalf("Breaking: %v", err)
	}
	if len(brkRep.Findings) != 1 || brkRep.Findings[0].Rule != "local:NO_MSG_DELETE" {
		t.Fatalf("Breaking findings = %+v, want [local:NO_MSG_DELETE]", brkRep.Findings)
	}

	// Explicit `lint: { enable: [] }` disables lint while `breaking` still runs from top-level `rulesets:`,
	// and explicit `breaking: { enable: [] }` disables breaking while `lint` still runs.
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: github.com/acme/sharedrs
rulesets:
  local: ./rules
lint:
  enable: []
`,
	})
	if rep, err := Lint(ctx, LintOptions{WorkingDir: sb.WorkDir, Cache: sb.Cache, Getenv: sb.Getenv}); err != nil || len(rep.Findings) != 0 {
		t.Fatalf("Lint with enable: [] = (%+v, %v), want 0 findings", rep, err)
	}
	if rep, err := Breaking(ctx, BreakingOptions{WorkingDir: sb.WorkDir, Against: oldDir, Cache: sb.Cache, Getenv: sb.Getenv}); err != nil || len(rep.Findings) != 1 || rep.Findings[0].Rule != "local:NO_MSG_DELETE" {
		t.Fatalf("Breaking with lint.enable: [] = (%+v, %v), want [local:NO_MSG_DELETE]", rep, err)
	}
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: github.com/acme/sharedrs
rulesets:
  local: ./rules
breaking:
  enable: []
`,
	})
	if rep, err := Breaking(ctx, BreakingOptions{WorkingDir: sb.WorkDir, Against: oldDir, Cache: sb.Cache, Getenv: sb.Getenv}); err != nil || len(rep.Findings) != 0 {
		t.Fatalf("Breaking with enable: [] = (%+v, %v), want 0 findings", rep, err)
	}
	if rep, err := Lint(ctx, LintOptions{WorkingDir: sb.WorkDir, Cache: sb.Cache, Getenv: sb.Getenv}); err != nil || len(rep.Findings) != 1 || rep.Findings[0].Rule != "local:MSG_PASCAL" {
		t.Fatalf("Lint with breaking.enable: [] = (%+v, %v), want [local:MSG_PASCAL]", rep, err)
	}

	// Multiple aliases (`lint_only` + `brk_only`) scope cleanly per section without lint-only rulesets breaking `pb breaking`.
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: github.com/acme/sharedrs
rulesets:
  brk_only: ./rules_brk
  lint_only: ./rules_lint
lint:
  enable:
    - lint_only:MSG_PASCAL
breaking:
  enable:
    - brk_only:NO_MSG_DELETE
`,
		"rules_lint/l.rules.yaml": `celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: case(message.name, "pascal") == message.name
    message: "message must be PascalCase"
`,
		"rules_brk/b.rules.yaml": `celEnv: 1
rules:
  - id: NO_MSG_DELETE
    kind: breaking
    target: message
    severity: error
    cel: "new != null"
    message: "message deleted"
`,
	})
	if rep, err := Lint(ctx, LintOptions{WorkingDir: sb.WorkDir, Cache: sb.Cache, Getenv: sb.Getenv}); err != nil || len(rep.Findings) != 1 || rep.Findings[0].Rule != "lint_only:MSG_PASCAL" {
		t.Fatalf("Lint across split aliases = (%+v, %v), want [lint_only:MSG_PASCAL]", rep, err)
	}
	if rep, err := Breaking(ctx, BreakingOptions{WorkingDir: sb.WorkDir, Against: oldDir, Cache: sb.Cache, Getenv: sb.Getenv}); err != nil || len(rep.Findings) != 1 || rep.Findings[0].Rule != "brk_only:NO_MSG_DELETE" {
		t.Fatalf("Breaking across split aliases = (%+v, %v), want [brk_only:NO_MSG_DELETE]", rep, err)
	}
}

func TestRunTestsRejectsEmptyTarget(t *testing.T) {
	dir := t.TempDir()
	pbtest.WriteFilesIn(t, dir, map[string]string{
		"pb.yaml": "module: github.com/acme/ruletest\n",
		"r.rules.yaml": `celEnv: 1
rules:
  - id: SAMPLE
    kind: lint
    target: file
    severity: error
    cel: "true"
    message: "ok"
`,
		"r_test.proto": "syntax = \"proto3\";\npackage acme.v1;\n",
	})
	preloaded, err := schema.LoadWorld(context.Background(), schema.WorldOptions{WorkingDir: dir})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}
	for _, emptyT := range []string{"", "   "} {
		if _, err := RunTests(context.Background(), TestOptions{
			WorkingDir: dir,
			Targets:    []string{emptyT},
		}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("RunTests(target=%q) = %v, want empty target error", emptyT, err)
		}
		if _, err := RunTests(context.Background(), TestOptions{
			World:      preloaded,
			WorkingDir: dir,
			Targets:    []string{emptyT},
		}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("RunTests(preloaded World, target=%q) = %v, want empty target error", emptyT, err)
		}
	}
}

func TestCELEnv1UniformFilesPackageFilesOptionImportsAndCommentStripping(t *testing.T) {
	ctx := context.Background()

	// 1. Uniform `files` across every lint target + `packageFiles` distinct from `files` on `target: package`.
	protoFiles := map[string][]byte{
		"acme/a/v1/a.proto": []byte(`syntax = "proto3";
package acme.a.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions {
  string ext_tag = 50001;
}
enum Kind {
  KIND_UNSPECIFIED = 0;
}
message Item {
  oneof pick {
    string name = 1;
  }
}
service Svc {
  rpc Get(Item) returns (Item);
}
`),
		"acme/b/v1/b.proto": []byte(`syntax = "proto3";
package acme.b.v1;
message Other { string v = 1; }
`),
	}
	checked := []string{"acme/a/v1/a.proto", "acme/b/v1/b.proto"}
	linked, err := compileProtoByteMap(ctx, protoFiles, checked)
	if err != nil {
		t.Fatalf("compile lint fixtures: %v", err)
	}
	env, err := NewEnv(NewSet(linked), nil)
	if err != nil {
		t.Fatal(err)
	}

	rsLint, err := BuildRulesetFromFiles("u", "u", map[string][]byte{"u.rules.yaml": []byte(`celEnv: 1
rules:
  - id: T_FILE
    kind: lint
    target: file
    severity: error
    cel: files.size() == 2 && file.name in files.map(f, f.name)
    message: file files binding failed
  - id: T_PKG
    kind: lint
    target: package
    severity: error
    cel: files.size() == 2 && packageFiles.size() == 1 && packageFiles[0].package == pkg
    message: packageFiles vs files binding failed
  - id: T_MSG
    kind: lint
    target: message
    severity: error
    cel: files.size() == 2
    message: msg files binding failed
  - id: T_FIELD
    kind: lint
    target: field
    severity: error
    cel: files.size() == 2
    message: field files binding failed
  - id: T_ONEOF
    kind: lint
    target: oneof
    severity: error
    cel: files.size() == 2
    message: oneof files binding failed
  - id: T_ENUM
    kind: lint
    target: enum
    severity: error
    cel: files.size() == 2
    message: enum files binding failed
  - id: T_EV
    kind: lint
    target: enum-value
    severity: error
    cel: files.size() == 2
    message: enum-value files binding failed
  - id: T_SVC
    kind: lint
    target: service
    severity: error
    cel: files.size() == 2
    message: service files binding failed
  - id: T_MTD
    kind: lint
    target: method
    severity: error
    cel: files.size() == 2
    message: method files binding failed
  - id: T_EXT
    kind: lint
    target: extension
    severity: error
    cel: files.size() == 2
    message: extension files binding failed
  - id: T_SET
    kind: lint
    target: set
    severity: error
    cel: files.size() == 2
    message: set files binding failed
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impLint := []*ImportedRuleset{{Alias: "u", Ruleset: rsLint}}
	selLint, err := SelectRules(KindLint, impLint, SelectionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := EvaluateLint(env, checked, func(p string) ([]byte, error) { return protoFiles[p], nil }, impLint, selLint, SuppressionConfig{})
	if err != nil || len(rep.Findings) != 0 {
		t.Fatalf("uniform files lint check = (%+v, %v), want 0 findings", rep, err)
	}

	// Reserved binding names (`packageFiles`, `oldPackageFiles`, `newPackageFiles`) rejected as import aliases.
	for _, reserved := range []string{"packageFiles", "oldPackageFiles", "newPackageFiles"} {
		_, bErr := BuildRulesetFromFiles("bad", "bad", map[string][]byte{"b.rules.yaml": []byte(fmt.Sprintf(`celEnv: 1
imports:
  - alias: %s
    path: ./other
rules:
  - id: R
    kind: lint
    target: file
    severity: error
    cel: "true"
    message: ok
`, reserved))}, func(config.RulesetImport, string) (*RulesetScope, error) {
			return &RulesetScope{Label: "other"}, nil
		})
		if !errors.Is(bErr, ErrRuleset) {
			t.Fatalf("expected ErrRuleset for reserved alias %q, got %v", reserved, bErr)
		}
	}

	// 2. Edition 2024 `optionImports(file)` on both `lint` and `breaking` (old vs new side isolation)
	//    + uniform `oldFiles`/`newFiles` & `oldPackageFiles`/`newPackageFiles`.
	oldOptFiles := map[string][]byte{
		"acme/opts/v1/opts.proto": []byte(`edition = "2024";
package acme.opts.old;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions {
  string label = 51001;
}
`),
		"acme/v1/use.proto": []byte(`edition = "2024";
package acme.v1;
import option "google/protobuf/go_features.proto";
import option "acme/opts/v1/opts.proto";
option features.(pb.go).api_level = API_OPAQUE;
message Use {
  option (acme.opts.old.label) = "v1";
  string id = 1;
}
`),
	}
	newOptFiles := map[string][]byte{
		"acme/opts/v1/opts.proto": []byte(`edition = "2024";
package acme.opts.newpkg;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions {
  string label = 51001;
}
`),
		"acme/v1/use.proto": []byte(`edition = "2024";
package acme.v1;
import option "google/protobuf/go_features.proto";
import option "acme/opts/v1/opts.proto";
option features.(pb.go).api_level = API_OPAQUE;
message Use {
  option (acme.opts.newpkg.label) = "v2";
  string id = 1;
}
`),
		"acme/v2/extra.proto": []byte(`edition = "2024";
package acme.v2;
message Extra { string x = 1; }
`),
	}
	oldOptLinked, err := compileProtoByteMap(ctx, oldOptFiles, []string{"acme/v1/use.proto"})
	if err != nil {
		t.Fatalf("compile old optionImports: %v", err)
	}
	newOptLinked, err := compileProtoByteMap(ctx, newOptFiles, []string{"acme/v1/use.proto", "acme/v2/extra.proto"})
	if err != nil {
		t.Fatalf("compile new optionImports: %v", err)
	}
	brkEnv, err := NewEnv(NewSet(newOptLinked), NewSet(oldOptLinked))
	if err != nil {
		t.Fatal(err)
	}
	rsOpt, err := BuildRulesetFromFiles("opt", "opt", map[string][]byte{"opt.rules.yaml": []byte(`celEnv: 1
rules:
  - id: CHECK_OPT_IMPORTS
    kind: lint
    target: file
    severity: error
    cel: file.name != 'acme/v1/use.proto' || (imports(file).size() == 0 && optionImports(file).map(i, i.name) == ['google/protobuf/go_features.proto', 'acme/opts/v1/opts.proto'] && optionImports(file)[1].package == 'acme.opts.newpkg')
    message: optionImports lint mismatch
  - id: BRK_OPT_SIDE_AND_UNIFORM_FILES
    kind: breaking
    target: file
    severity: error
    cel: old == null || new == null || (oldFiles.size() == 1 && newFiles.size() == 2 && optionImports(old).map(i, i.package) == ['pb', 'acme.opts.old'] && optionImports(new).map(i, i.package) == ['pb', 'acme.opts.newpkg'])
    message: breaking optionImports side isolation failed
  - id: BRK_PKG_FILES
    kind: breaking
    target: package
    severity: error
    cel: (oldPackage == 'acme.v1' && oldPackageFiles.size() == 1 && newPackageFiles.size() == 1 && oldFiles.size() == 1 && newFiles.size() == 2) || (oldPackage == null && oldPackageFiles == null && newPackage == 'acme.v2' && newPackageFiles.size() == 1 && oldFiles.size() == 1 && newFiles.size() == 2)
    message: breaking packageFiles mismatch
  - id: BRK_MSG_UNIFORM_FILES
    kind: breaking
    target: message
    severity: error
    cel: oldFiles.size() == 1 && newFiles.size() == 2
    message: breaking message oldFiles/newFiles mismatch
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impOpt := []*ImportedRuleset{{Alias: "opt", Ruleset: rsOpt}}
	selOptLint, _ := SelectRules(KindLint, impOpt, SelectionConfig{})
	if r, err := EvaluateLint(brkEnv, []string{"acme/v1/use.proto", "acme/v2/extra.proto"}, func(p string) ([]byte, error) { return newOptFiles[p], nil }, impOpt, selOptLint, SuppressionConfig{}); err != nil || len(r.Findings) != 0 {
		t.Fatalf("optionImports lint = (%+v, %v), want 0 findings", r, err)
	}
	selOptBrk, _ := SelectRules(KindBreaking, impOpt, SelectionConfig{})
	if r, err := EvaluateBreaking(brkEnv, []string{"acme/v1/use.proto"}, []string{"acme/v1/use.proto", "acme/v2/extra.proto"},
		func(p string) ([]byte, error) { return newOptFiles[p], nil },
		func(p string) ([]byte, error) { return oldOptFiles[p], nil },
		impOpt, selOptBrk, SuppressionConfig{}); err != nil || len(r.Findings) != 0 {
		t.Fatalf("optionImports breaking = (%+v, %v), want 0 findings", r, err)
	}

	// 3. `comments(desc)` strips `// pb:ignore` lines so they never satisfy doc-comment rules,
	//    while preserving real doc lines and prose mentioning `pb:ignore`.
	docProto := map[string][]byte{
		"acme/v1/doc.proto": []byte(`syntax = "proto3";
package acme.v1;

// pb:ignore OTHER_RULE
message OnlyIgnore {}

// Real doc line.
// pb:ignore OTHER_RULE
message DocPlusIgnore {}

// Mention pb:ignore in prose.
message ProseMention {}

// pb:ignore NEED_DOC
message ExplicitlyWaived {}
`),
	}
	docLinked, err := compileProtoByteMap(ctx, docProto, []string{"acme/v1/doc.proto"})
	if err != nil {
		t.Fatal(err)
	}
	docEnv, err := NewEnv(NewSet(docLinked), nil)
	if err != nil {
		t.Fatal(err)
	}
	rsDoc, err := BuildRulesetFromFiles("d", "d", map[string][]byte{"d.rules.yaml": []byte(`celEnv: 1
rules:
  - id: NEED_DOC
    kind: lint
    target: message
    severity: error
    cel: comments(message).leading.trim() != ''
    message:
      cel: "'missing doc on ' + message.name"
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impDoc := []*ImportedRuleset{{Alias: "d", Ruleset: rsDoc}}
	selDoc, _ := SelectRules(KindLint, impDoc, SelectionConfig{})
	docRep, err := EvaluateLint(docEnv, []string{"acme/v1/doc.proto"}, func(p string) ([]byte, error) { return docProto[p], nil }, impDoc, selDoc, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(comments stripping): %v", err)
	}
	if len(docRep.Findings) != 1 || docRep.Findings[0].Message != "missing doc on OnlyIgnore" {
		t.Fatalf("comments stripping findings = %+v, want only [missing doc on OnlyIgnore]", docRep.Findings)
	}
}

func TestSuppressionsPerRulePreFilterPackageAnchoringBareTagAndMultiLineSpan(t *testing.T) {
	ctx := context.Background()

	// 1. Per-rule `lint.ignore` pre-filtering on `target: set` and `target: package`.
	setFiles := map[string][]byte{
		"dir/a.proto": []byte("syntax = \"proto3\";\npackage acme.v1;\noption go_package = \"ex/a\";\n"),
		"dir/b.proto": []byte("syntax = \"proto3\";\npackage acme.other;\noption go_package = \"ex/b\";\n"),
	}
	setLinked, err := compileProtoByteMap(ctx, setFiles, []string{"dir/a.proto", "dir/b.proto"})
	if err != nil {
		t.Fatal(err)
	}
	setEnv, err := NewEnv(NewSet(setLinked), nil)
	if err != nil {
		t.Fatal(err)
	}
	rsSet, err := BuildRulesetFromFiles("s", "s", map[string][]byte{"s.rules.yaml": []byte(`celEnv: 1
rules:
  - id: DIR_SAME_PKG
    kind: lint
    target: set
    severity: error
    cel: unique(files.map(f, dir(f))).size() == unique(files.map(f, dir(f) + '\n' + f.package)).size()
    message: dir mismatch
  - id: DIR_SAME_PKG_2
    kind: lint
    target: set
    severity: error
    cel: unique(files.map(f, dir(f))).size() == unique(files.map(f, dir(f) + '\n' + f.package)).size()
    message: dir mismatch 2
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impSet := []*ImportedRuleset{{Alias: "s", Ruleset: rsSet}}
	selSet, _ := SelectRules(KindLint, impSet, SelectionConfig{})
	setRep, err := EvaluateLint(setEnv, []string{"dir/a.proto", "dir/b.proto"}, func(p string) ([]byte, error) { return setFiles[p], nil }, impSet, selSet, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"dir/b.proto"}, Rules: []string{"s:DIR_SAME_PKG"}}},
	})
	if err != nil {
		t.Fatalf("EvaluateLint(per-rule set ignore): %v", err)
	}
	if len(setRep.Findings) != 1 || setRep.Findings[0].Rule != "s:DIR_SAME_PKG_2" {
		t.Fatalf("per-rule set ignore findings = %+v, want only [s:DIR_SAME_PKG_2]", setRep.Findings)
	}

	// 2. `target: package` anchored to `package` line, `// pb:ignore` on `package` waives only waived file,
	//    and `--fix` edits ALL unsuppressed files in `packageFiles`.
	pkgDir := t.TempDir()
	pbtest.WriteFilesIn(t, pkgDir, map[string]string{
		"pb.yaml": "module: github.com/acme/pkgfix\nrulesets:\n  p: ./rules\n",
		"rules/p.rules.yaml": `celEnv: 1
rules:
  - id: PKG_LOWER
    kind: lint
    target: package
    severity: error
    cel: pkg == 'acme.v1'
    message: package must be acme.v1
    fix:
      replacement_cel: "'acme.v1'"
`,
		"acme/v1/a.proto": "syntax = \"proto3\";\n// pb:ignore p:PKG_LOWER\npackage Acme.V1;\nmessage A {}\n",
		"acme/v1/b.proto": "syntax = \"proto3\";\n\npackage Acme.V1;\nmessage B {}\n",
		"acme/v1/c.proto": "syntax = \"proto3\";\npackage Acme.V1;\nmessage C {}\n",
	})
	pkgRep, err := Lint(ctx, LintOptions{WorkingDir: pkgDir})
	if err != nil {
		t.Fatalf("Lint(target: package anchor): %v", err)
	}
	if len(pkgRep.Findings) != 1 || pkgRep.Findings[0].Path != "acme/v1/b.proto" || pkgRep.Findings[0].Line != 3 {
		t.Fatalf("package finding = %+v, want acme/v1/b.proto:3", pkgRep.Findings)
	}
	if len(pkgRep.Findings[0].AllFixes()) != 2 {
		t.Fatalf("expected 2 package quick-fix edits (b.proto & c.proto, excluding waived a.proto), got %+v", pkgRep.Findings[0].AllFixes())
	}
	fixRep, err := Lint(ctx, LintOptions{WorkingDir: pkgDir, Fix: true})
	if err != nil || len(fixRep.Findings) != 0 {
		t.Fatalf("Lint(--fix multi-file package) = (%+v, %v), want 0 findings", fixRep, err)
	}
	gotA, _ := os.ReadFile(filepath.Join(pkgDir, "acme/v1/a.proto"))
	gotB, _ := os.ReadFile(filepath.Join(pkgDir, "acme/v1/b.proto"))
	gotC, _ := os.ReadFile(filepath.Join(pkgDir, "acme/v1/c.proto"))
	if !strings.Contains(string(gotA), "package Acme.V1;") {
		t.Fatalf("waived a.proto was modified:\n%s", gotA)
	}
	if !strings.Contains(string(gotB), "package acme.v1;") || !strings.Contains(string(gotC), "package acme.v1;") {
		t.Fatalf("unsuppressed package files were not both fixed:\nb:\n%s\nc:\n%s", gotB, gotC)
	}

	// 2b. Inline `// pb:ignore` on package A MUST NOT mutate the uniform `files` binding seen by unrelated package B!
	isoPkgFiles := map[string][]byte{
		"acme/a/v1/a.proto": []byte("syntax = \"proto3\";\n// pb:ignore u:PKG_FILES_INTACT\npackage acme.a.v1;\nmessage A {}\n"),
		"acme/b/v1/b.proto": []byte("syntax = \"proto3\";\npackage acme.b.v1;\nmessage B {}\n"),
	}
	isoLinked, err := compileProtoByteMap(ctx, isoPkgFiles, []string{"acme/a/v1/a.proto", "acme/b/v1/b.proto"})
	if err != nil {
		t.Fatal(err)
	}
	isoEnv, _ := NewEnv(NewSet(isoLinked), nil)
	rsIsoPkg, _ := BuildRulesetFromFiles("u", "u", map[string][]byte{"u.rules.yaml": []byte(`celEnv: 1
rules:
  - id: PKG_FILES_INTACT
    kind: lint
    target: package
    severity: error
    cel: files.size() == 2 && packageFiles.size() == 1
    message: uniform files binding was mutated by another package's inline pb:ignore
`)}, nil)
	impIsoPkg := []*ImportedRuleset{{Alias: "u", Ruleset: rsIsoPkg}}
	selIsoPkg, _ := SelectRules(KindLint, impIsoPkg, SelectionConfig{})
	isoRep, err := EvaluateLint(isoEnv, []string{"acme/a/v1/a.proto", "acme/b/v1/b.proto"}, func(p string) ([]byte, error) { return isoPkgFiles[p], nil }, impIsoPkg, selIsoPkg, SuppressionConfig{})
	if err != nil || len(isoRep.Findings) != 0 {
		t.Fatalf("package // pb:ignore mutated unrelated package files binding: (%+v, %v)", isoRep, err)
	}

	// 3. Breaking `target: package` `// pb:ignore` suppresses breaking rule WITHOUT falsely triggering PACKAGE_NO_DELETE.
	brkOld := map[string][]byte{
		"acme/v1/a.proto": []byte("syntax = \"proto3\";\npackage acme.v1;\noption go_package = \"ex/old\";\n"),
	}
	brkNew := map[string][]byte{
		"acme/v1/a.proto": []byte("syntax = \"proto3\";\n// pb:ignore b:PKG_SAME_GO\npackage acme.v1;\noption go_package = \"ex/new\";\n"),
	}
	brkOldL, _ := compileProtoByteMap(ctx, brkOld, []string{"acme/v1/a.proto"})
	brkNewL, _ := compileProtoByteMap(ctx, brkNew, []string{"acme/v1/a.proto"})
	brkPkgEnv, _ := NewEnv(NewSet(brkNewL), NewSet(brkOldL))
	rsBrkPkg, _ := BuildRulesetFromFiles("b", "b", map[string][]byte{"b.rules.yaml": []byte(`celEnv: 1
rules:
  - id: PKG_NO_DEL
    kind: breaking
    target: package
    severity: error
    cel: newPackage != null
    message: package deleted
  - id: PKG_SAME_GO
    kind: breaking
    target: package
    severity: error
    cel: oldPackageFiles == null || newPackageFiles == null || options(oldPackageFiles[0])['go_package'] == options(newPackageFiles[0])['go_package']
    message: go_package changed
`)}, nil)
	impBrkPkg := []*ImportedRuleset{{Alias: "b", Ruleset: rsBrkPkg}}
	selBrkPkg, _ := SelectRules(KindBreaking, impBrkPkg, SelectionConfig{})
	brkPkgRep, err := EvaluateBreaking(brkPkgEnv, []string{"acme/v1/a.proto"}, []string{"acme/v1/a.proto"},
		func(p string) ([]byte, error) { return brkNew[p], nil },
		func(p string) ([]byte, error) { return brkOld[p], nil },
		impBrkPkg, selBrkPkg, SuppressionConfig{})
	if err != nil || len(brkPkgRep.Findings) != 0 {
		t.Fatalf("breaking package // pb:ignore = (%+v, %v), want 0 findings (no false PKG_NO_DEL)", brkPkgRep, err)
	}
	// Paired negative control: disallow_comment_ignores: true surfaces b:PKG_SAME_GO at line 3.
	brkPkgNeg, err := EvaluateBreaking(brkPkgEnv, []string{"acme/v1/a.proto"}, []string{"acme/v1/a.proto"},
		func(p string) ([]byte, error) { return brkNew[p], nil },
		func(p string) ([]byte, error) { return brkOld[p], nil },
		impBrkPkg, selBrkPkg, SuppressionConfig{DisallowCommentIgnores: true})
	if err != nil || len(brkPkgNeg.Findings) != 1 || brkPkgNeg.Findings[0].Rule != "b:PKG_SAME_GO" || brkPkgNeg.Findings[0].Line != 3 {
		t.Fatalf("breaking package disallow_comment_ignores = (%+v, %v), want [b:PKG_SAME_GO at line 3]", brkPkgNeg, err)
	}

	// 4. Bare `<TAG>` matching >1 enabled rules inside ONE ruleset is UNAMBIGUOUS (`// pb:ignore STYLE`),
	//    while multi-line formatted leaf `// pb:ignore` works and child `// pb:ignore` never leaks to container.
	rsTag, err := BuildRulesetFromFiles("st", "st", map[string][]byte{"st.rules.yaml": []byte(`celEnv: 1
rules:
  - id: F1
    kind: lint
    target: field
    severity: error
    tags: [STYLE]
    cel: case(field.name, 'snake') == field.name
    message: field must be snake_case
  - id: F2
    kind: lint
    target: field
    severity: error
    tags: [STYLE]
    cel: field.name.size() >= 3
    message: field too short
  - id: M1
    kind: lint
    target: message
    severity: error
    cel: case(message.name, 'pascal') == message.name
    message: message must be PascalCase
`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impTag := []*ImportedRuleset{{Alias: "st", Ruleset: rsTag}}
	selTag, _ := SelectRules(KindLint, impTag, SelectionConfig{})
	spanProto := map[string][]byte{
		"acme/v1/span.proto": []byte(`syntax = "proto3";
package acme.v1;

message bad_container {
  string X = 1 [
    deprecated = true,
    json_name = "x"
  ]; // pb:ignore STYLE
  string ok_field = 2; // pb:ignore M1
}
`),
	}
	spanLinked, err := compileProtoByteMap(ctx, spanProto, []string{"acme/v1/span.proto"})
	if err != nil {
		t.Fatal(err)
	}
	spanEnv, _ := NewEnv(NewSet(spanLinked), nil)
	spanRep, err := EvaluateLint(spanEnv, []string{"acme/v1/span.proto"}, func(p string) ([]byte, error) { return spanProto[p], nil }, impTag, selTag, SuppressionConfig{})
	if err != nil {
		t.Fatalf("EvaluateLint(bare tag + multi-line field): %v", err)
	}
	// `X` violated BOTH `st:F1` and `st:F2` and was suppressed via bare `STYLE` on its closing `];` line,
	// while `bad_container` STILL fails `st:M1` because child `// pb:ignore M1` must NOT leak to container!
	if len(spanRep.Findings) != 1 || spanRep.Findings[0].Rule != "st:M1" {
		t.Fatalf("bare tag + multi-line span findings = %+v, want only [st:M1]", spanRep.Findings)
	}

	// 4b. Proto2 `group` field is a braced container: inner child `// pb:ignore` MUST NOT leak upward to suppress the group!
	rsGrp, _ := BuildRulesetFromFiles("g", "g", map[string][]byte{"g.rules.yaml": []byte(`celEnv: 1
rules:
  - id: NO_GROUPS
    kind: lint
    target: field
    severity: error
    cel: field.type != 10
    message: proto2 groups are disallowed
`)}, nil)
	impGrp := []*ImportedRuleset{{Alias: "g", Ruleset: rsGrp}}
	selGrp, _ := SelectRules(KindLint, impGrp, SelectionConfig{})
	groupProto := map[string][]byte{
		"acme/v1/grp.proto": []byte(`syntax = "proto2";
package acme.v1;
message Holder {
  optional group BadGroup = 1 {
    optional string ok_inner = 2; // pb:ignore g:NO_GROUPS
  }
}
`),
	}
	grpLinked, err := compileProtoByteMap(ctx, groupProto, []string{"acme/v1/grp.proto"})
	if err != nil {
		t.Fatal(err)
	}
	grpEnv, _ := NewEnv(NewSet(grpLinked), nil)
	grpRep, err := EvaluateLint(grpEnv, []string{"acme/v1/grp.proto"}, func(p string) ([]byte, error) { return groupProto[p], nil }, impGrp, selGrp, SuppressionConfig{})
	if err != nil || len(grpRep.Findings) != 1 || grpRep.Findings[0].Rule != "g:NO_GROUPS" {
		t.Fatalf("proto2 group inner child pb:ignore leaked to group container: (%+v, %v)", grpRep, err)
	}

	// Positive control: Protobuf Editions `features.message_encoding = DELIMITED` fields and extensions
	// have `Kind() == GroupKind` with `Syntax() == Editions`, NOT braced proto2 group syntax, so
	// trailing `// pb:ignore` on the closing `];` of a multi-line option block MUST suppress them!
	rsDelim, _ := BuildRulesetFromFiles("g", "g", map[string][]byte{"g.rules.yaml": []byte(`celEnv: 1
rules:
  - id: NO_DELIMITED_FIELD
    kind: lint
    target: field
    severity: error
    cel: features(field).message_encoding != 2
    message: delimited field disallowed
  - id: NO_DELIMITED_EXT
    kind: lint
    target: extension
    severity: error
    cel: features(extension).message_encoding != 2
    message: delimited extension disallowed
`)}, nil)
	impDelim := []*ImportedRuleset{{Alias: "g", Ruleset: rsDelim}}
	selDelim, _ := SelectRules(KindLint, impDelim, SelectionConfig{})
	delimProto := map[string][]byte{
		"acme/v1/delim.proto": []byte(`edition = "2023";
package acme.v1;
message Payload {}
message Holder {
  extensions 100 to 199;
  Payload item = 1 [
    features.message_encoding = DELIMITED
  ]; // pb:ignore g:NO_DELIMITED_FIELD legacy wire encoding
}
extend Holder {
  Payload ext_item = 100 [
    features.message_encoding = DELIMITED
  ]; // pb:ignore g:NO_DELIMITED_EXT legacy wire extension
}
`),
	}
	delimLinked, err := compileProtoByteMap(ctx, delimProto, []string{"acme/v1/delim.proto"})
	if err != nil {
		t.Fatal(err)
	}
	delimEnv, _ := NewEnv(NewSet(delimLinked), nil)
	delimRep, err := EvaluateLint(delimEnv, []string{"acme/v1/delim.proto"}, func(p string) ([]byte, error) { return delimProto[p], nil }, impDelim, selDelim, SuppressionConfig{})
	if err != nil || len(delimRep.Findings) != 0 {
		t.Fatalf("Editions DELIMITED field/extension trailing ]; pb:ignore did not suppress: (%+v, %v)", delimRep, err)
	}
	// Negative control: without `// pb:ignore`, both rules fire on the DELIMITED field & extension.
	delimNoIg := map[string][]byte{
		"acme/v1/delim.proto": []byte(strings.ReplaceAll(string(delimProto["acme/v1/delim.proto"]), "pb:ignore", "note:")),
	}
	delimNoIgLinked, err := compileProtoByteMap(ctx, delimNoIg, []string{"acme/v1/delim.proto"})
	if err != nil {
		t.Fatal(err)
	}
	delimNoIgEnv, _ := NewEnv(NewSet(delimNoIgLinked), nil)
	delimNoIgRep, err := EvaluateLint(delimNoIgEnv, []string{"acme/v1/delim.proto"}, func(p string) ([]byte, error) { return delimNoIg[p], nil }, impDelim, selDelim, SuppressionConfig{})
	if err != nil || len(delimNoIgRep.Findings) != 2 {
		t.Fatalf("Editions DELIMITED without pb:ignore = (%+v, %v), want 2 findings", delimNoIgRep, err)
	}

	// 5. Malformed `// pb:ignore` directives fail closed with `ErrSuppression` symmetrically on BOTH
	//    failing AND passing declarations (in both lint and breaking)!
	for _, badLine := range []string{
		"// pb:ignore: F1",
		"// pb:ignore",
		"// pb:ignore F1, F2",
		"// pb:ignore :F1",
		"// pb:ignore st:",
	} {
		// Passing declaration: `good_name` satisfies `st:F1` and `st:F2`, yet malformed directive still fails closed!
		badSrc := fmt.Sprintf("syntax = \"proto3\";\npackage acme.v1;\nmessage Good {\n  %s\n  string good_name = 1;\n}\n", badLine)
		badMap := map[string][]byte{"acme/v1/bad.proto": []byte(badSrc)}
		badL, err := compileProtoByteMap(ctx, badMap, []string{"acme/v1/bad.proto"})
		if err != nil {
			t.Fatal(err)
		}
		badEnv, _ := NewEnv(NewSet(badL), NewSet(badL))
		if _, err := EvaluateLint(badEnv, []string{"acme/v1/bad.proto"}, func(p string) ([]byte, error) { return badMap[p], nil }, impTag, selTag, SuppressionConfig{}); !errors.Is(err, ErrSuppression) {
			t.Fatalf("lint malformed directive on passing decl %q = %v, want ErrSuppression", badLine, err)
		}
		if _, err := EvaluateBreaking(badEnv, []string{"acme/v1/bad.proto"}, []string{"acme/v1/bad.proto"},
			func(p string) ([]byte, error) { return badMap[p], nil },
			func(p string) ([]byte, error) { return badMap[p], nil },
			impBrkPkg, selBrkPkg, SuppressionConfig{}); !errors.Is(err, ErrSuppression) {
			t.Fatalf("breaking malformed directive on passing decl %q = %v, want ErrSuppression", badLine, err)
		}
	}

	// 6. `lint.ignore` and `breaking.ignore` are validated even when 0 rules are enabled.
	zeroDir := t.TempDir()
	pbtest.WriteFilesIn(t, zeroDir, map[string]string{
		"pb.yaml": "module: github.com/acme/zero\nlint:\n  enable: []\n  ignore:\n    - paths: [\"a.proto\"]\n      rules: [UNKNOWN_LINT_RULE]\nbreaking:\n  enable: []\n  ignore:\n    - paths: [\"a.proto\"]\n      rules: [UNKNOWN_BRK_RULE]\n",
		"a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
	})
	if _, err := Lint(ctx, LintOptions{WorkingDir: zeroDir}); !errors.Is(err, ErrConfig) {
		t.Fatalf("Lint with 0 rules and unknown lint.ignore rule = %v, want ErrConfig", err)
	}
	if _, err := Breaking(ctx, BreakingOptions{WorkingDir: zeroDir, Against: zeroDir}); !errors.Is(err, ErrConfig) {
		t.Fatalf("Breaking with 0 rules and unknown breaking.ignore rule = %v, want ErrConfig", err)
	}
	if _, err := EvaluateLint(spanEnv, []string{"acme/v1/span.proto"}, nil, impTag, nil, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"[bad"}}},
	}); !errors.Is(err, ErrConfig) {
		t.Fatalf("EvaluateLint(0 rules, invalid ignore) = %v, want ErrConfig", err)
	}
	if _, err := EvaluateBreaking(brkPkgEnv, []string{"acme/v1/a.proto"}, []string{"acme/v1/a.proto"}, nil, nil, impBrkPkg, nil, SuppressionConfig{
		Ignore: []config.IgnoreEntry{{Paths: []string{"a.proto"}, Rules: []string{"NO_SUCH"}}},
	}); !errors.Is(err, ErrConfig) {
		t.Fatalf("EvaluateBreaking(0 rules, invalid ignore) = %v, want ErrConfig", err)
	}
}

func TestIterativeFixConvergenceCycleNonConvergenceRuleIDsAndTestHasLine(t *testing.T) {
	ctx := context.Background()

	// 1. Overlapping 3-rule STYLE stack (`ENUM_VALUE_PREFIX` + `ENUM_VALUE_UPPER_SNAKE_CASE` + `ENUM_ZERO_VALUE_SUFFIX`)
	//    converges cleanly in 3 passes in BOTH `Lint(--fix)` AND `pb test` (`want_fixed` + `.golden`).
	styleRules := `celEnv: 1
rules:
  - id: ENUM_VALUE_PREFIX
    kind: lint
    target: enum-value
    severity: error
    cel: enumValue.name.startsWith(case(parent(enumValue).name, 'upper-snake') + '_')
    message: missing enum prefix
    fix:
      replacement_cel: "case(parent(enumValue).name, 'upper-snake') + '_' + enumValue.name"
  - id: ENUM_VALUE_UPPER_SNAKE_CASE
    kind: lint
    target: enum-value
    severity: error
    cel: case(enumValue.name, 'upper-snake') == enumValue.name
    message: must be UPPER_SNAKE_CASE
    fix:
      replacement_cel: "case(enumValue.name, 'upper-snake')"
  - id: ENUM_ZERO_VALUE_SUFFIX
    kind: lint
    target: enum-value
    severity: error
    cel: enumValue.number != 0 || enumValue.name.endsWith('_UNSPECIFIED')
    message: zero value must end in _UNSPECIFIED
    fix:
      replacement_cel: "enumValue.name + '_UNSPECIFIED'"
`
	convDir := t.TempDir()
	pbtest.WriteFilesIn(t, convDir, map[string]string{
		"pb.yaml":                    "module: github.com/acme/conv\nroot: proto\nrulesets:\n  s: ./rules\n",
		"rules/s.rules.yaml":         styleRules,
		"proto/acme/v1/status.proto": "syntax = \"proto3\";\npackage acme.v1;\nenum Status {\n  bad = 0;\n}\n",
		// `*.test.yaml` testing iterative `want_fixed`, omitted `line:` (`HasLine == false`) wildcard,
		// and wildcard-before-specific ordering without stealing.
		"rules/s.test.yaml": `cases:
  - name: iterative_style_and_hasline_wildcard
    rules: [ENUM_VALUE_PREFIX, ENUM_VALUE_UPPER_SNAKE_CASE, ENUM_ZERO_VALUE_SUFFIX]
    files:
      acme/v1/s.proto: |
        syntax = "proto3";
        package acme.v1;
        enum Status {
          bad = 0;
        }
    want:
      - rule: ENUM_VALUE_PREFIX
        path: acme/v1/s.proto
        message: missing enum prefix
      - rule: ENUM_VALUE_UPPER_SNAKE_CASE
        path: acme/v1/s.proto
        line: 4
        message: must be UPPER_SNAKE_CASE
      - rule: ENUM_ZERO_VALUE_SUFFIX
        path: acme/v1/s.proto
        message: zero value must end in _UNSPECIFIED
    want_fixed:
      acme/v1/s.proto: |
        syntax = "proto3";
        package acme.v1;
        enum Status {
          STATUS_BAD_UNSPECIFIED = 0;
        }
`,
		// `*_test.proto` with `pb fmt`-style multi-line option field trailing `// want` AND `.golden`.
		"rules/s_test.proto": `// pb:test rules: ENUM_VALUE_PREFIX, ENUM_VALUE_UPPER_SNAKE_CASE, ENUM_ZERO_VALUE_SUFFIX
syntax = "proto3";
package acme.v1;
enum Status {
  // want ENUM_VALUE_UPPER_SNAKE_CASE
  // want ENUM_ZERO_VALUE_SUFFIX
  bad = 0 [
    deprecated = true
  ]; // want ENUM_VALUE_PREFIX
}
`,
		"rules/s_test.proto.golden": `// pb:test rules: ENUM_VALUE_PREFIX, ENUM_VALUE_UPPER_SNAKE_CASE, ENUM_ZERO_VALUE_SUFFIX
syntax = "proto3";
package acme.v1;
enum Status {
  // want ENUM_VALUE_UPPER_SNAKE_CASE
  // want ENUM_ZERO_VALUE_SUFFIX
  STATUS_BAD_UNSPECIFIED = 0 [
    deprecated = true
  ]; // want ENUM_VALUE_PREFIX
}
`,
	})

	convRep, err := Lint(ctx, LintOptions{WorkingDir: convDir, Fix: true})
	if err != nil || len(convRep.Findings) != 0 {
		t.Fatalf("Lint(--fix iterative STYLE) = (%+v, %v), want 0 findings", convRep, err)
	}
	fixedStatus, _ := os.ReadFile(filepath.Join(convDir, "proto/acme/v1/status.proto"))
	if !strings.Contains(string(fixedStatus), "STATUS_BAD_UNSPECIFIED = 0;") {
		t.Fatalf("unexpected converged status.proto:\n%s", fixedStatus)
	}
	sum, err := RunTests(ctx, TestOptions{WorkingDir: convDir, Targets: []string{"./rules"}})
	if err != nil || sum.Passed != 2 || sum.Failed != 0 {
		t.Fatalf("RunTests(iterative want_fixed + multi-line want + HasLine) = (%+v, %v)", sum, err)
	}

	// Paired negative control for `HasLine`: explicit wrong `line:` MUST fail, and wildcard-before-specific
	// with 2 findings at lines 3 & 5 matches cleanly.
	hasLineDir := t.TempDir()
	pbtest.WriteFilesIn(t, hasLineDir, map[string]string{
		"pb.yaml": "module: github.com/acme/hl\n",
		"r.rules.yaml": `celEnv: 1
rules:
  - id: BAD_MSG
    kind: lint
    target: message
    severity: error
    cel: "false"
    message: bad msg
`,
		"r.test.yaml": `cases:
  - name: wildcard_before_specific_passes
    files:
      a.proto: |
        syntax = "proto3";
        package acme.v1;
        message First {}
        message Second {}
    want:
      - rule: BAD_MSG
        path: a.proto
        message: bad msg
      - rule: BAD_MSG
        path: a.proto
        line: 4
        message: bad msg
  - name: wrong_explicit_line_fails
    files:
      a.proto: |
        syntax = "proto3";
        package acme.v1;
        message First {}
    want:
      - rule: BAD_MSG
        path: a.proto
        line: 99
        message: bad msg
`,
	})
	hlSum, hlErr := RunTests(ctx, TestOptions{WorkingDir: hasLineDir})
	if !errors.Is(hlErr, ErrTestFailure) || hlSum.Passed != 1 || hlSum.Failed != 1 {
		t.Fatalf("HasLine positive+negative = (passed=%d failed=%d err=%v), want passed=1 failed=1 ErrTestFailure", hlSum.Passed, hlSum.Failed, hlErr)
	}

	// 2. Oscillation / cycle fails closed with `ErrFixConflict` naming BOTH rules and zero disk writes!
	cycDir := t.TempDir()
	origCycProto := "syntax = \"proto3\";\npackage acme.v1;\nmessage Foo {}\n"
	pbtest.WriteFilesIn(t, cycDir, map[string]string{
		"pb.yaml": "module: github.com/acme/cyc\nrulesets:\n  c: ./rules\n",
		"rules/c.rules.yaml": `celEnv: 1
rules:
  - id: FLIP_TO_BAR
    kind: lint
    target: message
    severity: error
    cel: message.name != 'Foo'
    message: rename Foo to Bar
    fix:
      replacement_cel: "'Bar'"
  - id: FLIP_TO_FOO
    kind: lint
    target: message
    severity: error
    cel: message.name != 'Bar'
    message: rename Bar to Foo
    fix:
      replacement_cel: "'Foo'"
`,
		"a.proto": origCycProto,
	})
	_, cycErr := Lint(ctx, LintOptions{WorkingDir: cycDir, Fix: true})
	if !errors.Is(cycErr, ErrFixConflict) || !strings.Contains(cycErr.Error(), "oscillated") || !strings.Contains(cycErr.Error(), "c:FLIP_TO_BAR") || !strings.Contains(cycErr.Error(), "c:FLIP_TO_FOO") {
		t.Fatalf("oscillating --fix = %v, want immediate oscillation ErrFixConflict naming both rules", cycErr)
	}
	if afterCyc, _ := os.ReadFile(filepath.Join(cycDir, "a.proto")); string(afterCyc) != origCycProto {
		t.Fatalf("oscillating --fix modified disk:\n%s", afterCyc)
	}

	// 3. Non-convergence past 8 passes fails closed with `ErrFixConflict` naming offending rule and zero disk writes!
	growDir := t.TempDir()
	origGrowProto := "syntax = \"proto3\";\npackage acme.v1;\nmessage M {}\n"
	pbtest.WriteFilesIn(t, growDir, map[string]string{
		"pb.yaml": "module: github.com/acme/grow\nrulesets:\n  g: ./rules\n",
		"rules/g.rules.yaml": `celEnv: 1
rules:
  - id: GROW_FOREVER
    kind: lint
    target: message
    severity: error
    cel: "false"
    message: keep growing
    fix:
      replacement_cel: "message.name + 'X'"
`,
		"a.proto": origGrowProto,
	})
	_, growErr := Lint(ctx, LintOptions{WorkingDir: growDir, Fix: true})
	if !errors.Is(growErr, ErrFixConflict) || !strings.Contains(growErr.Error(), "g:GROW_FOREVER") {
		t.Fatalf("non-converging --fix = %v, want ErrFixConflict naming g:GROW_FOREVER", growErr)
	}
	if afterGrow, _ := os.ReadFile(filepath.Join(growDir, "a.proto")); string(afterGrow) != origGrowProto {
		t.Fatalf("non-converging --fix modified disk:\n%s", afterGrow)
	}

	// Exact boundary: an 8-pass chain (`M` -> `MXXXXXXXX`) converges cleanly on pass 8.
	eightDir := t.TempDir()
	pbtest.WriteFilesIn(t, eightDir, map[string]string{
		"pb.yaml": "module: github.com/acme/eight\nrulesets:\n  e: ./rules\n",
		"rules/e.rules.yaml": `celEnv: 1
rules:
  - id: GROW_TO_NINE
    kind: lint
    target: message
    severity: error
    cel: message.name.size() >= 9
    message: must have length >= 9
    fix:
      replacement_cel: "message.name + 'X'"
`,
		"a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage M {}\n",
	})
	eightRep, err := Lint(ctx, LintOptions{WorkingDir: eightDir, Fix: true})
	if err != nil || len(eightRep.Findings) != 0 {
		t.Fatalf("8-pass boundary --fix = (%+v, %v), want 0 findings", eightRep, err)
	}
	if gotEight, _ := os.ReadFile(filepath.Join(eightDir, "a.proto")); !strings.Contains(string(gotEight), "message MXXXXXXXX {}") {
		t.Fatalf("8-pass boundary fixed content = %q", gotEight)
	}

	// 4. Direct `ComputeFixedFiles` includes offending rule IDs in conflict, out-of-bounds, and invalid-syntax errors.
	raw := []byte("syntax = \"proto3\";\nmessage Foo {}\n")
	lookup := func(string) ([]byte, error) { return raw, nil }
	_, confErr := ComputeFixedFiles([]Finding{
		{Rule: "r:FIRST", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartLine: 2, StartCol: 9, StartByte: 27, EndByte: 30, NewText: "Bar"}},
		{Rule: "r:SECOND", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartLine: 2, StartCol: 9, StartByte: 27, EndByte: 30, NewText: "Baz"}},
	}, lookup)
	if !errors.Is(confErr, ErrFixConflict) || !strings.Contains(confErr.Error(), "r:FIRST") || !strings.Contains(confErr.Error(), "r:SECOND") {
		t.Fatalf("ComputeFixedFiles conflict err = %v, want both rule IDs", confErr)
	}
	_, oobErr := ComputeFixedFiles([]Finding{
		{Rule: "r:OOB_RULE", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartByte: 0, EndByte: 999, NewText: "X"}},
	}, lookup)
	if !errors.Is(oobErr, ErrFixConflict) || !strings.Contains(oobErr.Error(), "r:OOB_RULE") {
		t.Fatalf("ComputeFixedFiles oob err = %v, want r:OOB_RULE", oobErr)
	}
	_, synErr := ComputeFixedFiles([]Finding{
		{Rule: "r:BAD_SYNTAX", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartByte: 27, EndByte: 30, NewText: "123???"}},
	}, lookup)
	if !errors.Is(synErr, ErrEval) || !strings.Contains(synErr.Error(), "r:BAD_SYNTAX") {
		t.Fatalf("ComputeFixedFiles syntax err = %v, want r:BAD_SYNTAX", synErr)
	}

	// 5. Overlapping zero-length insertions at the same offset (and `[k..k)` overlapping `[k..m)`) fail closed
	//    with `ErrFixConflict` instead of silently concatenating.
	for _, tc := range []struct {
		name  string
		edits []Finding
	}{
		{
			name: "two_insertions_same_offset",
			edits: []Finding{
				{Rule: "r:INS1", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartLine: 1, StartCol: 1, StartByte: 0, EndByte: 0, NewText: "// A\n"}},
				{Rule: "r:INS2", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartLine: 1, StartCol: 1, StartByte: 0, EndByte: 0, NewText: "// B\n"}},
			},
		},
		{
			name: "insertion_overlaps_replacement_start",
			edits: []Finding{
				{Rule: "r:INS1", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartLine: 1, StartCol: 1, StartByte: 0, EndByte: 0, NewText: "// A\n"}},
				{Rule: "r:REP1", Path: "a.proto", Fix: &TextEdit{Path: "a.proto", StartLine: 1, StartCol: 1, StartByte: 0, EndByte: 6, NewText: "syntax"}},
			},
		},
	} {
		// Make `REP1` non-no-op (`"edition"` instead of `"syntax"`).
		if tc.name == "insertion_overlaps_replacement_start" {
			tc.edits[1].Fix.NewText = "edition"
		}
		if _, err := ComputeFixedFiles(tc.edits, lookup); !errors.Is(err, ErrFixConflict) {
			t.Fatalf("ComputeFixedFiles(%s) = %v, want ErrFixConflict", tc.name, err)
		}
	}

	// 6. Semantic link error on pass 2 (`message foo` renamed to duplicate `message Foo`) reports `--fix`,
	//    offending rule ID, and leaves disk untouched.
	dupDir := t.TempDir()
	origDupProto := "syntax = \"proto3\";\npackage acme.v1;\nmessage foo {}\nmessage Foo {}\n"
	pbtest.WriteFilesIn(t, dupDir, map[string]string{
		"pb.yaml": "module: github.com/acme/dupfix\nrulesets:\n  d: ./rules\n",
		"rules/d.rules.yaml": `celEnv: 1
rules:
  - id: MSG_PASCAL
    kind: lint
    target: message
    severity: error
    cel: case(message.name, 'pascal') == message.name
    message: message must be PascalCase
    fix:
      replacement_cel: "case(message.name, 'pascal')"
`,
		"a.proto": origDupProto,
	})
	_, dupErr := Lint(ctx, LintOptions{WorkingDir: dupDir, Fix: true})
	if dupErr == nil || !strings.Contains(dupErr.Error(), "d:MSG_PASCAL") || !strings.Contains(dupErr.Error(), "no files were modified") {
		t.Fatalf("semantic pass-2 --fix error = %v, want rule ID + no-files-modified context", dupErr)
	}
	if afterDup, _ := os.ReadFile(filepath.Join(dupDir, "a.proto")); string(afterDup) != origDupProto {
		t.Fatalf("semantic pass-2 --fix modified disk:\n%s", afterDup)
	}

	// 7. Exact bipartite matching in `compareExpectedFindings` handles incomparable constraint pairs
	//    (`{line: 3}` alongside `{column: 1}` matched against `3:1` and `3:5`).
	incompGot := []Finding{
		{Rule: "R", Severity: SeverityError, Path: "a.proto", Line: 3, Column: 1, Message: "m"},
		{Rule: "R", Severity: SeverityError, Path: "a.proto", Line: 3, Column: 5, Message: "m"},
	}
	incompWant := []expectedDiag{
		{Rule: "R", Severity: SeverityError, Path: "a.proto", HasLine: true, Line: 3, HasMessage: true, Message: "m"},
		{Rule: "R", Severity: SeverityError, Path: "a.proto", HasColumn: true, Column: 1, HasMessage: true, Message: "m"},
	}
	if fails := compareExpectedFindings(incompGot, incompWant); len(fails) != 0 {
		t.Fatalf("bipartite compareExpectedFindings(incomparable constraints) failed: %v", fails)
	}
}

func TestPackageQuickFixAtomicity(t *testing.T) {
	ctx := context.Background()
	pkgRule := `celEnv: 1
rules:
  - id: PKG_LOWER
    kind: lint
    target: package
    severity: error
    cel: pkg == 'acme.v1'
    message: package must be acme.v1
    fix:
      replacement_cel: "'acme.v1'"
`

	// 1. Owned + local `replace` dependency sharing one package: `pb lint --fix` must refuse
	//    to split the package (zero files modified, neither owned nor dep touched).
	repRoot := t.TempDir()
	origA := "syntax = \"proto3\";\npackage Acme.V1;\nmessage A {}\n"
	origB := "syntax = \"proto3\";\npackage Acme.V1;\nmessage B {}\n"
	pbtest.WriteFilesIn(t, repRoot, map[string]string{
		"dep/pb.yaml":         "module: github.com/acme/dep\n",
		"dep/acme/v1/b.proto": origB,
		"app/pb.yaml": `module: github.com/acme/app
deps:
  github.com/acme/dep: v0.1.0
replace:
  github.com/acme/dep: ../dep
rulesets:
  p: ./rules
lint:
  inputs:
    - module: github.com/acme/app
    - module: github.com/acme/dep
`,
		"app/rules/p.rules.yaml": pkgRule,
		"app/acme/v1/a.proto":    origA,
	})
	repDep, err := Lint(ctx, LintOptions{WorkingDir: filepath.Join(repRoot, "app"), Fix: true})
	if err != nil {
		t.Fatalf("Lint(--fix, owned+replace dep): %v", err)
	}
	if len(repDep.Findings) != 1 || repDep.Findings[0].Rule != "p:PKG_LOWER" {
		t.Fatalf("expected 1 p:PKG_LOWER finding, got %+v", repDep.Findings)
	}
	if len(repDep.FixedFiles) != 0 || len(repDep.ModifiedHost) != 0 {
		t.Fatalf("expected zero modified files for split owned+dep package, got FixedFiles=%v ModifiedHost=%v", repDep.FixedFiles, repDep.ModifiedHost)
	}
	if gotA, _ := os.ReadFile(filepath.Join(repRoot, "app/acme/v1/a.proto")); string(gotA) != origA {
		t.Fatalf("owned a.proto was partially rewritten:\n%s", gotA)
	}
	if gotB, _ := os.ReadFile(filepath.Join(repRoot, "dep/acme/v1/b.proto")); string(gotB) != origB {
		t.Fatalf("dep b.proto was modified:\n%s", gotB)
	}

	// 2. Owned + `.binpb` descriptor set sharing one package: `locateFinding` must omit partial
	//    `Fix` when any package file lacks source bytes, and `--fix` must leave owned file untouched.
	binRoot := t.TempDir()
	fds := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    proto.String("acme/v1/b.proto"),
				Package: proto.String("Acme.V1"),
				Syntax:  proto.String("proto3"),
				MessageType: []*descriptorpb.DescriptorProto{
					{Name: proto.String("B")},
				},
			},
		},
	}
	rawBinPB, err := proto.Marshal(fds)
	if err != nil {
		t.Fatalf("marshal binpb: %v", err)
	}
	pbtest.WriteFilesIn(t, binRoot, map[string]string{
		"pb.yaml": `module: github.com/acme/binpkg
rulesets:
  p: ./rules
lint:
  inputs:
    - module: github.com/acme/binpkg
    - descriptor_set: ext.binpb
`,
		"rules/p.rules.yaml": pkgRule,
		"acme/v1/a.proto":    origA,
	})
	if err := os.WriteFile(filepath.Join(binRoot, "ext.binpb"), rawBinPB, 0o644); err != nil {
		t.Fatalf("write ext.binpb: %v", err)
	}
	repBin, err := Lint(ctx, LintOptions{WorkingDir: binRoot, Fix: true})
	if err != nil {
		t.Fatalf("Lint(--fix, owned+binpb): %v", err)
	}
	if len(repBin.Findings) != 1 || repBin.Findings[0].Rule != "p:PKG_LOWER" {
		t.Fatalf("expected 1 p:PKG_LOWER finding for owned+binpb, got %+v", repBin.Findings)
	}
	if repBin.Findings[0].Fix != nil || len(repBin.Findings[0].AdditionalFixes) != 0 {
		t.Fatalf("expected nil Fix when package includes .binpb file, got Fix=%+v Additional=%+v", repBin.Findings[0].Fix, repBin.Findings[0].AdditionalFixes)
	}
	if len(repBin.FixedFiles) != 0 {
		t.Fatalf("expected zero FixedFiles for owned+binpb, got %v", repBin.FixedFiles)
	}
	if gotA, _ := os.ReadFile(filepath.Join(binRoot, "acme/v1/a.proto")); string(gotA) != origA {
		t.Fatalf("owned a.proto was rewritten despite .binpb sibling:\n%s", gotA)
	}

	// 3. Direct `applyFixPass(..., deferOverlaps=true)` atomicity:
	//    (a) When `FILE_HEADER` overlaps `a.proto` of a 2-file `PKG_LOWER` group `[a.proto, b.proto]`,
	//        Pass 1 applies ONLY `FILE_HEADER` and leaves `b.proto` completely untouched.
	//    (b) When Group 1 overlaps ONLY the second file (`b.proto`) of Group 2 `[a.proto, b.proto]`,
	//        Group 2's edit on `a.proto` is discarded atomically as well.
	srcMap := map[string][]byte{
		"a.proto": []byte(origA),
		"b.proto": []byte(origB),
	}
	lookup := func(p string) ([]byte, error) {
		if b, ok := srcMap[p]; ok {
			return b, nil
		}
		return nil, os.ErrNotExist
	}
	aPkgStart := strings.Index(origA, "Acme.V1")
	bPkgStart := strings.Index(origB, "Acme.V1")

	patched1, rules1, err := applyFixPass([]Finding{
		{
			Rule: "r:FILE_HEADER",
			Path: "a.proto",
			Fix: &TextEdit{
				Path:      "a.proto",
				StartByte: 0,
				EndByte:   len(origA),
				NewText:   "// header\n" + origA,
			},
		},
		{
			Rule: "r:PKG_LOWER",
			Path: "a.proto",
			Fix: &TextEdit{
				Path:      "a.proto",
				StartByte: aPkgStart,
				EndByte:   aPkgStart + len("Acme.V1"),
				NewText:   "acme.v1",
			},
			AdditionalFixes: []TextEdit{
				{
					Path:      "b.proto",
					StartByte: bPkgStart,
					EndByte:   bPkgStart + len("Acme.V1"),
					NewText:   "acme.v1",
				},
			},
		},
	}, lookup, true)
	if err != nil {
		t.Fatalf("applyFixPass(a-overlap): %v", err)
	}
	if _, bTouched := patched1["b.proto"]; bTouched {
		t.Fatalf("expected b.proto to be deferred atomically with a.proto, got patched b.proto:\n%s", patched1["b.proto"])
	}
	if string(patched1["a.proto"]) != "// header\n"+origA || !slices.Equal(rules1, []string{"r:FILE_HEADER"}) {
		t.Fatalf("pass 1 got patched=%q rules=%v", patched1["a.proto"], rules1)
	}

	patched2, rules2, err := applyFixPass([]Finding{
		{
			Rule: "r:FIRST_BOTH",
			Path: "a.proto",
			Fix: &TextEdit{
				Path:      "a.proto",
				StartByte: 0,
				EndByte:   0,
				NewText:   "// a-hdr\n",
			},
			AdditionalFixes: []TextEdit{
				{
					Path:      "b.proto",
					StartByte: 0,
					EndByte:   len(origB),
					NewText:   "// b-hdr\n" + origB,
				},
			},
		},
		{
			Rule: "r:PKG_LOWER",
			Path: "a.proto",
			Fix: &TextEdit{
				Path:      "a.proto",
				StartByte: aPkgStart,
				EndByte:   aPkgStart + len("Acme.V1"),
				NewText:   "acme.v1",
			},
			AdditionalFixes: []TextEdit{
				{
					Path:      "b.proto",
					StartByte: bPkgStart,
					EndByte:   bPkgStart + len("Acme.V1"),
					NewText:   "acme.v1",
				},
			},
		},
	}, lookup, true)
	if err != nil {
		t.Fatalf("applyFixPass(b-overlap): %v", err)
	}
	if strings.Contains(string(patched2["a.proto"]), "acme.v1") || !slices.Equal(rules2, []string{"r:FIRST_BOTH"}) {
		t.Fatalf("expected r:PKG_LOWER to be deferred atomically when only b.proto conflicted; a.proto=%q rules=%v", patched2["a.proto"], rules2)
	}

	// 4. End-to-end iterative `Lint(--fix)`: `FILE_HEADER` (`target: file` `[0..len)` on `a.proto`)
	//    plus 2-file `PKG_LOWER` (`target: package`) converges cleanly across 2 passes without splitting the package.
	iterDir := t.TempDir()
	pbtest.WriteFilesIn(t, iterDir, map[string]string{
		"pb.yaml": "module: github.com/acme/iterpkg\nrulesets:\n  p: ./rules\n",
		"rules/p.rules.yaml": `celEnv: 1
rules:
  - id: FILE_EDITION
    kind: lint
    target: file
    severity: error
    cel: file.name != 'acme/v1/a.proto' || syntax(file) == 'editions'
    message: a.proto must use edition 2023
    fix:
      replacement_cel: |
        "edition = \"2023\";\npackage " + file.package + ";\nmessage A {}\n"
  - id: PKG_LOWER
    kind: lint
    target: package
    severity: error
    cel: pkg == 'acme.v1'
    message: package must be acme.v1
    fix:
      replacement_cel: "'acme.v1'"
`,
		"acme/v1/a.proto": origA,
		"acme/v1/b.proto": origB,
	})
	iterRep, err := Lint(ctx, LintOptions{WorkingDir: iterDir, Fix: true})
	if err != nil {
		t.Fatalf("Lint(--fix, iterative file+package overlap): %v", err)
	}
	if len(iterRep.Findings) != 0 {
		t.Fatalf("expected 0 findings after iterative convergence, got %+v", iterRep.Findings)
	}
	gotIterA, _ := os.ReadFile(filepath.Join(iterDir, "acme/v1/a.proto"))
	gotIterB, _ := os.ReadFile(filepath.Join(iterDir, "acme/v1/b.proto"))
	if !strings.Contains(string(gotIterA), `edition = "2023";`) || !strings.Contains(string(gotIterA), "package acme.v1;") {
		t.Fatalf("converged a.proto unexpected:\n%s", gotIterA)
	}
	if !strings.Contains(string(gotIterB), "package acme.v1;") {
		t.Fatalf("converged b.proto unexpected:\n%s", gotIterB)
	}

	// 5. Intra-finding no-op + overlapping edit symmetry in `ComputeFixedFiles`:
	//    both `[no-op earlier, real later]` and `[real earlier, no-op later]` succeed identically.
	symSrc := "syntax = \"proto3\";\npackage acme.v1;\nmessage Foo {}\n"
	symLookup := func(string) ([]byte, error) { return []byte(symSrc), nil }
	msgStart := strings.Index(symSrc, "message Foo")
	fooStart := strings.Index(symSrc, "Foo")
	for _, tc := range []struct {
		name string
		f    Finding
	}{
		{
			name: "noop_before_real",
			f: Finding{
				Rule: "r:SYM",
				Path: "a.proto",
				Fix: &TextEdit{
					Path:      "a.proto",
					StartByte: msgStart,
					EndByte:   fooStart + 3,
					NewText:   "message Foo", // no-op
				},
				AdditionalFixes: []TextEdit{
					{
						Path:      "a.proto",
						StartByte: fooStart,
						EndByte:   fooStart + 3,
						NewText:   "Bar",
					},
				},
			},
		},
		{
			name: "real_before_noop",
			f: Finding{
				Rule: "r:SYM",
				Path: "a.proto",
				Fix: &TextEdit{
					Path:      "a.proto",
					StartByte: msgStart,
					EndByte:   fooStart + 3,
					NewText:   "message Bar",
				},
				AdditionalFixes: []TextEdit{
					{
						Path:      "a.proto",
						StartByte: fooStart,
						EndByte:   fooStart + 3,
						NewText:   "Foo", // no-op inside earlier real edit
					},
				},
			},
		},
	} {
		out, err := ComputeFixedFiles([]Finding{tc.f}, symLookup)
		if err != nil {
			t.Fatalf("ComputeFixedFiles(%s): %v", tc.name, err)
		}
		if !strings.Contains(string(out["a.proto"]), "message Bar {}") {
			t.Fatalf("ComputeFixedFiles(%s) got %q", tc.name, out["a.proto"])
		}
	}

	// 6. Standalone `// want` comment line inside a multi-line leaf option block remaps
	//    to the leaf declaration's start line (matching `// pb:ignore` behavior).
	wantDir := t.TempDir()
	pbtest.WriteFilesIn(t, wantDir, map[string]string{
		"pb.yaml": "module: github.com/acme/wantml\n",
		"f.rules.yaml": `celEnv: 1
rules:
  - id: FIELD_SNAKE
    kind: lint
    target: field
    severity: error
    cel: field.name == case(field.name, 'snake')
    message: field must be snake_case
`,
		"f_test.proto": `// pb:test rules: FIELD_SNAKE
syntax = "proto3";
package acme.v1;
message M {
  string badName = 1 [
    // want FIELD_SNAKE
    deprecated = true
  ];
}
`,
	})
	wantSum, err := RunTests(ctx, TestOptions{WorkingDir: wantDir})
	if err != nil {
		t.Fatalf("RunTests(standalone // want in multi-line option): %v", err)
	}
	if wantSum.Passed != 1 || wantSum.Failed != 0 {
		t.Fatalf("RunTests(standalone // want in multi-line option) = %+v, want 1 passed 0 failed", wantSum)
	}
}
