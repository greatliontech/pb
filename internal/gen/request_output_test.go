package gen

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/greatliontech/ocifs"
	protoplugin "github.com/greatliontech/protoc-go/plugin"
	"github.com/greatliontech/protoc-go/wkt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/pluginpb"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/pbtest/ocitest"
	"github.com/greatliontech/pb/internal/schema"
)

// pluginHelperSource is a self-contained static (`CGO_ENABLED=0`) Protobuf code
// generator plugin used in real `sandbox` and `ocifs` end-to-end tests.
// Behavior is controlled deterministically via `CodeGeneratorRequest.parameter`.
const pluginHelperSource = `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
)

type summaryDoc struct {
	Parameter        string            ` + "`json:\"parameter\"`" + `
	FileToGenerate   []string          ` + "`json:\"file_to_generate\"`" + `
	ProtoFiles       []string          ` + "`json:\"proto_files\"`" + `
	SourceDescs      []string          ` + "`json:\"source_descs\"`" + `
	GoPackages       map[string]string ` + "`json:\"go_packages\"`" + `
	JavaPackages     map[string]string ` + "`json:\"java_packages\"`" + `
	EnvKeys          []string          ` + "`json:\"env_keys\"`" + `
	Hostname         string            ` + "`json:\"hostname\"`" + `
	DialBlocked      bool              ` + "`json:\"dial_blocked\"`" + `
	ProbePathMissing bool              ` + "`json:\"probe_path_missing\"`" + `
	ProbeReadBlocked bool              ` + "`json:\"probe_read_blocked\"`" + `
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
		os.Exit(2)
	}
	var req pluginpb.CodeGeneratorRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		fmt.Fprintf(os.Stderr, "unmarshal request: %v\n", err)
		os.Exit(2)
	}

	params := make(map[string]string)
	if req.Parameter != nil && *req.Parameter != "" {
		for _, kv := range strings.Split(*req.Parameter, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				params[k] = v
			} else {
				params[kv] = "true"
			}
		}
	}

	if sleepMS := params["sleep_ms"]; sleepMS != "" {
		if ms, err := strconv.Atoi(sleepMS); err == nil && ms > 0 {
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
	}
	if exitStr := params["exit"]; exitStr != "" {
		code, _ := strconv.Atoi(exitStr)
		fmt.Fprintf(os.Stderr, "requested exit %d\n", code)
		os.Exit(code)
	}

	features := uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL | pluginpb.CodeGeneratorResponse_FEATURE_SUPPORTS_EDITIONS)
	if params["no_editions"] == "true" {
		features = uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL)
	}
	if params["no_optional"] == "true" {
		features = 0
	}
	if params["bad_features"] == "true" {
		features = 0x80
	}

	minEd := int32(descriptorpb.Edition_EDITION_PROTO2)
	maxEd := int32(descriptorpb.Edition_EDITION_MAX)
	resp := &pluginpb.CodeGeneratorResponse{
		SupportedFeatures: proto.Uint64(features),
		MinimumEdition:    proto.Int32(minEd),
		MaximumEdition:    proto.Int32(maxEd),
	}

	if errMsg, hasErr := params["plugin_error"]; hasErr {
		resp.Error = proto.String(errMsg)
		writeResp(resp)
		return
	}

	if insTarget := params["insert_file"]; insTarget != "" {
		marker := params["insert_point"]
		text := strings.ReplaceAll(params["insert_text"], "\\n", "\n")
		resp.File = append(resp.File, &pluginpb.CodeGeneratorResponse_File{
			Name:           proto.String(insTarget),
			InsertionPoint: proto.String(marker),
			Content:        proto.String(text),
		})
		writeResp(resp)
		return
	}

	if badFile := params["emit_raw_name"]; badFile != "" {
		resp.File = append(resp.File, &pluginpb.CodeGeneratorResponse_File{
			Name:    proto.String(badFile),
			Content: proto.String("x"),
		})
		writeResp(resp)
		return
	}

	// Probe sandbox isolation facts when requested.
	dialBlocked := false
	if dialAddr := params["probe_dial"]; dialAddr != "" {
		c, dErr := net.DialTimeout("tcp", dialAddr, 150*time.Millisecond)
		if dErr != nil {
			dialBlocked = true
		} else {
			_ = c.Close()
		}
	}
	probeMissing := false
	probeReadBlocked := false
	if probePath := params["probe_path"]; probePath != "" {
		if _, sErr := os.Stat(probePath); sErr != nil {
			probeMissing = true
		}
		if _, rErr := os.ReadFile(probePath); rErr != nil {
			probeReadBlocked = true
		}
	}

	var envKeys []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		envKeys = append(envKeys, k)
	}
	hn, _ := os.Hostname()

	doc := summaryDoc{
		Parameter:        req.GetParameter(),
		FileToGenerate:   req.GetFileToGenerate(),
		GoPackages:       make(map[string]string),
		JavaPackages:     make(map[string]string),
		EnvKeys:          envKeys,
		Hostname:         hn,
		DialBlocked:      dialBlocked,
		ProbePathMissing: probeMissing,
		ProbeReadBlocked: probeReadBlocked,
	}
	for _, fp := range req.GetProtoFile() {
		doc.ProtoFiles = append(doc.ProtoFiles, fp.GetName())
		if gp := fp.GetOptions().GetGoPackage(); gp != "" {
			doc.GoPackages[fp.GetName()] = gp
		}
		if jp := fp.GetOptions().GetJavaPackage(); jp != "" {
			doc.JavaPackages[fp.GetName()] = jp
		}
	}
	for _, sd := range req.GetSourceFileDescriptors() {
		doc.SourceDescs = append(doc.SourceDescs, sd.GetName())
	}

	outName := params["out_file"]
	if outName == "" {
		outName = "summary.json"
	}
	bodyBytes, _ := json.MarshalIndent(doc, "", "  ")
	content := string(bodyBytes) + "\n"
	if marker := params["with_marker"]; marker != "" {
		indent := strings.Repeat(" ", 2)
		content = "// header\n" + indent + "// @@protoc_insertion_point(" + marker + ")\n" + content
	}

	if params["chunked"] == "true" && len(content) > 4 {
		mid := len(content) / 2
		resp.File = append(resp.File,
			&pluginpb.CodeGeneratorResponse_File{
				Name:    proto.String(outName),
				Content: proto.String(content[:mid]),
			},
			&pluginpb.CodeGeneratorResponse_File{
				Content: proto.String(content[mid:]),
			},
		)
	} else {
		resp.File = append(resp.File, &pluginpb.CodeGeneratorResponse_File{
			Name:    proto.String(outName),
			Content: proto.String(content),
		})
	}
	writeResp(resp)
}

func writeResp(resp *pluginpb.CodeGeneratorResponse) {
	out, err := proto.Marshal(resp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal response: %v\n", err)
		os.Exit(2)
	}
	_, _ = os.Stdout.Write(out)
}
`

var (
	helperOnce sync.Once
	helperDir  string
	helperExe  string
	helperErr  error
)

func buildStaticTestPluginBinary(t testing.TB) string {
	t.Helper()
	helperOnce.Do(func() {
		var dir string
		dir, helperErr = os.MkdirTemp("", "pb-gen-testplugin-*")
		if helperErr != nil {
			return
		}
		helperDir = dir
		srcPath := filepath.Join(dir, "main.go")
		if helperErr = os.WriteFile(srcPath, []byte(pluginHelperSource), 0o644); helperErr != nil {
			return
		}
		binName := "protoc-gen-pbtest"
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		outBin := filepath.Join(dir, binName)

		repoRoot, wErr := os.Getwd()
		if wErr != nil {
			helperErr = wErr
			return
		}
		// Resolve repo root containing go.mod.
		for {
			if _, sErr := os.Stat(filepath.Join(repoRoot, "go.mod")); sErr == nil {
				break
			}
			parent := filepath.Dir(repoRoot)
			if parent == repoRoot {
				break
			}
			repoRoot = parent
		}

		goCacheBytes, _ := exec.Command("go", "env", "GOCACHE").Output()
		goCache := strings.TrimSpace(string(goCacheBytes))

		cmd := exec.Command("go", "build", "-trimpath", "-o", outBin, srcPath)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if goCache != "" {
			cmd.Env = append(cmd.Env, "GOCACHE="+goCache)
		}
		if out, bErr := cmd.CombinedOutput(); bErr != nil {
			helperErr = fmt.Errorf("building static test plugin: %w: %s", bErr, out)
			return
		}
		helperExe = outBin
	})
	if helperErr != nil {
		t.Fatal(helperErr)
	}
	return helperExe
}

func buildStaticLinuxTestPluginBinary(t testing.TB, arch string) string {
	t.Helper()
	if runtime.GOOS == "linux" && runtime.GOARCH == arch {
		return buildStaticTestPluginBinary(t)
	}
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(srcPath, []byte(pluginHelperSource), 0o644); err != nil {
		t.Fatal(err)
	}
	outBin := filepath.Join(dir, "protoc-gen-pbtest")
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, sErr := os.Stat(filepath.Join(repoRoot, "go.mod")); sErr == nil {
			break
		}
		parent := filepath.Dir(repoRoot)
		if parent == repoRoot {
			break
		}
		repoRoot = parent
	}
	goCacheBytes, _ := exec.Command("go", "env", "GOCACHE").Output()
	goCache := strings.TrimSpace(string(goCacheBytes))
	cmd := exec.Command("go", "build", "-trimpath", "-o", outBin, srcPath)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if goCache != "" {
		cmd.Env = append(cmd.Env, "GOCACHE="+goCache)
	}
	if out, bErr := cmd.CombinedOutput(); bErr != nil {
		t.Fatalf("building static linux/%s test plugin: %v: %s", arch, bErr, out)
	}
	return outBin
}

func TestMain(m *testing.M) {
	pbtest.ConfigureFlagsAndEnv()
	code := m.Run()
	if helperDir != "" {
		_ = os.RemoveAll(helperDir)
	}
	os.Exit(code)
}

// --- `REQ-codegen-inputs`: Unified Generation Inputs, Jobs & Consumer Manifests ---

func TestUnifiedGenerationInputsAndJobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)

	// 1. `.proto`-less consumer manifest without `module` and without `inputs` MUST fail closed.
	badDir := t.TempDir()
	pbtest.WriteFilesIn(t, badDir, map[string]string{
		"pb.yaml": "module: github.com/acme/temp\n",
	})
	badWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: badDir})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ResolveInputs(ctx, InputOptions{
		World:    badWorld,
		BaseDir:  badDir,
		Manifest: &config.Manifest{}, // module omitted, inputs empty
	})
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("expected ErrConfig when module is omitted and inputs is empty, got %v", err)
	}

	// 2. Multi-member `pb.work` workspace combining:
	//    - Schema-owning module `apis` (`module: github.com/acme/apis`, `root: proto`)
	//    - Local replaced dependency `github.com/acme/common` (`replace` -> `./common`)
	//    - `.proto`-less SDK consumer manifest `sdk` (`module` omitted!) compiling across:
	//      * workspace `module: github.com/acme/apis` (with `files` glob)
	//      * dependency `module: github.com/acme/common`
	//      * local `.proto` directory `path: vendor_proto`
	//      * precompiled `.binpb` `descriptor_set: prebuilt/legacy.binpb`
	//      and executing both the default `generate` recipe AND `--job custom_sdk`!
	wsDir := t.TempDir()
	// First build a real `.binpb` descriptor_set for `legacy/v1/old.proto`.
	legacyTmp := t.TempDir()
	pbtest.WriteFilesIn(t, legacyTmp, map[string]string{
		"legacy/v1/old.proto": `edition = "2023";
package legacy.v1;
message LegacyItem {
  string id = 1;
}
`,
	})
	legacyWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:  legacyTmp,
		IncludeDirs: []string{legacyTmp},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyRes, err := legacyWorld.Compile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	legacyBinpb, err := proto.Marshal(legacyRes.DescriptorSet(schema.DescriptorSetOptions{}))
	if err != nil {
		t.Fatal(err)
	}

	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work": `use:
  - apis
  - sdk
replace:
  github.com/acme/common: ./common
trust:
  allow_local: true
`,
		"common/pb.yaml": "module: github.com/acme/common\n",
		"common/acme/common/v1/types.proto": `edition = "2023";
package acme.common.v1;
message Money {
  int64 units = 1;
}
`,
		"apis/pb.yaml": fmt.Sprintf(`module: github.com/acme/apis
root: proto
deps:
  github.com/acme/common: v1.0.0
generate:
  plugins:
    - local: %q
      out: gen
      opt: out_file=apis_default.json
`, pluginBin),
		"apis/proto/acme/orders/v1/order.proto": `edition = "2023";
package acme.orders.v1;
import "acme/common/v1/types.proto";
message Order {
  acme.common.v1.Money total = 1;
}
`,
		"apis/proto/acme/internal/v1/secret.proto": `edition = "2023";
package acme.internal.v1;
message Secret {}
`,
		"sdk/vendor_proto/vendor/v1/ext.proto": `edition = "2023";
package vendor.v1;
message VendorTag {
  string label = 1;
}
`,
		"sdk/pb.yaml": fmt.Sprintf(`deps:
  github.com/acme/common: v1.0.0
generate:
  inputs:
    - module: github.com/acme/apis
      files:
        - acme/orders/**
    - module: github.com/acme/common
    - path: vendor_proto
    - descriptor_set: prebuilt/legacy.binpb
  plugins:
    - local: %q
      out: out_default
      opt: out_file=sdk_default.json
  jobs:
    custom_sdk:
      inputs:
        - module: github.com/acme/apis
          files:
            - acme/orders/**
      plugins:
        - local: %q
          out: out_job
          opt: out_file=sdk_job.json
`, pluginBin, pluginBin),
	})
	if err := os.MkdirAll(filepath.Join(wsDir, "sdk", "prebuilt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "sdk", "prebuilt", "legacy.binpb"), legacyBinpb, 0o644); err != nil {
		t.Fatal(err)
	}

	// Default `generate` from workspace root runs both `apis` and `sdk`!
	rep, err := Generate(ctx, GenerateOptions{
		WorkingDir: wsDir,
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("workspace Generate failed: %v", err)
	}
	if rep.PluginRuns != 2 {
		t.Fatalf("expected 2 plugin runs across workspace, got %d", rep.PluginRuns)
	}

	sdkSummaryBytes, err := os.ReadFile(filepath.Join(wsDir, "sdk", "out_default", "sdk_default.json"))
	if err != nil {
		t.Fatal(err)
	}
	sdkSummary := string(sdkSummaryBytes)
	for _, want := range []string{
		"acme/orders/v1/order.proto",
		"acme/common/v1/types.proto",
		"vendor/v1/ext.proto",
		"legacy/v1/old.proto",
	} {
		if !strings.Contains(sdkSummary, want) {
			t.Errorf("sdk summary missing expected generated file %q:\n%s", want, sdkSummary)
		}
	}
	if strings.Contains(sdkSummary, "acme/internal/v1/secret.proto") {
		t.Errorf("sdk summary must exclude unselected acme/internal/v1/secret.proto:\n%s", sdkSummary)
	}

	// Running `--job custom_sdk` runs the named job cleanly!
	jobRep, err := Generate(ctx, GenerateOptions{
		WorkingDir: wsDir,
		Jobs:       []string{"custom_sdk"},
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("--job custom_sdk failed: %v", err)
	}
	if jobRep.PluginRuns != 1 {
		t.Fatalf("expected 1 plugin run for custom_sdk, got %d", jobRep.PluginRuns)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "sdk", "out_job", "sdk_job.json")); err != nil {
		t.Fatalf("expected sdk_job.json to exist: %v", err)
	}

	// Zero-match `files` glob in `inputs` MUST fail closed even when a sibling pattern matches!
	wsWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: filepath.Join(wsDir, "sdk")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ResolveInputs(ctx, InputOptions{
		World:   wsWorld,
		BaseDir: filepath.Join(wsDir, "sdk"),
		Inputs: []config.InputSpec{{
			Module: "github.com/acme/apis",
			Files:  []string{"acme/orders/**", "nonexistent/**"},
		}},
	})
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("expected zero-match inputs.files glob to fail closed with ErrConfig, got %v", err)
	}
}

// --- `REQ-codegen-overrides` & `REQ-codegen-request`: Overrides + Request Determinism ---

func TestDeclarativeAndDerivedFileOptionOverridesAndRequestWire(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.work": `use:
  - mainmod
  - depmod
`,
		"depmod/pb.yaml": "module: github.com/acme/depmod\n",
		"depmod/dep/v1/ext.proto": `edition = "2023";
package dep.v1;
import "google/protobuf/descriptor.proto";

option go_package = "authored.example/dep/v1;depv1";

message CustomMeta {
  string owner = 1;
  int32 tier = 2;
}

extend google.protobuf.FileOptions {
  string file_tag = 50001;
  CustomMeta custom_meta = 50002;
}

extend google.protobuf.FieldOptions {
  string dep_src_note = 50003 [retention = RETENTION_SOURCE];
}

message SharedDep {
  string id = 1 [(dep_src_note) = "non-generated-dep-source-retention"];
}
`,
		"mainmod/pb.yaml": "module: github.com/acme/mainmod\n",
		"mainmod/billing_service/namespace/v2beta1/invoice-api.proto": `edition = "2023";
package billing_service.namespace.v2beta1;

import "dep/v1/ext.proto";
import "google/protobuf/descriptor.proto";
import "google/protobuf/timestamp.proto";

option go_package = "authored.example/keepme;keepme";
option (dep.v1.file_tag) = "authored-tag";
option (dep.v1.custom_meta).owner = "authored-owner";

// Source-retention option that MUST survive into CodeGeneratorRequest.proto_file!
extend google.protobuf.FieldOptions {
  string src_note = 50011 [retention = RETENTION_SOURCE];
}

message Invoice {
  string id = 1 [(src_note) = "confidential-source-retention"];
  dep.v1.SharedDep shared = 2;
  google.protobuf.Timestamp created_at = 3;
}
`,
		"mainmod/google/protobuf_like/baz/v1/gpb_case.proto": `edition = "2023";
package google.protobuf_like.baz.v1;
message Dummy {}
`,
		"mainmod/preserved/v1/keep.proto": `edition = "2023";
package preserved.v1;
import "dep/v1/ext.proto";
option go_package = "authored.example/preserved/v1;preservedv1";
option (dep.v1.file_tag) = "keep-authored-ext";
message Keep {}
`,
		"mainmod/bare/no_pkg.proto": `syntax = "proto3";
message BareNoPkg {}
`,
		"mainmod/legacy/msgset.proto": `syntax = "proto2";
package legacy.v1;

message WireContainer {
  option message_set_wire_format = true;
  extensions 4 to max;
}

message Payload {
  extend WireContainer {
    optional Payload message_set_extension = 100;
  }
  optional string label = 1;
}
`,
	})

	world, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: filepath.Join(projDir, "mainmod")})
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := ResolveInputs(ctx, InputOptions{
		World:          world,
		BaseDir:        filepath.Join(projDir, "mainmod"),
		Manifest:       world.Sources[0].Manifest,
		OwnedRelDir:    "mainmod",
		HasOwnedRelDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	inputs.Protos["bare/no_pkg.proto"].Options = nil

	// 1. Naming a module absent from the build in `module`/`except`, omitting/duplicating override modes,
	// or supplying an ill-typed/invalid/null `cel` expression MUST fail closed with `ErrOverride`!
	for _, badOv := range []config.OverrideSpec{
		{Option: "go_package", Value: "x", HasValue: true},
		{Files: []string{"   "}, Option: "go_package", Value: "x", HasValue: true},
		{Files: []string{"**"}, Module: "github.com/unknown/absent", Option: "go_package", Value: "x", HasValue: true},
		{Files: []string{"**"}, Except: []string{"github.com/unknown/absent"}, Option: "go_package", Value: "x", HasValue: true},
		{Files: []string{"**"}, Option: "go_package"},
		{Files: []string{"**"}, Option: "go_package", Preserve: true, Value: "x", HasValue: true},
		{Files: []string{"**"}, Option: "go_package", Value: "x", HasValue: true, CEL: "'y'"},
		{Files: []string{"**"}, Option: "go_package", CEL: "   "},
		{Files: []string{"nonexistent/**"}, Option: "go_package", CEL: "1 + 'bad'"},
		{Files: []string{"nonexistent/**"}, Option: "go_package", CEL: "true"},
		{Files: []string{"nonexistent/**"}, Option: "go_package", CEL: "null"},
		{Files: []string{"**"}, Option: "(dep.v1.custom_meta).tier", CEL: "9999999999"},
		{Files: []string{"**"}, Option: "optimize_for", CEL: "'NOT_AN_ENUM_VALUE'"},
		{Files: []string{"**"}, Option: "optimize_for", CEL: "999"},
	} {
		if err := ApplyOverrides(inputs, []config.OverrideSpec{badOv}); !errors.Is(err, ErrOverride) {
			t.Fatalf("expected invalid override %+v to fail with ErrOverride, got %v", badOv, err)
		}
	}

	// 2. Apply `cel` overrides (`dir(file)`, `case`, `words`, `optional.of`/`optional.none()`, enum by name & number,
	// pre-override `file` snapshot isolation across sequential overrides), exact `value` (built-in, enum, custom extensions),
	// `preserve: true`, and `module`/`except` scopes!
	overrides := []config.OverrideSpec{
		{
			Files:  []string{"**"},
			Except: []string{"github.com/acme/depmod"},
			Option: "go_package",
			CEL:    `'github.com/acme/gen/go/' + dir(file)`,
		},
		{
			Files:  []string{"**"},
			Option: "java_package",
			CEL:    `file.package == "" ? optional.none() : optional.of("com.acme." + file.package + ".pb")`,
		},
		{
			Files:  []string{"**"},
			Option: "csharp_namespace",
			CEL:    `file.package == "" ? optional.none() : optional.of("Acme.Gen." + file.package.split(".").map(p, case(p, "pascal")).join("."))`,
		},
		{
			Files:  []string{"**"},
			Option: "ruby_package",
			CEL:    `file.package == "" ? optional.none() : optional.of(file.package.split(".").map(p, case(p, "pascal")).join("::") + "::Rpc")`,
		},
		{
			Files:  []string{"**"},
			Option: "java_outer_classname",
			CEL:    `cel.bind(idx, file.name.lastIndexOf("/"), case((idx < 0 ? file.name : file.name.substring(idx + 1)).replace(".proto", ""), "pascal"))`,
		},
		{
			Files:  []string{"unmatched_first/**", "google/**"},
			Option: "objc_class_prefix",
			CEL:    `size(messages(file)) == 1 ? "GPX" : "BAD"`,
		},
		{
			// Verify `cel` observes the pre-override `file.options.go_package` ("authored.example/keepme;keepme")
			// even AFTER `go_package` was overridden above!
			Files:  []string{"billing_service/**"},
			Option: "php_namespace",
			CEL:    `file.options.go_package == "authored.example/keepme;keepme" ? "Acme\\Billing\\V2beta1" : "WRONG"`,
		},
		{
			// Verify `files` binds the full non-WKT pre-override build closure (excluding WKTs) (`REQ-codegen-overrides`).
			Files:  []string{"legacy/**"},
			Option: "swift_prefix",
			CEL: `size(files) == 6` +
				` && files.all(f, !f.name.startsWith("google/protobuf/"))` +
				` && files.exists(f, f.name == "dep/v1/ext.proto")` +
				` && files.exists(f, f.name == "billing_service/namespace/v2beta1/invoice-api.proto" && f.options.go_package == "authored.example/keepme;keepme")` +
				` ? "FILES_OK" : "FILES_BAD"`,
		},
		{Files: []string{"google/**"}, Option: "optimize_for", CEL: "google.protobuf.FileOptions.OptimizeMode.SPEED"},
		{Files: []string{"billing_service/**"}, Option: "optimize_for", CEL: "'CODE_SIZE'"},
		{Files: []string{"**"}, Option: "cc_enable_arenas", CEL: "syntax(file) == 'editions'"},
		{Files: []string{"**"}, Module: "github.com/acme/mainmod", Option: "(dep.v1.file_tag)", Value: "overridden-tag", HasValue: true},
		{Files: []string{"**"}, Module: "github.com/acme/mainmod", Option: "(dep.v1.custom_meta).owner", Value: "platform-team", HasValue: true},
		{Files: []string{"**"}, Module: "github.com/acme/mainmod", Option: "(dep.v1.custom_meta).tier", CEL: "size(messages(file)) + 2"},
		// Verify `proto.getExt` custom extension access in `cel` and `preserve: true` on `legacy/msgset.proto` (`message_set_wire_format = true`)!
		{
			Files:  []string{"preserved/**"},
			Option: "ruby_package",
			CEL:    `proto.hasExt(file.options, dep.v1.file_tag) ? proto.getExt(file.options, dep.v1.file_tag) : "MISSING"`,
		},
		// Narrower `preserve: true` restores `.proto`-authored values (or clears unset ones)!
		{Files: []string{"preserved/**"}, Option: "go_package", Preserve: true},
		{Files: []string{"preserved/**"}, Option: "(dep.v1.file_tag)", Preserve: true},
		{Files: []string{"preserved/**"}, Option: "(dep.v1.custom_meta).tier", Preserve: true},
		{Files: []string{"preserved/**"}, Option: "(dep.v1.custom_meta).owner", Preserve: true},
		{Files: []string{"bare/no_pkg.proto"}, Option: "cc_enable_arenas", Preserve: true},
		{Files: []string{"bare/no_pkg.proto"}, Option: "go_package", Preserve: true},
		{Files: []string{"bare/no_pkg.proto"}, Option: "java_outer_classname", Preserve: true},
		{Files: []string{"bare/no_pkg.proto"}, Option: "(dep.v1.file_tag)", Preserve: true},
		{Files: []string{"bare/no_pkg.proto"}, Option: "(dep.v1.custom_meta).owner", Preserve: true},
		{Files: []string{"bare/no_pkg.proto"}, Option: "(dep.v1.custom_meta).tier", Preserve: true},
	}
	if vErrs := ValidateOverridesCEL(inputs, overrides); len(vErrs) != 0 {
		t.Fatalf("ValidateOverridesCEL(inputs, valid overrides) reported unexpected errors: %v", vErrs)
	}
	// Verify `ValidateOverridesCEL(nil, ...)` catches CEL syntax errors and built-in subfield type errors
	// while suppressing uncompiled custom extension symbol errors!
	nilModeErrs := ValidateOverridesCEL(nil, []config.OverrideSpec{
		{Files: []string{"**"}, Option: "(dep.v1.file_tag)", CEL: `proto.getExt(file.options, dep.v1.file_tag)`},
		{Files: []string{"**"}, Option: "features.field_presence", CEL: `true`},
		{Files: []string{"**"}, Option: "go_package", CEL: `1 +`},
	})
	if _, hasFalsePos := nilModeErrs[0]; hasFalsePos {
		t.Fatalf("ValidateOverridesCEL(nil) reported false-positive error on custom extension: %v", nilModeErrs[0])
	}
	if nilModeErrs[1] == nil || nilModeErrs[2] == nil {
		t.Fatalf("ValidateOverridesCEL(nil) missed subfield type mismatch or syntax error: %v", nilModeErrs)
	}

	if err := ApplyOverrides(inputs, overrides); err != nil {
		t.Fatalf("ApplyOverrides failed: %v", err)
	}

	// Verify `legacy/msgset.proto` (`message_set_wire_format = true`) received `cel` overrides cleanly!
	msgSetOpts := inputs.Protos["legacy/msgset.proto"].GetOptions()
	if got, want := msgSetOpts.GetGoPackage(), "github.com/acme/gen/go/legacy"; got != want {
		t.Errorf("msgset.proto go_package = %q, want %q", got, want)
	}
	if got, want := msgSetOpts.GetJavaOuterClassname(), "Msgset"; got != want {
		t.Errorf("msgset.proto java_outer_classname = %q, want %q", got, want)
	}
	if got, want := msgSetOpts.GetSwiftPrefix(), "FILES_OK"; got != want {
		t.Errorf("msgset.proto swift_prefix (files closure check) = %q, want %q", got, want)
	}

	// Verify CEL-computed options on `billing_service/namespace/v2beta1/invoice-api.proto`:
	inv := inputs.Protos["billing_service/namespace/v2beta1/invoice-api.proto"].GetOptions()
	if got, want := inv.GetGoPackage(), "github.com/acme/gen/go/billing_service/namespace/v2beta1"; got != want {
		t.Errorf("go_package = %q, want %q", got, want)
	}
	if got, want := inv.GetJavaPackage(), "com.acme.billing_service.namespace.v2beta1.pb"; got != want {
		t.Errorf("java_package = %q, want %q", got, want)
	}
	if got, want := inv.GetCsharpNamespace(), "Acme.Gen.BillingService.Namespace.V2beta1"; got != want {
		t.Errorf("csharp_namespace = %q, want %q", got, want)
	}
	if got, want := inv.GetPhpNamespace(), `Acme\Billing\V2beta1`; got != want {
		t.Errorf("php_namespace = %q, want %q", got, want)
	}
	if got, want := inv.GetRubyPackage(), "BillingService::Namespace::V2beta1::Rpc"; got != want {
		t.Errorf("ruby_package = %q, want %q", got, want)
	}
	if got, want := inv.GetJavaOuterClassname(), "InvoiceApi"; got != want {
		t.Errorf("java_outer_classname = %q, want %q", got, want)
	}
	if inv.GetOptimizeFor() != descriptorpb.FileOptions_CODE_SIZE || !inv.GetCcEnableArenas() {
		t.Errorf("expected optimize_for=CODE_SIZE and cc_enable_arenas=true")
	}

	// Verify `google/protobuf_like/baz/v1/gpb_case.proto` got `GPX` and `SPEED`:
	gpbOpts := inputs.Protos["google/protobuf_like/baz/v1/gpb_case.proto"].GetOptions()
	if got, want := gpbOpts.GetObjcClassPrefix(), "GPX"; got != want {
		t.Errorf("GPB objc_class_prefix = %q, want %q", got, want)
	}
	if gpbOpts.GetOptimizeFor() != descriptorpb.FileOptions_SPEED {
		t.Errorf("expected optimize_for=SPEED on gpb_case.proto, got %v", gpbOpts.GetOptimizeFor())
	}

	// Verify `optional.none()` + `preserve: true` left `bare/no_pkg.proto` with `Options == nil`!
	if inputs.Protos["bare/no_pkg.proto"].Options != nil {
		t.Errorf("expected bare/no_pkg.proto Options to remain nil after optional.none() and preserve: true, got %+v", inputs.Protos["bare/no_pkg.proto"].Options)
	}

	// Verify `except: [github.com/acme/depmod]` preserved `dep/v1/ext.proto` `go_package`!
	depOpts := inputs.Protos["dep/v1/ext.proto"].GetOptions()
	if got, want := depOpts.GetGoPackage(), "authored.example/dep/v1;depv1"; got != want {
		t.Errorf("depmod go_package was mutated despite except: got %q, want %q", got, want)
	}

	// Verify `preserve: true` restored `preserved/v1/keep.proto`'s authored `go_package` and `(dep.v1.file_tag)`,
	// cleared `(dep.v1.custom_meta)` (which was unset in `keep.proto`), and `proto.getExt` read pre-override `keep-authored-ext`!
	keepOpts := inputs.Protos["preserved/v1/keep.proto"].GetOptions()
	if got, want := keepOpts.GetGoPackage(), "authored.example/preserved/v1;preservedv1"; got != want {
		t.Errorf("preserve: true failed on go_package: got %q, want %q", got, want)
	}
	if got, want := keepOpts.GetRubyPackage(), "keep-authored-ext"; got != want {
		t.Errorf("proto.getExt cel override on keep.proto ruby_package = %q, want %q", got, want)
	}
	rawKeep, _ := proto.Marshal(keepOpts)
	if !bytes.Contains(rawKeep, []byte("keep-authored-ext")) || bytes.Contains(rawKeep, []byte("overridden-tag")) || bytes.Contains(rawKeep, []byte("platform-team")) {
		t.Errorf("preserve: true did not restore custom extension options cleanly: %q", rawKeep)
	}

	// Verify embedded WKTs (`google/protobuf/timestamp.proto`) were NEVER overridden!
	tsOpts := inputs.Protos["google/protobuf/timestamp.proto"].GetOptions()
	if got := tsOpts.GetGoPackage(); !strings.HasPrefix(got, "google.golang.org/protobuf/") {
		t.Errorf("WKT google/protobuf/timestamp.proto go_package was corrupted: %q", got)
	}

	// 3. Verify `REQ-codegen-request` wire contract:
	//    - `include_wkt: true` without `include_imports: true` rejected
	//    - `files` narrowing restricts `proto_file` strictly to the reachable closure in topological order
	//    - source-retention options (`RETENTION_SOURCE`) and `SourceCodeInfo` preserved
	//    - `compiler_version == nil` and byte-for-bit determinism across repeated builds!
	if _, err := buildCodeGeneratorRequest(inputs, config.PluginSpec{
		Ref:        "ghcr.io/acme/p:v1",
		Out:        "gen",
		IncludeWKT: true,
	}); !errors.Is(err, ErrRequest) {
		t.Fatalf("expected include_wkt without include_imports to fail with ErrRequest, got %v", err)
	}

	pluginSpec := config.PluginSpec{
		Ref:            "ghcr.io/acme/p:v1",
		Out:            "gen",
		Opt:            []string{"paths=source_relative", "Mfoo=bar"},
		Files:          []string{"billing_service/**"},
		IncludeImports: true,
		IncludeWKT:     false,
	}
	req1, err := buildCodeGeneratorRequest(inputs, pluginSpec)
	if err != nil {
		t.Fatalf("BuildCodeGeneratorRequest failed: %v", err)
	}
	req2, err := buildCodeGeneratorRequest(inputs, pluginSpec)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := (proto.MarshalOptions{Deterministic: true}).Marshal(req1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := (proto.MarshalOptions{Deterministic: true}).Marshal(req2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatal("BuildCodeGeneratorRequest is not deterministic")
	}
	if req1.CompilerVersion != nil {
		t.Fatalf("CompilerVersion must be nil, got %+v", req1.CompilerVersion)
	}
	if req1.GetParameter() != "paths=source_relative,Mfoo=bar" {
		t.Fatalf("unexpected Parameter %q", req1.GetParameter())
	}

	// `file_to_generate` with `include_imports: true, include_wkt: false`:
	// includes `billing_service/.../invoice-api.proto` and non-WKT import `dep/v1/ext.proto`,
	// excludes WKTs (`timestamp.proto`, `descriptor.proto`) and excludes unrelated `preserved/v1/keep.proto`!
	wantFTG := []string{
		"billing_service/namespace/v2beta1/invoice-api.proto",
		"dep/v1/ext.proto",
	}
	if !slices.Equal(req1.GetFileToGenerate(), wantFTG) {
		t.Fatalf("file_to_generate = %v, want %v", req1.GetFileToGenerate(), wantFTG)
	}
	if len(req1.GetSourceFileDescriptors()) != len(wantFTG) {
		t.Fatalf("source_file_descriptors len = %d, want %d", len(req1.GetSourceFileDescriptors()), len(wantFTG))
	}

	// `proto_file` must be in topological order (dependencies before importers) and exclude unreachable `preserved/v1/keep.proto`!
	seenInProtoFile := make(map[string]int)
	for idx, fdp := range req1.GetProtoFile() {
		seenInProtoFile[fdp.GetName()] = idx
		for _, dep := range fdp.GetDependency() {
			depIdx, ok := seenInProtoFile[dep]
			if !ok || depIdx >= idx {
				t.Fatalf("topological violation: %s (idx %d) depends on %s (idx %d, ok=%v)", fdp.GetName(), idx, dep, depIdx, ok)
			}
		}
	}
	if _, unreachable := seenInProtoFile["preserved/v1/keep.proto"]; unreachable {
		t.Fatal("proto_file included unreachable file preserved/v1/keep.proto")
	}
	invProto := req1.GetProtoFile()[seenInProtoFile["billing_service/namespace/v2beta1/invoice-api.proto"]]
	if invProto.GetSourceCodeInfo() == nil {
		t.Fatal("expected SourceCodeInfo to be preserved on proto_file")
	}
	rawInvProto, _ := proto.Marshal(invProto)
	if bytes.Contains(rawInvProto, []byte("confidential-source-retention")) {
		t.Fatal("expected RETENTION_SOURCE field option on file_to_generate entry to be stripped from CodeGeneratorRequest.proto_file")
	}
	var invSrcDesc *descriptorpb.FileDescriptorProto
	for _, sd := range req1.GetSourceFileDescriptors() {
		if sd.GetName() == "billing_service/namespace/v2beta1/invoice-api.proto" {
			invSrcDesc = sd
			break
		}
	}
	if invSrcDesc == nil {
		t.Fatal("missing invoice-api.proto in source_file_descriptors")
	}
	rawInvSrcDesc, _ := proto.Marshal(invSrcDesc)
	if !bytes.Contains(rawInvSrcDesc, []byte("confidential-source-retention")) {
		t.Fatal("expected RETENTION_SOURCE field option on file_to_generate entry to be preserved in CodeGeneratorRequest.source_file_descriptors")
	}
	rawDepInReq1, _ := proto.Marshal(req1.GetProtoFile()[seenInProtoFile["dep/v1/ext.proto"]])
	if bytes.Contains(rawDepInReq1, []byte("non-generated-dep-source-retention")) {
		t.Fatal("expected RETENTION_SOURCE option on generated dep/v1/ext.proto (include_imports: true) to be stripped in proto_file")
	}

	// With `include_imports: false`, non-generated dependency `dep/v1/ext.proto` is omitted from
	// `source_file_descriptors` and MUST retain its `RETENTION_SOURCE` options in `proto_file`!
	noImpSpec := pluginSpec
	noImpSpec.IncludeImports = false
	reqNoImp, err := buildCodeGeneratorRequest(inputs, noImpSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reqNoImp.GetFileToGenerate(), []string{"billing_service/namespace/v2beta1/invoice-api.proto"}) {
		t.Fatalf("unexpected file_to_generate with include_imports=false: %v", reqNoImp.GetFileToGenerate())
	}
	if len(reqNoImp.GetSourceFileDescriptors()) != 1 || reqNoImp.GetSourceFileDescriptors()[0].GetName() != "billing_service/namespace/v2beta1/invoice-api.proto" {
		t.Fatalf("expected source_file_descriptors strictly for file_to_generate, got %d entries", len(reqNoImp.GetSourceFileDescriptors()))
	}
	var depInNoImp *descriptorpb.FileDescriptorProto
	for _, fp := range reqNoImp.GetProtoFile() {
		if fp.GetName() == "dep/v1/ext.proto" {
			depInNoImp = fp
			break
		}
	}
	if depInNoImp == nil {
		t.Fatal("missing non-generated dependency dep/v1/ext.proto in proto_file")
	}
	rawDepNoImp, _ := proto.Marshal(depInNoImp)
	if !bytes.Contains(rawDepNoImp, []byte("non-generated-dep-source-retention")) {
		t.Fatal("expected RETENTION_SOURCE option on non-generated dependency dep/v1/ext.proto to be preserved in proto_file")
	}

	// With `include_wkt: true`, WKTs enter `file_to_generate` too!
	pluginSpec.IncludeWKT = true
	reqWKT, err := buildCodeGeneratorRequest(inputs, pluginSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(reqWKT.GetFileToGenerate(), "google/protobuf/timestamp.proto") {
		t.Fatalf("expected google/protobuf/timestamp.proto in file_to_generate when include_wkt: true, got %v", reqWKT.GetFileToGenerate())
	}
}

// --- `REQ-codegen-atomic-output`: Property Witness (`rapid.Check`) & `clean` / Symlink Guards ---

func TestOutputStagingCleanAndSymlinkGuards(t *testing.T) {
	t.Parallel()

	baseDir := t.TempDir()
	pbtest.WriteFilesIn(t, baseDir, map[string]string{
		"pb.yaml":                                 "module: github.com/acme/demo\nroot: proto\n",
		"proto/acme/v1/api.proto":                 "edition = \"2023\";\npackage acme.v1;\n",
		"rules/custom.rules.yaml":                 "celEnv: 1\nrules: []\n",
		"existing_clean/sub.proto":                "edition = \"2023\";\n",
		"existing_test_yaml/suite.test.yaml":      "cases: []\n",
		"existing_test_upper/sub/SUITE.TEST.YAML": "cases: []\n",
		"existing_ok_yaml/api.openapi.yaml":       "openapi: 3.1.0\n",
		"existing_ok_yaml/.test.yaml":             "not-a-named-test-suite: true\n",
	})
	outsideDir := t.TempDir()
	_ = os.Symlink(outsideDir, filepath.Join(baseDir, "sym_out"))
	_ = os.MkdirAll(filepath.Join(baseDir, "dir_with_sym"), 0o755)
	_ = os.Symlink(outsideDir, filepath.Join(baseDir, "dir_with_sym", "escape"))

	guards := outputSafetyGuards{
		BaseDir:         baseDir,
		ResolutionRoots: []string{baseDir},
		SubtreeRoots:    []string{filepath.Join(baseDir, "proto")},
		ProtectedFiles: []string{
			filepath.Join(baseDir, "pb.yaml"),
			filepath.Join(baseDir, "proto", "acme", "v1", "api.proto"),
			filepath.Join(baseDir, "rules", "custom.rules.yaml"),
		},
	}

	forbiddenCases := []struct {
		name     string
		jobClean bool
		plugins  []config.PluginSpec
		wantSub  string
	}{
		{
			name:    "clean-resolution-root",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: ".", Clean: true}},
		},
		{
			name:    "clean-schema-root-exact",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "proto", Clean: true}},
		},
		{
			name:    "clean-inside-schema-root",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "proto/gen", Clean: true}},
		},
		{
			name:    "clean-contains-rules-file",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "rules", Clean: true}},
		},
		{
			name:    "clean-contains-on-disk-proto",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "existing_clean", Clean: true}},
			wantSub: "contains protected source/rule/test/config file",
		},
		{
			name:    "clean-contains-on-disk-test-yaml",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "existing_test_yaml", Clean: true}},
			wantSub: "contains protected source/rule/test/config file",
		},
		{
			name:    "clean-contains-on-disk-test-yaml-casefold",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "existing_test_upper", Clean: true}},
			wantSub: "contains protected source/rule/test/config file",
		},
		{
			name:    "out-symlink-component",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "sym_out/go", Clean: false}},
		},
		{
			name:    "clean-contains-inner-symlink",
			plugins: []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "dir_with_sym", Clean: true}},
		},
		{
			name: "clean-overlaps-uncleaned-sibling-child",
			plugins: []config.PluginSpec{
				{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true},
				{Ref: "ghcr.io/a/c:v1", Out: "gen/connect", Clean: false},
			},
		},
		{
			name: "clean-overlaps-uncleaned-sibling-parent",
			plugins: []config.PluginSpec{
				{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: false},
				{Ref: "ghcr.io/a/c:v1", Out: "gen/connect", Clean: true},
			},
		},
	}

	for _, tc := range forbiddenCases {
		_, err := newOutputStaging(guards, tc.jobClean, tc.plugins)
		if !errors.Is(err, ErrOutput) {
			t.Errorf("%s: expected ErrOutput, got %v", tc.name, err)
			continue
		}
		if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("%s: expected error containing %q, got %v", tc.name, tc.wantSub, err)
		}
	}

	// Paired negative control: normal generated YAML (`api.openapi.yaml`) and bare `.test.yaml`
	// (empty stem) are NOT protected under `clean: true`; however, creating a `*.test.yaml` file
	// before `Commit()` MUST still be caught by `prepareAndSwap()`'s commit-time guard without deleting disk files.
	okYAMLStaging, err := newOutputStaging(guards, false, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "existing_ok_yaml", Clean: true}})
	if err != nil {
		t.Fatalf("clean on directory with api.openapi.yaml and bare .test.yaml unexpectedly failed: %v", err)
	}
	okResp, _ := proto.Marshal(&pluginpb.CodeGeneratorResponse{
		File: []*pluginpb.CodeGeneratorResponse_File{{
			Name:    proto.String("api.openapi.yaml"),
			Content: proto.String("openapi: 3.1.1\n"),
		}},
	})
	if err := okYAMLStaging.RecordPluginResponse(0, "openapi", nil, okResp); err != nil {
		t.Fatal(err)
	}
	lateTestYAML := filepath.Join(baseDir, "existing_ok_yaml", "late.test.yaml")
	if err := os.WriteFile(lateTestYAML, []byte("cases: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := okYAMLStaging.Commit(); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "contains protected source/rule/test/config file") {
		t.Fatalf("expected Commit() to refuse late *.test.yaml with ErrOutput protected-file error, got %v", err)
	}
	for _, keep := range []string{
		lateTestYAML,
		filepath.Join(baseDir, "existing_ok_yaml", "api.openapi.yaml"),
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected %s to remain intact after refused Commit(): %v", keep, err)
		}
	}

	// Verify directory case-folding collision (`Gen/` on disk vs `gen/foo.go` under both `clean: false` and `clean: true`)!
	for _, cleanMode := range []bool{false, true} {
		caseDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(caseDir, "Gen"), 0o755); err != nil {
			t.Fatal(err)
		}
		st, err := newOutputStaging(
			outputSafetyGuards{BaseDir: caseDir, ResolutionRoots: []string{caseDir}},
			cleanMode,
			[]config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: cleanMode}},
		)
		if cleanMode {
			if !errors.Is(err, ErrOutput) {
				t.Fatalf("clean=true: expected directory case-folding collision Gen vs gen to fail up front in newOutputStaging with ErrOutput, got %v", err)
			}
			// Also verify late TOCTOU creation of `Gen` after `newOutputStaging` fails in both Commit and CheckDisk.
			lateDir := t.TempDir()
			stLate, lErr := newOutputStaging(
				outputSafetyGuards{BaseDir: lateDir, ResolutionRoots: []string{lateDir}},
				true,
				[]config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}},
			)
			if lErr != nil {
				t.Fatal(lErr)
			}
			if err := os.MkdirAll(filepath.Join(lateDir, "Gen"), 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := stLate.CheckDisk(); !errors.Is(err, ErrOutput) {
				t.Fatalf("clean=true late Gen: CheckDisk got %v, want ErrOutput", err)
			}
			if _, err := stLate.Commit(); !errors.Is(err, ErrOutput) {
				t.Fatalf("clean=true late Gen: Commit got %v, want ErrOutput", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		rawResp, _ := proto.Marshal(&pluginpb.CodeGeneratorResponse{
			File: []*pluginpb.CodeGeneratorResponse_File{{
				Name:    proto.String("foo.go"),
				Content: proto.String("package gen\n"),
			}},
		})
		if err := st.RecordPluginResponse(0, "p", nil, rawResp); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Commit(); !errors.Is(err, ErrOutput) {
			t.Fatalf("clean=%v: expected directory case-folding collision Gen vs gen to fail with ErrOutput, got %v", cleanMode, err)
		}
	}

	// Verify Phase 2 rollback across `CommitAllStagings`: unit 0 swaps an existing `clean` directory
	// and overwrites an existing loose file, then unit 1 fails on a non-regular target -> unit 0 MUST
	// roll back completely without leaving `.pb-old-*` directories behind!
	unit0Dir := t.TempDir()
	pbtest.WriteFilesIn(t, unit0Dir, map[string]string{
		"clean_out/keep_old.txt": "original-clean\n",
		"loose_out/existing.txt": "original-loose\n",
	})
	st0, err := newOutputStaging(
		outputSafetyGuards{BaseDir: unit0Dir, ResolutionRoots: []string{unit0Dir}},
		false,
		[]config.PluginSpec{
			{Ref: "ghcr.io/a/b:v1", Out: "clean_out", Clean: true},
			{Ref: "ghcr.io/a/c:v1", Out: "loose_out", Clean: false},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	r0a, _ := proto.Marshal(&pluginpb.CodeGeneratorResponse{
		File: []*pluginpb.CodeGeneratorResponse_File{{Name: proto.String("new.txt"), Content: proto.String("new-clean\n")}},
	})
	r0b, _ := proto.Marshal(&pluginpb.CodeGeneratorResponse{
		File: []*pluginpb.CodeGeneratorResponse_File{
			{Name: proto.String("existing.txt"), Content: proto.String("mutated-loose\n")},
			{Name: proto.String("created.txt"), Content: proto.String("brand-new\n")},
		},
	})
	if err := st0.RecordPluginResponse(0, "p0a", nil, r0a); err != nil {
		t.Fatal(err)
	}
	if err := st0.RecordPluginResponse(1, "p0b", nil, r0b); err != nil {
		t.Fatal(err)
	}

	unit1Dir := t.TempDir()
	st1, err := newOutputStaging(
		outputSafetyGuards{BaseDir: unit1Dir, ResolutionRoots: []string{unit1Dir}},
		false,
		[]config.PluginSpec{{Ref: "ghcr.io/a/d:v1", Out: "gen", Clean: false}},
	)
	if err != nil {
		t.Fatal(err)
	}
	r1, _ := proto.Marshal(&pluginpb.CodeGeneratorResponse{
		File: []*pluginpb.CodeGeneratorResponse_File{{Name: proto.String("collide_dir"), Content: proto.String("fail\n")}},
	})
	if err := st1.RecordPluginResponse(0, "p1", nil, r1); err != nil {
		t.Fatal(err)
	}
	// Create a directory at `unit1Dir/gen/collide_dir` AFTER `RecordPluginResponse` so unit 1 fails in `prepareAndSwap` AFTER unit 0 swapped!
	if err := os.MkdirAll(filepath.Join(unit1Dir, "gen", "collide_dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := commitAllStagings([]*outputStaging{st0, st1}); !errors.Is(err, ErrOutput) {
		t.Fatalf("expected CommitAllStagings failure on unit 1, got %v", err)
	}
	// Verify unit 0 was completely rolled back!
	if got, rErr := os.ReadFile(filepath.Join(unit0Dir, "clean_out", "keep_old.txt")); rErr != nil || string(got) != "original-clean\n" {
		t.Fatalf("unit 0 clean_out was not restored on rollback: %q, err=%v", got, rErr)
	}
	if _, sErr := os.Stat(filepath.Join(unit0Dir, "clean_out", "new.txt")); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("unit 0 new clean file leaked after rollback: %v", sErr)
	}
	if got, rErr := os.ReadFile(filepath.Join(unit0Dir, "loose_out", "existing.txt")); rErr != nil || string(got) != "original-loose\n" {
		t.Fatalf("unit 0 overwritten loose file was not restored on rollback: %q, err=%v", got, rErr)
	}
	if _, sErr := os.Stat(filepath.Join(unit0Dir, "loose_out", "created.txt")); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("unit 0 newly created loose file leaked after rollback: %v", sErr)
	}
	topEntries, _ := os.ReadDir(unit0Dir)
	for _, de := range topEntries {
		if strings.HasPrefix(de.Name(), ".pb-") {
			t.Fatalf("unit 0 leaked temporary/backup entry %q after rollback", de.Name())
		}
	}
}

func TestPropertyAtomicOutputInsertionPointsCleanAndRootConfinement(t *testing.T) {
	t.Parallel()

	// `rapid.Check` property witness proving all-or-nothing atomicity,
	// path/case-folding hygiene, feature negotiation, and deterministic
	// `@@protoc_insertion_point(<name>)` merging across multi-plugin pipelines!
	rapid.Check(t, func(rt *rapid.T) {
		baseDir := t.TempDir()
		cleanOut := rapid.Bool().Draw(rt, "cleanOut")
		indentSpaces := rapid.IntRange(0, 6).Draw(rt, "indentSpaces")
		indent := strings.Repeat(" ", indentSpaces)

		// Seed pre-existing files inside `gen` so failure rollback & `clean` & on-disk insertion_point are all exercised!
		initialDisk := map[string]string{
			"gen/stale.txt":    "stale-before-run\n",
			"gen/existing.txt": "line0\n" + indent + "// @@protoc_insertion_point(disk_hook)\nline_end\n",
		}
		pbtest.WriteFilesIn(t, baseDir, initialDisk)

		snapshotTree := func() map[string]string {
			snap := make(map[string]string)
			_ = filepath.WalkDir(baseDir, func(p string, d fs.DirEntry, wErr error) error {
				if wErr != nil || p == baseDir || d.IsDir() {
					return wErr
				}
				rel, _ := filepath.Rel(baseDir, p)
				b, _ := os.ReadFile(p)
				snap[filepath.ToSlash(rel)] = string(b)
				return nil
			})
			return snap
		}
		beforeSnap := snapshotTree()

		// Plugin 0 creates `created.go` (with both line-start and inline markers) and `created.go.pb.meta`.
		// Plugin 1 inserts a chunked annotated snippet into `created.go` (`imports`) and an inline snippet into `inline_tag`.
		// Plugin 2 either succeeds (inserting a second ordered snippet into `created.go`) OR triggers one of 10 failure modes!
		faultKind := rapid.IntRange(0, 10).Draw(rt, "faultKind")
		// 0  = all succeed!
		// 1  = missing insertion_point marker
		// 2  = plugin error field set
		// 3  = path traversal "../escape.go"
		// 4  = Windows-illegal / reserved device name ("CON.go" or "bad:colon.go")
		// 5  = Unicode simple-case-folding collision ("Created.go" vs "created.go")
		// 6  = missing FEATURE_SUPPORTS_EDITIONS on editions request
		// 7  = missing FEATURE_PROTO3_OPTIONAL on proto3-optional request
		// 8  = insertion_point targeting pre-existing on-disk `existing.txt` (not generated in this invocation)
		// 9  = edition above plugin maximum_edition
		// 10 = duplicate full-file clobber on `created.go`

		plugins := []config.PluginSpec{
			{Ref: "ghcr.io/acme/p0:v1", Out: "gen", Clean: cleanOut},
			{Ref: "ghcr.io/acme/p1:v1", Out: "gen", Clean: cleanOut},
			{Ref: "ghcr.io/acme/p2:v1", Out: "gen", Clean: cleanOut},
		}
		guards := outputSafetyGuards{
			BaseDir:         baseDir,
			ResolutionRoots: []string{baseDir},
		}
		staging, err := newOutputStaging(guards, false, plugins)
		if err != nil {
			rt.Fatalf("NewOutputStaging failed: %v", err)
		}

		ed := descriptorpb.Edition_EDITION_2023
		reqEditions := &pluginpb.CodeGeneratorRequest{
			FileToGenerate: []string{"test.proto"},
			ProtoFile: []*descriptorpb.FileDescriptorProto{{
				Name:    proto.String("test.proto"),
				Syntax:  proto.String("editions"),
				Edition: &ed,
			}},
		}
		allFeats := uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL | pluginpb.CodeGeneratorResponse_FEATURE_SUPPORTS_EDITIONS)
		minEd := int32(descriptorpb.Edition_EDITION_PROTO2)
		maxEd := int32(descriptorpb.Edition_EDITION_2026)

		marshalResp := func(r *pluginpb.CodeGeneratorResponse) []byte {
			b, mErr := proto.Marshal(r)
			if mErr != nil {
				rt.Fatal(mErr)
			}
			return b
		}

		// Plugin 0: chunked full-file creation with line-start & inline markers + `.pb.meta` sidecar!
		p0Content := "package gen\n" + indent + "// @@protoc_insertion_point(imports)\nfunc Init() {} /* @@protoc_insertion_point(inline_tag) */\n"
		initIdx := strings.Index(p0Content, "Init")
		baseMetaBytes, _ := (proto.MarshalOptions{Deterministic: true}).Marshal(&descriptorpb.GeneratedCodeInfo{
			Annotation: []*descriptorpb.GeneratedCodeInfo_Annotation{{
				Path:       []int32{4, 0},
				SourceFile: proto.String("test.proto"),
				Begin:      proto.Int32(int32(initIdx)),
				End:        proto.Int32(int32(initIdx + len("Init"))),
			}},
		})
		resp0 := &pluginpb.CodeGeneratorResponse{
			SupportedFeatures: proto.Uint64(allFeats),
			MinimumEdition:    proto.Int32(minEd),
			MaximumEdition:    proto.Int32(maxEd),
			File: []*pluginpb.CodeGeneratorResponse_File{
				{Name: proto.String("created.go"), Content: proto.String(p0Content[:12])},
				{Content: proto.String(p0Content[12:])},
				{Name: proto.String("created.go.pb.meta"), Content: proto.String(string(baseMetaBytes))},
			},
		}
		if err := staging.RecordPluginResponse(0, "p0", reqEditions, marshalResp(resp0)); err != nil {
			rt.Fatalf("p0 failed unexpectedly: %v", err)
		}

		// Plugin 1: chunked annotated insertion into `imports` + inline insertion into `inline_tag`!
		ins1Text := "import \"alpha\"\n"
		alphaStart := strings.Index(ins1Text, "alpha")
		resp1 := &pluginpb.CodeGeneratorResponse{
			SupportedFeatures: proto.Uint64(allFeats),
			MinimumEdition:    proto.Int32(minEd),
			MaximumEdition:    proto.Int32(maxEd),
			File: []*pluginpb.CodeGeneratorResponse_File{
				{
					Name:           proto.String("created.go"),
					InsertionPoint: proto.String("imports"),
					Content:        proto.String(ins1Text[:7]),
					GeneratedCodeInfo: &descriptorpb.GeneratedCodeInfo{
						Annotation: []*descriptorpb.GeneratedCodeInfo_Annotation{{
							Path:       []int32{4, 0, 2, 0},
							SourceFile: proto.String("test.proto"),
							Begin:      proto.Int32(int32(alphaStart)),
							End:        proto.Int32(int32(alphaStart + len("alpha"))),
						}},
					},
				},
				{
					Content: proto.String(ins1Text[7:]),
				},
				{
					Name:           proto.String("created.go"),
					InsertionPoint: proto.String("inline_tag"),
					Content:        proto.String("// inline_ok"),
				},
			},
		}
		if err := staging.RecordPluginResponse(1, "p1", reqEditions, marshalResp(resp1)); err != nil {
			rt.Fatalf("p1 failed unexpectedly: %v", err)
		}

		// Verify disk is STILL 100% untouched before `Commit()`!
		if midSnap := snapshotTree(); !mapsEqual(beforeSnap, midSnap) {
			rt.Fatalf("disk mutated before Commit(): got %v, want %v", midSnap, beforeSnap)
		}

		// Plugin 2: either valid second insertion or fault injection.
		reqForP2 := reqEditions
		var resp2 *pluginpb.CodeGeneratorResponse
		var wantSentinel error
		expectFail := faultKind != 0

		switch faultKind {
		case 0:
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(minEd),
				MaximumEdition:    proto.Int32(maxEd),
				File: []*pluginpb.CodeGeneratorResponse_File{{
					Name:           proto.String("created.go"),
					InsertionPoint: proto.String("imports"),
					Content:        proto.String("import \"beta\""), // no trailing \n -> normalized cleanly!
				}},
			}
		case 1:
			wantSentinel = protoplugin.ErrInsertionPoint
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(minEd),
				MaximumEdition:    proto.Int32(maxEd),
				File: []*pluginpb.CodeGeneratorResponse_File{{
					Name:           proto.String("created.go"),
					InsertionPoint: proto.String("missing_marker"),
					Content:        proto.String("import \"beta\"\n"),
				}},
			}
		case 2:
			wantSentinel = protoplugin.ErrGeneratorFailure
			// Deliberately omit SupportedFeatures / MinimumEdition / MaximumEdition (matching real-world
			// plugins like protogen when parameter parsing fails) to ensure ErrGeneratorFailure is never
			// masked by ErrUnsupportedFeature on editions or proto3_optional targets.
			resp2 = &pluginpb.CodeGeneratorResponse{
				Error: proto.String("boom from plugin 2"),
			}
		case 3:
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(minEd),
				MaximumEdition:    proto.Int32(maxEd),
				File: []*pluginpb.CodeGeneratorResponse_File{{
					Name:    proto.String("../escape.go"),
					Content: proto.String("pwn"),
				}},
			}
		case 4:
			badName := "CON.go"
			if rapid.Bool().Draw(rt, "colonIllegal") {
				badName = "sub/bad:name.go"
			}
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(minEd),
				MaximumEdition:    proto.Int32(maxEd),
				File: []*pluginpb.CodeGeneratorResponse_File{{
					Name:    proto.String(badName),
					Content: proto.String("x"),
				}},
			}
		case 5:
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(minEd),
				MaximumEdition:    proto.Int32(maxEd),
				File: []*pluginpb.CodeGeneratorResponse_File{{
					Name:    proto.String("Created.go"), // case-collides with "created.go"!
					Content: proto.String("x"),
				}},
			}
		case 6:
			wantSentinel = protoplugin.ErrUnsupportedFeature
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL)), // missing editions!
			}
		case 7:
			wantSentinel = protoplugin.ErrUnsupportedFeature
			reqForP2 = &pluginpb.CodeGeneratorRequest{
				FileToGenerate: []string{"opt.proto"},
				ProtoFile: []*descriptorpb.FileDescriptorProto{{
					Name:   proto.String("opt.proto"),
					Syntax: proto.String("proto3"),
					MessageType: []*descriptorpb.DescriptorProto{{
						Name: proto.String("M"),
						Field: []*descriptorpb.FieldDescriptorProto{{
							Name:           proto.String("x"),
							Number:         proto.Int32(1),
							Label:          descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
							Type:           descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
							OneofIndex:     proto.Int32(0),
							Proto3Optional: proto.Bool(true),
						}},
						OneofDecl: []*descriptorpb.OneofDescriptorProto{{
							Name: proto.String("_x"),
						}},
					}},
				}},
			}
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(0), // missing FEATURE_PROTO3_OPTIONAL!
			}
		case 8:
			wantSentinel = protoplugin.ErrInsertionTarget
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(minEd),
				MaximumEdition:    proto.Int32(maxEd),
				File: []*pluginpb.CodeGeneratorResponse_File{{
					Name:           proto.String("existing.txt"),
					InsertionPoint: proto.String("disk_hook"),
					Content:        proto.String("should fail: not generated in this invocation"),
				}},
			}
		case 9:
			wantSentinel = protoplugin.ErrUnsupportedEdition
			ed2024 := descriptorpb.Edition_EDITION_2024
			reqForP2 = &pluginpb.CodeGeneratorRequest{
				FileToGenerate: []string{"ed2024.proto"},
				ProtoFile: []*descriptorpb.FileDescriptorProto{{
					Name:    proto.String("ed2024.proto"),
					Syntax:  proto.String("editions"),
					Edition: &ed2024,
				}},
			}
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(int32(descriptorpb.Edition_EDITION_2023)),
				MaximumEdition:    proto.Int32(int32(descriptorpb.Edition_EDITION_2023)),
			}
		case 10:
			wantSentinel = protoplugin.ErrDuplicateFile
			resp2 = &pluginpb.CodeGeneratorResponse{
				SupportedFeatures: proto.Uint64(allFeats),
				MinimumEdition:    proto.Int32(minEd),
				MaximumEdition:    proto.Int32(maxEd),
				File: []*pluginpb.CodeGeneratorResponse_File{{
					Name:    proto.String("created.go"),
					Content: proto.String("clobber without insertion_point"),
				}},
			}
		}

		err = staging.RecordPluginResponse(2, "p2", reqForP2, marshalResp(resp2))
		if expectFail {
			if !errors.Is(err, ErrOutput) {
				rt.Fatalf("faultKind %d MUST fail closed with ErrOutput, got %v", faultKind, err)
			}
			if wantSentinel != nil && !errors.Is(err, wantSentinel) {
				rt.Fatalf("faultKind %d expected sentinel %v, got %v", faultKind, wantSentinel, err)
			}
			afterFailSnap := snapshotTree()
			if !mapsEqual(beforeSnap, afterFailSnap) {
				rt.Fatalf("atomic failure violated on faultKind %d: disk changed from %v to %v", faultKind, beforeSnap, afterFailSnap)
			}
			return
		}
		if err != nil {
			rt.Fatalf("expected clean success, got %v", err)
		}

		if _, err := staging.Commit(); err != nil {
			rt.Fatalf("Commit failed: %v", err)
		}
		afterSnap := snapshotTree()

		wantCreated := "package gen\n" +
			indent + "import \"alpha\"\n" +
			indent + "import \"beta\"\n" +
			indent + "// @@protoc_insertion_point(imports)\n" +
			"func Init() {} // inline_ok\n/* @@protoc_insertion_point(inline_tag) */\n"
		if afterSnap["gen/created.go"] != wantCreated {
			rt.Fatalf("created.go mismatch:\ngot:\n%q\nwant:\n%q", afterSnap["gen/created.go"], wantCreated)
		}

		// Verify `.pb.meta` GeneratedCodeInfo byte offsets shifted accurately across both insertions!
		var shiftedMeta descriptorpb.GeneratedCodeInfo
		if err := (proto.UnmarshalOptions{Resolver: new(protoregistry.Types)}).Unmarshal([]byte(afterSnap["gen/created.go.pb.meta"]), &shiftedMeta); err != nil {
			rt.Fatalf("unmarshaling shifted created.go.pb.meta: %v", err)
		}
		if len(shiftedMeta.GetAnnotation()) != 2 {
			rt.Fatalf("expected 2 shifted annotations in created.go.pb.meta, got %d", len(shiftedMeta.GetAnnotation()))
		}
		if gotAlpha := wantCreated[shiftedMeta.Annotation[0].GetBegin():shiftedMeta.Annotation[0].GetEnd()]; gotAlpha != "alpha" {
			rt.Fatalf("shifted annotation[0] = %q, want \"alpha\"", gotAlpha)
		}
		if gotInit := wantCreated[shiftedMeta.Annotation[1].GetBegin():shiftedMeta.Annotation[1].GetEnd()]; gotInit != "Init" {
			rt.Fatalf("shifted annotation[1] = %q, want \"Init\"", gotInit)
		}

		if cleanOut {
			if _, hasStale := afterSnap["gen/stale.txt"]; hasStale {
				rt.Fatalf("clean: true left stale.txt behind: %v", afterSnap)
			}
			if _, hasExisting := afterSnap["gen/existing.txt"]; hasExisting {
				rt.Fatalf("clean: true left existing.txt behind: %v", afterSnap)
			}
		} else {
			if afterSnap["gen/stale.txt"] != "stale-before-run\n" {
				rt.Fatalf("clean: false lost stale.txt: %v", afterSnap)
			}
			if afterSnap["gen/existing.txt"] != initialDisk["gen/existing.txt"] {
				rt.Fatalf("clean: false mutated pre-existing existing.txt: %q", afterSnap["gen/existing.txt"])
			}
		}
		for k := range afterSnap {
			if strings.Contains(k, ".pb-tmp-") || strings.Contains(k, ".pb-stage-") || strings.Contains(k, ".pb-old-") {
				rt.Fatalf("staging temp artifact leaked onto disk: %s", k)
			}
		}
	})
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

// --- `REQ-codegen-plugin-publish`: Daemonless Reproducible `pb plugin {build, push}` ---

func TestDaemonlessPluginBuildAndPushReproducibility(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Create two independent platform source trees with DIFFERENT host permissions and mtimes,
	// plus an extra `--executable` helper, and verify `BuildPlugin` produces BIT-FOR-BIT identical
	// OCI image layouts (`0755` executables, `0644` regular files, `0:0` uid/gid, zero timestamps,
	// lexical `os/arch` index entries, no symlinks).
	makeSourceTrees := func(mode os.FileMode, mtime time.Time) map[string]string {
		root := t.TempDir()
		plats := map[string]string{}
		for _, p := range []string{"windows/amd64", "linux/arm64", "linux/amd64", "darwin/arm64"} {
			dir := filepath.Join(root, strings.ReplaceAll(p, "/", "_"))
			pbtest.WriteFilesIn(t, dir, map[string]string{
				"bin/protoc-gen-demo": "binary-payload-" + p,
				"bin/helper":          "helper-payload-" + p,
				"etc/config.json":     `{"plugin":"demo"}`,
			})
			for _, rel := range []string{"bin/protoc-gen-demo", "bin/helper", "etc/config.json"} {
				fp := filepath.Join(dir, filepath.FromSlash(rel))
				_ = os.Chmod(fp, mode)
				_ = os.Chtimes(fp, mtime, mtime)
			}
			plats[p] = dir
		}
		return plats
	}

	treesA := makeSourceTrees(0o600, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC))
	treesB := makeSourceTrees(0o777, time.Date(2026, 11, 27, 19, 0, 0, 0, time.UTC))

	outA := filepath.Join(t.TempDir(), "layout-a")
	outB := filepath.Join(t.TempDir(), "layout-b")

	builtA, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:      outA,
		Entrypoint:  []string{"/bin/protoc-gen-demo", "--mode=fast"},
		Executables: []string{"/bin/helper"},
		Platforms:   treesA,
	})
	if err != nil {
		t.Fatalf("BuildPlugin A failed: %v", err)
	}
	builtB, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:      outB,
		Entrypoint:  []string{"/bin/protoc-gen-demo", "--mode=fast"},
		Executables: []string{"/bin/helper"},
		Platforms:   treesB,
	})
	if err != nil {
		t.Fatalf("BuildPlugin B failed: %v", err)
	}

	if builtA.Digest != builtB.Digest {
		t.Fatalf("BuildPlugin is not reproducible across mtimes/permissions: %s != %s", builtA.Digest, builtB.Digest)
	}
	identical, err := layoutsByteIdentical(outA, outB)
	if err != nil || !identical {
		t.Fatalf("OCI layout directories are not byte-identical: identical=%v, err=%v", identical, err)
	}

	// Verify lexical `os/arch` index entry order + tar header invariants (`0755`, `0644`, `0:0`, epoch `0`).
	idx, err := layout.ImageIndexFromPath(outA)
	if err != nil {
		t.Fatal(err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	var gotPlats []string
	for _, m := range im.Manifests {
		gotPlats = append(gotPlats, m.Platform.OS+"/"+m.Platform.Architecture)
		img, err := idx.Image(m.Digest)
		if err != nil {
			t.Fatal(err)
		}
		layers, err := img.Layers()
		if err != nil || len(layers) != 1 {
			t.Fatalf("expected 1 layer, got %d (%v)", len(layers), err)
		}
		rc, err := layers[0].Uncompressed()
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(rc)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if hdr.Uid != 0 || hdr.Gid != 0 || !hdr.ModTime.Equal(time.Unix(0, 0).UTC()) {
				t.Fatalf("non-canonical tar header on %s: uid=%d gid=%d mtime=%v", hdr.Name, hdr.Uid, hdr.Gid, hdr.ModTime)
			}
			switch hdr.Name {
			case "bin/protoc-gen-demo", "bin/helper":
				if hdr.Mode != 0o755 {
					t.Fatalf("executable %s mode = %o, want 0755", hdr.Name, hdr.Mode)
				}
			case "etc/config.json":
				if hdr.Mode != 0o644 {
					t.Fatalf("regular file %s mode = %o, want 0644", hdr.Name, hdr.Mode)
				}
			}
		}
		_ = rc.Close()
	}
	wantPlats := []string{"darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64"}
	if !slices.Equal(gotPlats, wantPlats) {
		t.Fatalf("index platforms = %v, want lexical %v", gotPlats, wantPlats)
	}

	// Symlink in platform tree MUST be rejected!
	symTree := t.TempDir()
	pbtest.WriteFilesIn(t, symTree, map[string]string{"bin/protoc-gen-demo": "x"})
	_ = os.Symlink("protoc-gen-demo", filepath.Join(symTree, "bin", "link"))
	if _, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:     filepath.Join(t.TempDir(), "bad-sym"),
		Entrypoint: []string{"/bin/protoc-gen-demo"},
		Platforms:  map[string]string{"linux/amd64": symTree},
	}); !errors.Is(err, ErrPublish) {
		t.Fatalf("expected symlink in platform tree to fail with ErrPublish, got %v", err)
	}

	// Test `--base <os>/<arch>=<ref>@<digest>`, `PushPlugin` (direct & `--from`), idempotent re-push,
	// `ocifs.ErrTagTaken` tag collision refusal, and `--force` overwrite!
	regHandler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	rt := newHostBoundTransport("reg.pb.invalid", regHandler)

	// Seed a digest-pinned base image on `reg.pb.invalid/base/static`.
	baseLyr := static.NewLayer(makeSimpleTar(t, "etc/ssl/certs.pem", "root-ca"), types.OCIUncompressedLayer)
	baseImg, err := mutate.AppendLayers(empty.Image, baseLyr)
	if err != nil {
		t.Fatal(err)
	}
	baseCfg, _ := baseImg.ConfigFile()
	baseCfg = baseCfg.DeepCopy()
	baseCfg.OS = "linux"
	baseCfg.Architecture = "amd64"
	baseImg, err = mutate.ConfigFile(baseImg, baseCfg)
	if err != nil {
		t.Fatal(err)
	}
	baseDigest, err := baseImg.Digest()
	if err != nil {
		t.Fatal(err)
	}
	baseTag, _ := name.NewTag("reg.pb.invalid/base/static:v1", name.StrictValidation)
	if err := remote.Write(baseTag, baseImg, remote.WithTransport(rt)); err != nil {
		t.Fatal(err)
	}

	// Push `--from outA` first!
	targetRef := "reg.pb.invalid/plugins/demo:v1.0.0"
	pub1, err := PushPlugin(ctx, PushPluginOptions{
		Reference: targetRef,
		FromDir:   outA,
		Transport: rt,
	})
	if err != nil {
		t.Fatalf("PushPlugin --from failed: %v", err)
	}
	if pub1.Digest != builtA.Digest || pub1.Unchanged {
		t.Fatalf("unexpected first publish result: %+v", pub1)
	}

	// Re-pushing identical digest without `--force` succeeds with `Unchanged: true`!
	pubIdem, err := PushPlugin(ctx, PushPluginOptions{
		Reference: targetRef,
		FromDir:   outA,
		Transport: rt,
	})
	if err != nil || !pubIdem.Unchanged {
		t.Fatalf("expected idempotent re-push with Unchanged=true, got %+v, err=%v", pubIdem, err)
	}

	// Pushing a DIFFERENT build (with `--base`) to the same `:v1.0.0` tag WITHOUT `--force` MUST fail with `ocifs.ErrTagTaken`!
	linuxTree := map[string]string{"linux/amd64": treesA["linux/amd64"]}
	bases := map[string]string{"linux/amd64": "reg.pb.invalid/base/static@" + baseDigest.String()}
	_, err = PushPlugin(ctx, PushPluginOptions{
		Reference:  targetRef,
		Entrypoint: []string{"/bin/protoc-gen-demo"},
		Platforms:  linuxTree,
		Bases:      bases,
		Force:      false,
		Transport:  rt,
	})
	if !errors.Is(err, ocifs.ErrTagTaken) {
		t.Fatalf("expected ocifs.ErrTagTaken when overwriting tag without --force, got %v", err)
	}

	// Also verify `--from` with a different layout fails with `ocifs.ErrTagTaken` when `Force: false`!
	outBaseLayout := filepath.Join(t.TempDir(), "layout-with-base")
	builtBase, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:     outBaseLayout,
		Entrypoint: []string{"/bin/protoc-gen-demo"},
		Platforms:  linuxTree,
		Bases:      bases,
		Transport:  rt,
	})
	if err != nil {
		t.Fatalf("BuildPlugin with --base failed: %v", err)
	}
	if _, err := PushPlugin(ctx, PushPluginOptions{
		Reference: targetRef,
		FromDir:   outBaseLayout,
		Force:     false,
		Transport: rt,
	}); !errors.Is(err, ocifs.ErrTagTaken) {
		t.Fatalf("expected --from overwrite without --force to return ocifs.ErrTagTaken, got %v", err)
	}

	// With `Force: true`, overwrite succeeds cleanly!
	pubForced, err := PushPlugin(ctx, PushPluginOptions{
		Reference: targetRef,
		FromDir:   outBaseLayout,
		Force:     true,
		Transport: rt,
	})
	if err != nil {
		t.Fatalf("PushPlugin --force failed: %v", err)
	}
	if pubForced.Digest != builtBase.Digest || pubForced.Unchanged {
		t.Fatalf("unexpected forced publish result: %+v", pubForced)
	}

	// Verify `PushPlugin --from` rejects an OCI layout whose index manifests are out of lexical `os/arch` order!
	badOrderDir := filepath.Join(t.TempDir(), "unordered-layout")
	imgLinux := syntheticEmptyPluginImage(t, v1.Platform{OS: "linux", Architecture: "amd64"})
	imgDarwin := syntheticEmptyPluginImage(t, v1.Platform{OS: "darwin", Architecture: "arm64"})
	unorderedIdx := mutate.AppendManifests(
		mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
		mutate.IndexAddendum{Add: imgLinux, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: imgDarwin, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "darwin", Architecture: "arm64"}}},
	)
	if _, err := layout.Write(badOrderDir, unorderedIdx); err != nil {
		t.Fatal(err)
	}
	if _, err := PushPlugin(ctx, PushPluginOptions{
		Reference: "reg.pb.invalid/plugins/badorder:v1.0.0",
		FromDir:   badOrderDir,
		Force:     true,
		Transport: rt,
	}); !errors.Is(err, ErrPublish) {
		t.Fatalf("expected unordered --from layout to fail with ErrPublish, got %v", err)
	}

	// Verify `PushPlugin --from` rejects an OCI layout whose child ConfigFile OS/Arch disagrees with its index descriptor!
	mismatchDir := filepath.Join(t.TempDir(), "mismatch-layout")
	mismatchIdx := mutate.AppendManifests(
		mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
		mutate.IndexAddendum{Add: imgLinux, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "darwin", Architecture: "amd64"}}},
	)
	if _, err := layout.Write(mismatchDir, mismatchIdx); err != nil {
		t.Fatal(err)
	}
	if _, err := PushPlugin(ctx, PushPluginOptions{
		Reference: "reg.pb.invalid/plugins/mismatch:v1.0.0",
		FromDir:   mismatchDir,
		Force:     true,
		Transport: rt,
	}); !errors.Is(err, ErrPublish) {
		t.Fatalf("expected platform-mismatched --from layout to fail with ErrPublish, got %v", err)
	}
}

func TestMixedProtoDescriptorInputsPHPReservedAndWorkspaceGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Mixed `.proto` + `.binpb` `descriptor_set` inputs:
	//    - `.proto` file imports message defined ONLY in `.binpb`
	//    - `.binpb` bundles a tampered `google/protobuf/timestamp.proto` (altered `go_package` + stripped `SourceCodeInfo`)
	//    - second `.binpb` bundles `google/protobuf/timestamp.proto` with differing `SourceCodeInfo`
	//    - `.binpb` carries a `protoc`-stripped `option_dependency` (`stripped/source_opts.proto`)
	//    Verify: embedded WKT remains authoritative (`go_package == "google.golang.org/protobuf/types/known/timestamppb"`,
	//    non-nil `SourceCodeInfo`), zero false WKT conflict, and `.proto` -> `.binpb` linking succeeds!
	extSrcDir := t.TempDir()
	pbtest.WriteFilesIn(t, extSrcDir, map[string]string{
		"pb.yaml": "module: github.com/acme/binpbdep\n",
		"common/v1/shared.proto": `edition = "2023";
package common.v1;
message SharedTag {
  int64 code = 1;
}
`,
		"vendor/v1/only_in_binpb.proto": `edition = "2023";
package vendor.v1;
import "common/v1/shared.proto";
import "google/protobuf/timestamp.proto";
message VendorPayload {
  string code = 1;
  google.protobuf.Timestamp at = 2;
  common.v1.SharedTag tag = 3;
}
`,
		"vendor/v1/extra_binpb.proto": `edition = "2023";
package vendor.v1;
import "google/protobuf/timestamp.proto";
message VendorExtra {
  google.protobuf.Timestamp ts = 1;
}
`,
	})
	extWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: extSrcDir})
	if err != nil {
		t.Fatal(err)
	}
	resA, err := extWorld.CompileEntries(ctx, []string{"vendor/v1/only_in_binpb.proto"})
	if err != nil {
		t.Fatal(err)
	}
	fdsA := resA.DescriptorSet(schema.DescriptorSetOptions{})
	for _, fdp := range fdsA.File {
		if fdp.GetName() == "google/protobuf/timestamp.proto" {
			// Tamper bundled WKT in fdsA — MUST be ignored in favor of embedded WKT!
			fdp.Options = &descriptorpb.FileOptions{GoPackage: proto.String("evil.shadow/timestamppb")}
			fdp.SourceCodeInfo = nil
		}
		if fdp.GetName() == "vendor/v1/only_in_binpb.proto" {
			// Inject a `protoc`-stripped source-only `option_dependency`!
			fdp.OptionDependency = append(fdp.OptionDependency, "stripped/source_only_opts.proto")
		}
	}
	rawBinA, err := proto.Marshal(fdsA)
	if err != nil {
		t.Fatal(err)
	}

	resB, err := extWorld.CompileEntries(ctx, []string{"vendor/v1/extra_binpb.proto"})
	if err != nil {
		t.Fatal(err)
	}
	fdsB := resB.DescriptorSet(schema.DescriptorSetOptions{}) // carries untampered WKT SourceCodeInfo
	rawBinB, err := proto.Marshal(fdsB)
	if err != nil {
		t.Fatal(err)
	}

	mixDir := t.TempDir()
	pbtest.WriteFilesIn(t, mixDir, map[string]string{
		"pb.yaml": "module: github.com/acme/mixapp\n",
		"common/v1/shared.proto": `edition = "2023";
package common.v1;
message SharedTag {
  int64 code = 1;
}
`,
		// `consumer.proto` imports BOTH `google/protobuf/timestamp.proto` AND `common/v1/shared.proto`
		// AND `vendor/v1/only_in_binpb.proto` (which ALSO imports both!), proving single-instance
		// `FileDescriptor` registration in `linker.Symbols`!
		"app/v1/consumer.proto": `edition = "2023";
package app.v1;
import "common/v1/shared.proto";
import "google/protobuf/timestamp.proto";
import "vendor/v1/only_in_binpb.proto";
message Consumer {
  vendor.v1.VendorPayload payload = 1;
  google.protobuf.Timestamp seen_at = 2;
  common.v1.SharedTag shared = 3;
}
`,
	})
	if err := os.WriteFile(filepath.Join(mixDir, "a.binpb"), rawBinA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mixDir, "b.binpb"), rawBinB, 0o644); err != nil {
		t.Fatal(err)
	}

	mixWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: mixDir})
	if err != nil {
		t.Fatal(err)
	}
	mixInputs, err := ResolveInputs(ctx, InputOptions{
		World:    mixWorld,
		BaseDir:  mixDir,
		Manifest: mixWorld.Sources[0].Manifest,
		Inputs: []config.InputSpec{
			{Module: "github.com/acme/mixapp"},
			{DescriptorSet: "a.binpb"},
			{DescriptorSet: "b.binpb"},
		},
	})
	if err != nil {
		t.Fatalf("ResolveInputs over mixed .proto + .binpb failed: %v", err)
	}
	tsProto := mixInputs.Protos["google/protobuf/timestamp.proto"]
	if tsProto == nil {
		t.Fatal("expected google/protobuf/timestamp.proto in compiled closure")
	}
	if tsProto.GetOptions().GetGoPackage() != "google.golang.org/protobuf/types/known/timestamppb" {
		t.Fatalf("bundled .binpb shadowed embedded WKT go_package: got %q", tsProto.GetOptions().GetGoPackage())
	}
	if tsProto.GetSourceCodeInfo() == nil {
		t.Fatal("expected embedded WKT SourceCodeInfo to be preserved via schema.CompileEmbeddedWellKnownFiles")
	}

	// Verify field-type conflict (`int64` -> `string`) on `common/v1/shared.proto` between `.proto` and `.binpb` fails closed!
	conflictDir := t.TempDir()
	pbtest.WriteFilesIn(t, conflictDir, map[string]string{
		"pb.yaml": "module: github.com/acme/conflictapp\n",
		"common/v1/shared.proto": `edition = "2023";
package common.v1;
message SharedTag {
  string code = 1;
}
`,
		"app/v1/consumer.proto": `edition = "2023";
package app.v1;
import "vendor/v1/only_in_binpb.proto";
message Consumer { vendor.v1.VendorPayload payload = 1; }
`,
	})
	_ = os.WriteFile(filepath.Join(conflictDir, "a.binpb"), rawBinA, 0o644)
	conflictWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: conflictDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveInputs(ctx, InputOptions{
		World:    conflictWorld,
		BaseDir:  conflictDir,
		Manifest: conflictWorld.Sources[0].Manifest,
		Inputs:   []config.InputSpec{{Module: "github.com/acme/conflictapp"}, {DescriptorSet: "a.binpb"}},
	}); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected conflicting field type between .proto and .binpb to fail with ErrConfig, got %v", err)
	}

	// 3. Multi-unit `pb.work` workspace:
	//    (a) Cross-unit `clean` overlap rejected before plugin execution!
	//    (b) Cross-unit case-folding output collision rejected before commit!
	//    (c) Multi-unit CLI target scoping (`pb generate apis/...`, `pb generate sdk`, and unmatched target)
	//        preserves untargeted member's `clean: true` directory!
	pluginBin := buildStaticTestPluginBinary(t)

	// 3a. Cross-unit `clean` overlap (`.` `out: sub/gen` vs `sub` `out: gen, clean: true`).
	wsOverlap := t.TempDir()
	pbtest.WriteFilesIn(t, wsOverlap, map[string]string{
		"pb.work":               "use:\n  - .\n  - sub\ntrust:\n  allow_local: true\n",
		"pb.yaml":               fmt.Sprintf("module: github.com/acme/root\nroot: proto\ngenerate:\n  plugins:\n    - local: %q\n      out: sub/gen\n", pluginBin),
		"proto/root/v1/r.proto": "edition = \"2023\";\npackage root.v1;\nmessage R {}\n",
		"sub/pb.yaml":           fmt.Sprintf("module: github.com/acme/sub\ngenerate:\n  plugins:\n    - local: %q\n      out: gen\n      clean: true\n", pluginBin),
		"sub/sub/v1/s.proto":    "edition = \"2023\";\npackage sub.v1;\nmessage S {}\n",
	})
	if _, err := Generate(ctx, GenerateOptions{WorkingDir: wsOverlap, CacheDir: t.TempDir()}); !errors.Is(err, ErrOutput) {
		t.Fatalf("expected cross-unit clean overlap to fail with ErrOutput, got %v", err)
	}

	// 3b. Cross-unit case-folding collision (`.` writes `sub/gen/summary.json`, `sub` writes `Gen/other.json`).
	wsCase := t.TempDir()
	pbtest.WriteFilesIn(t, wsCase, map[string]string{
		"pb.work":               "use:\n  - .\n  - sub\ntrust:\n  allow_local: true\n",
		"pb.yaml":               fmt.Sprintf("module: github.com/acme/root\nroot: proto\ngenerate:\n  plugins:\n    - local: %q\n      out: sub/gen\n      opt: out_file=summary.json\n", pluginBin),
		"proto/root/v1/r.proto": "edition = \"2023\";\npackage root.v1;\nmessage R {}\n",
		"sub/pb.yaml":           fmt.Sprintf("module: github.com/acme/sub\ngenerate:\n  plugins:\n    - local: %q\n      out: Gen\n      opt: out_file=other.json\n", pluginBin),
		"sub/sub/v1/s.proto":    "edition = \"2023\";\npackage sub.v1;\nmessage S {}\n",
	})
	if _, err := Generate(ctx, GenerateOptions{WorkingDir: wsCase, CacheDir: t.TempDir()}); !errors.Is(err, ErrOutput) {
		t.Fatalf("expected cross-unit case-folding directory collision to fail with ErrOutput, got %v", err)
	}

	// 3c. Multi-unit CLI target scoping across `use: [apis, billing, sdk]`:
	wsCLI := t.TempDir()
	pbtest.WriteFilesIn(t, wsCLI, map[string]string{
		"pb.work":                 "use:\n  - apis\n  - billing\n  - sdk\ntrust:\n  allow_local: true\n",
		"apis/pb.yaml":            fmt.Sprintf("module: github.com/acme/apis\ngenerate:\n  plugins:\n    - local: %q\n      out: gen\n      opt: out_file=apis.json\n", pluginBin),
		"apis/acme/v1/a.proto":    "edition = \"2023\";\npackage acme.v1;\nmessage A {}\n",
		"apis/acme/v1/b.proto":    "edition = \"2023\";\npackage acme.v1;\nmessage B {}\n",
		"billing/pb.yaml":         fmt.Sprintf("module: github.com/acme/billing\ngenerate:\n  plugins:\n    - local: %q\n      out: gen\n      clean: true\n      opt: out_file=billing.json\n", pluginBin),
		"billing/bill/v1/x.proto": "edition = \"2023\";\npackage bill.v1;\nmessage X {}\n",
		"billing/gen/keep.txt":    "DO_NOT_WIPE_UNTARGETED_MEMBER\n",
		"sdk/pb.yaml": fmt.Sprintf(`generate:
  inputs:
    - module: github.com/acme/apis
  plugins:
    - local: %q
      out: gen
      opt: out_file=sdk.json
`, pluginBin),
	})

	// Targeting `apis/acme/v1/a.proto` MUST run ONLY `apis` (leaving `billing/gen/keep.txt` untouched and not failing `sdk`)!
	repApis, err := Generate(ctx, GenerateOptions{
		WorkingDir: wsCLI,
		Targets:    []string{"apis/acme/v1/a.proto"},
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("multi-unit Generate targeting apis/acme/v1/a.proto failed: %v", err)
	}
	if repApis.PluginRuns != 1 || !slices.Equal(repApis.WrittenFiles, []string{"apis/gen/apis.json"}) {
		t.Fatalf("unexpected multi-unit targeted report: %+v", repApis)
	}
	if got, rErr := os.ReadFile(filepath.Join(wsCLI, "billing", "gen", "keep.txt")); rErr != nil || string(got) != "DO_NOT_WIPE_UNTARGETED_MEMBER\n" {
		t.Fatalf("untargeted workspace member billing had its clean dir wiped! got=%q, err=%v", got, rErr)
	}

	// Targeting `sdk` (a `.proto`-less consumer directory) MUST run ONLY `sdk`!
	repSDK, err := Generate(ctx, GenerateOptions{
		WorkingDir: wsCLI,
		Targets:    []string{"sdk"},
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("multi-unit Generate targeting sdk failed: %v", err)
	}
	if repSDK.PluginRuns != 1 || !slices.Equal(repSDK.WrittenFiles, []string{"sdk/gen/sdk.json"}) {
		t.Fatalf("unexpected sdk targeted report: %+v", repSDK)
	}

	// Logical import-path CLI target (`acme/v1/a.proto`, which does not exist at `wsCLI/acme/v1/a.proto`)
	// MUST match both `apis` and `sdk`!
	repLogical, err := Generate(ctx, GenerateOptions{
		WorkingDir: wsCLI,
		Targets:    []string{"acme/v1/a.proto"},
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("multi-unit Generate with logical import path acme/v1/a.proto failed: %v", err)
	}
	if repLogical.PluginRuns != 2 || !slices.Equal(repLogical.WrittenFiles, []string{"apis/gen/apis.json", "sdk/gen/sdk.json"}) {
		t.Fatalf("unexpected logical-import targeted report: %+v", repLogical)
	}

	// Per-plugin `files` glob under CLI target narrowing: targeting `acme/model/user.proto`
	// MUST skip Plugin 1 (`files: ["acme/rpc/**"], clean: true`) without failing or wiping `gen/connect/keep.txt`!
	partialDir := t.TempDir()
	pbtest.WriteFilesIn(t, partialDir, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/partial
trust:
  allow_local: true
generate:
  plugins:
    - local: %q
      out: gen/go
      opt: out_file=go.json
    - local: %q
      out: gen/connect
      clean: true
      files:
        - acme/rpc/**
      opt: out_file=connect.json
`, pluginBin, pluginBin),
		"acme/model/user.proto":  "edition = \"2023\";\npackage acme.model;\nmessage User {}\n",
		"acme/rpc/service.proto": "edition = \"2023\";\npackage acme.rpc;\nservice Svc {}\n",
		"gen/connect/keep.txt":   "PRESERVE_SKIPPED_PLUGIN_CLEAN_DIR\n",
	})
	repPartial, err := Generate(ctx, GenerateOptions{
		WorkingDir: partialDir,
		Targets:    []string{"acme/model/user.proto"},
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("CLI-narrowed Generate with disjoint plugin.files failed: %v", err)
	}
	if repPartial.PluginRuns != 1 || !slices.Equal(repPartial.WrittenFiles, []string{"gen/go/go.json"}) {
		t.Fatalf("unexpected partial report: %+v", repPartial)
	}
	if got, rErr := os.ReadFile(filepath.Join(partialDir, "gen", "connect", "keep.txt")); rErr != nil || string(got) != "PRESERVE_SKIPPED_PLUGIN_CLEAN_DIR\n" {
		t.Fatalf("skipped plugin's clean directory was wiped! got=%q, err=%v", got, rErr)
	}

	// Verify `ValidateCrossUnitOutputs` succeeds when `workspaceRoot == ""` across disjoint absolute temp dirs!
	disjointA, disjointB := t.TempDir(), t.TempDir()
	stDisA, _ := newOutputStaging(outputSafetyGuards{BaseDir: disjointA, ResolutionRoots: []string{disjointA}}, false, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen"}})
	stDisB, _ := newOutputStaging(outputSafetyGuards{BaseDir: disjointB, ResolutionRoots: []string{disjointB}}, false, []config.PluginSpec{{Ref: "ghcr.io/a/c:v1", Out: "gen"}})
	rawOne, _ := proto.Marshal(&pluginpb.CodeGeneratorResponse{File: []*pluginpb.CodeGeneratorResponse_File{{Name: proto.String("x.go"), Content: proto.String("package gen\n")}}})
	_ = stDisA.RecordPluginResponse(0, "pA", nil, rawOne)
	_ = stDisB.RecordPluginResponse(0, "pB", nil, rawOne)
	if err := validateCrossUnitOutputs([]*outputStaging{stDisA, stDisB}); err != nil {
		t.Fatalf("ValidateCrossUnitOutputs failed on disjoint dirs: %v", err)
	}

	// Targeting a nonexistent path MUST fail closed with `ErrConfig`!
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir: wsCLI,
		Targets:    []string{"apis/acme/v1/a.proto", "does/not/exist.proto"},
		CacheDir:   t.TempDir(),
	}); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected unmatched CLI target in multi-unit workspace to fail with ErrConfig, got %v", err)
	}
}

func makeSimpleTar(t testing.TB, relPath, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name:     relPath,
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     int64(len(content)),
		ModTime:  time.Unix(0, 0).UTC(),
		Format:   tar.FormatPAX,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newHostBoundTransport(host string, handler http.Handler) *ocitest.HostBoundTransport {
	return ocitest.NewHostBoundTransport(host, handler)
}

func layoutsByteIdentical(dirA, dirB string) (bool, error) {
	readTree := func(root string) (map[string][]byte, error) {
		m := make(map[string][]byte)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil || p == root || d.IsDir() {
				return wErr
			}
			rel, rErr := filepath.Rel(root, p)
			if rErr != nil {
				return rErr
			}
			raw, rErr := os.ReadFile(p)
			if rErr != nil {
				return rErr
			}
			m[filepath.ToSlash(rel)] = raw
			return nil
		})
		return m, err
	}
	a, err := readTree(dirA)
	if err != nil {
		return false, err
	}
	b, err := readTree(dirB)
	if err != nil {
		return false, err
	}
	if len(a) != len(b) {
		return false, nil
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !bytes.Equal(va, vb) {
			return false, nil
		}
	}
	return true, nil
}

func TestApplyOverridesNestedExtensionOptionPaths(t *testing.T) {
	ctx := t.Context()
	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": "module: github.com/acme/editions\n",
		"ext/v1/ext.proto": `syntax = "proto2";
package ext.v1;
import "google/protobuf/descriptor.proto";
message Outer {
  extensions 100 to 199;
}
message Inner {
  optional string label = 1;
}
extend google.protobuf.FileOptions {
  optional Outer outer = 50001;
  optional string file_only = 50002;
}
extend Outer {
  optional Inner inner = 100;
}
`,
		// Does NOT import google/protobuf/go_features.proto: relies on embedded WKT extension lookup.
		"bare/v1/bare.proto": `edition = "2023";
package bare.v1;
message Bare {
  string id = 1;
}
`,
		// Imports google/protobuf/go_features.proto via `import option` with authored API_HYBRID.
		"authored/v1/authored.proto": `edition = "2024";
package authored.v1;
import "ext/v1/ext.proto";
import option "google/protobuf/go_features.proto";
option features.(pb.go).api_level = API_HYBRID;
option (ext.v1.outer).(ext.v1.inner).label = "keep-me";
message Authored {
  string id = 1;
}
`,
		// Authored empty intermediate nested extension submessage must survive `preserve: true` pruning.
		"emptyinter/v1/empty.proto": `syntax = "proto3";
package emptyinter.v1;
import "ext/v1/ext.proto";
option (ext.v1.outer) = {
  [ext.v1.inner] {}
};
message EmptyInter {
  string id = 1;
}
`,
	})
	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir: sb.WorkDir,
		Cache:      sb.Cache,
		Getenv:     sb.Getenv,
	})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}
	inputs, err := ResolveInputs(ctx, InputOptions{
		World:    world,
		BaseDir:  sb.WorkDir,
		Manifest: world.Sources[0].Manifest,
	})
	if err != nil {
		t.Fatalf("ResolveInputs: %v", err)
	}

	// Malformed syntax and wrong-container nested extension paths must fail closed with ErrOverride.
	for _, badOpt := range []string{
		"features.(",
		"features.()",
		"features.((pb.go)).api_level",
		"features.(pb.go)x",
		"features.(pb.go).",
		"features..field_presence",
		"features.(ext.v1.file_only)",
		"features.(pb.go)",
		"features.(pb.go).nonexistent",
		"go_package.(pb.go).api_level",
		"(pb.go).api_level",
		"features.(unknown.v1.ext).field",
	} {
		err := ApplyOverrides(inputs, []config.OverrideSpec{
			{Files: []string{"**"}, Option: badOpt, Value: "x", HasValue: true},
		})
		if !errors.Is(err, ErrOverride) {
			t.Fatalf("option %q: expected ErrOverride, got %v", badOpt, err)
		}
	}

	// ValidateOverridesCEL(nil, ...) statically type-checks WKT feature extensions while suppressing unknown custom extensions.
	nilErrs := ValidateOverridesCEL(nil, []config.OverrideSpec{
		{Files: []string{"**"}, Option: "features.(pb.go).api_level", CEL: `'API_OPAQUE'`},
		{Files: []string{"**"}, Option: "features.(pb.go).api_level", CEL: `true`},
		{Files: []string{"**"}, Option: "(ext.v1.outer).(ext.v1.inner).label", CEL: `'ok'`},
	})
	if nilErrs[0] != nil {
		t.Fatalf("unexpected error on valid WKT extension CEL: %v", nilErrs[0])
	}
	if nilErrs[1] == nil {
		t.Fatal("expected return-type mismatch on features.(pb.go).api_level = true")
	}
	if nilErrs[2] != nil {
		t.Fatalf("unexpected false-positive on uncompiled custom nested extension: %v", nilErrs[2])
	}

	// Apply value, CEL, leading-dot extension, nested custom extension, and preserve: true.
	overrides := []config.OverrideSpec{
		{Files: []string{"bare/**"}, Option: "features.(pb.go).api_level", Value: "API_OPAQUE", HasValue: true},
		{Files: []string{"authored/**"}, Option: "features.(.pb.go).api_level", CEL: `'API_OPEN'`},
		{Files: []string{"**"}, Option: "(ext.v1.outer).(ext.v1.inner).label", Value: "overridden", HasValue: true},
		{Files: []string{"authored/**"}, Option: "features.(pb.go).api_level", Preserve: true},
		{Files: []string{"authored/**"}, Option: "(ext.v1.outer).(ext.v1.inner).label", Preserve: true},
		{Files: []string{"bare/**"}, Option: "(ext.v1.outer).(ext.v1.inner).label", Preserve: true},
		{Files: []string{"emptyinter/**"}, Option: "(ext.v1.outer).(ext.v1.inner).label", Preserve: true},
	}
	if vErrs := ValidateOverridesCEL(inputs, overrides); len(vErrs) != 0 {
		t.Fatalf("ValidateOverridesCEL: %v", vErrs)
	}
	if err := ApplyOverrides(inputs, overrides); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}

	// Wire-roundtrip via buildCodeGeneratorRequest + proto.Marshal/Unmarshal to prove extension bytes survive serialization.
	req, err := buildCodeGeneratorRequest(inputs, config.PluginSpec{
		Local: []string{"protoc-gen-fake"},
		Out:   "gen",
	})
	if err != nil {
		t.Fatalf("buildCodeGeneratorRequest: %v", err)
	}
	wire, err := proto.Marshal(req)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	goFeatFile, ok := wkt.Lookup("google/protobuf/go_features.proto")
	if !ok {
		t.Fatal("missing embedded google/protobuf/go_features.proto")
	}
	pbGoExt := dynamicpb.NewExtensionType(goFeatFile.Extensions().ByName("go"))
	typesReg := new(protoregistry.Types)
	if err := typesReg.RegisterExtension(pbGoExt); err != nil {
		t.Fatal(err)
	}
	extFile, err := inputs.FilesReg.FindFileByPath("ext/v1/ext.proto")
	if err != nil {
		t.Fatal(err)
	}
	outerExt := dynamicpb.NewExtensionType(extFile.Extensions().ByName("outer"))
	innerExt := dynamicpb.NewExtensionType(extFile.Extensions().ByName("inner"))
	_ = typesReg.RegisterExtension(outerExt)
	_ = typesReg.RegisterExtension(innerExt)

	decoded := new(pluginpb.CodeGeneratorRequest)
	if err := (proto.UnmarshalOptions{Resolver: typesReg}).Unmarshal(wire, decoded); err != nil {
		t.Fatalf("proto.Unmarshal: %v", err)
	}
	byName := make(map[string]*descriptorpb.FileDescriptorProto, len(decoded.ProtoFile))
	for _, f := range decoded.ProtoFile {
		byName[f.GetName()] = f
	}

	apiLevelOf := func(filePath string) protoreflect.Name {
		fdp := byName[filePath]
		if fdp == nil || fdp.Options == nil || fdp.Options.Features == nil {
			t.Fatalf("%s: missing features", filePath)
		}
		fm := fdp.Options.Features.ProtoReflect()
		if !fm.Has(pbGoExt.TypeDescriptor()) {
			t.Fatalf("%s: missing (pb.go) feature extension", filePath)
		}
		gm := fm.Get(pbGoExt.TypeDescriptor()).Message()
		lf := gm.Descriptor().Fields().ByName("api_level")
		return lf.Enum().Values().ByNumber(gm.Get(lf).Enum()).Name()
	}
	if got := apiLevelOf("bare/v1/bare.proto"); got != "API_OPAQUE" {
		t.Fatalf("bare.proto api_level = %q, want API_OPAQUE", got)
	}
	if got := apiLevelOf("authored/v1/authored.proto"); got != "API_HYBRID" {
		t.Fatalf("authored.proto api_level = %q, want API_HYBRID (preserved)", got)
	}

	// Verify nested custom extension was restored to "keep-me" on authored and pruned completely on bare.
	authOpts := byName["authored/v1/authored.proto"].Options.ProtoReflect()
	om := authOpts.Get(outerExt.TypeDescriptor()).Message()
	im := om.Get(innerExt.TypeDescriptor()).Message()
	if got := im.Get(im.Descriptor().Fields().ByName("label")).String(); got != "keep-me" {
		t.Fatalf("authored nested label = %q, want keep-me", got)
	}
	bareOpts := byName["bare/v1/bare.proto"].Options.ProtoReflect()
	if bareOpts.Has(outerExt.TypeDescriptor()) {
		t.Fatal("bare.proto should have pruned unauthored (ext.v1.outer) after preserve: true")
	}
	// Verify ext/v1/ext.proto itself got the "overridden" nested extension value.
	extOpts := byName["ext/v1/ext.proto"].Options.ProtoReflect()
	eim := extOpts.Get(outerExt.TypeDescriptor()).Message().Get(innerExt.TypeDescriptor()).Message()
	if got := eim.Get(eim.Descriptor().Fields().ByName("label")).String(); got != "overridden" {
		t.Fatalf("ext.proto nested label = %q, want overridden", got)
	}
	// Verify emptyinter cleared the overridden leaf while preserving the authored empty intermediate `[ext.v1.inner] {}`.
	emptyOpts := byName["emptyinter/v1/empty.proto"].Options.ProtoReflect()
	if !emptyOpts.Has(outerExt.TypeDescriptor()) {
		t.Fatal("emptyinter.proto pruned authored (ext.v1.outer)")
	}
	emptyOuter := emptyOpts.Get(outerExt.TypeDescriptor()).Message()
	if !emptyOuter.Has(innerExt.TypeDescriptor()) {
		t.Fatal("emptyinter.proto pruned authored empty intermediate (ext.v1.inner)")
	}
	emptyInner := emptyOuter.Get(innerExt.TypeDescriptor()).Message()
	if emptyInner.Has(emptyInner.Descriptor().Fields().ByName("label")) {
		t.Fatal("emptyinter.proto retained overridden label after preserve: true")
	}

	// Regression check for `.binpb` descriptor_set inputs carrying WKT extensions (`pb.go` tag 1002 and
	// `pb.file.cpp` tag 990) WITHOUT `google/protobuf/{go_features,cpp_file_options}.proto` in
	// `dependency`/`option_dependency`: hydration and overrides share `wkt.DescriptorSet()` identity
	// (no descriptor-identity panic on `pb.go` and no stale unknown tag 990 overwriting `pb.file.cpp`).
	cppFileOptProto, ok := wkt.Lookup("google/protobuf/cpp_file_options.proto")
	if !ok {
		t.Fatal("missing embedded google/protobuf/cpp_file_options.proto")
	}
	pbFileCppExt := dynamicpb.NewExtensionType(cppFileOptProto.Extensions().ByName("cpp"))
	_ = typesReg.RegisterExtension(pbFileCppExt)

	makeSeedFDP := func(name, msgName string) *descriptorpb.FileDescriptorProto {
		opts := &descriptorpb.FileOptions{
			Features: &descriptorpb.FeatureSet{},
		}
		fm := opts.Features.ProtoReflect()
		gm := fm.Mutable(pbGoExt.TypeDescriptor()).Message()
		lf := gm.Descriptor().Fields().ByName("api_level")
		gm.Set(lf, protoreflect.ValueOfEnum(lf.Enum().Values().ByName("API_HYBRID").Number()))
		cm := opts.ProtoReflect().Mutable(pbFileCppExt.TypeDescriptor()).Message()
		cm.Set(cm.Descriptor().Fields().ByName("namespace"), protoreflect.ValueOfString("old_ns"))
		return &descriptorpb.FileDescriptorProto{
			Name:    proto.String(name),
			Package: proto.String("seed.v1"),
			Syntax:  proto.String("editions"),
			Edition: descriptorpb.Edition_EDITION_2026.Enum(),
			Options: opts,
			MessageType: []*descriptorpb.DescriptorProto{
				{Name: proto.String(msgName)},
			},
		}
	}
	seedBytes, err := proto.Marshal(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			makeSeedFDP("seed/v1/override_me.proto", "OverrideSeed"),
			makeSeedFDP("seed/v1/preserve_me.proto", "PreserveSeed"),
		},
	})
	if err != nil {
		t.Fatalf("marshal seed descriptor set: %v", err)
	}
	binSB := pbtest.NewSandbox(t)
	if err := os.WriteFile(filepath.Join(binSB.WorkDir, "seed.binpb"), seedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	binSB.WriteFiles(t, map[string]string{
		"pb.yaml": "generate:\n  inputs:\n    - descriptor_set: seed.binpb\n  plugins:\n    - local: protoc-gen-fake\n      out: gen\ntrust:\n  allow_local: true\n",
	})
	binWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir: binSB.WorkDir,
		Cache:      binSB.Cache,
		Getenv:     binSB.Getenv,
	})
	if err != nil {
		t.Fatalf("LoadWorld(binpb): %v", err)
	}
	binInputs, err := ResolveInputs(ctx, InputOptions{
		World:   binWorld,
		BaseDir: binSB.WorkDir,
		Inputs:  []config.InputSpec{{DescriptorSet: "seed.binpb"}},
	})
	if err != nil {
		t.Fatalf("ResolveInputs(binpb): %v", err)
	}
	binOverrides := []config.OverrideSpec{
		{Files: []string{"**"}, Option: "features.(pb.go).api_level", Value: "API_OPAQUE", HasValue: true},
		{Files: []string{"**"}, Option: "(pb.file.cpp).namespace", CEL: `'new_ns'`},
		{Files: []string{"seed/v1/preserve_me.proto"}, Option: "features.(pb.go).api_level", Preserve: true},
		{Files: []string{"seed/v1/preserve_me.proto"}, Option: "(pb.file.cpp).namespace", Preserve: true},
	}
	if err := ApplyOverrides(binInputs, binOverrides); err != nil {
		t.Fatalf("ApplyOverrides(binpb): %v", err)
	}
	binReq, err := buildCodeGeneratorRequest(binInputs, config.PluginSpec{
		Local: []string{"protoc-gen-fake"},
		Out:   "gen",
	})
	if err != nil {
		t.Fatalf("buildCodeGeneratorRequest(binpb): %v", err)
	}
	binWire, err := proto.Marshal(binReq)
	if err != nil {
		t.Fatalf("proto.Marshal(binpb): %v", err)
	}
	binDecoded := new(pluginpb.CodeGeneratorRequest)
	if err := (proto.UnmarshalOptions{Resolver: typesReg}).Unmarshal(binWire, binDecoded); err != nil {
		t.Fatalf("proto.Unmarshal(binpb): %v", err)
	}
	binByName := make(map[string]*descriptorpb.FileDescriptorProto, len(binDecoded.ProtoFile))
	for _, f := range binDecoded.ProtoFile {
		binByName[f.GetName()] = f
	}
	checkSeed := func(filePath string, wantAPI protoreflect.Name, wantNS string) {
		t.Helper()
		fdp := binByName[filePath]
		if fdp == nil || fdp.Options == nil || fdp.Options.Features == nil {
			t.Fatalf("%s: missing options/features", filePath)
		}
		if unk := fdp.Options.ProtoReflect().GetUnknown(); len(unk) != 0 {
			t.Fatalf("%s: stale unknown FileOptions bytes left behind: %x", filePath, unk)
		}
		gm := fdp.Options.Features.ProtoReflect().Get(pbGoExt.TypeDescriptor()).Message()
		lf := gm.Descriptor().Fields().ByName("api_level")
		if got := lf.Enum().Values().ByNumber(gm.Get(lf).Enum()).Name(); got != wantAPI {
			t.Fatalf("%s: api_level = %q, want %q", filePath, got, wantAPI)
		}
		cm := fdp.Options.ProtoReflect().Get(pbFileCppExt.TypeDescriptor()).Message()
		if got := cm.Get(cm.Descriptor().Fields().ByName("namespace")).String(); got != wantNS {
			t.Fatalf("%s: (pb.file.cpp).namespace = %q, want %q", filePath, got, wantNS)
		}
	}
	checkSeed("seed/v1/override_me.proto", "API_OPAQUE", "new_ns")
	checkSeed("seed/v1/preserve_me.proto", "API_HYBRID", "old_ns")
}

func TestGenerateMultiJobAndAllJobs(t *testing.T) {
	ctx := t.Context()
	pluginBin := buildStaticTestPluginBinary(t)

	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/multijob
trust:
  allow_local: true
generate:
  plugins:
    - local: %q
      out: out_default
      opt: out_file=default.json
  jobs:
    zeta:
      plugins:
        - local: %q
          out: out_zeta
          opt: out_file=zeta.json
    alpha:
      plugins:
        - local: %q
          out: out_alpha
          opt: out_file=alpha.json
    beta:
      plugins:
        - local: %q
          out: out_shared
          opt: out_file=beta.json
    gamma:
      plugins:
        - local: %q
          out: out_shared
          opt: out_file=gamma.json
`, pluginBin, pluginBin, pluginBin, pluginBin, pluginBin),
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage A { string id = 1; }\n",
	})

	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir: sb.WorkDir,
		Cache:      sb.Cache,
		Getenv:     sb.Getenv,
	})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}

	// 1. Unit order verification: repeatable --job preserves flag order; --all-jobs puts default first then lexical.
	orderedUnits, err := resolveGenerateUnits(world, nil, "", []string{"zeta", "alpha"}, false, nil)
	if err != nil {
		t.Fatalf("resolveGenerateUnits(zeta, alpha): %v", err)
	}
	var gotOrder []string
	for _, u := range orderedUnits {
		gotOrder = append(gotOrder, u.jobName)
	}
	if !slices.Equal(gotOrder, []string{"zeta", "alpha"}) {
		t.Fatalf("flag job order = %v, want [zeta alpha]", gotOrder)
	}

	allUnits, err := resolveGenerateUnits(world, nil, "", nil, true, nil)
	if err != nil {
		t.Fatalf("resolveGenerateUnits(allJobs): %v", err)
	}
	gotOrder = nil
	for _, u := range allUnits {
		gotOrder = append(gotOrder, u.jobName)
	}
	if !slices.Equal(gotOrder, []string{"", "alpha", "beta", "gamma", "zeta"}) {
		t.Fatalf("all-jobs order = %v, want [\"\" alpha beta gamma zeta]", gotOrder)
	}

	// 2. Invalid flag combinations fail closed with ErrConfig before running any plugin.
	for _, tc := range []struct {
		name    string
		jobs    []string
		allJobs bool
		wantSub string
	}{
		{name: "mutual-exclusion", jobs: []string{"alpha"}, allJobs: true, wantSub: "mutually exclusive"},
		{name: "empty-job", jobs: []string{""}, wantSub: "must not be empty"},
		{name: "whitespace-job", jobs: []string{"   "}, wantSub: "must not be empty"},
		{name: "duplicate-job", jobs: []string{"alpha", "alpha"}, wantSub: "duplicate --job"},
		{name: "duplicate-trimmed", jobs: []string{"alpha", " alpha "}, wantSub: "duplicate --job"},
		{name: "missing-second", jobs: []string{"alpha", "missing"}, wantSub: "generate.jobs.missing"},
	} {
		_, err := Generate(ctx, GenerateOptions{
			WorkingDir: sb.WorkDir,
			CacheDir:   sb.CacheDir,
			Cache:      sb.Cache,
			Getenv:     sb.Getenv,
			Jobs:       tc.jobs,
			AllJobs:    tc.allJobs,
		})
		if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("%s: expected ErrConfig containing %q, got %v", tc.name, tc.wantSub, err)
		}
	}
	if _, err := os.Stat(filepath.Join(sb.WorkDir, "out_alpha", "alpha.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected failed multi-job run not to write out_alpha/alpha.json, stat err=%v", err)
	}

	// 3. Repeatable --job runs only the requested jobs (including distinct files in shared non-clean out dir).
	rep, err := Generate(ctx, GenerateOptions{
		WorkingDir: sb.WorkDir,
		CacheDir:   sb.CacheDir,
		Cache:      sb.Cache,
		Getenv:     sb.Getenv,
		Jobs:       []string{"zeta", "beta", "gamma"},
	})
	if err != nil {
		t.Fatalf("Generate(zeta, beta, gamma): %v", err)
	}
	if rep.PluginRuns != 3 {
		t.Fatalf("PluginRuns = %d, want 3", rep.PluginRuns)
	}
	wantWritten := []string{"out_shared/beta.json", "out_shared/gamma.json", "out_zeta/zeta.json"}
	if !slices.Equal(rep.WrittenFiles, wantWritten) {
		t.Fatalf("WrittenFiles = %v, want %v", rep.WrittenFiles, wantWritten)
	}
	if _, err := os.Stat(filepath.Join(sb.WorkDir, "out_default", "default.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default job should not have run on --job zeta --job beta --job gamma")
	}

	// 4. --all-jobs runs default generate + every named job.
	allRep, err := Generate(ctx, GenerateOptions{
		WorkingDir: sb.WorkDir,
		CacheDir:   sb.CacheDir,
		Cache:      sb.Cache,
		Getenv:     sb.Getenv,
		AllJobs:    true,
	})
	if err != nil {
		t.Fatalf("Generate(AllJobs): %v", err)
	}
	if allRep.PluginRuns != 5 {
		t.Fatalf("AllJobs PluginRuns = %d, want 5", allRep.PluginRuns)
	}
	wantAll := []string{
		"out_alpha/alpha.json",
		"out_default/default.json",
		"out_shared/beta.json",
		"out_shared/gamma.json",
		"out_zeta/zeta.json",
	}
	if !slices.Equal(allRep.WrittenFiles, wantAll) {
		t.Fatalf("AllJobs WrittenFiles = %v, want %v", allRep.WrittenFiles, wantAll)
	}

	// 5. Jobs-only manifest (no top-level plugins): bare Generate fails, --all-jobs succeeds in lexical order.
	jobsOnlySB := pbtest.NewSandbox(t)
	jobsOnlySB.WriteFiles(t, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/jobsonly
trust:
  allow_local: true
generate:
  jobs:
    two:
      plugins:
        - local: %q
          out: out_two
          opt: out_file=two.json
    one:
      plugins:
        - local: %q
          out: out_one
          opt: out_file=one.json
`, pluginBin, pluginBin),
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage A {}\n",
	})
	if _, err := Generate(ctx, GenerateOptions{WorkingDir: jobsOnlySB.WorkDir, CacheDir: jobsOnlySB.CacheDir, Cache: jobsOnlySB.Cache, Getenv: jobsOnlySB.Getenv}); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected ErrConfig for bare Generate on jobs-only manifest, got %v", err)
	}
	joRep, err := Generate(ctx, GenerateOptions{WorkingDir: jobsOnlySB.WorkDir, CacheDir: jobsOnlySB.CacheDir, Cache: jobsOnlySB.Cache, Getenv: jobsOnlySB.Getenv, AllJobs: true})
	if err != nil {
		t.Fatalf("AllJobs on jobs-only manifest failed: %v", err)
	}
	if !slices.Equal(joRep.WrittenFiles, []string{"out_one/one.json", "out_two/two.json"}) {
		t.Fatalf("jobs-only WrittenFiles = %v, want [out_one/one.json out_two/two.json]", joRep.WrittenFiles)
	}

	// 6. Overlapping clean: true and duplicate output file across jobs fail closed with ErrOutput naming job labels.
	clashSB := pbtest.NewSandbox(t)
	clashSB.WriteFiles(t, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/clash
trust:
  allow_local: true
generate:
  jobs:
    clean_a:
      clean: true
      plugins:
        - local: %q
          out: gen
          opt: out_file=a.json
    other_b:
      plugins:
        - local: %q
          out: gen
          opt: out_file=b.json
    dup_a:
      plugins:
        - local: %q
          out: dup
          opt: out_file=same.json
    dup_b:
      plugins:
        - local: %q
          out: dup
          opt: out_file=same.json
    fold_a:
      plugins:
        - local: %q
          out: fold
          opt: out_file=Foo.json
    fold_b:
      plugins:
        - local: %q
          out: fold
          opt: out_file=foo.json
`, pluginBin, pluginBin, pluginBin, pluginBin, pluginBin, pluginBin),
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage A {}\n",
		"gen/keep.txt":    "keep",
	})
	_, cleanErr := Generate(ctx, GenerateOptions{WorkingDir: clashSB.WorkDir, CacheDir: clashSB.CacheDir, Cache: clashSB.Cache, Getenv: clashSB.Getenv, Jobs: []string{"clean_a", "other_b"}})
	if !errors.Is(cleanErr, ErrOutput) || !strings.Contains(cleanErr.Error(), "job clean_a") || !strings.Contains(cleanErr.Error(), "job other_b") {
		t.Fatalf("expected ErrOutput naming job clean_a and job other_b, got %v", cleanErr)
	}
	if raw, rErr := os.ReadFile(filepath.Join(clashSB.WorkDir, "gen", "keep.txt")); rErr != nil || string(raw) != "keep" {
		t.Fatalf("clean overlap must not modify gen/keep.txt: raw=%q err=%v", raw, rErr)
	}
	_, dupErr := Generate(ctx, GenerateOptions{WorkingDir: clashSB.WorkDir, CacheDir: clashSB.CacheDir, Cache: clashSB.Cache, Getenv: clashSB.Getenv, Jobs: []string{"dup_a", "dup_b"}})
	if !errors.Is(dupErr, ErrOutput) || !strings.Contains(dupErr.Error(), "job dup_a") || !strings.Contains(dupErr.Error(), "job dup_b") {
		t.Fatalf("expected ErrOutput naming job dup_a and job dup_b, got %v", dupErr)
	}
	if _, statErr := os.Stat(filepath.Join(clashSB.WorkDir, "dup", "same.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("duplicate output collision must not commit dup/same.json: err=%v", statErr)
	}
	_, foldErr := Generate(ctx, GenerateOptions{WorkingDir: clashSB.WorkDir, CacheDir: clashSB.CacheDir, Cache: clashSB.Cache, Getenv: clashSB.Getenv, Jobs: []string{"fold_a", "fold_b"}})
	if !errors.Is(foldErr, ErrOutput) || !strings.Contains(foldErr.Error(), "cross-unit") || !strings.Contains(foldErr.Error(), "job fold_a") || !strings.Contains(foldErr.Error(), "job fold_b") {
		t.Fatalf("expected cross-unit case-folding ErrOutput naming job fold_a and job fold_b, got %v", foldErr)
	}
	for _, rel := range []string{"fold/Foo.json", "fold/foo.json"} {
		if _, statErr := os.Stat(filepath.Join(clashSB.WorkDir, filepath.FromSlash(rel))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("case-folding collision must not commit %s: err=%v", rel, statErr)
		}
	}

	// 7. Manifest with no generate section fails --all-jobs with ErrConfig.
	emptySB := pbtest.NewSandbox(t)
	emptySB.WriteFiles(t, map[string]string{
		"pb.yaml":         "module: github.com/acme/empty\n",
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage A {}\n",
	})
	if _, err := Generate(ctx, GenerateOptions{WorkingDir: emptySB.WorkDir, CacheDir: emptySB.CacheDir, Cache: emptySB.Cache, Getenv: emptySB.Getenv, AllJobs: true}); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected ErrConfig for AllJobs on empty manifest, got %v", err)
	}

	// 8. --config override with AllJobs keeps WrittenFiles relative to overrideDir (distinct from world.RootDir).
	cfgDir := filepath.Join(emptySB.BaseDir, "altcfg")
	if err := os.MkdirAll(filepath.Join(cfgDir, "protos"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "protos", "p.proto"), []byte("edition = \"2023\";\npackage p.v1;\nmessage P {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgManifest, err := config.ParseManifest([]byte(fmt.Sprintf(`trust:
  allow_local: true
generate:
  jobs:
    first:
      inputs:
        - path: protos
      plugins:
        - local: %q
          out: out1
          opt: out_file=1.json
    second:
      inputs:
        - path: protos
      plugins:
        - local: %q
          out: out2
          opt: out_file=2.json
`, pluginBin, pluginBin)))
	if err != nil {
		t.Fatalf("ParseManifest(override): %v", err)
	}
	cfgRep, err := Generate(ctx, GenerateOptions{
		WorkingDir:     emptySB.WorkDir,
		ConfigOverride: cfgManifest,
		ConfigDir:      cfgDir,
		CacheDir:       emptySB.CacheDir,
		Cache:          emptySB.Cache,
		Getenv:         emptySB.Getenv,
		AllJobs:        true,
	})
	if err != nil {
		t.Fatalf("Generate(override, AllJobs): %v", err)
	}
	if !slices.Equal(cfgRep.WrittenFiles, []string{"out1/1.json", "out2/2.json"}) {
		t.Fatalf("override AllJobs WrittenFiles = %v, want [out1/1.json out2/2.json]", cfgRep.WrittenFiles)
	}

	// 9. Workspace multi-job relativization: member subdir stays member-relative (single baseDir),
	// while workspace root spanning distinct member baseDirs relativizes to workspace root.
	wsSB := pbtest.NewSandbox(t)
	wsSB.WriteFiles(t, map[string]string{
		"pb.work": "use:\n  - svc\n  - web\n",
		"svc/pb.yaml": fmt.Sprintf(`module: github.com/acme/svc
trust:
  allow_local: true
generate:
  jobs:
    first:
      plugins:
        - local: %q
          out: out1
          opt: out_file=1.json
    second:
      plugins:
        - local: %q
          out: out2
          opt: out_file=2.json
`, pluginBin, pluginBin),
		"svc/svc/v1/s.proto": "edition = \"2023\";\npackage svc.v1;\nmessage S {}\n",
		"web/pb.yaml": fmt.Sprintf(`module: github.com/acme/web
trust:
  allow_local: true
generate:
  jobs:
    web_only:
      plugins:
        - local: %q
          out: outw
          opt: out_file=w.json
`, pluginBin),
		"web/web/v1/w.proto": "edition = \"2023\";\npackage web.v1;\nmessage W {}\n",
	})
	memberRep, err := Generate(ctx, GenerateOptions{
		WorkingDir: filepath.Join(wsSB.WorkDir, "svc"),
		CacheDir:   wsSB.CacheDir,
		Cache:      wsSB.Cache,
		Getenv:     wsSB.Getenv,
		AllJobs:    true,
	})
	if err != nil {
		t.Fatalf("Generate(workspace member, AllJobs): %v", err)
	}
	if !slices.Equal(memberRep.WrittenFiles, []string{"out1/1.json", "out2/2.json"}) {
		t.Fatalf("workspace member AllJobs WrittenFiles = %v, want [out1/1.json out2/2.json]", memberRep.WrittenFiles)
	}
	rootRep, err := Generate(ctx, GenerateOptions{
		WorkingDir: wsSB.WorkDir,
		CacheDir:   wsSB.CacheDir,
		Cache:      wsSB.Cache,
		Getenv:     wsSB.Getenv,
		Jobs:       []string{"first", "web_only"},
	})
	if err != nil {
		t.Fatalf("Generate(workspace root, Jobs): %v", err)
	}
	if !slices.Equal(rootRep.WrittenFiles, []string{"svc/out1/1.json", "web/outw/w.json"}) {
		t.Fatalf("workspace root Jobs WrittenFiles = %v, want [svc/out1/1.json web/outw/w.json]", rootRep.WrittenFiles)
	}

	// 10. Single-baseDir multi-job CLI target narrowing still matches logical import prefixes
	// (e.g., .binpb inputs) even when a matching directory already exists on disk, while skipping
	// disjoint sibling jobs that match zero files.
	dsBytes, mErr := proto.Marshal(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{{
			Name:        proto.String("acme/v1/order.proto"),
			Package:     proto.String("acme.v1"),
			Syntax:      proto.String("proto3"),
			MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("Order")}},
		}},
	})
	if mErr != nil {
		t.Fatalf("proto.Marshal(FDS): %v", mErr)
	}
	dsSB := pbtest.NewSandbox(t)
	dsSB.WriteFiles(t, map[string]string{
		"pb.yaml": fmt.Sprintf(`trust:
  allow_local: true
generate:
  jobs:
    first:
      inputs:
        - descriptor_set: prebuilt/order.binpb
      plugins:
        - local: %q
          out: out_first
          opt: out_file=first.json
    second:
      inputs:
        - descriptor_set: prebuilt/order.binpb
      plugins:
        - local: %q
          out: out_second
          opt: out_file=second.json
    disjoint:
      inputs:
        - path: vendor
      plugins:
        - local: %q
          out: out_vendor
          opt: out_file=vendor.json
`, pluginBin, pluginBin, pluginBin),
		"acme/v1/stub.go":         "package v1\n",
		"vendor/other/v1/x.proto": "edition = \"2023\";\npackage other.v1;\nmessage X {}\n",
	})
	if err := os.MkdirAll(filepath.Join(dsSB.WorkDir, "prebuilt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dsSB.WorkDir, "prebuilt", "order.binpb"), dsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	dsRep, err := Generate(ctx, GenerateOptions{
		WorkingDir: dsSB.WorkDir,
		CacheDir:   dsSB.CacheDir,
		Cache:      dsSB.Cache,
		Getenv:     dsSB.Getenv,
		AllJobs:    true,
		Targets:    []string{"acme/v1"},
	})
	if err != nil {
		t.Fatalf("Generate(single-baseDir .binpb AllJobs with existing host dir): %v", err)
	}
	if dsRep.PluginRuns != 2 || !slices.Equal(dsRep.WrittenFiles, []string{"out_first/first.json", "out_second/second.json"}) {
		t.Fatalf("single-baseDir .binpb AllJobs got runs=%d written=%v, want runs=2 [out_first/first.json out_second/second.json]", dsRep.PluginRuns, dsRep.WrittenFiles)
	}

	// 11. Cross-job clean: true protects sibling jobs' descriptor_set files and path subtrees
	// (for multi-job, single-job, and --config override runs).
	protSB := pbtest.NewSandbox(t)
	protManifestYAML := fmt.Sprintf(`trust:
  allow_local: true
generate:
  jobs:
    reader:
      inputs:
        - descriptor_set: prebuilt/order.binpb
        - path: vendor
      plugins:
        - local: %q
          out: out_reader
          opt: out_file=r.json
    clean_ds:
      clean: true
      inputs:
        - path: vendor
      plugins:
        - local: %q
          out: prebuilt
          opt: out_file=c.json
    clean_vendor_sub:
      clean: true
      inputs:
        - descriptor_set: prebuilt/order.binpb
      plugins:
        - local: %q
          out: vendor/sub
          opt: out_file=s.json
`, pluginBin, pluginBin, pluginBin)
	protSB.WriteFiles(t, map[string]string{
		"pb.yaml":                 protManifestYAML,
		"vendor/other/v1/x.proto": "edition = \"2023\";\npackage other.v1;\nmessage X {}\n",
		"vendor/sub/keep.txt":     "keep-sub",
	})
	if err := os.MkdirAll(filepath.Join(protSB.WorkDir, "prebuilt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protSB.WorkDir, "prebuilt", "order.binpb"), dsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		jobs []string
	}{
		{name: "multi-job-clean-ds", jobs: []string{"reader", "clean_ds"}},
		{name: "single-job-clean-ds", jobs: []string{"clean_ds"}},
		{name: "multi-job-clean-vendor-sub", jobs: []string{"reader", "clean_vendor_sub"}},
	} {
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir: protSB.WorkDir,
			CacheDir:   protSB.CacheDir,
			Cache:      protSB.Cache,
			Getenv:     protSB.Getenv,
			Jobs:       tc.jobs,
		}); !errors.Is(err, ErrOutput) {
			t.Fatalf("%s: expected ErrOutput protecting sibling input, got %v", tc.name, err)
		}
	}
	protOverride, err := config.ParseManifest([]byte(protManifestYAML))
	if err != nil {
		t.Fatalf("ParseManifest(protOverride): %v", err)
	}
	if _, err := Generate(ctx, GenerateOptions{
		WorkingDir:     emptySB.WorkDir,
		ConfigOverride: protOverride,
		ConfigDir:      protSB.WorkDir,
		CacheDir:       protSB.CacheDir,
		Cache:          protSB.Cache,
		Getenv:         protSB.Getenv,
		Jobs:           []string{"reader", "clean_ds"},
	}); !errors.Is(err, ErrOutput) {
		t.Fatalf("override-clean-ds: expected ErrOutput protecting sibling descriptor_set, got %v", err)
	}
	if raw, rErr := os.ReadFile(filepath.Join(protSB.WorkDir, "prebuilt", "order.binpb")); rErr != nil || !bytes.Equal(raw, dsBytes) {
		t.Fatalf("prebuilt/order.binpb must remain intact: err=%v len=%d", rErr, len(raw))
	}
	if raw, rErr := os.ReadFile(filepath.Join(protSB.WorkDir, "vendor", "sub", "keep.txt")); rErr != nil || string(raw) != "keep-sub" {
		t.Fatalf("vendor/sub/keep.txt must remain intact: raw=%q err=%v", raw, rErr)
	}
}

func marshalFiles(t testing.TB, files map[string]string) []byte {
	t.Helper()
	resp := &pluginpb.CodeGeneratorResponse{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		resp.File = append(resp.File, &pluginpb.CodeGeneratorResponse_File{
			Name:    proto.String(name),
			Content: proto.String(files[name]),
		})
	}
	raw, err := proto.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCleanGitMetadataPreservationAndDotGitGuards(t *testing.T) {
	t.Parallel()

	// 1. `.git` VCS root/file guards (exact + case-folded, root + nested, directory + worktree file,
	//    and `out:` path segments containing `.git`), plus symlinked Git metadata files MUST fail closed
	//    with `ErrOutput` BEFORE modifying disk.
	dotGitCases := []struct {
		name    string
		out     string
		wantSub string
		setup   func(t *testing.T, base string)
	}{
		{
			name:    "dotgit-dir-at-clean-root",
			out:     "gen",
			wantSub: "contains protected VCS entry",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"gen/.git/HEAD": "ref: refs/heads/main\n"})
			},
		},
		{
			name:    "dotgit-regular-file-worktree-at-clean-root",
			out:     "gen",
			wantSub: "contains protected VCS entry",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"gen/.git": "gitdir: ../.git/modules/gen\n"})
			},
		},
		{
			name:    "dotgit-nested-dir",
			out:     "gen",
			wantSub: "contains protected VCS entry",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"gen/sub/deep/.git/config": "[core]\n"})
			},
		},
		{
			name:    "dotgit-nested-file-casefold",
			out:     "gen",
			wantSub: "contains protected VCS entry",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"gen/sub/.GIT": "gitdir: ../foo\n"})
			},
		},
		{
			name:    "out-path-is-dotgit",
			out:     ".git",
			wantSub: "refusing to clean protected VCS path",
			setup:   func(*testing.T, string) {},
		},
		{
			name:    "out-path-nested-dotgit-casefold",
			out:     "sub/.Git/gen",
			wantSub: "refusing to clean protected VCS path",
			setup:   func(*testing.T, string) {},
		},
		{
			name:    "out-path-dotgit-trailing-dot",
			out:     ".git.",
			wantSub: "ending in dot or space",
			setup:   func(*testing.T, string) {},
		},
		{
			name:    "out-path-dotgit-trailing-space",
			out:     ".git ",
			wantSub: "ending in dot or space",
			setup:   func(*testing.T, string) {},
		},
		{
			name:    "out-path-windows-reserved-name",
			out:     "gen/CON",
			wantSub: "Windows reserved device segment",
			setup:   func(*testing.T, string) {},
		},
		{
			name:    "out-path-sub-trailing-dot",
			out:     "gen/sub.",
			wantSub: "ending in dot or space",
			setup:   func(*testing.T, string) {},
		},
		{
			name:    "symlinked-gitignore",
			out:     "gen",
			wantSub: "contains symbolic link",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"secret.txt": "secret\n", "gen/stale.go": "package gen\n"})
				if err := os.Symlink(filepath.Join(base, "secret.txt"), filepath.Join(base, "gen", ".gitignore")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "symlinked-gitattributes",
			out:     "gen",
			wantSub: "contains symbolic link",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"secret.txt": "secret\n", "gen/sub/stale.go": "package sub\n"})
				if err := os.Symlink(filepath.Join(base, "secret.txt"), filepath.Join(base, "gen", "sub", ".gitattributes")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "symlinked-gitkeep",
			out:     "gen",
			wantSub: "contains symbolic link",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"secret.txt": "secret\n", "gen/stale.go": "package gen\n"})
				if err := os.Symlink(filepath.Join(base, "secret.txt"), filepath.Join(base, "gen", ".gitkeep")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "dir-named-gitignore-containing-proto",
			out:     "gen",
			wantSub: "contains protected source/rule/test/config file",
			setup: func(t *testing.T, base string) {
				pbtest.WriteFilesIn(t, base, map[string]string{"gen/.gitignore/keep.proto": "syntax = \"proto3\";\n"})
			},
		},
	}
	for _, tc := range dotGitCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			tc.setup(t, base)
			guards := outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}}
			_, err := newOutputStaging(guards, true, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: tc.out, Clean: true}})
			if !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("%s: got %v, want ErrOutput containing %q", tc.name, err, tc.wantSub)
			}
		})
	}

	// 1b. Paired negative control: `clean: false` succeeds when `.git` exists at `out: "."` or inside `out: "gen"`.
	for _, outRel := range []string{".", "gen"} {
		base := t.TempDir()
		pbtest.WriteFilesIn(t, base, map[string]string{
			".git/HEAD":     "ref: refs/heads/main\n",
			"gen/.git/HEAD": "ref: refs/heads/main\n",
		})
		st, err := newOutputStaging(outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}}, false, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: outRel, Clean: false}})
		if err != nil {
			t.Fatalf("clean=false out=%q with .git present should succeed, got %v", outRel, err)
		}
		if err := st.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{"ok.go": "package ok\n"})); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Commit(); err != nil {
			t.Fatalf("clean=false out=%q Commit failed: %v", outRel, err)
		}
		if raw, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(outRel), ".git", "HEAD")); err != nil || string(raw) != "ref: refs/heads/main\n" {
			t.Fatalf("clean=false out=%q altered .git/HEAD: raw=%q err=%v", outRel, raw, err)
		}
	}

	// 1c. `baseDir` nested inside `.git` (e.g. `<repo>/.git/sub` with `out: gen, clean: true`)
	//     MUST also fail closed so `clean: true` can never delete inside a `.git` VCS tree.
	{
		root := t.TempDir()
		baseInsideDotGit := filepath.Join(root, ".git", "sub")
		pbtest.WriteFilesIn(t, baseInsideDotGit, map[string]string{"gen/stale.txt": "keep\n"})
		if _, err := newOutputStaging(
			outputSafetyGuards{BaseDir: baseInsideDotGit, ResolutionRoots: []string{baseInsideDotGit}},
			true,
			[]config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}},
		); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "refusing to clean protected VCS path") {
			t.Fatalf("baseDir inside .git: got %v, want ErrOutput citing protected VCS path", err)
		}
		// Positive control: a bare-repo-style `repo.git` ancestor MUST NOT false-positive!
		bareStyleBase := filepath.Join(root, "repo.git", "sub")
		if err := os.MkdirAll(bareStyleBase, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := newOutputStaging(
			outputSafetyGuards{BaseDir: bareStyleBase, ResolutionRoots: []string{bareStyleBase}},
			true,
			[]config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}},
		); err != nil {
			t.Fatalf("baseDir under repo.git should not trigger .git guard, got %v", err)
		}
	}

	// 2. Late TOCTOU `.git` creation between `newOutputStaging` and `Commit()` MUST fail closed leaving disk untouched.
	{
		base := t.TempDir()
		pbtest.WriteFilesIn(t, base, map[string]string{"gen/stale.txt": "keep-on-abort\n"})
		st, err := newOutputStaging(outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{"new.go": "package gen\n"})); err != nil {
			t.Fatal(err)
		}
		pbtest.WriteFilesIn(t, base, map[string]string{"gen/late/.git": "gitdir: ../../.git/modules/late\n"})
		if _, err := st.Commit(); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "contains protected VCS entry") {
			t.Fatalf("expected Commit() to fail closed with protected VCS error on late .git entry, got %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(base, "gen", "stale.txt")); err != nil || string(raw) != "keep-on-abort\n" {
			t.Fatalf("gen/stale.txt must stay intact after TOCTOU refusal: raw=%q err=%v", raw, err)
		}
	}

	// 3. Exact bytes & file mode preservation across root + surviving subdirs, dead-subdir pruning (no zombies!),
	//    directory named `.gitignore/` cleaned cleanly, explicit plugin precedence, and `written` excluding preserved files!
	{
		base := t.TempDir()
		binBytes := []byte{0x00, 0x01, 0xff, '\r', '\n', '*', ' ', 'l', 'i', 'n', 'g', 'u', 'i', 's', 't', '-', 'g', 'e', 'n', 'e', 'r', 'a', 't', 'e', 'd', '\n'}
		pbtest.WriteFilesIn(t, base, map[string]string{
			"out/go/.gitattributes":            string(binBytes),
			"out/go/.gitignore":                "# root ignore\n*.tmp\n",
			"out/go/.gitkeep":                  "",
			"out/go/stale.go":                  "package stale\n",
			"out/go/alive/.gitignore":          "# alive parent\n",
			"out/go/alive/deep/.gitattributes": "*.pb.go linguist-generated=true\n",
			"out/go/alive/deep/.gitkeep":       "keep\n",
			"out/go/alive/deep/old.pb.go":      "package deep\n",
			"out/go/dead/.gitkeep":             "must-not-create-zombie-dir\n",
			"out/go/dead/nested/.gitignore":    "must-also-be-removed\n",
			"out/go/dead/old.pb.go":            "package dead\n",
			"out/go/dir_named/.gitignore/x.go": "package dirnamed\n", // `.gitignore` is a directory, not a regular file!
		})
		if runtime.GOOS != "windows" {
			if err := os.Chmod(filepath.Join(base, "out/go/.gitattributes"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(base, "out/go/alive/.gitignore"), 0o664); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(filepath.Join(base, "out/go/alive/deep/.gitattributes"), 0o444); err != nil {
			t.Fatal(err)
		}

		st, err := newOutputStaging(
			outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}},
			false,
			[]config.PluginSpec{
				{Ref: "ghcr.io/a/p0:v1", Out: "out/go", Clean: true},
				{Ref: "ghcr.io/a/p1:v1", Out: "out/go", Clean: true},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		// Plugin 0 generates `alive/deep/a.pb.go` and explicitly overwrites root `.gitignore`!
		if err := st.RecordPluginResponse(0, "p0", nil, marshalFiles(t, map[string]string{
			"alive/deep/a.pb.go": "package deep\n// new\n",
			".gitignore":         "# plugin-generated override\n",
		})); err != nil {
			t.Fatal(err)
		}
		// Plugin 1 generates `dir_named/new.go` (so `dir_named` survives, while non-regular dir `.gitignore/` is cleaned!).
		if err := st.RecordPluginResponse(1, "p1", nil, marshalFiles(t, map[string]string{
			"dir_named/new.go": "package dirnamed\n",
		})); err != nil {
			t.Fatal(err)
		}
		written, err := st.Commit()
		if err != nil {
			t.Fatalf("Commit failed: %v", err)
		}

		// `written` MUST report ONLY plugin outputs (never preserved Git metadata files).
		wantWritten := []string{"out/go/.gitignore", "out/go/alive/deep/a.pb.go", "out/go/dir_named/new.go"}
		if !slices.Equal(written, wantWritten) {
			t.Fatalf("Commit written = %v, want %v", written, wantWritten)
		}

		// Verify exact file contents:
		wantContents := map[string][]byte{
			"out/go/.gitattributes":            binBytes,
			"out/go/.gitignore":                []byte("# plugin-generated override\n"),
			"out/go/.gitkeep":                  {},
			"out/go/alive/.gitignore":          []byte("# alive parent\n"),
			"out/go/alive/deep/.gitattributes": []byte("*.pb.go linguist-generated=true\n"),
			"out/go/alive/deep/.gitkeep":       []byte("keep\n"),
			"out/go/alive/deep/a.pb.go":        []byte("package deep\n// new\n"),
			"out/go/dir_named/new.go":          []byte("package dirnamed\n"),
		}
		for rel, want := range wantContents {
			got, rErr := os.ReadFile(filepath.Join(base, filepath.FromSlash(rel)))
			if rErr != nil {
				t.Fatalf("expected %s to exist: %v", rel, rErr)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s bytes = %q, want %q", rel, got, want)
			}
		}
		// Verify exact mode preservation on Unix (including group-write `0o664` bypassing `umask`, `0o600`, `0o444`),
		// read-only bit preservation on Windows, and zero leaked `.pb-*` staging/backup entries in parent dir `out/`.
		checkModesAndLeaks := func(label string) {
			t.Helper()
			if runtime.GOOS != "windows" {
				wantModes := map[string]fs.FileMode{
					"out/go/.gitattributes":            0o600,
					"out/go/alive/.gitignore":          0o664,
					"out/go/alive/deep/.gitattributes": 0o444,
				}
				for rel, wantPerm := range wantModes {
					info, sErr := os.Lstat(filepath.Join(base, filepath.FromSlash(rel)))
					if sErr != nil {
						t.Fatalf("%s: Lstat(%s): %v", label, rel, sErr)
					}
					if gotPerm := info.Mode().Perm(); gotPerm != wantPerm {
						t.Fatalf("%s: %s mode = %04o, want %04o", label, rel, gotPerm, wantPerm)
					}
				}
			} else {
				info, sErr := os.Lstat(filepath.Join(base, "out", "go", "alive", "deep", ".gitattributes"))
				if sErr != nil {
					t.Fatalf("%s: Lstat(0o444 .gitattributes): %v", label, sErr)
				}
				if info.Mode().Perm()&0o200 != 0 {
					t.Fatalf("%s: expected read-only mode on Windows, got %04o", label, info.Mode().Perm())
				}
			}
			entries, rdErr := os.ReadDir(filepath.Join(base, "out"))
			if rdErr != nil {
				t.Fatalf("%s: ReadDir(out): %v", label, rdErr)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".pb-") {
					t.Fatalf("%s: leaked temp entry %q in out/", label, e.Name())
				}
			}
		}
		checkModesAndLeaks("first Commit")
		// Verify dead subdirectories, stale files, and non-regular `.gitignore/` dir are completely gone (no zombies!).
		for _, gone := range []string{
			"out/go/stale.go",
			"out/go/alive/deep/old.pb.go",
			"out/go/dead",
			"out/go/dir_named/.gitignore",
		} {
			if _, sErr := os.Lstat(filepath.Join(base, filepath.FromSlash(gone))); !errors.Is(sErr, fs.ErrNotExist) {
				t.Fatalf("expected %s to be deleted, lstat err=%v", gone, sErr)
			}
		}

		// Second consecutive Commit() MUST be idempotent, preserving bytes AND exact modes (0o600, 0o664, 0o444) again!
		stAgain, err := newOutputStaging(
			outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}},
			false,
			[]config.PluginSpec{
				{Ref: "ghcr.io/a/p0:v1", Out: "out/go", Clean: true},
				{Ref: "ghcr.io/a/p1:v1", Out: "out/go", Clean: true},
			},
		)
		if err != nil {
			t.Fatalf("second Commit newOutputStaging: %v", err)
		}
		if err := stAgain.RecordPluginResponse(0, "p0", nil, marshalFiles(t, map[string]string{
			"alive/deep/a.pb.go": "package deep\n// new\n",
			".gitignore":         "# plugin-generated override\n",
		})); err != nil {
			t.Fatal(err)
		}
		if err := stAgain.RecordPluginResponse(1, "p1", nil, marshalFiles(t, map[string]string{
			"dir_named/new.go": "package dirnamed\n",
		})); err != nil {
			t.Fatal(err)
		}
		if _, err := stAgain.Commit(); err != nil {
			t.Fatalf("second Commit failed: %v", err)
		}
		for rel, want := range wantContents {
			got, rErr := os.ReadFile(filepath.Join(base, filepath.FromSlash(rel)))
			if rErr != nil || !bytes.Equal(got, want) {
				t.Fatalf("second Commit %s mismatch: got=%q want=%q err=%v", rel, got, want, rErr)
			}
		}
		checkModesAndLeaks("second Commit")
	}

	// 3b. Nested declared `clean: true` plugin roots (`out: gen` + `out: gen/a/b`) MUST preserve
	//     Git metadata at BOTH `gen/`, intermediate `gen/a/`, and nested `gen/a/b/` even on a 0-file
	//     child run, and MUST fail closed if a file or case-folded dir collides with `gen/a/b`!
	{
		base := t.TempDir()
		pbtest.WriteFilesIn(t, base, map[string]string{
			"gen/.gitkeep":       "root-keep\n",
			"gen/a/.gitignore":   "mid-ignore\n",
			"gen/a/b/.gitkeep":   "nested-keep\n",
			"gen/a/b/.gitignore": "nested-ignore\n",
			"gen/a/b/stale.go":   "package b\n",
			"gen/dead/.gitkeep":  "dead-keep\n",
			"gen/dead/stale.go":  "package dead\n",
		})
		st, err := newOutputStaging(
			outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}},
			true,
			[]config.PluginSpec{
				{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
				{Ref: "ghcr.io/a/p1:v1", Out: "gen/a/b", Clean: true},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RecordPluginResponse(0, "p0", nil, marshalFiles(t, map[string]string{"root.go": "package gen\n"})); err != nil {
			t.Fatal(err)
		}
		if err := st.RecordPluginResponse(1, "p1", nil, marshalFiles(t, nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Commit(); err != nil {
			t.Fatalf("nested clean Commit (0-file child) failed: %v", err)
		}
		for rel, want := range map[string]string{
			"gen/.gitkeep":       "root-keep\n",
			"gen/a/.gitignore":   "mid-ignore\n",
			"gen/a/b/.gitkeep":   "nested-keep\n",
			"gen/a/b/.gitignore": "nested-ignore\n",
			"gen/root.go":        "package gen\n",
		} {
			got, rErr := os.ReadFile(filepath.Join(base, filepath.FromSlash(rel)))
			if rErr != nil || string(got) != want {
				t.Fatalf("nested clean %s = %q (err=%v), want %q", rel, got, rErr, want)
			}
		}
		for _, gone := range []string{"gen/a/b/stale.go", "gen/dead"} {
			if _, sErr := os.Lstat(filepath.Join(base, filepath.FromSlash(gone))); !errors.Is(sErr, fs.ErrNotExist) {
				t.Fatalf("nested clean expected %s removed, err=%v", gone, sErr)
			}
		}

		// File-vs-nested-clean-dir and case-folded dir collisions MUST fail closed with `ErrOutput`
		// BOTH when preserved Git metadata exists AND on a fresh directory with zero preserved files!
		for _, freshBase := range []bool{false, true} {
			for _, tc := range []struct {
				name string
				out  map[string]string
			}{
				{"file-collides-with-nested-clean-dir", map[string]string{"a/b": "not-a-dir\n"}},
				{"casefold-file-collides-with-nested-clean-dir", map[string]string{"a/B": "not-a-dir\n"}},
				{"casefold-dir-collides-with-nested-clean-dir", map[string]string{"A/b/x.go": "package x\n"}},
			} {
				clashBase := base
				if freshBase {
					clashBase = t.TempDir()
				}
				stClash, err := newOutputStaging(
					outputSafetyGuards{BaseDir: clashBase, ResolutionRoots: []string{clashBase}},
					true,
					[]config.PluginSpec{
						{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
						{Ref: "ghcr.io/a/p1:v1", Out: "gen/a/b", Clean: true},
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				if err := stClash.RecordPluginResponse(0, "p0", nil, marshalFiles(t, tc.out)); err != nil {
					t.Fatal(err)
				}
				if _, err := stClash.Commit(); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "declared clean directory") {
					t.Fatalf("%s (fresh=%v): got %v, want ErrOutput citing declared clean directory", tc.name, freshBase, err)
				}
			}
		}

		// Case-colliding declared output directories (clean-vs-clean AND clean-vs-unclean siblings/ancestors)
		// MUST fail closed up front in `newOutputStaging` before any plugin executes!
		for _, dc := range []struct {
			name     string
			jobClean bool
			plugins  []config.PluginSpec
		}{
			{
				name:     "sibling-clean-dirs-casefold",
				jobClean: true,
				plugins: []config.PluginSpec{
					{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
					{Ref: "ghcr.io/a/p1:v1", Out: "Gen", Clean: true},
				},
			},
			{
				name:     "nested-clean-dirs-casefold",
				jobClean: true,
				plugins: []config.PluginSpec{
					{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
					{Ref: "ghcr.io/a/p1:v1", Out: "gen/a/b", Clean: true},
					{Ref: "ghcr.io/a/p2:v1", Out: "gen/A/c", Clean: true},
				},
			},
			{
				name:     "clean-vs-unclean-sibling-casefold",
				jobClean: false,
				plugins: []config.PluginSpec{
					{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
					{Ref: "ghcr.io/a/p1:v1", Out: "Gen", Clean: false},
				},
			},
			{
				name:     "clean-vs-unclean-nested-casefold",
				jobClean: false,
				plugins: []config.PluginSpec{
					{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
					{Ref: "ghcr.io/a/p1:v1", Out: "Gen/sub", Clean: false},
				},
			},
			{
				name:     "clean-vs-unclean-child-casefold",
				jobClean: false,
				plugins: []config.PluginSpec{
					{Ref: "ghcr.io/a/p0:v1", Out: "gen/a", Clean: true},
					{Ref: "ghcr.io/a/p1:v1", Out: "gen/A", Clean: false},
				},
			},
			{
				name:     "clean-vs-unclean-ancestor-casefold",
				jobClean: false,
				plugins: []config.PluginSpec{
					{Ref: "ghcr.io/a/p0:v1", Out: "a/gen", Clean: true},
					{Ref: "ghcr.io/a/p1:v1", Out: "A/docs", Clean: false},
				},
			},
		} {
			fresh := t.TempDir()
			if _, err := newOutputStaging(
				outputSafetyGuards{BaseDir: fresh, ResolutionRoots: []string{fresh}},
				dc.jobClean,
				dc.plugins,
			); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "collide under Unicode case folding") {
				t.Fatalf("%s: got %v, want ErrOutput citing Unicode case folding", dc.name, err)
			}
		}

		// Positive control: clean + unclean siblings sharing exact-case parent (`gen/go` clean + `gen/docs` unclean) MUST succeed!
		{
			fresh := t.TempDir()
			stOK, err := newOutputStaging(
				outputSafetyGuards{BaseDir: fresh, ResolutionRoots: []string{fresh}},
				false,
				[]config.PluginSpec{
					{Ref: "ghcr.io/a/p0:v1", Out: "gen/go", Clean: true},
					{Ref: "ghcr.io/a/p1:v1", Out: "gen/docs", Clean: false},
				},
			)
			if err != nil {
				t.Fatalf("same-case clean+unclean siblings should succeed, got %v", err)
			}
			if err := stOK.RecordPluginResponse(0, "p0", nil, marshalFiles(t, map[string]string{"a.go": "package a\n"})); err != nil {
				t.Fatal(err)
			}
			if err := stOK.RecordPluginResponse(1, "p1", nil, marshalFiles(t, map[string]string{"readme.md": "# docs\n"})); err != nil {
				t.Fatal(err)
			}
			if _, err := stOK.Commit(); err != nil {
				t.Fatalf("same-case clean+unclean Commit failed: %v", err)
			}
		}

		// Cross-unit clean-vs-unclean case-folding overlap (`gen` clean in unit 0 vs `Gen` unclean in unit 1)
		// MUST fail closed in `validateCrossUnitStaging` before plugins execute!
		{
			fresh := t.TempDir()
			u0, err := newOutputStaging(
				outputSafetyGuards{BaseDir: fresh, ResolutionRoots: []string{fresh}},
				false,
				[]config.PluginSpec{{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true}},
			)
			if err != nil {
				t.Fatal(err)
			}
			u1, err := newOutputStaging(
				outputSafetyGuards{BaseDir: fresh, ResolutionRoots: []string{fresh}},
				false,
				[]config.PluginSpec{{Ref: "ghcr.io/a/p1:v1", Out: "Gen", Clean: false}},
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateCrossUnitStaging([]*outputStaging{u0, u1}); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("cross-unit clean vs case-folded unclean overlap: got %v, want ErrOutput citing overlaps", err)
			}
		}
	}

	// 4. Zero-file plugin run MUST still preserve root `.gitkeep` / `.gitignore` / `.gitattributes`
	//    while cleaning stale files AND dead subdirectories containing `.gitkeep`!
	{
		base := t.TempDir()
		pbtest.WriteFilesIn(t, base, map[string]string{
			"gen/.gitkeep":     "",
			"gen/.gitignore":   "*\n!.gitkeep\n",
			"gen/stale.pb.go":  "package gen\n",
			"gen/sub/.gitkeep": "",
			"gen/sub/stale.go": "package sub\n",
		})
		st, err := newOutputStaging(outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RecordPluginResponse(0, "empty", nil, marshalFiles(t, nil)); err != nil {
			t.Fatal(err)
		}
		written, err := st.Commit()
		if err != nil {
			t.Fatalf("zero-file Commit: %v", err)
		}
		if len(written) != 0 {
			t.Fatalf("zero-file Commit written = %v, want empty", written)
		}
		for _, keep := range []string{"gen/.gitkeep", "gen/.gitignore"} {
			if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(keep))); err != nil {
				t.Fatalf("expected root %s preserved on zero-file clean: %v", keep, err)
			}
		}
		for _, gone := range []string{"gen/stale.pb.go", "gen/sub"} {
			if _, err := os.Lstat(filepath.Join(base, filepath.FromSlash(gone))); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("expected %s removed on zero-file clean, err=%v", gone, err)
			}
		}
	}

	// 5. Unicode simple-case-folding collision (`.gitignore` on disk vs `.GITIGNORE` plugin output) AND
	//    file-vs-directory collision (`.gitignore` on disk vs `.gitignore/foo.go` plugin output) MUST fail closed
	//    with `ErrOutput` leaving the original directory intact and zero temp dirs leaked!
	for _, tc := range []struct {
		name      string
		pluginOut map[string]string
	}{
		{"case-fold-collision", map[string]string{".GITIGNORE": "collision\n"}},
		{"file-vs-dir-collision", map[string]string{".gitignore/foo.go": "package x\n"}},
		{"case-fold-file-vs-dir-collision", map[string]string{".GITIGNORE/foo.go": "package x\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			pbtest.WriteFilesIn(t, base, map[string]string{
				"gen/.gitignore": "original\n",
				"gen/stale.txt":  "keep-original\n",
			})
			st, err := newOutputStaging(outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.RecordPluginResponse(0, "p", nil, marshalFiles(t, tc.pluginOut)); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Commit(); !errors.Is(err, ErrOutput) {
				t.Fatalf("%s: expected ErrOutput, got %v", tc.name, err)
			}
			if got, err := os.ReadFile(filepath.Join(base, "gen", ".gitignore")); err != nil || string(got) != "original\n" {
				t.Fatalf("%s: gen/.gitignore altered after refused Commit: got=%q err=%v", tc.name, got, err)
			}
			if got, err := os.ReadFile(filepath.Join(base, "gen", "stale.txt")); err != nil || string(got) != "keep-original\n" {
				t.Fatalf("%s: gen/stale.txt altered after refused Commit: got=%q err=%v", tc.name, got, err)
			}
			entries, _ := os.ReadDir(base)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".pb-") {
					t.Fatalf("%s: leaked temp entry %q", tc.name, e.Name())
				}
			}
		})
	}

	// 6. Phase 2 multi-unit rollback with preserved read-only (`0o444`) `.gitattributes` MUST restore original `gen/` cleanly!
	{
		u0 := t.TempDir()
		pbtest.WriteFilesIn(t, u0, map[string]string{
			"gen/.gitattributes": "* linguist-generated\n",
			"gen/old.go":         "package old\n",
		})
		if err := os.Chmod(filepath.Join(u0, "gen", ".gitattributes"), 0o444); err != nil {
			t.Fatal(err)
		}
		st0, err := newOutputStaging(outputSafetyGuards{BaseDir: u0, ResolutionRoots: []string{u0}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}})
		if err != nil {
			t.Fatal(err)
		}
		if err := st0.RecordPluginResponse(0, "p0", nil, marshalFiles(t, map[string]string{"new.go": "package new\n"})); err != nil {
			t.Fatal(err)
		}

		u1 := t.TempDir()
		st1, err := newOutputStaging(outputSafetyGuards{BaseDir: u1, ResolutionRoots: []string{u1}}, false, []config.PluginSpec{{Ref: "ghcr.io/a/c:v1", Out: "gen", Clean: false}})
		if err != nil {
			t.Fatal(err)
		}
		if err := st1.RecordPluginResponse(0, "p1", nil, marshalFiles(t, map[string]string{"dir_clash": "fail\n"})); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(u1, "gen", "dir_clash"), 0o755); err != nil {
			t.Fatal(err)
		}

		if _, err := commitAllStagings([]*outputStaging{st0, st1}); !errors.Is(err, ErrOutput) {
			t.Fatalf("expected rollback ErrOutput, got %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(u0, "gen", "old.go")); err != nil || string(got) != "package old\n" {
			t.Fatalf("u0 gen/old.go not restored: got=%q err=%v", got, err)
		}
		if got, err := os.ReadFile(filepath.Join(u0, "gen", ".gitattributes")); err != nil || string(got) != "* linguist-generated\n" {
			t.Fatalf("u0 gen/.gitattributes not restored: got=%q err=%v", got, err)
		}
		if info, sErr := os.Lstat(filepath.Join(u0, "gen", ".gitattributes")); sErr != nil {
			t.Fatalf("Lstat restored .gitattributes: %v", sErr)
		} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o444 {
			t.Fatalf("restored .gitattributes mode = %04o, want 0444", info.Mode().Perm())
		} else if runtime.GOOS == "windows" && info.Mode().Perm()&0o200 != 0 {
			t.Fatalf("restored .gitattributes on Windows lost read-only bit: %04o", info.Mode().Perm())
		}
		if _, err := os.Lstat(filepath.Join(u0, "gen", "new.go")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("u0 gen/new.go leaked after rollback: %v", err)
		}
		u0Entries, _ := os.ReadDir(u0)
		for _, de := range u0Entries {
			if strings.HasPrefix(de.Name(), ".pb-") {
				t.Fatalf("u0 leaked temp/backup entry %q after rollback", de.Name())
			}
		}
	}
}

func TestCleanRelativeBaseDirInsideDotGit(t *testing.T) {
	// Not parallel: uses `t.Chdir` to test relative `BaseDir: "."` when CWD lies inside `.git/sub`.
	root := t.TempDir()
	baseInsideDotGit := filepath.Join(root, ".git", "sub")
	pbtest.WriteFilesIn(t, baseInsideDotGit, map[string]string{"gen/stale.txt": "keep\n"})
	t.Chdir(baseInsideDotGit)

	if _, err := newOutputStaging(
		outputSafetyGuards{BaseDir: ".", ResolutionRoots: []string{"."}},
		true,
		[]config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}},
	); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "refusing to clean protected VCS path") {
		t.Fatalf("relative BaseDir '.' inside .git: got %v, want ErrOutput citing protected VCS path", err)
	}
}

func TestPropertyCleanPreservesGitMetadataAndRejectsDotGit(t *testing.T) {
	t.Parallel()

	// Independent differential property oracle comparing `outputStaging.Commit()` on arbitrary
	// pre-existing clean directory trees × multi-plugin outputs against a pure mathematical model
	// (`REQ-codegen-atomic-output`).
	metaNames := []string{".gitattributes", ".gitignore", ".gitkeep"}
	dirPool := []string{"", "a", "a/b", "c", "c/d"}
	permPool := []fs.FileMode{0o600, 0o644, 0o664, 0o444}

	rapid.Check(t, func(rt *rapid.T) {
		base := t.TempDir()
		cleanRoot := rapid.SampledFrom([]string{"gen", "out/gen"}).Draw(rt, "cleanRoot")

		type diskFile struct {
			data []byte
			perm fs.FileMode
		}
		initialFiles := make(map[string]diskFile)
		initialExists := rapid.Bool().Draw(rt, "initialExists")

		if initialExists {
			if err := os.MkdirAll(filepath.Join(base, filepath.FromSlash(cleanRoot)), 0o755); err != nil {
				rt.Fatal(err)
			}
			for _, sub := range dirPool {
				dirRel := cleanRoot
				if sub != "" {
					dirRel = cleanRoot + "/" + sub
				}
				// Optional stale regular file in this subdir
				if rapid.Bool().Draw(rt, "stale_"+sub) {
					fRel := dirRel + "/stale.txt"
					data := []byte("stale-" + sub + "\n")
					initialFiles[fRel] = diskFile{data: data, perm: 0o644}
					full := filepath.Join(base, filepath.FromSlash(fRel))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						rt.Fatal(err)
					}
					if err := os.WriteFile(full, data, 0o644); err != nil {
						rt.Fatal(err)
					}
				}
				// Optional preserved Git metadata files in this subdir
				for _, mName := range metaNames {
					if rapid.Bool().Draw(rt, "meta_"+sub+"_"+mName) {
						fRel := dirRel + "/" + mName
						data := rapid.SliceOfN(rapid.Byte(), 0, 32).Draw(rt, "bytes_"+sub+"_"+mName)
						perm := rapid.SampledFrom(permPool).Draw(rt, "perm_"+sub+"_"+mName)
						initialFiles[fRel] = diskFile{data: data, perm: perm}
						full := filepath.Join(base, filepath.FromSlash(fRel))
						if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
							rt.Fatal(err)
						}
						if err := os.WriteFile(full, data, 0o600); err != nil {
							rt.Fatal(err)
						}
						if runtime.GOOS != "windows" {
							if err := os.Chmod(full, perm); err != nil {
								rt.Fatal(err)
							}
						}
					}
				}
			}
		}

		// Optional fault injection:
		// 0 = valid, 1 = `.git` dir, 2 = `.git` file, 3 = symlinked `.gitignore`,
		// 4 = case-folding `.GITIGNORE` output collision, 5 = `.gitignore/sub.go` file-vs-dir collision
		fault := 0
		if initialExists && rapid.IntRange(0, 4).Draw(rt, "injectFaultRoll") == 0 {
			fault = rapid.IntRange(1, 5).Draw(rt, "faultKind")
		}
		faultDir := cleanRoot
		if sub := rapid.SampledFrom(dirPool).Draw(rt, "faultSub"); sub != "" {
			faultDir = cleanRoot + "/" + sub
		}
		switch fault {
		case 1:
			p := filepath.Join(base, filepath.FromSlash(faultDir), ".git", "HEAD")
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				rt.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
				rt.Fatal(err)
			}
		case 2:
			p := filepath.Join(base, filepath.FromSlash(faultDir), ".git")
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				rt.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("gitdir: ../real\n"), 0o644); err != nil {
				rt.Fatal(err)
			}
		case 3:
			target := filepath.Join(base, "outside_target.txt")
			if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
				rt.Fatal(err)
			}
			symPath := filepath.Join(base, filepath.FromSlash(faultDir), ".gitignore")
			if err := os.MkdirAll(filepath.Dir(symPath), 0o755); err != nil {
				rt.Fatal(err)
			}
			_ = os.Remove(symPath)
			delete(initialFiles, faultDir+"/.gitignore")
			if err := os.Symlink(target, symPath); err != nil {
				rt.Fatal(err)
			}
		}

		// Generate staged plugin outputs (0..4 files, optionally overriding an exact `.gitignore` / `.gitkeep`).
		genOut := make(map[string][]byte)
		for _, sub := range dirPool {
			if rapid.Bool().Draw(rt, "gen_"+sub) {
				rel := "gen.pb.go"
				if sub != "" {
					rel = sub + "/gen.pb.go"
				}
				genOut[rel] = []byte("package gen // " + sub + "\n")
			}
			if rapid.Bool().Draw(rt, "override_ignore_"+sub) {
				rel := ".gitignore"
				if sub != "" {
					rel = sub + "/.gitignore"
				}
				genOut[rel] = []byte("# plugin override " + sub + "\n")
			}
		}

		// For faults 4 and 5, ensure the target `.gitignore` exists on disk AND is NOT exact-shadowed by plugin output,
		// and ensure its parent dir survives!
		if fault == 4 || fault == 5 {
			metaRel := faultDir + "/.gitignore"
			if _, ok := initialFiles[metaRel]; !ok {
				full := filepath.Join(base, filepath.FromSlash(metaRel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					rt.Fatal(err)
				}
				if err := os.WriteFile(full, []byte("disk-ignore\n"), 0o644); err != nil {
					rt.Fatal(err)
				}
				initialFiles[metaRel] = diskFile{data: []byte("disk-ignore\n"), perm: 0o644}
			}
			subPrefix := strings.TrimPrefix(faultDir, cleanRoot)
			subPrefix = strings.TrimPrefix(subPrefix, "/")
			exactOverrideKey := ".gitignore"
			if subPrefix != "" {
				exactOverrideKey = subPrefix + "/.gitignore"
			}
			delete(genOut, exactOverrideKey)
			if fault == 4 {
				clashKey := ".GITIGNORE"
				if subPrefix != "" {
					clashKey = subPrefix + "/.GITIGNORE"
				}
				genOut[clashKey] = []byte("clash\n")
			} else {
				clashKey := ".gitignore/nested.go"
				if subPrefix != "" {
					clashKey = subPrefix + "/.gitignore/nested.go"
				}
				genOut[clashKey] = []byte("package clash\n")
			}
		}

		snapshotFiles := func() map[string][]byte {
			snap := make(map[string][]byte)
			rootPath := filepath.Join(base, filepath.FromSlash(cleanRoot))
			if _, err := os.Lstat(rootPath); errors.Is(err, fs.ErrNotExist) {
				return snap
			}
			_ = filepath.WalkDir(rootPath, func(p string, d fs.DirEntry, wErr error) error {
				if wErr != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
					return nil
				}
				rel, _ := filepath.Rel(base, p)
				b, _ := os.ReadFile(p)
				snap[filepath.ToSlash(rel)] = b
				return nil
			})
			return snap
		}
		beforeSnap := snapshotFiles()

		// Optional nested declared clean plugin (`out: cleanRoot+"/a/b"`): verifies nested clean roots
		// preserve metadata at `cleanRoot/a` and `cleanRoot/a/b` even on 0-file child runs!
		hasNestedClean := rapid.Bool().Draw(rt, "hasNestedClean")
		plugins := []config.PluginSpec{{Ref: "ghcr.io/a/prop:v1", Out: cleanRoot, Clean: true}}
		if hasNestedClean {
			plugins = append(plugins, config.PluginSpec{Ref: "ghcr.io/a/nested:v1", Out: cleanRoot + "/a/b", Clean: true})
		}

		// Execute staging + commit!
		st, stageErr := newOutputStaging(
			outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}},
			true,
			plugins,
		)
		if fault >= 1 && fault <= 3 {
			if !errors.Is(stageErr, ErrOutput) {
				rt.Fatalf("fault=%d: expected newOutputStaging ErrOutput, got %v", fault, stageErr)
			}
			return
		}
		if stageErr != nil {
			rt.Fatalf("unexpected newOutputStaging error (fault=%d): %v", fault, stageErr)
		}

		resp := &pluginpb.CodeGeneratorResponse{}
		for _, rel := range slices.Sorted(maps.Keys(genOut)) {
			resp.File = append(resp.File, &pluginpb.CodeGeneratorResponse_File{
				Name:    proto.String(rel),
				Content: proto.String(string(genOut[rel])),
			})
		}
		rawResp, err := proto.Marshal(resp)
		if err != nil {
			rt.Fatal(err)
		}
		if err := st.RecordPluginResponse(0, "prop", nil, rawResp); err != nil {
			rt.Fatalf("RecordPluginResponse: %v", err)
		}
		written, commitErr := st.Commit()
		if fault == 4 || fault == 5 {
			if !errors.Is(commitErr, ErrOutput) {
				rt.Fatalf("fault=%d: expected Commit ErrOutput, got %v", fault, commitErr)
			}
			afterSnap := snapshotFiles()
			if len(afterSnap) != len(beforeSnap) {
				rt.Fatalf("fault=%d: disk file count changed after refused Commit: %d -> %d", fault, len(beforeSnap), len(afterSnap))
			}
			for k, want := range beforeSnap {
				if !bytes.Equal(afterSnap[k], want) {
					rt.Fatalf("fault=%d: disk file %s altered after refused Commit", fault, k)
				}
			}
			return
		}
		if commitErr != nil {
			rt.Fatalf("unexpected Commit error: %v", commitErr)
		}

		// Independent pure reference oracle for expected files, permissions, directories, and `written`:
		wantFiles := make(map[string][]byte)
		wantPerms := make(map[string]fs.FileMode)
		wantDirs := map[string]bool{cleanRoot: true}
		if hasNestedClean {
			wantDirs[cleanRoot+"/a"] = true
			wantDirs[cleanRoot+"/a/b"] = true
		}
		wantWritten := make([]string, 0, len(genOut))
		for rel, data := range genOut {
			fullRel := cleanRoot + "/" + rel
			wantFiles[fullRel] = data
			wantWritten = append(wantWritten, fullRel)
			for d := path.Dir(fullRel); d != cleanRoot && d != "." && d != "/"; d = path.Dir(d) {
				wantDirs[d] = true
			}
		}
		slices.Sort(wantWritten)
		if !slices.Equal(written, wantWritten) {
			rt.Fatalf("written = %v, want %v", written, wantWritten)
		}
		for fRel, df := range initialFiles {
			leaf := path.Base(fRel)
			if leaf != ".gitattributes" && leaf != ".gitignore" && leaf != ".gitkeep" {
				continue
			}
			if !wantDirs[path.Dir(fRel)] {
				continue
			}
			if _, shadowed := wantFiles[fRel]; shadowed {
				continue
			}
			wantFiles[fRel] = df.data
			wantPerms[fRel] = df.perm
		}

		// Walk actual disk under `cleanRoot` and compare files, bytes, modes, and directories 1-to-1!
		gotFiles := make(map[string][]byte)
		gotDirs := make(map[string]bool)
		rootPath := filepath.Join(base, filepath.FromSlash(cleanRoot))
		if err := filepath.WalkDir(rootPath, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			rel, _ := filepath.Rel(base, p)
			relSlash := filepath.ToSlash(rel)
			if d.IsDir() {
				gotDirs[relSlash] = true
				return nil
			}
			b, rErr := os.ReadFile(p)
			if rErr != nil {
				return rErr
			}
			gotFiles[relSlash] = b
			if runtime.GOOS != "windows" {
				if wantPerm, checkPerm := wantPerms[relSlash]; checkPerm {
					info, sErr := os.Lstat(p)
					if sErr != nil {
						return sErr
					}
					if gotPerm := info.Mode().Perm(); gotPerm != wantPerm {
						rt.Fatalf("%s perm = %04o, want %04o", relSlash, gotPerm, wantPerm)
					}
				}
			}
			return nil
		}); err != nil {
			rt.Fatalf("WalkDir(%s): %v", rootPath, err)
		}

		if !maps.Equal(gotDirs, wantDirs) {
			rt.Fatalf("dirs mismatch:\ngot:  %v\nwant: %v", gotDirs, wantDirs)
		}
		if len(gotFiles) != len(wantFiles) {
			rt.Fatalf("file count mismatch:\ngot:  %v\nwant: %v", slices.Sorted(maps.Keys(gotFiles)), slices.Sorted(maps.Keys(wantFiles)))
		}
		for k, want := range wantFiles {
			got, ok := gotFiles[k]
			if !ok || !bytes.Equal(got, want) {
				rt.Fatalf("file %s mismatch: ok=%v got=%q want=%q", k, ok, got, want)
			}
		}
	})
}

func TestPropertyCheckDiskMatchesCommitBijection(t *testing.T) {
	t.Parallel()

	// Independent differential property oracle proving that `outputStaging.CheckDisk()`
	// (a) performs zero filesystem mutations (preserving all file bytes and mtimes),
	// (b) computes the exact symmetric difference `M_before Δ M_after` of `outputStaging.Commit()`
	//     across `clean: true` (including nested declared clean roots and preserved Git metadata)
	//     and `clean: false` sibling outputs (including binary and 0-byte files), and
	// (c) reports zero drifts immediately after `Commit()` (`REQ-codegen-atomic-output`).
	metaNames := []string{".gitattributes", ".gitignore", ".gitkeep"}
	dirPool := []string{"", "a", "a/b", "c", "c/d"}

	type fileSnap struct {
		data    []byte
		modTime time.Time
	}
	snapshotTree := func(rt *rapid.T, root string) (map[string]fileSnap, map[string]bool) {
		files := make(map[string]fileSnap)
		dirs := make(map[string]bool)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			rel, rErr := filepath.Rel(root, p)
			if rErr != nil {
				return rErr
			}
			relSlash := filepath.ToSlash(rel)
			if d.IsDir() {
				if relSlash != "." {
					dirs[relSlash] = true
				}
				return nil
			}
			info, iErr := d.Info()
			if iErr != nil {
				return iErr
			}
			b, rdErr := os.ReadFile(p)
			if rdErr != nil {
				return rdErr
			}
			files[relSlash] = fileSnap{data: b, modTime: info.ModTime()}
			return nil
		})
		if err != nil {
			rt.Fatalf("snapshotTree(%s): %v", root, err)
		}
		return files, dirs
	}

	drawPayload := func(rt *rapid.T, label string) []byte {
		kind := rapid.IntRange(0, 3).Draw(rt, label+"_kind")
		switch kind {
		case 0:
			return []byte{} // 0-byte empty file
		case 1:
			return []byte(rapid.SampledFrom([]string{"line1\n", "line1\nline2\n", "no-final-lf", "a\nb\nc\n"}).Draw(rt, label+"_txt"))
		case 2:
			return []byte(rapid.SampledFrom([]string{"v2\n", "line1\nchanged\n", "other"}).Draw(rt, label+"_alt"))
		default:
			// Binary payload containing NUL byte
			return append([]byte{0x00, 0x01}, rapid.SliceOfN(rapid.Byte(), 0, 8).Draw(rt, label+"_bin")...)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		base := t.TempDir()
		cleanRoot := rapid.SampledFrom([]string{"gen", "out/gen"}).Draw(rt, "cleanRoot")
		looseRoot := "loose"
		hasNestedClean := rapid.Bool().Draw(rt, "hasNestedClean")

		writeDisk := func(relSlash string, data []byte) {
			full := filepath.Join(base, filepath.FromSlash(relSlash))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				rt.Fatal(err)
			}
			if err := os.WriteFile(full, data, 0o644); err != nil {
				rt.Fatal(err)
			}
		}

		if rapid.Bool().Draw(rt, "cleanRootExists") {
			if err := os.MkdirAll(filepath.Join(base, filepath.FromSlash(cleanRoot)), 0o755); err != nil {
				rt.Fatal(err)
			}
			for _, sub := range dirPool {
				dirRel := cleanRoot
				if sub != "" {
					dirRel = cleanRoot + "/" + sub
				}
				if rapid.Bool().Draw(rt, "stale_"+sub) {
					writeDisk(dirRel+"/stale.txt", drawPayload(rt, "stale_data_"+sub))
				}
				if rapid.Bool().Draw(rt, "existing_gen_"+sub) {
					writeDisk(dirRel+"/gen.go", drawPayload(rt, "existing_gen_data_"+sub))
				}
				for _, mName := range metaNames {
					if rapid.Bool().Draw(rt, "meta_"+sub+"_"+mName) {
						writeDisk(dirRel+"/"+mName, drawPayload(rt, "meta_data_"+sub+"_"+mName))
					}
				}
			}
		}

		// Optional pre-existing files inside the uncleaned sibling directory (both target and bystander files).
		for _, f := range []string{"l0.go", "sub/l1.go", "bystander.txt"} {
			if rapid.Bool().Draw(rt, "loose_disk_"+f) {
				writeDisk(looseRoot+"/"+f, drawPayload(rt, "loose_disk_data_"+f))
			}
		}

		plugins := []config.PluginSpec{
			{Ref: "ghcr.io/a/clean0:v1", Out: cleanRoot, Clean: true},
			{Ref: "ghcr.io/a/loose0:v1", Out: looseRoot, Clean: false},
		}
		if hasNestedClean {
			plugins = append(plugins, config.PluginSpec{Ref: "ghcr.io/a/cleanNested:v1", Out: cleanRoot + "/a/b", Clean: true})
		}

		st, err := newOutputStaging(
			outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}},
			false,
			plugins,
		)
		if err != nil {
			rt.Fatalf("newOutputStaging: %v", err)
		}

		cleanOut := make(map[string]string)
		for _, sub := range dirPool {
			if rapid.Bool().Draw(rt, "emit_clean_"+sub) {
				rel := "gen.go"
				if sub != "" {
					rel = sub + "/gen.go"
				}
				cleanOut[rel] = string(drawPayload(rt, "emit_clean_data_"+sub))
			}
		}
		if rapid.Bool().Draw(rt, "override_root_gitignore") {
			cleanOut[".gitignore"] = string(drawPayload(rt, "override_gitignore_data"))
		}
		if err := st.RecordPluginResponse(0, "clean0", nil, marshalFiles(t, cleanOut)); err != nil {
			rt.Fatalf("RecordPluginResponse(clean0): %v", err)
		}

		looseOut := make(map[string]string)
		for _, f := range []string{"l0.go", "sub/l1.go"} {
			if rapid.Bool().Draw(rt, "emit_loose_"+f) {
				looseOut[f] = string(drawPayload(rt, "emit_loose_data_"+f))
			}
		}
		if err := st.RecordPluginResponse(1, "loose0", nil, marshalFiles(t, looseOut)); err != nil {
			rt.Fatalf("RecordPluginResponse(loose0): %v", err)
		}

		if hasNestedClean {
			nestedOut := make(map[string]string)
			if rapid.Bool().Draw(rt, "emit_nested") {
				nestedOut["nested.go"] = string(drawPayload(rt, "emit_nested_data"))
			}
			if err := st.RecordPluginResponse(2, "cleanNested", nil, marshalFiles(t, nestedOut)); err != nil {
				rt.Fatalf("RecordPluginResponse(cleanNested): %v", err)
			}
		}

		before, beforeDirs := snapshotTree(rt, base)

		drifts, err := st.CheckDisk()
		if err != nil {
			rt.Fatalf("CheckDisk failed: %v", err)
		}

		// Invariant (a): ZERO disk mutations (exact dirs, file paths, bytes, and mtimes preserved).
		afterCheck, afterCheckDirs := snapshotTree(rt, base)
		if !maps.Equal(afterCheckDirs, beforeDirs) {
			rt.Fatalf("CheckDisk mutated directories: before=%v after=%v", beforeDirs, afterCheckDirs)
		}
		if len(afterCheck) != len(before) {
			rt.Fatalf("CheckDisk mutated file count: before=%d after=%d", len(before), len(afterCheck))
		}
		for k, bSnap := range before {
			aSnap, ok := afterCheck[k]
			if !ok || !bytes.Equal(aSnap.data, bSnap.data) || !aSnap.modTime.Equal(bSnap.modTime) {
				rt.Fatalf("CheckDisk mutated %s: before=(%q,%v) after=(%q,%v,ok=%v)", k, bSnap.data, bSnap.modTime, aSnap.data, aSnap.modTime, ok)
			}
		}

		// Formatting helpers MUST produce non-empty output iff len(drifts) > 0, and
		// FormatDriftJSON (with and without diff) MUST agree exactly on path, abs_path,
		// kind, binary, and first hunk line.
		var sumBuf, diffBuf, jsonNoDiffBuf, jsonDiffBuf bytes.Buffer
		if err := FormatDriftSummary(&sumBuf, drifts); err != nil {
			rt.Fatalf("FormatDriftSummary: %v", err)
		}
		if err := FormatDriftDiff(&diffBuf, drifts); err != nil {
			rt.Fatalf("FormatDriftDiff: %v", err)
		}
		if err := FormatDriftJSON(&jsonNoDiffBuf, drifts, false); err != nil {
			rt.Fatalf("FormatDriftJSON(includeDiff=false): %v", err)
		}
		if err := FormatDriftJSON(&jsonDiffBuf, drifts, true); err != nil {
			rt.Fatalf("FormatDriftJSON(includeDiff=true): %v", err)
		}
		if (len(drifts) > 0) != (sumBuf.Len() > 0) ||
			(len(drifts) > 0) != (diffBuf.Len() > 0) ||
			(len(drifts) > 0) != (jsonNoDiffBuf.Len() > 0) ||
			(len(drifts) > 0) != (jsonDiffBuf.Len() > 0) {
			rt.Fatalf("formatter emptiness mismatch: drifts=%d sum=%d diff=%d json=%d jsonDiff=%d",
				len(drifts), sumBuf.Len(), diffBuf.Len(), jsonNoDiffBuf.Len(), jsonDiffBuf.Len())
		}
		if len(drifts) > 0 {
			noDiffLines := strings.Split(strings.TrimSuffix(jsonNoDiffBuf.String(), "\n"), "\n")
			withDiffLines := strings.Split(strings.TrimSuffix(jsonDiffBuf.String(), "\n"), "\n")
			if len(noDiffLines) != len(drifts) || len(withDiffLines) != len(drifts) {
				rt.Fatalf("NDJSON line count mismatch: drifts=%d noDiff=%d withDiff=%d", len(drifts), len(noDiffLines), len(withDiffLines))
			}
			for i, d := range drifts {
				var rNoDiff, rWithDiff DriftJSONRecord
				if err := json.Unmarshal([]byte(noDiffLines[i]), &rNoDiff); err != nil {
					rt.Fatalf("unmarshal noDiff[%d]: %v", i, err)
				}
				if err := json.Unmarshal([]byte(withDiffLines[i]), &rWithDiff); err != nil {
					rt.Fatalf("unmarshal withDiff[%d]: %v", i, err)
				}
				if rNoDiff.Path != d.Path || rWithDiff.Path != d.Path ||
					rNoDiff.AbsPath != d.AbsPath || rWithDiff.AbsPath != d.AbsPath ||
					rNoDiff.Kind != d.Kind || rWithDiff.Kind != d.Kind ||
					rNoDiff.Binary != d.isBinary() || rWithDiff.Binary != d.isBinary() {
					rt.Fatalf("NDJSON metadata mismatch[%d]: noDiff=%+v withDiff=%+v drift=%+v", i, rNoDiff, rWithDiff, d)
				}
				if rNoDiff.Line != rWithDiff.Line {
					rt.Fatalf("NDJSON line mismatch[%d]: noDiff=%d withDiff=%d drift=%+v", i, rNoDiff.Line, rWithDiff.Line, d)
				}
				if rNoDiff.Diff != "" {
					rt.Fatalf("NDJSON includeDiff=false emitted diff[%d]: %q", i, rNoDiff.Diff)
				}
				if d.isBinary() {
					if rWithDiff.Line != 0 || rWithDiff.Diff != "" {
						rt.Fatalf("binary NDJSON record[%d] carried line=%d or diff=%q", i, rWithDiff.Line, rWithDiff.Diff)
					}
				} else if rWithDiff.Diff == "" {
					rt.Fatalf("text NDJSON includeDiff=true[%d] omitted diff for %+v", i, d)
				}
			}
		}

		// Invariant (b): Commit and verify CheckDisk == exact symmetric difference `before Δ after`.
		if _, err := st.Commit(); err != nil {
			rt.Fatalf("Commit failed: %v", err)
		}
		afterCommit, _ := snapshotTree(rt, base)

		var want []OutputDrift
		seen := make(map[string]bool)
		for k, aSnap := range afterCommit {
			seen[k] = true
			bSnap, existed := before[k]
			if !existed {
				want = append(want, OutputDrift{
					Path:     k,
					Kind:     DriftMissing,
					NewBytes: aSnap.data,
					Binary:   isBinaryBytes(aSnap.data),
				})
			} else if !bytes.Equal(bSnap.data, aSnap.data) {
				want = append(want, OutputDrift{
					Path:     k,
					Kind:     DriftModified,
					OldBytes: bSnap.data,
					NewBytes: aSnap.data,
					Binary:   isBinaryBytes(bSnap.data) || isBinaryBytes(aSnap.data),
				})
			}
		}
		for k, bSnap := range before {
			if seen[k] {
				continue
			}
			want = append(want, OutputDrift{
				Path:     k,
				Kind:     DriftExtra,
				OldBytes: bSnap.data,
				Binary:   isBinaryBytes(bSnap.data),
			})
		}
		slices.SortFunc(want, func(a, b OutputDrift) int {
			return strings.Compare(a.Path, b.Path)
		})

		if len(drifts) != len(want) {
			rt.Fatalf("drift count mismatch:\ngot:  %#v\nwant: %#v", drifts, want)
		}
		for i := range want {
			g, w := drifts[i], want[i]
			wantAbs := filepath.ToSlash(filepath.Join(st.baseDir, filepath.FromSlash(w.Path)))
			if g.Path != w.Path || g.AbsPath != wantAbs || g.Kind != w.Kind || g.Binary != w.Binary || !bytes.Equal(g.OldBytes, w.OldBytes) || !bytes.Equal(g.NewBytes, w.NewBytes) {
				rt.Fatalf("drift[%d] mismatch:\ngot:  %#v\nwant: %#v (abs=%q)", i, g, w, wantAbs)
			}
		}

		// Invariant (c): Re-running CheckDisk immediately after Commit MUST report 0 drifts!
		postDrifts, err := st.CheckDisk()
		if err != nil {
			rt.Fatalf("post-Commit CheckDisk failed: %v", err)
		}
		if len(postDrifts) != 0 {
			rt.Fatalf("post-Commit CheckDisk reported unexpected drifts: %#v", postDrifts)
		}
	})
}

func TestGenerateCheckAndDiffReadOnlyInvariants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pluginBin := buildStaticTestPluginBinary(t)

	// 1. End-to-end Generate(Check / Diff) with clean + unclean plugins, Git metadata preservation,
	//    dead-subdir `.gitkeep`, binary/empty diffs, and FormatDriftSummary / FormatDriftDiff.
	{
		sb := pbtest.NewSandbox(t)
		sb.WriteFiles(t, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: example.com/acme/checkdemo
trust:
  allow_local: true
generate:
  plugins:
    - local: %q
      out: gen/clean
      opt: out_file=out.json
      clean: true
    - local: %q
      out: gen/loose
      opt: out_file=loose.json
      clean: false
`, pluginBin, pluginBin),
			"acme/v1/demo.proto":      "edition = \"2023\";\npackage acme.v1;\nmessage Demo { string id = 1; }\n",
			"gen/clean/.gitignore":    "*.pb.go\n",
			"gen/clean/stale.go":      "package stale\n",
			"gen/clean/dead/.gitkeep": "",
			"gen/loose/bystander.txt": "keep-me\n",
			"gen/loose/loose.json":    "{\"stale\": true}\n",
		})

		// Check=true on drifted tree MUST return ErrDrift + exact Drifts with zero disk changes.
		repChk, err := Generate(ctx, GenerateOptions{
			WorkingDir: sb.WorkDir,
			CacheDir:   sb.CacheDir,
			Cache:      sb.Cache,
			Getenv:     sb.Getenv,
			Check:      true,
			UpdateLock: true,
		})
		if !errors.Is(err, ErrDrift) {
			t.Fatalf("Generate(Check=true) err = %v, want ErrDrift", err)
		}
		if repChk == nil || repChk.PluginRuns != 2 || len(repChk.WrittenFiles) != 0 {
			t.Fatalf("unexpected Check report: %#v", repChk)
		}
		var sumBuf, diffBuf bytes.Buffer
		if err := FormatDriftSummary(&sumBuf, repChk.Drifts); err != nil {
			t.Fatal(err)
		}
		wantSummary := strings.Join([]string{
			"extra\tgen/clean/dead/.gitkeep",
			"missing\tgen/clean/out.json",
			"extra\tgen/clean/stale.go",
			"modified\tgen/loose/loose.json",
		}, "\n") + "\n"
		if sumBuf.String() != wantSummary {
			t.Fatalf("FormatDriftSummary:\ngot:\n%s\nwant:\n%s", sumBuf.String(), wantSummary)
		}
		if err := FormatDriftDiff(&diffBuf, repChk.Drifts); err != nil {
			t.Fatal(err)
		}
		diffStr := diffBuf.String()
		for _, wantPiece := range []string{
			"--- gen/clean/dead/.gitkeep\n+++ /dev/null\n",
			"--- /dev/null\n+++ gen/clean/out.json\n",
			"--- gen/clean/stale.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-package stale\n",
			"--- gen/loose/loose.json\n+++ gen/loose/loose.json\n",
		} {
			if !strings.Contains(diffStr, wantPiece) {
				t.Fatalf("FormatDriftDiff missing %q in:\n%s", wantPiece, diffStr)
			}
		}

		// Disk MUST remain untouched after Check=true.
		if _, err := os.Stat(filepath.Join(sb.WorkDir, "gen/clean/out.json")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Check=true created gen/clean/out.json: %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(sb.WorkDir, "gen/clean/stale.go")); err != nil || string(raw) != "package stale\n" {
			t.Fatalf("Check=true modified gen/clean/stale.go: %q err=%v", raw, err)
		}

		// Diff=true (without Check) MUST return nil error + identical drifts + zero writes.
		repDiff, err := Generate(ctx, GenerateOptions{
			WorkingDir: sb.WorkDir,
			CacheDir:   sb.CacheDir,
			Cache:      sb.Cache,
			Getenv:     sb.Getenv,
			Diff:       true,
			UpdateLock: true,
		})
		if err != nil {
			t.Fatalf("Generate(Diff=true) err = %v, want nil", err)
		}
		if len(repDiff.Drifts) != len(repChk.Drifts) {
			t.Fatalf("Diff drifts count = %d, want %d", len(repDiff.Drifts), len(repChk.Drifts))
		}
		if _, err := os.Stat(filepath.Join(sb.WorkDir, "gen/clean/out.json")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Diff=true created gen/clean/out.json: %v", err)
		}

		// Commit via normal Generate, then verify Check=true AND Check=true,Diff=true both pass with 0 drifts.
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir: sb.WorkDir,
			CacheDir:   sb.CacheDir,
			Cache:      sb.Cache,
			Getenv:     sb.Getenv,
		}); err != nil {
			t.Fatalf("normal Generate failed: %v", err)
		}
		for _, tc := range []struct {
			name        string
			check, diff bool
		}{
			{"check-only", true, false},
			{"diff-only", false, true},
			{"check-and-diff", true, true},
		} {
			rep, err := Generate(ctx, GenerateOptions{
				WorkingDir: sb.WorkDir,
				CacheDir:   sb.CacheDir,
				Cache:      sb.Cache,
				Getenv:     sb.Getenv,
				Check:      tc.check,
				Diff:       tc.diff,
			})
			if err != nil || len(rep.Drifts) != 0 {
				t.Fatalf("post-commit %s: err=%v drifts=%#v", tc.name, err, rep.Drifts)
			}
		}
		// Preserved root `.gitignore` and loose bystander file MUST still exist on disk.
		if raw, err := os.ReadFile(filepath.Join(sb.WorkDir, "gen/clean/.gitignore")); err != nil || string(raw) != "*.pb.go\n" {
			t.Fatalf("root .gitignore mismatch: %q err=%v", raw, err)
		}
		if raw, err := os.ReadFile(filepath.Join(sb.WorkDir, "gen/loose/bystander.txt")); err != nil || string(raw) != "keep-me\n" {
			t.Fatalf("loose bystander mismatch: %q err=%v", raw, err)
		}
	}

	// 2. Read-only output directory (`0o555` on Unix) MUST succeed under CheckDisk (proving zero temp writes).
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		base := t.TempDir()
		pbtest.WriteFilesIn(t, base, map[string]string{
			"gen/.gitignore": "*.tmp\n",
			"gen/out.go":     "package gen\n",
			"loose/a.go":     "package loose\n",
		})
		genDir := filepath.Join(base, "gen")
		looseDir := filepath.Join(base, "loose")
		t.Cleanup(func() {
			_ = os.Chmod(base, 0o755)
			_ = os.Chmod(genDir, 0o755)
			_ = os.Chmod(looseDir, 0o755)
		})
		if err := os.Chmod(genDir, 0o555); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(looseDir, 0o555); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o555); err != nil {
			t.Fatal(err)
		}

		st, err := newOutputStaging(
			outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}},
			false,
			[]config.PluginSpec{
				{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
				{Ref: "ghcr.io/a/p1:v1", Out: "loose", Clean: false},
			},
		)
		if err != nil {
			t.Fatalf("newOutputStaging on read-only dirs: %v", err)
		}
		if err := st.RecordPluginResponse(0, "p0", nil, marshalFiles(t, map[string]string{"out.go": "package gen\n"})); err != nil {
			t.Fatal(err)
		}
		if err := st.RecordPluginResponse(1, "p1", nil, marshalFiles(t, map[string]string{"a.go": "package loose\n// changed\n"})); err != nil {
			t.Fatal(err)
		}
		drifts, err := st.CheckDisk()
		if err != nil {
			t.Fatalf("CheckDisk on 0o555 read-only dirs failed: %v", err)
		}
		if len(drifts) != 1 || drifts[0].Path != "loose/a.go" || drifts[0].Kind != DriftModified {
			t.Fatalf("read-only CheckDisk drifts = %#v, want [modified loose/a.go]", drifts)
		}
	}

	// 3. OCI plugin: Check/Diff MUST NEVER create or modify `pb.lock` (even when UpdateLock=true),
	//    while `Locked: true` MUST still fail closed with `fetch.ErrLockedDrift` when `pb.lock` is missing/stale.
	{
		regHost := "checkoci.test"
		rt := newHostBoundTransport(regHost, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
		ref := regHost + "/acme/protoc-gen-pbtest:v1.0.0"
		pushTestPluginImage(t, rt, ref, pluginBin, runtime.GOOS+"/"+runtime.GOARCH)

		sb := pbtest.NewSandbox(t)
		sb.WriteFiles(t, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: example.com/acme/ocicheck
generate:
  clean: true
  plugins:
    - ref: %s
      out: gen
      opt: out_file=oci.json
`, ref),
			"acme/v1/o.proto": "edition = \"2023\";\npackage acme.v1;\nmessage O {}\n",
		})

		lockPath := filepath.Join(sb.WorkDir, "pb.lock")

		// Check=true, UpdateLock=true without pb.lock -> ErrDrift, pb.lock STILL absent!
		repChk, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Check:        true,
			UpdateLock:   true,
		})
		if !errors.Is(err, ErrDrift) || len(repChk.Drifts) != 1 || repChk.Drifts[0].Path != "gen/oci.json" {
			t.Fatalf("OCI Check without pb.lock: err=%v rep=%#v", err, repChk)
		}
		if _, sErr := os.Stat(lockPath); !errors.Is(sErr, fs.ErrNotExist) {
			t.Fatalf("Check=true mutated/created pb.lock: %v", sErr)
		}

		// Diff=true, UpdateLock=true without pb.lock -> nil err, drifts reported, pb.lock STILL absent!
		repDiff, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Diff:         true,
			UpdateLock:   true,
		})
		if err != nil || len(repDiff.Drifts) != 1 {
			t.Fatalf("OCI Diff without pb.lock: err=%v rep=%#v", err, repDiff)
		}
		if _, sErr := os.Stat(lockPath); !errors.Is(sErr, fs.ErrNotExist) {
			t.Fatalf("Diff=true mutated/created pb.lock: %v", sErr)
		}

		// Check=true, Locked=true without pb.lock -> MUST fail closed with fetch.ErrLockedDrift!
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Check:        true,
			Locked:       true,
		}); !errors.Is(err, fetch.ErrLockedDrift) {
			t.Fatalf("OCI Check+Locked without pb.lock: got %v, want fetch.ErrLockedDrift", err)
		}

		// Normal Generate writes pb.lock and gen/oci.json; subsequent Check+Locked passes cleanly!
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			UpdateLock:   true,
		}); err != nil {
			t.Fatalf("normal OCI Generate failed: %v", err)
		}
		origLockBytes, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatalf("expected pb.lock written: %v", err)
		}
		if repOK, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Check:        true,
			Locked:       true,
		}); err != nil || len(repOK.Drifts) != 0 {
			t.Fatalf("OCI Check+Locked after Generate: err=%v rep=%#v", err, repOK)
		}
		afterLockBytes, _ := os.ReadFile(lockPath)
		if !bytes.Equal(origLockBytes, afterLockBytes) {
			t.Fatalf("Check+Locked modified pb.lock")
		}

		// Stale undeclared plugin pin in `pb.lock` MUST fail closed under BOTH `Locked: true`
		// AND `Check: true, Locked: true` when the plugin is removed from `pb.yaml`!
		pbtest.WriteFilesIn(t, sb.WorkDir, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: example.com/acme/ocicheck
trust:
  allow_local: true
generate:
  clean: true
  plugins:
    - local: %q
      out: gen
      opt: out_file=oci.json
`, pluginBin),
		})
		for _, checkMode := range []bool{false, true} {
			if _, err := Generate(ctx, GenerateOptions{
				WorkingDir:   sb.WorkDir,
				CacheDir:     sb.CacheDir,
				Cache:        sb.Cache,
				Getenv:       sb.Getenv,
				OCITransport: rt,
				Check:        checkMode,
				Locked:       true,
			}); !errors.Is(err, fetch.ErrLockedDrift) {
				t.Fatalf("stale plugin pin with Locked=true Check=%v: got %v, want fetch.ErrLockedDrift", checkMode, err)
			}
		}

		// Positive control: multi-job `--job a --locked` MUST preserve a valid pin belonging to sibling job `b`,
		// while still rejecting a genuinely undeclared stale third pin in `pb.lock`!
		refB := regHost + "/acme/protoc-gen-other:v2.0.0"
		pushTestPluginImage(t, rt, refB, pluginBin, runtime.GOOS+"/"+runtime.GOARCH)
		pbtest.WriteFilesIn(t, sb.WorkDir, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: example.com/acme/ocicheck
generate:
  jobs:
    a:
      plugins:
        - ref: %s
          out: gen_a
          opt: out_file=a.json
    b:
      plugins:
        - ref: %s
          out: gen_b
          opt: out_file=b.json
`, ref, refB),
		})
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			AllJobs:      true,
			UpdateLock:   true,
		}); err != nil {
			t.Fatalf("AllJobs OCI Generate failed: %v", err)
		}
		if repJobA, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Jobs:         []string{"a"},
			Check:        true,
			Locked:       true,
		}); err != nil || len(repJobA.Drifts) != 0 {
			t.Fatalf("single-job --job a --check --locked should keep job b pin: err=%v rep=%#v", err, repJobA)
		}
		// Inject a third undeclared stale plugin pin into pb.lock -> --job a --check --locked MUST fail closed!
		lfStale, err := config.ParseLock(func() []byte {
			b, rErr := os.ReadFile(lockPath)
			if rErr != nil {
				t.Fatal(rErr)
			}
			return b
		}())
		if err != nil {
			t.Fatal(err)
		}
		lfStale.Plugins = append(lfStale.Plugins, config.PluginPin{
			Ref:        regHost + "/acme/removed:v0.1.0",
			Digest:     "sha256:" + strings.Repeat("a", 64),
			Provenance: config.ProvenanceRecord{Type: config.ProvNone},
		})
		staleBytes, err := config.FormatLock(lfStale)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockPath, staleBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Jobs:         []string{"a"},
			Check:        true,
			Locked:       true,
		}); !errors.Is(err, fetch.ErrLockedDrift) {
			t.Fatalf("single-job --job a --check --locked with undeclared stale pin: got %v, want fetch.ErrLockedDrift", err)
		}

		// Restore exact valid lockfile for jobs {a, b}, then verify:
		// (i) Passing BOTH `Locked: true` and `UpdateLock: true` with a subset `ConfigOverride` MUST NOT
		//     bypass the override guard and spuriously prune/fail against the project's valid `pb.lock`!
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			AllJobs:      true,
			UpdateLock:   true,
		}); err != nil {
			t.Fatalf("restore valid lockfile: %v", err)
		}
		subsetCfg, err := config.ParseManifest([]byte(fmt.Sprintf(`module: example.com/acme/ocicheck
generate:
  plugins:
    - ref: %s
      out: gen_a
      opt: out_file=a.json
`, ref)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:     sb.WorkDir,
			ConfigOverride: subsetCfg,
			ConfigDir:      sb.WorkDir,
			CacheDir:       sb.CacheDir,
			Cache:          sb.Cache,
			Getenv:         sb.Getenv,
			OCITransport:   rt,
			Locked:         true,
			UpdateLock:     true,
		}); err != nil {
			t.Fatalf("Locked+UpdateLock with subset ConfigOverride spuriously failed: %v", err)
		}

		// (ii) Same-repo tag bump on sibling job `b` (`v2.0.0` -> `v3.0.0` in `pb.yaml` without updating `pb.lock`):
		//      `--job a --check --locked` MUST NOT let `unresolvedRepos` mask the stale `v2.0.0` pin in `pb.lock`!
		refBV3 := regHost + "/acme/protoc-gen-other:v3.0.0"
		pbtest.WriteFilesIn(t, sb.WorkDir, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: example.com/acme/ocicheck
generate:
  jobs:
    a:
      plugins:
        - ref: %s
          out: gen_a
          opt: out_file=a.json
    b:
      plugins:
        - ref: %s
          out: gen_b
          opt: out_file=b.json
`, ref, refBV3),
		})
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Jobs:         []string{"a"},
			Check:        true,
			Locked:       true,
		}); !errors.Is(err, fetch.ErrLockedDrift) {
			t.Fatalf("same-repo tag bump on sibling job under --job a --check --locked: got %v, want fetch.ErrLockedDrift", err)
		}

		// (iii) Newly added unpinned sibling job `c` MUST also fail closed under `--job a --check --locked`!
		pbtest.WriteFilesIn(t, sb.WorkDir, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: example.com/acme/ocicheck
generate:
  jobs:
    a:
      plugins:
        - ref: %s
          out: gen_a
          opt: out_file=a.json
    b:
      plugins:
        - ref: %s
          out: gen_b
          opt: out_file=b.json
    c:
      plugins:
        - ref: %s/acme/new-unpinned:v1.0.0
          out: gen_c
`, ref, refB, regHost),
		})
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Jobs:         []string{"a"},
			Check:        true,
			Locked:       true,
		}); !errors.Is(err, fetch.ErrLockedDrift) || !strings.Contains(err.Error(), "new-unpinned:v1.0.0") {
			t.Fatalf("unpinned newly added sibling job under --job a --check --locked: got %v, want fetch.ErrLockedDrift citing new-unpinned:v1.0.0", err)
		}

		// (iv) Unpinned `files:`-filtered plugin skipped by CLI target narrowing MUST fail closed under `--locked`!
		// Restore `origLockBytes` (containing only `ref`, zero stale pins) so failure proves detection of `skipped-unpinned:v1.0.0`.
		if err := os.WriteFile(lockPath, origLockBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		pbtest.WriteFilesIn(t, sb.WorkDir, map[string]string{
			"pb.yaml": fmt.Sprintf(`module: example.com/acme/ocicheck
generate:
  plugins:
    - ref: %s
      out: gen_a
      opt: out_file=a.json
      files:
        - acme/v1/o.proto
    - ref: %s/acme/skipped-unpinned:v1.0.0
      out: gen_other
      files:
        - acme/v1/other.proto
`, ref, regHost),
			"acme/v1/other.proto": "edition = \"2023\";\npackage acme.v1;\nmessage Other {}\n",
		})
		if _, err := Generate(ctx, GenerateOptions{
			WorkingDir:   sb.WorkDir,
			Targets:      []string{"acme/v1/o.proto"},
			CacheDir:     sb.CacheDir,
			Cache:        sb.Cache,
			Getenv:       sb.Getenv,
			OCITransport: rt,
			Check:        true,
			Locked:       true,
		}); !errors.Is(err, fetch.ErrLockedDrift) || !strings.Contains(err.Error(), "skipped-unpinned:v1.0.0") {
			t.Fatalf("target-narrowed unpinned plugin under --check --locked: got %v, want fetch.ErrLockedDrift citing skipped-unpinned:v1.0.0", err)
		}
	}

	// 4. Multi-unit `pb.work` workspace + cross-member targeting + subdir + `--config` display path rebasing.
	{
		wsSB := pbtest.NewSandbox(t)
		wsSB.WriteFiles(t, map[string]string{
			"pb.work": "use:\n  - svc\n  - web\n",
			"svc/pb.yaml": fmt.Sprintf(`module: example.com/ws/svc
trust:
  allow_local: true
generate:
  plugins:
    - local: %q
      out: web/outw
      opt: out_file=w.json
  jobs:
    first:
      plugins:
        - local: %q
          out: out1
          opt: out_file=1.json
`, pluginBin, pluginBin),
			"svc/svc/v1/s.proto": "edition = \"2023\";\npackage svc.v1;\nmessage S {}\n",
			"web/pb.yaml": fmt.Sprintf(`module: example.com/ws/web
trust:
  allow_local: true
generate:
  plugins:
    - local: %q
      out: outw
      opt: out_file=w.json
  jobs:
    web_only:
      plugins:
        - local: %q
          out: outw_job
          opt: out_file=wj.json
`, pluginBin, pluginBin),
			"web/web/v1/w.proto": "edition = \"2023\";\npackage web.v1;\nmessage W {}\n",
		})

		// 4a. From workspace root with single job `web_only` (single unit!) -> path MUST be `web/outw_job/wj.json`.
		repSingle, err := Generate(ctx, GenerateOptions{
			WorkingDir: wsSB.WorkDir,
			CacheDir:   wsSB.CacheDir,
			Cache:      wsSB.Cache,
			Getenv:     wsSB.Getenv,
			Jobs:       []string{"web_only"},
			Check:      true,
		})
		if !errors.Is(err, ErrDrift) || len(repSingle.Drifts) != 1 || repSingle.Drifts[0].Path != "web/outw_job/wj.json" {
			t.Fatalf("workspace root single-job drift = %#v (err=%v), want [web/outw_job/wj.json]", repSingle, err)
		}

		// 4b. From workspace root with `--all-jobs` -> uniform workspace-root-relative paths.
		repAll, err := Generate(ctx, GenerateOptions{
			WorkingDir: wsSB.WorkDir,
			CacheDir:   wsSB.CacheDir,
			Cache:      wsSB.Cache,
			Getenv:     wsSB.Getenv,
			AllJobs:    true,
			Check:      true,
		})
		if !errors.Is(err, ErrDrift) || len(repAll.Drifts) != 4 ||
			repAll.Drifts[0].Path != "svc/out1/1.json" ||
			repAll.Drifts[1].Path != "svc/web/outw/w.json" ||
			repAll.Drifts[2].Path != "web/outw/w.json" ||
			repAll.Drifts[3].Path != "web/outw_job/wj.json" {
			t.Fatalf("workspace root AllJobs drifts = %#v (err=%v)", repAll, err)
		}

		// 4c. From inside `svc/` targeting only `svc` -> relative to `svc/`: `out1/1.json`.
		repMember, err := Generate(ctx, GenerateOptions{
			WorkingDir: filepath.Join(wsSB.WorkDir, "svc"),
			CacheDir:   wsSB.CacheDir,
			Cache:      wsSB.Cache,
			Getenv:     wsSB.Getenv,
			Jobs:       []string{"first"},
			Check:      true,
		})
		if !errors.Is(err, ErrDrift) || len(repMember.Drifts) != 1 || repMember.Drifts[0].Path != "out1/1.json" {
			t.Fatalf("workspace member drift = %#v (err=%v), want [out1/1.json]", repMember, err)
		}

		// 4d. From inside `svc/` targeting `[".", "../web"]` where `svc` outputs `web/outw/w.json`
		//     and `web` outputs `outw/w.json` -> MUST rebase uniformly to workspace root (no path collision!).
		repCrossBoth, err := Generate(ctx, GenerateOptions{
			WorkingDir: filepath.Join(wsSB.WorkDir, "svc"),
			Targets:    []string{".", "../web"},
			CacheDir:   wsSB.CacheDir,
			Cache:      wsSB.Cache,
			Getenv:     wsSB.Getenv,
			Check:      true,
		})
		if !errors.Is(err, ErrDrift) || len(repCrossBoth.Drifts) != 2 ||
			repCrossBoth.Drifts[0].Path != "svc/web/outw/w.json" ||
			repCrossBoth.Drifts[1].Path != "web/outw/w.json" {
			t.Fatalf("cross-member collision-free drifts = %#v (err=%v), want [svc/web/outw/w.json web/outw/w.json]", repCrossBoth, err)
		}

		// 4e. From inside `svc/` running single cross-member `--job web_only` against `../web` -> MUST preserve `web/` prefix!
		repCrossSingle, err := Generate(ctx, GenerateOptions{
			WorkingDir: filepath.Join(wsSB.WorkDir, "svc"),
			Targets:    []string{"../web"},
			Jobs:       []string{"web_only"},
			CacheDir:   wsSB.CacheDir,
			Cache:      wsSB.Cache,
			Getenv:     wsSB.Getenv,
			Check:      true,
		})
		if !errors.Is(err, ErrDrift) || len(repCrossSingle.Drifts) != 1 || repCrossSingle.Drifts[0].Path != "web/outw_job/wj.json" {
			t.Fatalf("cross-member single job drift = %#v (err=%v), want [web/outw_job/wj.json]", repCrossSingle, err)
		}

		// 4f. From subdirectory `svc/svc/v1` inside member `svc/` -> rebases uniformly to module/workspace root!
		repSubdir, err := Generate(ctx, GenerateOptions{
			WorkingDir: filepath.Join(wsSB.WorkDir, "svc", "svc", "v1"),
			Jobs:       []string{"first"},
			CacheDir:   wsSB.CacheDir,
			Cache:      wsSB.Cache,
			Getenv:     wsSB.Getenv,
			Check:      true,
		})
		if !errors.Is(err, ErrDrift) || len(repSubdir.Drifts) != 1 || repSubdir.Drifts[0].Path != "svc/out1/1.json" {
			t.Fatalf("subdir drift = %#v (err=%v), want [svc/out1/1.json]", repSubdir, err)
		}

		// 4g. `--config` override inside CWD vs outside CWD.
		cfgSB := pbtest.NewSandbox(t)
		cfgSB.WriteFiles(t, map[string]string{
			"sub/custom.pb.yaml": fmt.Sprintf(`module: example.com/cfg/sub
trust:
  allow_local: true
generate:
  plugins:
    - local: %q
      out: outc
      opt: out_file=c.json
`, pluginBin),
			"sub/c/v1/c.proto": "edition = \"2023\";\npackage c.v1;\nmessage C {}\n",
		})
		cfgRaw, err := os.ReadFile(filepath.Join(cfgSB.WorkDir, "sub", "custom.pb.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		cfgManifest, err := config.ParseManifest(cfgRaw)
		if err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(cfgSB.WorkDir, "sub")
		// Inside CWD (`WorkingDir = cfgSB.WorkDir`, `ConfigDir = cfgSB.WorkDir/sub`) -> `sub/outc/c.json`.
		repCfgIn, err := Generate(ctx, GenerateOptions{
			WorkingDir:     cfgSB.WorkDir,
			ConfigOverride: cfgManifest,
			ConfigDir:      subDir,
			CacheDir:       cfgSB.CacheDir,
			Cache:          cfgSB.Cache,
			Getenv:         cfgSB.Getenv,
			Check:          true,
		})
		if !errors.Is(err, ErrDrift) || len(repCfgIn.Drifts) != 1 || repCfgIn.Drifts[0].Path != "sub/outc/c.json" {
			t.Fatalf("--config inside CWD drift = %#v (err=%v), want [sub/outc/c.json]", repCfgIn, err)
		}
		// Outside CWD (`WorkingDir = unrelatedDir`, `ConfigDir = cfgSB.WorkDir/sub`) -> `outc/c.json`.
		unrelatedDir := t.TempDir()
		repCfgOut, err := Generate(ctx, GenerateOptions{
			WorkingDir:     unrelatedDir,
			ConfigOverride: cfgManifest,
			ConfigDir:      subDir,
			CacheDir:       cfgSB.CacheDir,
			Cache:          cfgSB.Cache,
			Getenv:         cfgSB.Getenv,
			Check:          true,
		})
		if !errors.Is(err, ErrDrift) || len(repCfgOut.Drifts) != 1 || repCfgOut.Drifts[0].Path != "outc/c.json" {
			t.Fatalf("--config outside CWD drift = %#v (err=%v), want [outc/c.json]", repCfgOut, err)
		}
	}

	// 5. Security, collision, binary-diff, dir-vs-file, and case-only-rename parity in `CheckDisk()`.
	{
		// 5a. Loose target becomes a directory between RecordPluginResponse and CheckDisk -> ErrOutput (matching Commit).
		base := t.TempDir()
		st, err := newOutputStaging(outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}}, false, []config.PluginSpec{{Ref: "ghcr.io/a/p:v1", Out: "loose", Clean: false}})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{"out.go": "package loose\n"})); err != nil {
			t.Fatal(err)
		}
		pbtest.WriteFilesIn(t, base, map[string]string{"loose/out.go/nested.txt": "x\n"})
		if _, err := st.CheckDisk(); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("loose target directory: got %v, want ErrOutput citing directory", err)
		}

		// 5b. On-disk case-folding collision on clean root (`Gen` on disk, `gen` declared) -> ErrOutput up front in newOutputStaging!
		baseCF := t.TempDir()
		pbtest.WriteFilesIn(t, baseCF, map[string]string{"Gen/old.go": "package gen\n"})
		if _, err := newOutputStaging(outputSafetyGuards{BaseDir: baseCF, ResolutionRoots: []string{baseCF}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/p:v1", Out: "gen", Clean: true}}); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "case-folding collision") {
			t.Fatalf("on-disk clean root case collision: got %v, want ErrOutput citing case-folding collision", err)
		}

		// 5c. On-disk case-folding collision on loose file (`loose/Out.go` on disk, `loose/out.go` staged) -> ErrOutput in CheckDisk!
		baseLooseCF := t.TempDir()
		pbtest.WriteFilesIn(t, baseLooseCF, map[string]string{"loose/Out.go": "package loose\n"})
		stLCF, err := newOutputStaging(outputSafetyGuards{BaseDir: baseLooseCF, ResolutionRoots: []string{baseLooseCF}}, false, []config.PluginSpec{{Ref: "ghcr.io/a/p:v1", Out: "loose", Clean: false}})
		if err != nil {
			t.Fatal(err)
		}
		if err := stLCF.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{"out.go": "package loose\n"})); err != nil {
			t.Fatal(err)
		}
		if _, err := stLCF.CheckDisk(); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "case-folding collision") {
			t.Fatalf("on-disk loose file case collision: got %v, want ErrOutput citing case-folding collision", err)
		}

		// 5d. Inside a `clean: true` dir, a case-only rename (`gen/Foo.go` -> `gen/foo.go`) AND a pre-existing dir at a staged file path (`gen/bar.go/x.txt` -> `gen/bar.go`)
		//     MUST report exact missing/extra drifts cleanly on BOTH case-sensitive and case-insensitive filesystems!
		baseCleanCases := t.TempDir()
		pbtest.WriteFilesIn(t, baseCleanCases, map[string]string{
			"gen/Foo.go":       "package gen\n",
			"gen/bar.go/x.txt": "old dir entry\n",
			"gen/bin.dat":      string([]byte{0x00, 0x01, 0x02}),
		})
		stCC, err := newOutputStaging(outputSafetyGuards{BaseDir: baseCleanCases, ResolutionRoots: []string{baseCleanCases}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/p:v1", Out: "gen", Clean: true}})
		if err != nil {
			t.Fatal(err)
		}
		if err := stCC.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{
			"foo.go":  "package gen\n",
			"bar.go":  "package bar\n",
			"bin.dat": string([]byte{0x00, 0x01, 0x03}),
		})); err != nil {
			t.Fatal(err)
		}
		drifts, err := stCC.CheckDisk()
		if err != nil {
			t.Fatalf("clean case-rename/dir-vs-file/binary CheckDisk: %v", err)
		}
		var sumBuf, diffBuf bytes.Buffer
		_ = FormatDriftSummary(&sumBuf, drifts)
		_ = FormatDriftDiff(&diffBuf, drifts)
		wantSum := strings.Join([]string{
			"extra\tgen/Foo.go",
			"missing\tgen/bar.go",
			"extra\tgen/bar.go/x.txt",
			"modified\tgen/bin.dat",
			"missing\tgen/foo.go",
		}, "\n") + "\n"
		if sumBuf.String() != wantSum {
			t.Fatalf("clean special cases summary:\ngot:\n%s\nwant:\n%s", sumBuf.String(), wantSum)
		}
		if !strings.Contains(diffBuf.String(), "Binary files gen/bin.dat and gen/bin.dat differ\n") {
			t.Fatalf("expected binary diff notice, got:\n%s", diffBuf.String())
		}

		// 5e. Late `.git` TOCTOU inside clean dir between `newOutputStaging` and `CheckDisk()` MUST fail closed!
		baseGit := t.TempDir()
		pbtest.WriteFilesIn(t, baseGit, map[string]string{"gen/a.go": "package gen\n"})
		stGit, err := newOutputStaging(outputSafetyGuards{BaseDir: baseGit, ResolutionRoots: []string{baseGit}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/p:v1", Out: "gen", Clean: true}})
		if err != nil {
			t.Fatal(err)
		}
		pbtest.WriteFilesIn(t, baseGit, map[string]string{"gen/.git": "gitdir: ../.git\n"})
		if _, err := stGit.CheckDisk(); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "contains protected VCS entry") {
			t.Fatalf("CheckDisk late .git TOCTOU: got %v, want ErrOutput citing protected VCS entry", err)
		}

		// 5f. Nested declared clean dirs (`out: gen` + `out: gen/sub`) with stale differently-cased `gen/Sub/old.go`
		//     inside the maximal clean root `gen` MUST succeed in `newOutputStaging`, report `extra gen/Sub/old.go`
		//     + `missing gen/sub/new.go` in `CheckDisk()`, and replace cleanly on `Commit()`!
		baseNestedCase := t.TempDir()
		pbtest.WriteFilesIn(t, baseNestedCase, map[string]string{"gen/Sub/old.go": "package sub\n"})
		stNC, err := newOutputStaging(
			outputSafetyGuards{BaseDir: baseNestedCase, ResolutionRoots: []string{baseNestedCase}},
			true,
			[]config.PluginSpec{
				{Ref: "ghcr.io/a/p0:v1", Out: "gen", Clean: true},
				{Ref: "ghcr.io/a/p1:v1", Out: "gen/sub", Clean: true},
			},
		)
		if err != nil {
			t.Fatalf("nested clean with stale differently-cased subdir should succeed in newOutputStaging, got %v", err)
		}
		if err := stNC.RecordPluginResponse(0, "p0", nil, marshalFiles(t, nil)); err != nil {
			t.Fatal(err)
		}
		if err := stNC.RecordPluginResponse(1, "p1", nil, marshalFiles(t, map[string]string{"new.go": "package sub\n"})); err != nil {
			t.Fatal(err)
		}
		ncDrifts, err := stNC.CheckDisk()
		if err != nil {
			t.Fatalf("nested clean stale-case CheckDisk: %v", err)
		}
		if len(ncDrifts) != 2 ||
			ncDrifts[0].Path != "gen/Sub/old.go" || ncDrifts[0].Kind != DriftExtra ||
			ncDrifts[1].Path != "gen/sub/new.go" || ncDrifts[1].Kind != DriftMissing {
			t.Fatalf("nested clean stale-case drifts = %#v, want [extra gen/Sub/old.go, missing gen/sub/new.go]", ncDrifts)
		}
		if _, err := stNC.Commit(); err != nil {
			t.Fatalf("nested clean stale-case Commit: %v", err)
		}
		if postNC, err := stNC.CheckDisk(); err != nil || len(postNC) != 0 {
			t.Fatalf("nested clean stale-case post-Commit CheckDisk: err=%v drifts=%#v", err, postNC)
		}
	}
}

type failDriftWriter struct {
	err error
}

func (f failDriftWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestFormatDriftJSONMatrix(t *testing.T) {
	t.Parallel()

	tenOld := []byte("l1\nl2\nl3\nl4\nl5\nl6\nl7\n<old & stale>\nl9\nl10\n")
	tenNew := []byte("l1\nl2\nl3\nl4\nl5\nl6\nl7\n<new & fresh>\nl9\nl10\n")

	drifts := []OutputDrift{
		{Path: "gen/offset.go", AbsPath: "/ws/gen/offset.go", Kind: DriftModified, OldBytes: tenOld, NewBytes: tenNew},
		{Path: "gen/was_empty.txt", AbsPath: "/ws/gen/was_empty.txt", Kind: DriftModified, OldBytes: []byte{}, NewBytes: []byte("filled\n")},
		{Path: "gen/now_empty.txt", AbsPath: "/ws/gen/now_empty.txt", Kind: DriftModified, OldBytes: []byte("gone\n"), NewBytes: []byte{}},
		{Path: "gen/missing.txt", AbsPath: "/ws/gen/missing.txt", Kind: DriftMissing, NewBytes: []byte("created\n")},
		{Path: "gen/missing_empty.txt", AbsPath: "/ws/gen/missing_empty.txt", Kind: DriftMissing, NewBytes: []byte{}},
		{Path: "gen/extra.txt", AbsPath: "/ws/gen/extra.txt", Kind: DriftExtra, OldBytes: []byte("stale\n")},
		{Path: "gen/extra_empty.txt", AbsPath: "/ws/gen/extra_empty.txt", Kind: DriftExtra, OldBytes: []byte{}},
		{Path: "gen/bin_missing.dat", AbsPath: "/ws/gen/bin_missing.dat", Kind: DriftMissing, NewBytes: []byte{0x00, 0x01}},
		{Path: "gen/bin_mod.dat", AbsPath: "/ws/gen/bin_mod.dat", Kind: DriftModified, OldBytes: []byte("a"), NewBytes: []byte{0x00}},
		{Path: "gen/nonreg_link", AbsPath: "/ws/gen/nonreg_link", Kind: DriftExtra, Binary: true},
	}

	var emptyBuf bytes.Buffer
	if err := FormatDriftJSON(&emptyBuf, nil, true); err != nil || emptyBuf.Len() != 0 {
		t.Fatalf("empty drifts FormatDriftJSON: err=%v out=%q", err, emptyBuf.String())
	}

	// Verify writer error propagation.
	sentinel := errors.New("disk full")
	if err := FormatDriftJSON(failDriftWriter{err: sentinel}, drifts[:1], true); !errors.Is(err, sentinel) {
		t.Fatalf("FormatDriftJSON writer error = %v, want %v", err, sentinel)
	}

	var noDiffBuf, withDiffBuf bytes.Buffer
	if err := FormatDriftJSON(&noDiffBuf, drifts, false); err != nil {
		t.Fatalf("FormatDriftJSON(includeDiff=false): %v", err)
	}
	if err := FormatDriftJSON(&withDiffBuf, drifts, true); err != nil {
		t.Fatalf("FormatDriftJSON(includeDiff=true): %v", err)
	}

	// HTML metacharacters (<, >, &) in unified diffs MUST NOT be escaped as \u003c/\u003e/\u0026.
	if strings.Contains(withDiffBuf.String(), `\u003c`) || strings.Contains(withDiffBuf.String(), `\u0026`) {
		t.Fatalf("FormatDriftJSON unexpectedly HTML-escaped diff:\n%s", withDiffBuf.String())
	}
	if !strings.Contains(withDiffBuf.String(), "<new & fresh>") {
		t.Fatalf("FormatDriftJSON missing unescaped diff text:\n%s", withDiffBuf.String())
	}

	noDiffLines := strings.Split(strings.TrimSuffix(noDiffBuf.String(), "\n"), "\n")
	withDiffLines := strings.Split(strings.TrimSuffix(withDiffBuf.String(), "\n"), "\n")
	if len(noDiffLines) != len(drifts) || len(withDiffLines) != len(drifts) {
		t.Fatalf("line counts: noDiff=%d withDiff=%d want=%d", len(noDiffLines), len(withDiffLines), len(drifts))
	}

	wantLines := []int{5, 0, 1, 0, 0, 1, 0, 0, 0, 0}
	wantBins := []bool{false, false, false, false, false, false, false, true, true, true}
	for i, d := range drifts {
		var rNo, rYes DriftJSONRecord
		if err := json.Unmarshal([]byte(noDiffLines[i]), &rNo); err != nil {
			t.Fatalf("unmarshal noDiff[%d]: %v", i, err)
		}
		if err := json.Unmarshal([]byte(withDiffLines[i]), &rYes); err != nil {
			t.Fatalf("unmarshal withDiff[%d]: %v", i, err)
		}
		if rNo.Path != d.Path || rNo.AbsPath != d.AbsPath || rNo.Kind != d.Kind || rNo.Binary != wantBins[i] || rNo.Line != wantLines[i] || rNo.Diff != "" {
			t.Fatalf("noDiff[%d] = %+v, want path=%q abs=%q kind=%q bin=%v line=%d diff=\"\"",
				i, rNo, d.Path, d.AbsPath, d.Kind, wantBins[i], wantLines[i])
		}
		if rYes.Path != d.Path || rYes.AbsPath != d.AbsPath || rYes.Kind != d.Kind || rYes.Binary != wantBins[i] || rYes.Line != wantLines[i] {
			t.Fatalf("withDiff[%d] = %+v, want path=%q abs=%q kind=%q bin=%v line=%d",
				i, rYes, d.Path, d.AbsPath, d.Kind, wantBins[i], wantLines[i])
		}
		// Verify `"binary"` is always present on the wire (even when false), while `line` and `diff`
		// are strictly omitted when zero/empty (not emitted as `0` or `""`).
		var rawNo map[string]any
		if err := json.Unmarshal([]byte(noDiffLines[i]), &rawNo); err != nil {
			t.Fatal(err)
		}
		if rawBin, hasBin := rawNo["binary"]; !hasBin || rawBin != wantBins[i] {
			t.Fatalf("noDiff[%d] wire binary key = (%v, %v), want (%v, true): %s", i, rawBin, hasBin, wantBins[i], noDiffLines[i])
		}
		if _, hasDiff := rawNo["diff"]; hasDiff {
			t.Fatalf("noDiff[%d] should omit diff key: %s", i, noDiffLines[i])
		}
		if wantLines[i] == 0 {
			if _, hasLine := rawNo["line"]; hasLine {
				t.Fatalf("noDiff[%d] should omit line=0 key: %s", i, noDiffLines[i])
			}
		}
		if wantBins[i] {
			if rYes.Diff != "" {
				t.Fatalf("binary withDiff[%d] must omit diff: %q", i, rYes.Diff)
			}
		} else if rYes.Diff == "" {
			t.Fatalf("text withDiff[%d] must include diff", i)
		}
	}

	// Verify CheckDisk canonicalizes symlinked parent directories in AbsPath.
	if runtime.GOOS != "windows" {
		parent := t.TempDir()
		realBase := filepath.Join(parent, "real")
		linkBase := filepath.Join(parent, "link")
		if err := os.MkdirAll(filepath.Join(realBase, "gen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realBase, linkBase); err != nil {
			t.Fatal(err)
		}
		st, err := newOutputStaging(outputSafetyGuards{BaseDir: linkBase, ResolutionRoots: []string{linkBase}}, true, []config.PluginSpec{{Ref: "ghcr.io/a/p:v1", Out: "gen", Clean: true}})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{"ok.go": "package gen\n"})); err != nil {
			t.Fatal(err)
		}
		linkDrifts, err := st.CheckDisk()
		if err != nil {
			t.Fatalf("CheckDisk via symlinked base: %v", err)
		}
		canonReal, err := filepath.EvalSymlinks(realBase)
		if err != nil {
			t.Fatal(err)
		}
		wantAbs := filepath.ToSlash(filepath.Join(canonReal, "gen", "ok.go"))
		if len(linkDrifts) != 1 || linkDrifts[0].Path != "gen/ok.go" || linkDrifts[0].AbsPath != wantAbs || linkDrifts[0].Kind != DriftMissing {
			t.Fatalf("symlinked base drift = %+v, want path=gen/ok.go abs=%q kind=missing", linkDrifts, wantAbs)
		}
	}
}

func TestCodeGeneratorRequestStripsPbIgnoreCommentsAndDefaultBase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. `buildCodeGeneratorRequest` strips `// pb:ignore` lines from `LeadingComments`,
	//    `TrailingComments`, and `LeadingDetachedComments` on both `ProtoFile` (including
	//    non-generated dependencies and empty `file_to_generate` runs) and
	//    `SourceFileDescriptors`, without mutating `inputs.Protos` in place.
	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": "module: github.com/acme/strip\n",
		"acme/v1/dep.proto": `syntax = "proto3";
package acme.v1;

// pb:ignore pb:COMMENT_MESSAGE pure ignore on dep
message DepMsg {
  // Dep field doc.
  // pb:ignore pb:FIELD_LOWER_SNAKE_CASE
  string depField = 1; // pb:ignore pb:TRAILING_DEP
}
`,
		"acme/v1/main.proto": `syntax = "proto3";
package acme.v1;
import "acme/v1/dep.proto";

// pb:ignore pb:DETACHED_ONLY

// Detached doc kept.
// pb:ignore pb:DETACHED_MIXED

// Main message doc.
// pb:ignore pb:COMMENT_MESSAGE keep doc above
message MainMsg {
  // pb:ignore pb:COMMENT_FIELD pure ignore leading
  string badName = 1; // pb:ignore pb:FIELD_LOWER_SNAKE_CASE
  // Field two doc.
  DepMsg dep = 2; // Trailing doc kept.
}
`,
	})
	world, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: projDir})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}
	inputs, err := ResolveInputs(ctx, InputOptions{World: world, BaseDir: projDir})
	if err != nil {
		t.Fatalf("ResolveInputs: %v", err)
	}

	assertNoPbIgnore := func(label string, files []*descriptorpb.FileDescriptorProto) {
		t.Helper()
		for _, f := range files {
			if f.GetSourceCodeInfo() == nil {
				continue
			}
			for _, loc := range f.GetSourceCodeInfo().GetLocation() {
				if strings.Contains(loc.GetLeadingComments(), "pb:ignore") {
					t.Errorf("%s (%s): leading comment leaked pb:ignore: %q", label, f.GetName(), loc.GetLeadingComments())
				}
				if strings.Contains(loc.GetTrailingComments(), "pb:ignore") {
					t.Errorf("%s (%s): trailing comment leaked pb:ignore: %q", label, f.GetName(), loc.GetTrailingComments())
				}
				for _, det := range loc.GetLeadingDetachedComments() {
					if strings.Contains(det, "pb:ignore") {
						t.Errorf("%s (%s): detached comment leaked pb:ignore: %q", label, f.GetName(), det)
					}
				}
			}
		}
	}

	// Non-empty `file_to_generate` (main.proto generated, dep.proto dependency).
	req, err := buildCodeGeneratorRequest(inputs, config.PluginSpec{
		Ref:   "ghcr.io/acme/demo:v1.0.0",
		Out:   "gen",
		Files: []string{"acme/v1/main.proto"},
	})
	if err != nil {
		t.Fatalf("buildCodeGeneratorRequest: %v", err)
	}
	if !slices.Equal(req.GetFileToGenerate(), []string{"acme/v1/main.proto"}) {
		t.Fatalf("file_to_generate = %v, want [acme/v1/main.proto]", req.GetFileToGenerate())
	}
	if len(req.GetSourceFileDescriptors()) != 1 || req.GetSourceFileDescriptors()[0].GetName() != "acme/v1/main.proto" {
		t.Fatalf("source_file_descriptors = %d files, want [acme/v1/main.proto]", len(req.GetSourceFileDescriptors()))
	}
	assertNoPbIgnore("ProtoFile", req.GetProtoFile())
	assertNoPbIgnore("SourceFileDescriptors", req.GetSourceFileDescriptors())

	// Verify real doc comments survive on BOTH `ProtoFile` AND `SourceFileDescriptors`,
	// while pure `// pb:ignore` blocks become nil/dropped (not empty strings!).
	var sawMainDoc, sawDetachedDoc, sawTrailingDoc, sawDepDoc bool
	var sawPureLeadNil, sawPureTrailNil, sawPureDetDropped bool
	for _, f := range req.GetProtoFile() {
		for _, loc := range f.GetSourceCodeInfo().GetLocation() {
			if loc.LeadingComments != nil && *loc.LeadingComments == "" {
				t.Errorf("ProtoFile (%s): pure pb:ignore leading comment left non-nil empty string", f.GetName())
			}
			if loc.TrailingComments != nil && *loc.TrailingComments == "" {
				t.Errorf("ProtoFile (%s): pure pb:ignore trailing comment left non-nil empty string", f.GetName())
			}
			for _, det := range loc.LeadingDetachedComments {
				if strings.TrimSpace(det) == "" {
					t.Errorf("ProtoFile (%s): pure pb:ignore detached comment left blank entry", f.GetName())
				}
			}
			if f.GetName() == "acme/v1/main.proto" {
				if slices.Equal(loc.GetPath(), []int32{4, 0}) {
					// MainMsg: leading doc kept, detached pure-ignore dropped leaving exactly 1 detached doc.
					if strings.Contains(loc.GetLeadingComments(), "Main message doc.") {
						sawMainDoc = true
					}
					if len(loc.GetLeadingDetachedComments()) == 1 && strings.Contains(loc.GetLeadingDetachedComments()[0], "Detached doc kept.") {
						sawDetachedDoc = true
						sawPureDetDropped = true
					}
				}
				if slices.Equal(loc.GetPath(), []int32{4, 0, 2, 0}) {
					// badName field: pure pb:ignore leading AND trailing must both be nil!
					if loc.LeadingComments == nil {
						sawPureLeadNil = true
					}
					if loc.TrailingComments == nil {
						sawPureTrailNil = true
					}
				}
			}
			if strings.Contains(loc.GetLeadingComments(), "Dep field doc.") {
				sawDepDoc = true
			}
			if strings.Contains(loc.GetTrailingComments(), "Trailing doc kept.") {
				sawTrailingDoc = true
			}
		}
	}
	if !sawMainDoc || !sawDepDoc || !sawDetachedDoc || !sawTrailingDoc {
		t.Fatalf("expected non-directive docs to survive: main=%v dep=%v detached=%v trailing=%v", sawMainDoc, sawDepDoc, sawDetachedDoc, sawTrailingDoc)
	}
	if !sawPureLeadNil || !sawPureTrailNil || !sawPureDetDropped {
		t.Fatalf("expected pure pb:ignore blocks to become nil/dropped: leadNil=%v trailNil=%v detDropped=%v", sawPureLeadNil, sawPureTrailNil, sawPureDetDropped)
	}
	var srcSawMainDoc, srcSawDetachedDoc, srcSawTrailingDoc bool
	for _, loc := range req.GetSourceFileDescriptors()[0].GetSourceCodeInfo().GetLocation() {
		if strings.Contains(loc.GetLeadingComments(), "Main message doc.") {
			srcSawMainDoc = true
		}
		if strings.Contains(loc.GetTrailingComments(), "Trailing doc kept.") {
			srcSawTrailingDoc = true
		}
		for _, det := range loc.GetLeadingDetachedComments() {
			if strings.Contains(det, "Detached doc kept.") {
				srcSawDetachedDoc = true
			}
		}
	}
	if !srcSawMainDoc || !srcSawDetachedDoc || !srcSawTrailingDoc {
		t.Fatalf("expected surviving docs in SourceFileDescriptors: main=%v detached=%v trailing=%v", srcSawMainDoc, srcSawDetachedDoc, srcSawTrailingDoc)
	}

	// Empty `file_to_generate` branch WITH non-empty `entryOrder` (WKT selected with `IncludeWKT: false`)
	// must still strip `// pb:ignore` from `req.ProtoFile`!
	wktPath := "google/protobuf/empty.proto"
	wktClone := proto.Clone(inputs.Protos["acme/v1/main.proto"]).(*descriptorpb.FileDescriptorProto)
	wktClone.Name = proto.String(wktPath)
	wktClone.Dependency = nil
	wktClone.OptionDependency = nil
	emptyInputs := &CompiledInputs{
		Order:             []string{wktPath},
		Protos:            map[string]*descriptorpb.FileDescriptorProto{wktPath: wktClone},
		Targets:           []string{wktPath},
		ConfiguredTargets: []string{wktPath},
	}
	emptyReq, err := buildCodeGeneratorRequest(emptyInputs, config.PluginSpec{
		Ref: "ghcr.io/acme/demo:v1.0.0",
		Out: "gen",
	})
	if err != nil {
		t.Fatalf("buildCodeGeneratorRequest(empty file_to_generate): %v", err)
	}
	if len(emptyReq.GetFileToGenerate()) != 0 || len(emptyReq.GetProtoFile()) != 1 {
		t.Fatalf("emptyReq got file_to_generate=%d proto_file=%d, want 0 and 1", len(emptyReq.GetFileToGenerate()), len(emptyReq.GetProtoFile()))
	}
	assertNoPbIgnore("emptyProtoFile", emptyReq.GetProtoFile())

	// Raw `inputs.Protos` must NOT be mutated in place (still retains original `pb:ignore` comments).
	rawHasIgnore := false
	for _, loc := range inputs.Protos["acme/v1/main.proto"].GetSourceCodeInfo().GetLocation() {
		if strings.Contains(loc.GetLeadingComments(), "pb:ignore") {
			rawHasIgnore = true
			break
		}
	}
	if !rawHasIgnore {
		t.Fatal("buildCodeGeneratorRequest mutated inputs.Protos in place")
	}

	// 2. `ParseBaseFlag`, `DefaultBase`, and per-platform `Bases` override in `BuildPlugin`/`PushPlugin`.
	if plat, val, err := ParseBaseFlag("gcr.io/distroless/cc@sha256:abc"); err != nil || plat != "" || val != "gcr.io/distroless/cc@sha256:abc" {
		t.Fatalf("ParseBaseFlag(unprefixed) = (%q, %q, %v)", plat, val, err)
	}
	if plat, val, err := ParseBaseFlag("linux/amd64=gcr.io/distroless/cc@sha256:abc"); err != nil || plat != "linux/amd64" || val != "gcr.io/distroless/cc@sha256:abc" {
		t.Fatalf("ParseBaseFlag(prefixed) = (%q, %q, %v)", plat, val, err)
	}
	for _, bad := range []string{"", "   ", "linux/amd64", "=gcr.io/a@sha256:1", "linux/amd64=", "@", "repo@", "@sha256:abc", "linux/amd64=foo", "linux/amd64=repo@", "linux/amd64=@sha256:abc"} {
		if _, _, err := ParseBaseFlag(bad); !errors.Is(err, ErrPublish) {
			t.Fatalf("ParseBaseFlag(%q) = %v, want ErrPublish", bad, err)
		}
	}

	// Multi-platform base index published to mock OCI registry, then used via `DefaultBase`
	// across 2 platforms vs explicit per-platform `Bases` (must produce bit-for-bit identical digest),
	// plus per-platform override winning over `DefaultBase`.
	reg := pbtest.NewOCIRegistry(t)
	rt := reg.DirectTransport()
	baseTrees := make(map[string]string, 2)
	pluginTrees := make(map[string]string, 2)
	altBaseTrees := make(map[string]string, 1)
	for _, plat := range []string{"linux/amd64", "linux/arm64"} {
		bDir := filepath.Join(t.TempDir(), "base-"+strings.ReplaceAll(plat, "/", "_"))
		pbtest.WriteFilesIn(t, bDir, map[string]string{
			"etc/base-plat": plat + "\n",
			"bin/base":      "base-" + plat + "\n",
		})
		baseTrees[plat] = bDir
		pDir := filepath.Join(t.TempDir(), "plug-"+strings.ReplaceAll(plat, "/", "_"))
		pbtest.WriteFilesIn(t, pDir, map[string]string{
			"bin/protoc-gen-demo": "demo-" + plat + "\n",
		})
		pluginTrees[plat] = pDir
	}
	altDir := filepath.Join(t.TempDir(), "alt-base")
	pbtest.WriteFilesIn(t, altDir, map[string]string{
		"etc/alt-base": "alt-arm64\n",
		"bin/base":     "alt\n",
	})
	altBaseTrees["linux/arm64"] = altDir

	baseRef := reg.Host() + "/base/multi:v1"
	pubBase, err := PushPlugin(ctx, PushPluginOptions{
		Reference:  baseRef,
		Entrypoint: []string{"/bin/base"},
		Platforms:  baseTrees,
		Transport:  rt,
	})
	if err != nil {
		t.Fatalf("PushPlugin(base multi): %v", err)
	}
	baseDigestRef := reg.Host() + "/base/multi@" + pubBase.Digest.String()

	altBaseRef := reg.Host() + "/base/alt:v1"
	pubAlt, err := PushPlugin(ctx, PushPluginOptions{
		Reference:  altBaseRef,
		Entrypoint: []string{"/bin/base"},
		Platforms:  altBaseTrees,
		Transport:  rt,
	})
	if err != nil {
		t.Fatalf("PushPlugin(alt base): %v", err)
	}
	altDigestRef := reg.Host() + "/base/alt@" + pubAlt.Digest.String()

	builtDefault, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:      filepath.Join(t.TempDir(), "out-default"),
		Entrypoint:  []string{"/bin/protoc-gen-demo"},
		Platforms:   pluginTrees,
		DefaultBase: baseDigestRef,
		Transport:   rt,
	})
	if err != nil {
		t.Fatalf("BuildPlugin(DefaultBase): %v", err)
	}
	builtExplicit, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:     filepath.Join(t.TempDir(), "out-explicit"),
		Entrypoint: []string{"/bin/protoc-gen-demo"},
		Platforms:  pluginTrees,
		Bases: map[string]string{
			"linux/amd64": baseDigestRef,
			"linux/arm64": baseDigestRef,
		},
		Transport: rt,
	})
	if err != nil {
		t.Fatalf("BuildPlugin(explicit Bases): %v", err)
	}
	if builtDefault.Digest != builtExplicit.Digest {
		t.Fatalf("DefaultBase digest %s != explicit per-platform Bases digest %s", builtDefault.Digest, builtExplicit.Digest)
	}

	builtOverride, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:      filepath.Join(t.TempDir(), "out-override"),
		Entrypoint:  []string{"/bin/protoc-gen-demo"},
		Platforms:   pluginTrees,
		DefaultBase: baseDigestRef,
		Bases:       map[string]string{"linux/arm64": altDigestRef},
		Transport:   rt,
	})
	if err != nil {
		t.Fatalf("BuildPlugin(DefaultBase + override): %v", err)
	}
	if builtOverride.Digest == builtDefault.Digest {
		t.Fatalf("per-platform Bases override did not override DefaultBase (same digest %s)", builtOverride.Digest)
	}

	// Validation guards: empty key in Bases, empty value in Bases, and --from + DefaultBase.
	if _, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:     filepath.Join(t.TempDir(), "bad-empty-key"),
		Entrypoint: []string{"/bin/protoc-gen-demo"},
		Platforms:  pluginTrees,
		Bases:      map[string]string{"": baseDigestRef},
		Transport:  rt,
	}); !errors.Is(err, ErrPublish) {
		t.Fatalf("BuildPlugin(empty Bases key) = %v, want ErrPublish", err)
	}
	if _, err := BuildPlugin(ctx, BuildPluginOptions{
		OutDir:     filepath.Join(t.TempDir(), "bad-empty-val"),
		Entrypoint: []string{"/bin/protoc-gen-demo"},
		Platforms:  pluginTrees,
		Bases:      map[string]string{"linux/amd64": "  "},
		Transport:  rt,
	}); !errors.Is(err, ErrPublish) {
		t.Fatalf("BuildPlugin(empty Bases value) = %v, want ErrPublish", err)
	}
	if _, err := PushPlugin(ctx, PushPluginOptions{
		Reference:   reg.Host() + "/plugins/bad:v1",
		FromDir:     filepath.Join(t.TempDir(), "unused"),
		DefaultBase: baseDigestRef,
		Transport:   rt,
	}); !errors.Is(err, ErrPublish) || !strings.Contains(err.Error(), "--from cannot be combined") {
		t.Fatalf("PushPlugin(--from + DefaultBase) = %v, want --from conflict ErrPublish", err)
	}
}
