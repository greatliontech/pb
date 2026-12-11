package dep

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/gen"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
	"github.com/greatliontech/pb/internal/pbtest/ocitest"
	"github.com/greatliontech/pb/internal/schema"
	"github.com/greatliontech/provenance/provtest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

type mockProxyModule struct {
	modPath string
	version string
	files   map[string]string // archive-relative path -> content
	root    string
}

func startMockModuleProxy(t *testing.T, modules ...mockProxyModule) (*pbtest.ProxyServer, *fetch.ClientOptions) {
	t.Helper()
	specs := make([]pbtest.ModuleSpec, 0, len(modules))
	for _, m := range modules {
		_, hasMod := m.files[config.ManifestFileName]
		specs = append(specs, pbtest.ModuleSpec{
			Path:        m.modPath,
			Version:     m.version,
			Root:        m.root,
			Synthesized: !hasMod,
			Files:       m.files,
		})
	}
	srv := pbtest.NewProxyServer(t, specs...)
	return srv, srv.ClientOptions(t)
}

// Witnesses: REQ-mig-invocation, REQ-mod-minimal-deps
func TestTidyProjectReplacementsAndTransitiveRulesets(t *testing.T) {
	ctx := context.Background()

	// Proxy serves:
	// - `github.com/acme/fork-api@v1.2.0` (target of `replace: github.com/acme/upstream-api: github.com/acme/fork-api@v1.2.0`)
	// - `github.com/acme/top-rules@v0.1.0` importing `github.com/acme/base-rules@v0.3.0` transitively!
	forkMod := mockProxyModule{
		modPath: "github.com/acme/fork-api",
		version: "v1.2.0",
		files: map[string]string{
			"pb.yaml":            "module: github.com/acme/fork-api\n",
			"up/v1/shared.proto": "syntax = \"proto3\";\npackage up.v1;\nmessage Shared {}\n",
		},
	}
	baseRules := mockProxyModule{
		modPath: "github.com/acme/base-rules",
		version: "v0.3.0",
		files: map[string]string{
			"pb.yaml": "module: github.com/acme/base-rules\n",
			"base.rules.yaml": `celEnv: 1
functions:
  - name: isProto3
    params: [{name: s, type: string}]
    returns: bool
    cel: s == "proto3"
rules: []
`,
		},
	}
	topRules := mockProxyModule{
		modPath: "github.com/acme/top-rules",
		version: "v0.1.0",
		files: map[string]string{
			"pb.yaml": "module: github.com/acme/top-rules\n",
			"top.rules.yaml": `celEnv: 1
imports:
  - path: github.com/acme/base-rules
    version: v0.3.0
    alias: base
rules:
  - id: MUST_PROTO3
    kind: lint
    target: file
    severity: error
    cel: base.isProto3(syntax(file))
    message: must be proto3
`,
		},
	}
	_, clientOpts := startMockModuleProxy(t, forkMod, baseRules, topRules)
	cacheDir := t.TempDir()

	rootDir := t.TempDir()
	localVendor := filepath.Join(rootDir, "vendor", "localdep")
	appDir := filepath.Join(rootDir, "app")
	for _, d := range []string{filepath.Join(localVendor, "loc", "v1"), filepath.Join(appDir, "app", "v1")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(localVendor, "pb.yaml"), []byte("module: github.com/acme/localdep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localVendor, "loc", "v1", "loc.proto"), []byte("syntax = \"proto3\";\npackage loc.v1;\nmessage Loc {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "pb.work"), []byte(`use:
  - app
replace:
  github.com/acme/localdep: ./vendor/localdep
  github.com/acme/upstream-api: github.com/acme/fork-api@v1.2.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "pb.yaml"), []byte(`module: github.com/acme/app
deps:
  github.com/acme/localdep: v0.0.0-20260101000000-000000000000
  github.com/acme/upstream-api: v1.0.0
rulesets:
  top: github.com/acme/top-rules@v0.1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app", "v1", "app.proto"), []byte(`syntax = "proto3";
package app.v1;
import "loc/v1/loc.proto";
import "up/v1/shared.proto";
message App {
  loc.v1.Loc loc = 1;
  up.v1.Shared sh = 2;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	lf, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    rootDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("TidyProject: %v", err)
	}
	// `localdep` is directory-replaced -> NOT in `pb.lock.modules`; `upstream-api` is fork-replaced -> `fork-api@v1.2.0` IS in `pb.lock.modules`!
	if len(lf.Modules) != 1 || lf.Modules[0].Path != "github.com/acme/fork-api" || lf.Modules[0].Version != "v1.2.0" {
		t.Fatalf("unexpected pb.lock.modules: %+v", lf.Modules)
	}
	// Both `base-rules@v0.3.0` and `top-rules@v0.1.0` MUST be pinned in `pb.lock.rulesets`!
	if len(lf.Rulesets) != 2 ||
		lf.Rulesets[0].Path != "github.com/acme/base-rules" ||
		lf.Rulesets[1].Path != "github.com/acme/top-rules" {
		t.Fatalf("expected transitive ruleset pins [base-rules, top-rules], got %+v", lf.Rulesets)
	}

	// Also verify when ONE external module (`combined`) serves as BOTH a `.proto` dep AND a ruleset
	// importing `base-rules@v0.3.0` transitively: `moduleLoader` MUST scan its `*.rules.yaml` and pin `base-rules`!
	combinedMod := mockProxyModule{
		modPath: "github.com/acme/combined",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":              "module: github.com/acme/combined\n",
			"comb/v1/common.proto": "syntax = \"proto3\";\npackage comb.v1;\nmessage Common {}\n",
			"comb.rules.yaml": `celEnv: 1
imports:
  - path: github.com/acme/base-rules
    version: v0.3.0
    alias: base
rules:
  - id: CHECK_PROTO3
    kind: lint
    target: file
    severity: error
    cel: base.isProto3(syntax(file))
    message: must be proto3
`,
		},
	}
	_, combClientOpts := startMockModuleProxy(t, combinedMod, baseRules)
	combDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(combDir, "c", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(combDir, "pb.yaml"), []byte(`module: github.com/acme/c
deps:
  github.com/acme/combined: v1.0.0
rulesets:
  comb: github.com/acme/combined@v1.0.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(combDir, "c", "v1", "c.proto"), []byte("syntax = \"proto3\";\npackage c.v1;\nimport \"comb/v1/common.proto\";\nmessage C { comb.v1.Common x = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	combCacheDir := t.TempDir()
	combLF, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    combDir,
		CacheDir:      combCacheDir,
		ClientOptions: combClientOpts,
		Getenv:        func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("TidyProject(combined): %v", err)
	}
	if len(combLF.Modules) != 1 || len(combLF.Rulesets) != 2 || combLF.Rulesets[0].Path != "github.com/acme/base-rules" || combLF.Rulesets[1].Path != "github.com/acme/combined" {
		t.Fatalf("expected combined module in modules AND [base-rules, combined] in rulesets, got %+v", combLF)
	}
}

func TestTidyProjectRefusesSymlinkTargets(t *testing.T) {
	dir := t.TempDir()
	cacheDir := t.TempDir()
	outsideLock := filepath.Join(t.TempDir(), "outside.lock")
	if err := os.WriteFile(outsideLock, []byte("sentinel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte("module: github.com/acme/symtest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.proto"), []byte("syntax = \"proto3\";\npackage symtest.v1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "pb.lock")
	if err := os.Symlink(outsideLock, lockPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := TidyProject(context.Background(), TidyOptions{
		WorkingDir: dir,
		CacheDir:   cacheDir,
		Getenv:     func(string) string { return "" },
	})
	if !errors.Is(err, config.ErrSymlinkTarget) {
		t.Fatalf("expected ErrSymlinkTarget for symlinked pb.lock, got %v", err)
	}
	raw, rErr := os.ReadFile(outsideLock)
	if rErr != nil || string(raw) != "sentinel\n" {
		t.Fatalf("symlink target modified: %q (%v)", string(raw), rErr)
	}

	// `--locked` must also refuse a symlinked pb.lock rather than following it,
	// and `fetch.CheckLockedFile` directly must wrap `fetch.ErrLockedDrift`.
	_, err = TidyProject(context.Background(), TidyOptions{
		WorkingDir: dir,
		CacheDir:   cacheDir,
		Locked:     true,
		Getenv:     func(string) string { return "" },
	})
	if !errors.Is(err, config.ErrSymlinkTarget) {
		t.Fatalf("expected ErrSymlinkTarget symlink refusal under --locked TidyProject, got %v", err)
	}
	if cErr := fetch.CheckLockedFile(lockPath, &config.LockFile{Version: 1}); !errors.Is(cErr, fetch.ErrLockedDrift) || !strings.Contains(cErr.Error(), "symbolic link") {
		t.Fatalf("expected ErrLockedDrift symlink refusal from CheckLockedFile, got %v", cErr)
	}
}

func TestGetAndTidyNestedManifestBoundaries(t *testing.T) {
	ctx := context.Background()

	nestedProviderMod := mockProxyModule{
		modPath: "example.com/ext/nested",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":             "module: example.com/ext/nested\n",
			"nested/v1/sub.proto": "syntax = \"proto3\";\npackage nested.v1;\nmessage Sub {}\n",
		},
	}
	moneyMod := mockProxyModule{
		modPath: "example.com/ext/money",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":              "module: example.com/ext/money\n",
			"money/v1/money.proto": "syntax = \"proto3\";\npackage money.v1;\nmessage Money {}\n",
		},
	}
	_, clientOpts := startMockModuleProxy(t, nestedProviderMod, moneyMod)
	cacheDir := t.TempDir()

	// 1. Synthesized local-directory `replace` target (`vendor_mono` without root `pb.yaml`) containing:
	//    - `top/v1/top.proto` (owned by `example.com/ext/mono`)
	//    - `nested/pb.yaml` + `nested/v1/sub.proto` (separate nested submodule — MUST be skipped so
	//      `vendor_mono` does NOT claim `nested/v1/sub.proto`!)
	//    - `.git/nested/v1/sub.proto` and `@v/nested/v1/sub.proto` (MUST be skipped!)
	rootDir := t.TempDir()
	vendorMono := filepath.Join(rootDir, "vendor_mono")
	for _, d := range []string{
		filepath.Join(vendorMono, "top", "v1"),
		filepath.Join(vendorMono, "nested", "v1"),
		filepath.Join(vendorMono, ".git", "nested", "v1"),
		filepath.Join(vendorMono, "@v", "nested", "v1"),
		filepath.Join(rootDir, "app", "app", "v1"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vendorMono, "top", "v1", "top.proto"), []byte("syntax = \"proto3\";\npackage top.v1;\nmessage Top {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested submodule inside synthesized `vendor_mono` at relative path `nested/v1/sub.proto`:
	if err := os.WriteFile(filepath.Join(vendorMono, "nested", "pb.yaml"), []byte("module: example.com/ext/mono/nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vendorMono, "nested", "v1", "sub.proto"), []byte("syntax = \"proto3\";\npackage nested.v1;\nmessage Sub {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// `.git` and `@v` decoys inside `vendor_mono`:
	if err := os.WriteFile(filepath.Join(vendorMono, ".git", "decoy.proto"), []byte("syntax = \"proto3\";\npackage decoy;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vendorMono, "@v", "decoy.proto"), []byte("syntax = \"proto3\";\npackage decoy;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(rootDir, "pb.work"), []byte(`use:
  - app
replace:
  example.com/ext/mono: ./vendor_mono
`), 0o644); err != nil {
		t.Fatal(err)
	}
	appDir := filepath.Join(rootDir, "app")
	// `app` imports `nested/v1/sub.proto` (provided by `example.com/ext/nested@v1.0.0`, NOT `vendor_mono`,
	// because `vendor_mono/nested/` has its own `pb.yaml`!).
	if err := os.WriteFile(filepath.Join(appDir, "pb.yaml"), []byte(`module: github.com/acme/app
deps:
  example.com/ext/mono: v0.1.0
  example.com/ext/nested: v1.0.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app", "v1", "app.proto"), []byte(`syntax = "proto3";
package app.v1;
import "nested/v1/sub.proto";
import ".git/decoy.proto";
message Req {
  nested.v1.Sub s = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Because `.git/decoy.proto` and `@v/decoy.proto` inside `vendor_mono` MUST be skipped,
	// `TidyProject` must reject both `import ".git/decoy.proto"` and `import "@v/decoy.proto"` as unsatisfied!
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    appDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err == nil || !strings.Contains(err.Error(), "unsatisfied import \".git/decoy.proto\"") {
		t.Fatalf("expected .git/decoy.proto to be ignored and fail as unsatisfied import, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app", "v1", "app.proto"), []byte(`syntax = "proto3";
package app.v1;
import "@v/decoy.proto";
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    appDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err == nil || !strings.Contains(err.Error(), "unsatisfied import \"@v/decoy.proto\"") {
		t.Fatalf("expected @v/decoy.proto to be ignored and fail as unsatisfied import, got %v", err)
	}

	// Remove the decoy import so `app.proto` imports only `nested/v1/sub.proto`.
	if err := os.WriteFile(filepath.Join(appDir, "app", "v1", "app.proto"), []byte(`syntax = "proto3";
package app.v1;
import "nested/v1/sub.proto";
message Req {
  nested.v1.Sub s = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// `dep.Get` removing `example.com/ext/mono@none` while adding `example.com/ext/money@v1.0.0` MUST succeed:
	// `vendor_mono/nested/pb.yaml` bounds `vendor_mono`, so `example.com/ext/mono` neither claims `nested/v1/sub.proto`
	// as a duplicate provider nor blocks `@none` removal!
	if err := Get(ctx, Options{
		WorkingDir:    appDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}, []string{"example.com/ext/mono@none", "example.com/ext/money@v1.0.0"}); err != nil {
		t.Fatalf("dep.Get with nested submodule inside synthesized replace dir failed: %v", err)
	}
	rawAppM, err := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	parsedAppM, err := config.ParseManifest(rawAppM)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := parsedAppM.Deps["example.com/ext/mono"]; leaked {
		t.Fatalf("expected example.com/ext/mono@none to be removed, got deps=%v", parsedAppM.Deps)
	}
	if parsedAppM.Deps["example.com/ext/nested"] != "v1.0.0" || parsedAppM.Deps["example.com/ext/money"] != "v1.0.0" {
		t.Fatalf("unexpected deps after dep.Get: %v", parsedAppM.Deps)
	}

	// 2. Consumer manifest at workspace root `.` (`pb.yaml` without `module`) alongside nested `app/pb.yaml`
	//    AND a loose `rootDir/loose.proto` importing `"top/v1/top.proto"`:
	//    consumer manifests own zero `.proto` files (`REQ-cfg-manifest-schema`), so `dep.Get` inside `.`
	//    MUST drop `example.com/ext/mono@none` despite `loose.proto`!
	if err := os.WriteFile(filepath.Join(rootDir, "loose.proto"), []byte(`syntax = "proto3";
package loose.v1;
import "top/v1/top.proto";
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "pb.work"), []byte(`use:
  - .
  - app
replace:
  example.com/ext/mono: ./vendor_mono
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "pb.yaml"), []byte(`deps:
  example.com/ext/mono: v0.1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Get(ctx, Options{
		WorkingDir:    rootDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}, []string{"example.com/ext/mono@none", "example.com/ext/money@v1.0.0"}); err != nil {
		t.Fatalf("dep.Get on consumer root manifest with nested workspace member failed: %v", err)
	}
	rawRootM, err := os.ReadFile(filepath.Join(rootDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	parsedRootM, err := config.ParseManifest(rawRootM)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := parsedRootM.Deps["example.com/ext/mono"]; leaked {
		t.Fatalf("consumer manifest must own zero .proto files; mono@none should be removed, got %v", parsedRootM.Deps)
	}
	if parsedRootM.Deps["example.com/ext/money"] != "v1.0.0" {
		t.Fatalf("expected money@v1.0.0 in consumer manifest, got %v", parsedRootM.Deps)
	}

	// 3. Declared module (`pb.yaml` with `module` set) containing an illegal nested `pb.yaml` strictly below `<root>`
	//    MUST fail with `mod.ErrNestedManifest` in both `Get` and `TidyProject` (`REQ-mod-include-root`).
	badNestedDir := filepath.Join(appDir, "sub")
	if err := os.MkdirAll(badNestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badNestedDir, "pb.yaml"), []byte("module: github.com/acme/app/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Get(ctx, Options{
		WorkingDir:    appDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}, []string{"example.com/ext/money@v1.0.0"}); !errors.Is(err, mod.ErrNestedManifest) {
		t.Fatalf("expected ErrNestedManifest from dep.Get on nested pb.yaml inside declared module, got %v", err)
	}
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    appDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); !errors.Is(err, mod.ErrNestedManifest) {
		t.Fatalf("expected ErrNestedManifest from dep.TidyProject on nested pb.yaml inside declared module, got %v", err)
	}
}

func TestProviderMigrationDeadNoneLocalRulesParityAndExistingRulePins(t *testing.T) {
	ctx := context.Background()

	oldAPI := mockProxyModule{
		modPath: "example.com/old/api",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":             "module: example.com/old/api\n",
			"shared/v1/foo.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage Foo {}\n",
		},
	}
	newAPI := mockProxyModule{
		modPath: "example.com/new/api",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":             "module: example.com/new/api\n",
			"shared/v1/foo.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage Foo { int32 id = 1; }\n",
		},
	}
	usedRules := mockProxyModule{
		modPath: "example.com/rules/used",
		version: "v0.1.0",
		files: map[string]string{
			"pb.yaml": "module: example.com/rules/used\n",
			"used.rules.yaml": `celEnv: 1
rules:
  - id: ALWAYS_OK
    kind: lint
    target: file
    severity: error
    cel: "true"
    message: ok
`,
		},
	}
	extraRules := mockProxyModule{
		modPath: "example.com/rules/extra",
		version: "v0.2.0",
		files: map[string]string{
			"pb.yaml": "module: example.com/rules/extra\n",
			"extra.rules.yaml": `celEnv: 1
rules: []
`,
		},
	}
	unusedRules := mockProxyModule{
		modPath: "example.com/rules/unused",
		version: "v0.9.0",
		files: map[string]string{
			"pb.yaml": "module: example.com/rules/unused\n",
			"unused.rules.yaml": `celEnv: 1
rules: []
`,
		},
	}
	combinedRulesAndProto := mockProxyModule{
		modPath: "example.com/acme/combined",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":         "module: example.com/acme/combined\n",
			"comb/v1/c.proto": "syntax = \"proto3\";\npackage comb.v1;\nmessage C {}\n",
			"comb.rules.yaml": "celEnv: 1\nrules: []\n",
		},
	}
	sibRules := mockProxyModule{
		modPath: "example.com/rules/sib",
		version: "v0.3.0",
		files: map[string]string{
			"pb.yaml":        "module: example.com/rules/sib\n",
			"sib.rules.yaml": "celEnv: 1\nrules: []\n",
		},
	}
	badLocalImportRules := mockProxyModule{
		modPath: "example.com/rules/badlocal",
		version: "v0.1.0",
		files: map[string]string{
			"pb.yaml": "module: example.com/rules/badlocal\n",
			"bad.rules.yaml": `celEnv: 1
imports:
  - path: ./forbidden-local
    alias: fl
rules: []
`,
		},
	}
	_, clientOpts := startMockModuleProxy(t, oldAPI, newAPI, usedRules, extraRules, unusedRules, combinedRulesAndProto, sibRules, badLocalImportRules)
	cacheDir := t.TempDir()

	// 1. Provider migration `pb dep get example.com/old/api@none example.com/new/api@v1.0.0` AND
	//    removal of a 404 dead unimported dependency `example.com/dead/gone@none`!
	proj1 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj1, "app", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj1, "pb.yaml"), []byte(`module: github.com/acme/migrator
deps:
  example.com/dead/gone: v1.0.0
  example.com/old/api: v1.0.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj1, "app", "v1", "app.proto"), []byte(`syntax = "proto3";
package app.v1;
import "shared/v1/foo.proto";
message M { shared.v1.Foo f = 1; }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Get(ctx, Options{
		WorkingDir:    proj1,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}, []string{"example.com/dead/gone@none", "example.com/old/api@none", "example.com/new/api@v1.0.0"}); err != nil {
		t.Fatalf("provider migration + dead @none dep.Get failed: %v", err)
	}
	m1Raw, _ := os.ReadFile(filepath.Join(proj1, "pb.yaml"))
	m1, err := config.ParseManifest(m1Raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(m1.Deps) != 1 || m1.Deps["example.com/new/api"] != "v1.0.0" {
		t.Fatalf("expected sole dep example.com/new/api@v1.0.0 after migration, got %v", m1.Deps)
	}
	// Removing `example.com/new/api@none` WITHOUT a replacement provider MUST still fail with `*mod.DowngradeBlockedError`!
	var blockedErr *mod.DowngradeBlockedError
	if err := Get(ctx, Options{
		WorkingDir:    proj1,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}, []string{"example.com/new/api@none"}); !errors.As(err, &blockedErr) {
		t.Fatalf("expected DowngradeBlockedError removing sole provider, got %v", err)
	}

	// 2. Missing local `replace` target MUST fail closed; symlinked local `replace` target MUST resolve;
	//    rooted `./local-rules` (`root: cel`) + standalone `manifestDir/extra.rules.yaml` outside `root: proto`
	//    MUST match `check.Lint(..., Locked: true)` with zero lockfile drift!
	proj2 := t.TempDir()
	missingRep := filepath.Join(proj2, "pb.yaml")
	if err := os.WriteFile(missingRep, []byte(`module: github.com/acme/checkparity
deps:
  example.com/local/rep: v0.1.0
replace:
  example.com/local/rep: ./does-not-exist
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    proj2,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err == nil {
		t.Fatal("expected TidyProject to fail on non-existent local replace directory")
	}

	realRepBase := t.TempDir()
	realRepDir := filepath.Join(realRepBase, "real_rep")
	realSiblingRulesDir := filepath.Join(realRepBase, "sibling_rules")
	if err := os.MkdirAll(filepath.Join(realRepDir, "rep", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realSiblingRulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRepDir, "pb.yaml"), []byte("module: example.com/local/rep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRepDir, "rep", "v1", "rep.proto"), []byte("syntax = \"proto3\";\npackage rep.v1;\nmessage R {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRepDir, "rep.rules.yaml"), []byte(`celEnv: 1
imports:
  - path: ../sibling_rules
    alias: sib
rules: []
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realSiblingRulesDir, "sib.rules.yaml"), []byte(`celEnv: 1
imports:
  - path: example.com/rules/sib
    version: v0.3.0
    alias: ext_sib
rules: []
`), 0o644); err != nil {
		t.Fatal(err)
	}
	symRepDir := filepath.Join(proj2, "sym_rep")
	if err := os.Symlink(realRepDir, symRepDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Local ruleset directory with `pb.yaml` declaring `root: cel`, plus an outside `testdata/ignored.rules.yaml`
	// importing `example.com/rules/unused@v0.9.0` (which MUST NOT be pinned!).
	localRulesDir := filepath.Join(proj2, "local-rules")
	for _, d := range []string{
		filepath.Join(localRulesDir, "cel"),
		filepath.Join(localRulesDir, "testdata"),
		filepath.Join(proj2, "proto", "p", "v1"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(localRulesDir, "pb.yaml"), []byte("module: example.com/local/rules\nroot: cel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localRulesDir, "cel", "active.rules.yaml"), []byte(`celEnv: 1
imports:
  - path: example.com/rules/used
    version: v0.1.0
    alias: u
rules: []
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localRulesDir, "testdata", "ignored.rules.yaml"), []byte(`celEnv: 1
imports:
  - path: example.com/rules/unused
    version: v0.9.0
    alias: bad
rules: []
`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Standalone `*.rules.yaml` in `proj2` outside `root: proto` (for `pb test`) importing `example.com/rules/extra@v0.2.0`!
	if err := os.WriteFile(filepath.Join(proj2, "standalone.rules.yaml"), []byte(`celEnv: 1
imports:
  - path: example.com/rules/extra
    version: v0.2.0
    alias: ex
rules: []
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj2, "proto", "p", "v1", "p.proto"), []byte(`syntax = "proto3";
package p.v1;
import "rep/v1/rep.proto";
message P { rep.v1.R r = 1; }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj2, "pb.yaml"), []byte(`module: github.com/acme/checkparity
root: proto
deps:
  example.com/local/rep: v0.1.0
replace:
  example.com/local/rep: ./sym_rep
rulesets:
  comb: example.com/acme/combined@v1.0.0
  loc: ./local-rules
  lrep: example.com/local/rep@v0.1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}

	lf2, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    proj2,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("TidyProject(proj2) failed: %v", err)
	}
	// `pb.lock.rulesets` MUST contain `[acme/combined, rules/extra, rules/sib, rules/used]` and NOT `rules/unused`!
	var gotRulePaths []string
	for _, rp := range lf2.Rulesets {
		gotRulePaths = append(gotRulePaths, rp.Path)
	}
	wantRulePaths := []string{"example.com/acme/combined", "example.com/rules/extra", "example.com/rules/sib", "example.com/rules/used"}
	if !slices.Equal(gotRulePaths, wantRulePaths) {
		t.Fatalf("unexpected pb.lock.rulesets: got %v, want %v", gotRulePaths, wantRulePaths)
	}
	// Verify `check.Lint` with `Locked: true` agrees 100% with `TidyProject`!
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	world2, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    proj2,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("schema.LoadWorld(Locked: true): %v", err)
	}
	if _, err := check.Lint(ctx, check.LintOptions{
		World:         world2,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	}); err != nil {
		t.Fatalf("check.Lint(Locked: true) failed after TidyProject: %v", err)
	}

	// 3. Offline `PBPROXY=off` `dep.Get` of `example.com/acme/combined@v1.0.0` (already cached & pinned in `pb.lock.rulesets`!)
	//    MUST hit the verified cache via `existingRulePins` without failing with `ErrProxyOff`,
	//    and subdirectory consumer member `sdk/go` MUST use `"sdk/go"` as `ownerName` in `DowngradeBlockedError`!
	offSrcs, _ := fetch.ParseProxyList("off")
	if err := Get(ctx, Options{
		WorkingDir:    proj2,
		CacheDir:      cacheDir,
		ClientOptions: &fetch.ClientOptions{ProxySources: offSrcs},
		Getenv: func(k string) string {
			if k == "PBPROXY" {
				return "off"
			}
			return ""
		},
	}, []string{"example.com/acme/combined@v1.0.0"}); err != nil {
		t.Fatalf("offline dep.Get of module already pinned in pb.lock.rulesets failed: %v", err)
	}

	wsConsumer := t.TempDir()
	sdkGoDir := filepath.Join(wsConsumer, "sdk", "go")
	if err := os.MkdirAll(sdkGoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsConsumer, "pb.work"), []byte("use:\n  - sdk/go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdkGoDir, "pb.yaml"), []byte(`deps:
  example.com/new/api: v1.0.0
lint:
  inputs:
    - module: example.com/new/api
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var subBlocked *mod.DowngradeBlockedError
	if err := Get(ctx, Options{
		WorkingDir:    sdkGoDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}, []string{"example.com/new/api@none"}); !errors.As(err, &subBlocked) || len(subBlocked.Chain) == 0 || subBlocked.Chain[0] != "sdk/go" {
		t.Fatalf("expected DowngradeBlockedError with Chain[0]==\"sdk/go\", got err=%v (chain=%v)", err, subBlocked)
	}

	// 4. External cached ruleset importing a local filesystem path (`./forbidden-local`) MUST fail closed!
	projBadRS := t.TempDir()
	if err := os.WriteFile(filepath.Join(projBadRS, "pb.yaml"), []byte(`module: github.com/acme/badrs
rulesets:
  bad: example.com/rules/badlocal@v0.1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    projBadRS,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err == nil || !strings.Contains(err.Error(), "external ruleset cannot import local filesystem path") {
		t.Fatalf("expected TidyProject to reject local path import from external ruleset, got %v", err)
	}
}

func TestDiamondMVSGraphPinsAllVisitedNodesForLockedAndOfflineLoads(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)
	proxy := pbtest.NewProxyServer(t,
		pbtest.ModuleSpec{
			Path:    "example.com/diam/leaf",
			Version: "v1.0.0",
			Files: map[string]string{
				"leaf/v1/leaf.proto": "syntax = \"proto3\";\npackage leaf.v1;\nmessage Leaf { string id = 1; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/diam/leaf",
			Version: "v1.1.0",
			Files: map[string]string{
				"leaf/v1/leaf.proto": "syntax = \"proto3\";\npackage leaf.v1;\nmessage Leaf { string id = 1; int32 rev = 2; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/diam/left",
			Version: "v1.0.0",
			Deps:    map[string]string{"example.com/diam/leaf": "v1.0.0"},
			Files: map[string]string{
				"left/v1/left.proto": "syntax = \"proto3\";\npackage left.v1;\nimport \"leaf/v1/leaf.proto\";\nmessage Left { leaf.v1.Leaf l = 1; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/diam/right",
			Version: "v1.0.0",
			Deps:    map[string]string{"example.com/diam/leaf": "v1.1.0"},
			Files: map[string]string{
				"right/v1/right.proto": "syntax = \"proto3\";\npackage right.v1;\nimport \"leaf/v1/leaf.proto\";\nmessage Right { leaf.v1.Leaf r = 1; }\n",
			},
		},
	)
	clientOpts := proxy.ClientOptions(t)

	sb.WriteManifest(t, ".", &config.Manifest{
		Module: "github.com/acme/diamond_app",
		Root:   ".",
		Deps: map[string]string{
			"example.com/diam/left":  "v1.0.0",
			"example.com/diam/right": "v1.0.0",
		},
	})
	sb.WriteFiles(t, map[string]string{
		"app/v1/app.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"left/v1/left.proto\";\nimport \"right/v1/right.proto\";\nmessage App { left.v1.Left a = 1; right.v1.Right b = 2; }\n",
	})

	lf, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		CacheDir:      sb.CacheDir,
		ClientOptions: clientOpts,
		Getenv:        sb.Getenv,
	})
	if err != nil {
		t.Fatalf("TidyProject: %v", err)
	}

	// Both `leaf@v1.0.0` (consulted via `left@v1.0.0`) and `leaf@v1.1.0` (selected via `right@v1.0.0`)
	// MUST be pinned in `pb.lock.modules` so `--locked` and `OfflineOnly` MVS traversal succeed!
	gotPins := make([]string, 0, len(lf.Modules))
	for _, mp := range lf.Modules {
		gotPins = append(gotPins, mp.Path+"@"+mp.Version)
	}
	wantPins := []string{
		"example.com/diam/leaf@v1.0.0",
		"example.com/diam/leaf@v1.1.0",
		"example.com/diam/left@v1.0.0",
		"example.com/diam/right@v1.0.0",
	}
	if !slices.Equal(gotPins, wantPins) {
		t.Fatalf("pb.lock.modules = %v, want %v", gotPins, wantPins)
	}

	// `schema.LoadWorld(Locked: true)` MUST succeed and expose ONLY `leaf@v1.1.0` in `Sources`!
	lockedWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("LoadWorld(Locked: true) failed on diamond MVS graph: %v", err)
	}
	var leafSourceVers []string
	for _, s := range lockedWorld.Sources {
		if s.Module == "example.com/diam/leaf" {
			leafSourceVers = append(leafSourceVers, s.Version)
		}
	}
	if !slices.Equal(leafSourceVers, []string{"v1.1.0"}) {
		t.Fatalf("expected sole selected leaf@v1.1.0 in World.Sources, got %v", leafSourceVers)
	}
	if _, err := lockedWorld.Compile(ctx); err != nil {
		t.Fatalf("lockedWorld.Compile: %v", err)
	}

	// `schema.LoadWorld(OfflineOnly: true)` MUST succeed with zero `Unpinned` entries!
	offWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:  sb.WorkDir,
		Cache:       sb.Cache,
		OfflineOnly: true,
	})
	if err != nil || len(offWorld.Unpinned) != 0 {
		t.Fatalf("LoadWorld(OfflineOnly: true): err=%v unpinned=%v", err, offWorld.Unpinned)
	}
}

func TestTidyRejectsCaseCollidingAndReservedOwnedPaths(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml":   "module: example.com/acme/reserved\n",
		"CON.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Con {}\n",
	})
	_, err := TidyProject(ctx, TidyOptions{
		WorkingDir: sb.WorkDir,
		Cache:      sb.Cache,
		Getenv:     sb.Getenv,
	})
	if !errors.Is(err, mod.ErrArchivePath) {
		t.Fatalf("expected TidyProject to reject Windows-reserved CON.proto with mod.ErrArchivePath, got %v", err)
	}
}

func TestTidyNestedLocalRulesetWithDefaultRootAndRelativeImport(t *testing.T) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(t)

	extRuleSpec := pbtest.ModuleSpec{
		Path:    "example.com/rules/ext",
		Version: "v1.0.0",
		Files: map[string]string{
			"ext.rules.yaml": "celEnv: 1\nrules: []\n",
		},
	}
	proxy := pbtest.NewProxyServer(t, extRuleSpec)
	clientOpts := pbtest.NewProxyChain(t, true, proxy)

	// Default `root: .` with `rulesets: {r: ./rules}` where `rules/a.rules.yaml`
	// imports `./helper` (`rules/helper/h.rules.yaml`), which in turn imports `example.com/rules/ext@v1.0.0`.
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: example.com/acme/defaultroot
trust:
  posture: allow-unsigned
rulesets:
  r: ./rules
`,
		"acme/v1/item.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Item { int32 id = 1; }\n",
		"rules/helper/h.rules.yaml": `celEnv: 1
imports:
  - alias: ext
    path: example.com/rules/ext
    version: v1.0.0
functions:
  - name: okName
    params:
      - name: s
        type: string
    returns: bool
    cel: s != ""
rules: []
`,
		"rules/a.rules.yaml": `celEnv: 1
imports:
  - alias: h
    path: ./helper
rules:
  - id: NON_EMPTY_MSG
    kind: lint
    target: message
    severity: error
    cel: h.okName(message.name)
    message: bad
`,
	})

	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("TidyProject failed on nested local ruleset under root: .: %v", err)
	}

	rawLock, err := os.ReadFile(filepath.Join(sb.WorkDir, "pb.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lf, err := config.ParseLock(rawLock)
	if err != nil {
		t.Fatal(err)
	}
	if len(lf.Rulesets) != 1 || lf.Rulesets[0].Path != "example.com/rules/ext" || lf.Rulesets[0].Version != "v1.0.0" {
		t.Fatalf("expected pb.lock rulesets to pin example.com/rules/ext@v1.0.0, got %+v", lf.Rulesets)
	}

	if _, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Locked:        true,
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("check.Lint(Locked: true) failed on nested local ruleset under root: .: %v", err)
	}
}

func TestTidyUpgradesUnsignedPinsSatisfiesDescriptorSetAndPrunesDeadDeps(t *testing.T) {
	ctx := context.Background()

	// 1. Provenance upgrade (`none -> verified`) across Git `modules`, `rulesets`, and OCI `plugins`
	//    on `TidyProject` when `trust` posture is tightened to `require-provenance`.
	sshKey := provtest.NewSSHKey(t)
	pkixKey := provtest.NewPKIXKey(t)

	gitOrig := pbtest.NewGitOrigin(t, object.SHA1)
	gitOrig.SetRepoPath("acme/signedmod")
	modTree := gitOrig.Repo().BuildTree(t, []pbtest.RepoFile{
		{Path: "pb.yaml", Mode: object.ModeRegular, Data: []byte("module: example.com/acme/signedmod\n")},
		{Path: "ext/v1/meta.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage ext.v1;\nmessage Meta { string tag = 1; }\n")},
		{Path: "rules.rules.yaml", Mode: object.ModeRegular, Data: []byte("celEnv: 1\nrules: []\n")},
	})
	modCommit := gitOrig.PersistRawCommit(t, gittest.MustUnsignedCommitBytes(modTree.ID(), nil, pbtest.DefaultCommitTime, "release v1.0.0\n"))
	signedTagRaw := sshKey.SignedTag(t, gittest.MustUnsignedTagBytes(modCommit.ID(), "v1.0.0", pbtest.DefaultCommitTime, "v1.0.0\n"), provtest.SSHOptions{})
	modTag := gitOrig.PersistRawTag(t, signedTagRaw)
	peeled := modCommit.ID()
	gitOrig.SetBranch("main", modCommit.ID())
	gitOrig.Repo().SetRef("refs/tags/v1.0.0", modTag.ID(), &peeled)

	ociHandler := ocitest.NewReferrersHandler()
	ociRT := ocitest.NewHostBoundTransport("oci.pb.invalid", ociHandler)
	pluginRef := "oci.pb.invalid/acme/gen:v1.0.0"
	pluginTree := t.TempDir()
	pbtest.WriteFilesIn(t, pluginTree, map[string]string{"bin/gen": "#!/bin/sh\n"})
	pubPlug, err := gen.PushPlugin(ctx, gen.PushPluginOptions{
		Reference:  pluginRef,
		Entrypoint: []string{"/bin/gen"},
		Platforms:  map[string]string{runtime.GOOS + "/" + runtime.GOARCH: pluginTree},
		Transport:  ociRT,
		Getenv:     func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("PushPlugin: %v", err)
	}
	ocitest.AttachSimpleSigningTag(t, ociRT, "oci.pb.invalid/acme/gen", pubPlug.Digest, pkixKey.Envelope(t, pubPlug.Digest.String(), provtest.PKIXCarrierOptions{}))

	// Build a `.binpb` descriptor_set (`audit/v1/ext.proto`) that imports `ext/v1/meta.proto` from `example.com/acme/signedmod`!
	dsBuildDir := t.TempDir()
	pbtest.WriteFilesIn(t, dsBuildDir, map[string]string{
		"pb.yaml":           "module: example.com/acme/dsbuild\n",
		"ext/v1/meta.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage Meta { string tag = 1; }\n",
		"audit/v1/ext.proto": `edition = "2024";
package audit.v1;
import "google/protobuf/descriptor.proto";
import "ext/v1/meta.proto";
extend google.protobuf.MessageOptions {
  ext.v1.Meta meta = 53220;
}
`,
	})
	dsW, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: dsBuildDir})
	if err != nil {
		t.Fatal(err)
	}
	dsR, err := dsW.CompileEntries(ctx, []string{"audit/v1/ext.proto"})
	if err != nil {
		t.Fatal(err)
	}
	slimAuditBinpb, err := proto.Marshal(dsR.DescriptorSet(schema.DescriptorSetOptions{ExcludeImports: true, RetainOptions: true}))
	if err != nil {
		t.Fatal(err)
	}

	// Workspace:
	// - `apis/ledger` imports `audit/v1/ext.proto` (from `descriptors/audit_v1.binpb`, which in turn imports `ext/v1/meta.proto` from `example.com/acme/signedmod`).
	// - `apis/catalog` imports `acme/ledger/v1/ledger.proto` AND carries an unimported retired `example.com/retired/tax: v0.1.0` (404 on `gitOrig`!).
	wsSB := pbtest.NewSandbox(t)
	wsDir := wsSB.WorkDir
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work": `use:
  - apis/ledger
  - apis/catalog
trust:
  posture: allow-unsigned
`,
		"apis/ledger/pb.yaml": fmt.Sprintf(`module: example.com/acme/ledger
deps:
  example.com/acme/signedmod: v1.0.0
rulesets:
  r: example.com/acme/signedmod@v1.0.0
lint:
  inputs:
    - path: .
    - descriptor_set: descriptors/audit_v1.binpb
generate:
  plugins:
    - ref: %s
      out: gen
`, pluginRef),
		"apis/ledger/acme/ledger/v1/ledger.proto": `edition = "2024";
package acme.ledger.v1;
import option "audit/v1/ext.proto";
export message LedgerEntry {
  option (audit.v1.meta) = { tag: "fin" };
  string id = 1;
}
`,
		"apis/catalog/pb.yaml": `module: example.com/acme/catalog
deps:
  example.com/acme/ledger: v0.1.0
  example.com/retired/tax: v0.1.0
`,
		"apis/catalog/acme/catalog/v1/catalog.proto": `edition = "2024";
package acme.catalog.v1;
import "acme/ledger/v1/ledger.proto";
export message CatalogItem {
  acme.ledger.v1.LedgerEntry entry = 1;
}
`,
	})
	dsTarget := filepath.Join(wsDir, "apis", "ledger", "descriptors", "audit_v1.binpb")
	if err := os.MkdirAll(filepath.Dir(dsTarget), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dsTarget, slimAuditBinpb, 0o644); err != nil {
		t.Fatal(err)
	}

	directOpts := gitOrig.DirectClientOptions(t)

	// Initial `TidyProject` under `allow-unsigned` MUST:
	// - satisfy `audit/v1/ext.proto` via `descriptors/audit_v1.binpb`,
	// - retain `example.com/acme/signedmod` (needed by `audit_v1.binpb`),
	// - prune dead unimported `example.com/retired/tax` without failing on 404,
	// - pin `modules`, `rulesets`, and `plugins` with `provenance: none`!
	lfUnsigned, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    wsDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Getenv:        wsSB.Getenv,
	})
	if err != nil {
		t.Fatalf("initial TidyProject(allow-unsigned): %v", err)
	}
	if len(lfUnsigned.Modules) != 1 || lfUnsigned.Modules[0].Provenance.Type != config.ProvNone ||
		len(lfUnsigned.Rulesets) != 1 || lfUnsigned.Rulesets[0].Provenance.Type != config.ProvNone ||
		len(lfUnsigned.Plugins) != 1 || lfUnsigned.Plugins[0].Provenance.Type != config.ProvNone {
		t.Fatalf("expected all 3 pins to start with provenance: none, got %+v", lfUnsigned)
	}
	catYAML, _ := os.ReadFile(filepath.Join(wsDir, "apis", "catalog", "pb.yaml"))
	if strings.Contains(string(catYAML), "example.com/retired/tax") {
		t.Fatalf("expected dead unimported example.com/retired/tax to be pruned, got:\n%s", catYAML)
	}

	// Tighten `pb.work` `trust` to `require-provenance` with `sshKey` and `pkixKey`!
	strictWork := fmt.Sprintf(`use:
  - apis/ledger
  - apis/catalog
trust:
  posture: require-provenance
  modules:
    - prefix: example.com/acme
      posture: require-provenance
      keys:
        - %q
  plugins:
    - prefix: oci.pb.invalid/acme
      posture: require-provenance
      keys:
        - %q
`, sshKey.Public(), pkixKey.Public())
	if err := os.WriteFile(filepath.Join(wsDir, "pb.work"), []byte(strictWork), 0o644); err != nil {
		t.Fatal(err)
	}

	// `Locked: true` and `Verify` MUST both reject the unupgraded `provenance: none` lockfile!
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    wsDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Locked:        true,
		Getenv:        wsSB.Getenv,
	}); !errors.Is(err, fetch.ErrTrustPolicy) {
		t.Fatalf("expected TidyProject(Locked: true) to fail with ErrTrustPolicy on ProvNone lockfile, got %v", err)
	}
	if err := Verify(ctx, Options{
		WorkingDir:    wsDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Getenv:        wsSB.Getenv,
	}); !errors.Is(err, fetch.ErrTrustPolicy) {
		t.Fatalf("expected Verify to fail with ErrTrustPolicy before tidy upgrade, got %v", err)
	}

	// Unlocked `TidyProject` MUST upgrade all 3 pins (`modules`, `rulesets`, `plugins`) on the exact same digests!
	lfUpgraded, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    wsDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Getenv:        wsSB.Getenv,
	})
	if err != nil {
		t.Fatalf("TidyProject(upgrade ProvNone -> verified): %v", err)
	}
	if lfUpgraded.Modules[0].Digest != lfUnsigned.Modules[0].Digest || lfUpgraded.Modules[0].Provenance.Type != config.ProvGitPinnedKey ||
		lfUpgraded.Rulesets[0].Digest != lfUnsigned.Rulesets[0].Digest || lfUpgraded.Rulesets[0].Provenance.Type != config.ProvGitPinnedKey ||
		lfUpgraded.Plugins[0].Digest != lfUnsigned.Plugins[0].Digest || lfUpgraded.Plugins[0].Provenance.Type != config.ProvImagePinnedKey {
		t.Fatalf("unexpected upgraded lockfile: %+v", lfUpgraded)
	}

	// Verify `Get` in `apis/ledger` and `apis/catalog` preserves workspace sibling deps and
	// `descriptor_set` external dependencies rather than shadowing them via local `path` inputs!
	var downgradeErr *mod.DowngradeBlockedError
	if err := Get(ctx, Options{
		WorkingDir:    filepath.Join(wsDir, "apis", "ledger"),
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Getenv:        wsSB.Getenv,
	}, []string{"example.com/acme/signedmod@none"}); !errors.As(err, &downgradeErr) {
		t.Fatalf("expected Get(signedmod@none) in apis/ledger to fail with DowngradeBlockedError (used by audit_v1.binpb), got %v", err)
	}
	downgradeErr = nil
	if err := Get(ctx, Options{
		WorkingDir:    filepath.Join(wsDir, "apis", "catalog"),
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Getenv:        wsSB.Getenv,
	}, []string{"example.com/acme/ledger@none"}); !errors.As(err, &downgradeErr) {
		t.Fatalf("expected Get(ledger@none) in apis/catalog to fail with DowngradeBlockedError, got %v", err)
	}
	if err := Get(ctx, Options{
		WorkingDir:    filepath.Join(wsDir, "apis", "catalog"),
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Getenv:        wsSB.Getenv,
	}, []string{"example.com/acme/signedmod@v1.0.0"}); err != nil {
		t.Fatalf("Get(signedmod@v1.0.0) in apis/catalog failed: %v", err)
	}
	catAfterGet, _ := os.ReadFile(filepath.Join(wsDir, "apis", "catalog", "pb.yaml"))
	if !strings.Contains(string(catAfterGet), "example.com/acme/ledger: v0.1.0") {
		t.Fatalf("Get in apis/catalog dropped sibling dep example.com/acme/ledger:\n%s", catAfterGet)
	}

	// Offline `Verify` and `TidyProject(Locked: true)` now pass!
	ociRT.SetOffline(true)
	if err := Verify(ctx, Options{
		WorkingDir:    wsDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		OCITransport:  ociRT,
		Getenv:        wsSB.Getenv,
	}); err != nil {
		t.Fatalf("Verify after provenance upgrade failed: %v", err)
	}

	// 2. Standalone project with zero external imports and `PBPROXY=off` prunes unused `deps` completely offline!
	offlineSB := pbtest.NewSandbox(t)
	offlineSB.WriteFiles(t, map[string]string{
		"pb.yaml":          "module: example.com/acme/offline\ndeps:\n  example.com/retired/unused: v1.0.0\n",
		"acme/v1/ok.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Ok { string id = 1; }\n",
	})
	offSrcs, _ := fetch.ParseProxyList("off")
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    offlineSB.WorkDir,
		CacheDir:      offlineSB.CacheDir,
		Cache:         offlineSB.Cache,
		ClientOptions: &fetch.ClientOptions{ProxySources: offSrcs},
		Getenv:        offlineSB.Getenv,
	}); err != nil {
		t.Fatalf("TidyProject with zero external imports and proxy=off failed: %v", err)
	}
	offYAML, _ := os.ReadFile(filepath.Join(offlineSB.WorkDir, "pb.yaml"))
	if strings.Contains(string(offYAML), "example.com/retired/unused") {
		t.Fatalf("expected unused dep pruned offline, got:\n%s", offYAML)
	}
}

func TestLocalInputScopingGlobsAndBundledDescriptorSet(t *testing.T) {
	ctx := context.Background()
	_, directOpts := startMockModuleProxy(t, mockProxyModule{
		modPath: "example.com/acme/ext",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":           "module: example.com/acme/ext\n",
			"ext/v1/meta.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage Meta { string tag = 1; }\n",
		},
	})

	// Build a full `.binpb` (WITHOUT `--exclude-imports`) bundling `ext/v1/meta.proto` alongside `legacy/v1/audit.proto`.
	fullBuildDir := t.TempDir()
	pbtest.WriteFilesIn(t, fullBuildDir, map[string]string{
		"pb.yaml":             "module: example.com/acme/fullbuild\n",
		"ext/v1/meta.proto":   "syntax = \"proto3\";\npackage ext.v1;\nmessage Meta { string tag = 1; }\n",
		"legacy/v1/aud.proto": "syntax = \"proto3\";\npackage legacy.v1;\nimport \"ext/v1/meta.proto\";\nmessage Aud { ext.v1.Meta m = 1; }\n",
	})
	fbW, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: fullBuildDir})
	if err != nil {
		t.Fatal(err)
	}
	fbR, err := fbW.CompileEntries(ctx, []string{"legacy/v1/aud.proto"})
	if err != nil {
		t.Fatal(err)
	}
	fullBinpb, err := proto.Marshal(fbR.DescriptorSet(schema.DescriptorSetOptions{ExcludeImports: false}))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Module declaring `deps: { example.com/acme/ext: v1.0.0 }` + owned `.proto` importing `ext/v1/meta.proto`
	//    + `breaking.inputs` referencing `full.binpb` MUST retain `example.com/acme/ext` in `pb.yaml` & `pb.lock`,
	//    AND ignore unselected broken files excluded by `inputs[].files` globs!
	sb1 := pbtest.NewSandbox(t)
	sb1.WriteFiles(t, map[string]string{
		"pb.yaml": `module: example.com/acme/invoicing
root: proto
deps:
  example.com/acme/ext: v1.0.0
lint:
  inputs:
    - path: proto/acme/v1/invoice.proto
    - path: third_party
      files:
        - good/**
breaking:
  inputs:
    - descriptor_set: descriptors/full.binpb
`,
		"proto/acme/v1/invoice.proto":      "syntax = \"proto3\";\npackage acme.v1;\nimport \"ext/v1/meta.proto\";\nmessage Invoice { ext.v1.Meta m = 1; }\n",
		"third_party/good/v1/helper.proto": "syntax = \"proto3\";\npackage good.v1;\nmessage Helper { string id = 1; }\n",
		"third_party/scratch/broken.proto": "syntax = \"proto3\";\npackage scratch;\nimport \"nonexistent/v1/missing.proto\";\nmessage Bad {}\n",
	})
	if err := os.MkdirAll(filepath.Join(sb1.WorkDir, "descriptors"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sb1.WorkDir, "descriptors", "full.binpb"), fullBinpb, 0o644); err != nil {
		t.Fatal(err)
	}
	lf1, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    sb1.WorkDir,
		CacheDir:      sb1.CacheDir,
		Cache:         sb1.Cache,
		ClientOptions: directOpts,
		Getenv:        sb1.Getenv,
	})
	if err != nil {
		t.Fatalf("TidyProject(bundled .binpb + files glob + root:proto single-file path): %v", err)
	}
	invYAML, _ := os.ReadFile(filepath.Join(sb1.WorkDir, "pb.yaml"))
	if !strings.Contains(string(invYAML), "example.com/acme/ext: v1.0.0") || len(lf1.Modules) != 1 {
		t.Fatalf("expected example.com/acme/ext retained despite full.binpb bundling ext/v1/meta.proto, got pb.yaml:\n%s\nlock: %+v", invYAML, lf1.Modules)
	}

	// Single-file `path: proto/acme/v1/invoice.proto` under `root: proto` MUST NOT satisfy bogus `import "proto/acme/v1/invoice.proto";`!
	sb1.WriteFiles(t, map[string]string{
		"proto/acme/v1/bad_imp.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"proto/acme/v1/invoice.proto\";\nmessage BadImp {}\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    sb1.WorkDir,
		CacheDir:      sb1.CacheDir,
		Cache:         sb1.Cache,
		ClientOptions: directOpts,
		Getenv:        sb1.Getenv,
	}); err == nil || !strings.Contains(err.Error(), `unsatisfied import "proto/acme/v1/invoice.proto"`) {
		t.Fatalf("expected bogus non-root import path to fail TidyProject, got %v", err)
	}

	// 2. Workspace `path:` input isolation across sibling members (`services/a` `path:` MUST NOT shadow `services/b` `deps`)!
	wsSB := pbtest.NewSandbox(t)
	wsSB.WriteFiles(t, map[string]string{
		"pb.work": "use:\n  - services/a\n  - services/b\n",
		"services/a/pb.yaml": `lint:
  inputs:
    - path: local_protos
`,
		"services/a/local_protos/ext/v1/meta.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage Meta { string tag = 1; }\n",
		"services/b/pb.yaml": `module: example.com/acme/serviceb
deps:
  example.com/acme/ext: v1.0.0
`,
		"services/b/acme/b/v1/b.proto": "syntax = \"proto3\";\npackage acme.b.v1;\nimport \"ext/v1/meta.proto\";\nmessage B { ext.v1.Meta m = 1; }\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    wsSB.WorkDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		Getenv:        wsSB.Getenv,
	}); err != nil {
		t.Fatalf("TidyProject(workspace path isolation): %v", err)
	}
	svcBYAML, _ := os.ReadFile(filepath.Join(wsSB.WorkDir, "services", "b", "pb.yaml"))
	if !strings.Contains(string(svcBYAML), "example.com/acme/ext: v1.0.0") {
		t.Fatalf("sibling path: input leaked across workspace and pruned example.com/acme/ext:\n%s", svcBYAML)
	}

	// Verify `services/a`'s private `path:` input (`priv/v1/only_a.proto`) NEVER satisfies an
	// unprovided import in `services/b` OR in a sibling `.binpb` expanded during closure traversal!
	wsSB.WriteFiles(t, map[string]string{
		"services/a/local_protos/priv/v1/only_a.proto": "syntax = \"proto3\";\npackage priv.v1;\nmessage OnlyA {}\n",
		"services/b/acme/b/v1/b.proto":                 "syntax = \"proto3\";\npackage acme.b.v1;\nimport \"priv/v1/only_a.proto\";\nmessage B {}\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    wsSB.WorkDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: directOpts,
		Getenv:        wsSB.Getenv,
	}); err == nil || !strings.Contains(err.Error(), `unsatisfied import "priv/v1/only_a.proto"`) {
		t.Fatalf("expected services/b import of services/a private path file to fail closed, got %v", err)
	}

	// 3. Multiple missing dead `deps` alongside an unsatisfied import MUST attribute ALL dead `deps` in error output!
	multiDeadSB := pbtest.NewSandbox(t)
	multiDeadSB.WriteFiles(t, map[string]string{
		"pb.yaml": `module: example.com/acme/multidead
deps:
  a.example.com/retired: v0.1.0
  z.example.com/needed: v9.9.9
`,
		"acme/v1/use.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"needed/v1/foo.proto\";\nmessage Use {}\n",
	})
	_, multiErr := TidyProject(ctx, TidyOptions{
		WorkingDir:    multiDeadSB.WorkDir,
		CacheDir:      multiDeadSB.CacheDir,
		Cache:         multiDeadSB.Cache,
		ClientOptions: directOpts,
		Getenv:        multiDeadSB.Getenv,
	})
	if multiErr == nil || !strings.Contains(multiErr.Error(), "a.example.com/retired") || !strings.Contains(multiErr.Error(), "z.example.com/needed") {
		t.Fatalf("expected error to attribute both missing deps, got %v", multiErr)
	}
}

func TestUpdateDoesNotDowngradeNewerPseudoVersionOrPrerelease(t *testing.T) {
	ctx := t.Context()
	const (
		pseudoVer = "v1.0.1-0.20261206120000-abcdef012345"
		preVer    = "v0.3.0-rc.1"
	)
	proxy := pbtest.NewProxyServer(t,
		pbtest.ModuleSpec{
			Path:    "example.com/m/api",
			Version: "v1.0.0",
			Files: map[string]string{
				"api/v1/api.proto": "syntax = \"proto3\";\npackage api.v1;\nmessage Api { string id = 1; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/m/api",
			Version: pseudoVer,
			Files: map[string]string{
				"api/v1/api.proto": "syntax = \"proto3\";\npackage api.v1;\nmessage Api { string id = 1; string tag = 2; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/m/old",
			Version: "v1.0.0",
			Files: map[string]string{
				"old/v1/old.proto": "syntax = \"proto3\";\npackage old.v1;\nmessage Old { string id = 1; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/m/old",
			Version: "v1.2.0",
			Files: map[string]string{
				"old/v1/old.proto": "syntax = \"proto3\";\npackage old.v1;\nmessage Old { string id = 1; int32 rev = 2; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/r/rules",
			Version: "v0.2.0",
			Files: map[string]string{
				"lint.rules.yaml": "celEnv: 1\nrules:\n  - id: OK\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/r/rules",
			Version: preVer,
			Files: map[string]string{
				"lint.rules.yaml": "celEnv: 1\nrules:\n  - id: OK\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
			},
		},
	)
	clientOpts := pbtest.NewProxyChain(t, true, proxy)

	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: example.com/acme/app
deps:
  example.com/m/api: %s
  example.com/m/old: v1.0.0
rulesets:
  r: example.com/r/rules@%s
`, pseudoVer, preVer),
		"app/v1/app.proto": `syntax = "proto3";
package app.v1;
import "api/v1/api.proto";
import "old/v1/old.proto";
message App {
  api.v1.Api a = 1;
  old.v1.Old o = 2;
}
`,
	})
	opts := Options{
		WorkingDir:    sb.WorkDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Getenv:        sb.Getenv,
	}

	// 1. No-arg Update advances `old` (v1.0.0 -> v1.2.0) without downgrading newer pseudo-version `api` or prerelease `rules`.
	if err := Update(ctx, opts, nil); err != nil {
		t.Fatalf("Update(nil): %v", err)
	}
	m, _ := sb.ReadManifest(t, ".")
	if got := m.Deps["example.com/m/old"]; got != "v1.2.0" {
		t.Fatalf("old dep = %q, want v1.2.0", got)
	}
	if got := m.Deps["example.com/m/api"]; got != pseudoVer {
		t.Fatalf("api dep downgraded to %q, want %q", got, pseudoVer)
	}
	if got := m.Rulesets["r"].Version; got != preVer {
		t.Fatalf("rules version downgraded to %q, want %q", got, preVer)
	}

	// 2. Tagless targeted Update also refuses to downgrade newer pseudo-version or prerelease.
	if err := Update(ctx, opts, []string{"example.com/m/api", "example.com/r/rules"}); err != nil {
		t.Fatalf("Update(tagless targets): %v", err)
	}
	m, _ = sb.ReadManifest(t, ".")
	if got := m.Deps["example.com/m/api"]; got != pseudoVer {
		t.Fatalf("tagless Update downgraded api to %q, want %q", got, pseudoVer)
	}
	if got := m.Rulesets["r"].Version; got != preVer {
		t.Fatalf("tagless Update downgraded rules to %q, want %q", got, preVer)
	}

	// 3. Explicit `@version` targeted Update still allows pinning/re-resolving to the requested release.
	if err := Update(ctx, opts, []string{"example.com/m/api@v1.0.0", "example.com/r/rules@v0.2.0"}); err != nil {
		t.Fatalf("Update(explicit versions): %v", err)
	}
	m, _ = sb.ReadManifest(t, ".")
	if got := m.Deps["example.com/m/api"]; got != "v1.0.0" {
		t.Fatalf("explicit Update api = %q, want v1.0.0", got)
	}
	if got := m.Rulesets["r"].Version; got != "v0.2.0" {
		t.Fatalf("explicit Update rules = %q, want v0.2.0", got)
	}

	// 4. Targeted Update on an owned workspace module fails closed (does not query upstream).
	wsSB := pbtest.NewSandbox(t)
	wsSB.WriteFiles(t, map[string]string{
		"pb.work":               "use:\n  - rules\n  - app\n",
		"rules/pb.yaml":         "module: example.com/r/rules\n",
		"rules/lint.rules.yaml": "celEnv: 1\nrules:\n  - id: OK\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
		"app/pb.yaml": `module: example.com/ws/app
deps:
  example.com/r/rules: v0.1.0
rulesets:
  r: example.com/r/rules
`,
		"app/app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nmessage A {}\n",
	})
	wsOpts := Options{
		WorkingDir:    wsSB.WorkDir,
		CacheDir:      wsSB.CacheDir,
		Cache:         wsSB.Cache,
		ClientOptions: clientOpts,
		Getenv:        wsSB.Getenv,
	}
	if err := Update(ctx, wsOpts, []string{"example.com/r/rules"}); err == nil || !strings.Contains(err.Error(), "owned workspace module") {
		t.Fatalf("expected owned workspace module error on targeted Update, got %v", err)
	}
}

func TestDepGetTidyUpdatePreserveCommentsAndImportHint(t *testing.T) {
	ctx := context.Background()
	proxy := pbtest.NewProxyServer(t,
		pbtest.ModuleSpec{
			Path:    "example.com/m/a",
			Version: "v1.0.0",
			Files: map[string]string{
				"a/v1/a.proto": "syntax = \"proto3\";\npackage a.v1;\nmessage A {}\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/m/a",
			Version: "v1.1.0",
			Files: map[string]string{
				"a/v1/a.proto": "syntax = \"proto3\";\npackage a.v1;\nmessage A { string v = 1; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/m/unused",
			Version: "v1.0.0",
			Files: map[string]string{
				"u/v1/u.proto": "syntax = \"proto3\";\npackage u.v1;\nmessage U {}\n",
			},
		},
	)
	clientOpts := pbtest.NewProxyChain(t, true, proxy)

	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
# service manifest
module: example.com/acme/app
# keep lint comments
lint:
  exclude:
    # legacy exception
    - pb:RPC_REQUEST_STANDARD_NAME
`,
		"app/v1/app.proto": `syntax = "proto3";
package app.v1;
import "a/v1/a.proto";
message App { a.v1.A a = 1; }
`,
	})
	opts := Options{
		WorkingDir:    sb.WorkDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Getenv:        sb.Getenv,
	}

	assertComments := func(stage string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(sb.WorkDir, "pb.yaml"))
		if err != nil {
			t.Fatalf("%s: read pb.yaml: %v", stage, err)
		}
		for _, want := range []string{
			"# yaml-language-server: $schema=",
			"# service manifest",
			"# keep lint comments",
			"# legacy exception",
		} {
			if !strings.Contains(string(raw), want) {
				t.Fatalf("%s: lost comment %q in pb.yaml:\n%s", stage, want, raw)
			}
		}
	}

	// 1. `dep get` preserves comments and custom file mode while adding deps.
	manifestPath := filepath.Join(sb.WorkDir, "pb.yaml")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(manifestPath, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Get(ctx, opts, []string{"example.com/m/a@v1.0.0", "example.com/m/unused@v1.0.0"}); err != nil {
		t.Fatalf("Get: %v", err)
	}
	assertComments("after Get")
	if runtime.GOOS != "windows" {
		st, err := os.Stat(manifestPath)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("after Get: mode = %o (%v), want 0600", st.Mode().Perm(), err)
		}
	}

	// 2. Untargeted and targeted `dep update` preserve comments while advancing versions.
	if err := Update(ctx, opts, nil); err != nil {
		t.Fatalf("Update(nil): %v", err)
	}
	assertComments("after untargeted Update")
	m, _ := sb.ReadManifest(t, ".")
	if m.Deps["example.com/m/a"] != "v1.1.0" {
		t.Fatalf("untargeted Update did not advance example.com/m/a: got %q", m.Deps["example.com/m/a"])
	}
	if err := Update(ctx, opts, []string{"example.com/m/a@v1.0.0"}); err != nil {
		t.Fatalf("Update(targeted): %v", err)
	}
	assertComments("after targeted Update")
	if err := Update(ctx, opts, []string{"example.com/m/a"}); err != nil {
		t.Fatalf("Update(targeted latest): %v", err)
	}
	assertComments("after targeted Update latest")

	// 3. `dep tidy` preserves comments while pruning unused dep.
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    sb.WorkDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("TidyProject: %v", err)
	}
	assertComments("after Tidy")
	m, _ = sb.ReadManifest(t, ".")
	if _, hasUnused := m.Deps["example.com/m/unused"]; hasUnused {
		t.Fatalf("TidyProject did not prune unused dep: %+v", m.Deps)
	}

	// 4. `writeUpdatedManifestWithBackup` refuses symbolic link targets cleanly.
	if runtime.GOOS != "windows" {
		symDir := t.TempDir()
		realFile := filepath.Join(symDir, "real.yaml")
		linkFile := filepath.Join(symDir, "pb.yaml")
		if err := os.WriteFile(realFile, []byte("module: example.com/acme/sym\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realFile, linkFile); err != nil {
			t.Fatal(err)
		}
		if err := writeUpdatedManifestWithBackup(linkFile, &config.Manifest{Module: "example.com/acme/sym"}, nil); !errors.Is(err, config.ErrSymlinkTarget) {
			t.Fatalf("writeUpdatedManifestWithBackup(symlink) = %v, want ErrSymlinkTarget", err)
		}
	}

	// 5. `PruneUnreachableOverrides` honors `--locked` and preserves surviving comments when unlocked.
	sbOv := pbtest.NewSandbox(t)
	sbOv.WriteFiles(t, map[string]string{
		"pb.yaml": `# header
module: example.com/acme/ov
deps:
  example.com/m/a: v1.0.0
generate:
  plugins:
    - local: protoc-gen-go
      out: gen
  overrides:
    # dead override
    - files:
        - "**"
      module: example.com/m/unused
      option: go_package
      value: example.com/unused
    # keep override
    - files:
        - "**"
      except:
        # drop except
        - example.com/m/unused
        # keep except
        - example.com/m/a
      option: go_package
      value: example.com/ov
`,
		"app/v1/app.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"a/v1/a.proto\";\nmessage App { a.v1.A a = 1; }\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    sbOv.WorkDir,
		CacheDir:      sbOv.CacheDir,
		Cache:         sbOv.Cache,
		ClientOptions: clientOpts,
		Getenv:        sbOv.Getenv,
	}); err != nil {
		t.Fatalf("initial TidyProject(ov): %v", err)
	}
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:                sbOv.WorkDir,
		CacheDir:                  sbOv.CacheDir,
		Cache:                     sbOv.Cache,
		ClientOptions:             clientOpts,
		PruneUnreachableOverrides: true,
		Locked:                    true,
		Getenv:                    sbOv.Getenv,
	}); !errors.Is(err, fetch.ErrLockedDrift) {
		t.Fatalf("PruneUnreachableOverrides with Locked=true: got %v, want ErrLockedDrift", err)
	}
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:                sbOv.WorkDir,
		CacheDir:                  sbOv.CacheDir,
		Cache:                     sbOv.Cache,
		ClientOptions:             clientOpts,
		PruneUnreachableOverrides: true,
		Getenv:                    sbOv.Getenv,
	}); err != nil {
		t.Fatalf("PruneUnreachableOverrides: %v", err)
	}
	ovRaw, err := os.ReadFile(filepath.Join(sbOv.WorkDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# header", "# keep override", "# keep except", "- example.com/m/a"} {
		if !strings.Contains(string(ovRaw), want) {
			t.Fatalf("PruneUnreachableOverrides lost %q:\n%s", want, ovRaw)
		}
	}
	for _, forbid := range []string{"# dead override", "# drop except"} {
		if strings.Contains(string(ovRaw), forbid) {
			t.Fatalf("PruneUnreachableOverrides kept dropped %q:\n%s", forbid, ovRaw)
		}
	}

	// 6. Unsatisfied well-known import suggests `pb dep get <module>@latest` (both plain and alongside deadDepErrs).
	sbHint := pbtest.NewSandbox(t)
	sbHint.WriteFiles(t, map[string]string{
		"pb.yaml": "module: example.com/acme/hint\n",
		"h/v1/h.proto": `syntax = "proto3";
package h.v1;
import "google/type/money.proto";
message H { google.type.Money m = 1; }
`,
	})
	_, err = TidyProject(ctx, TidyOptions{
		WorkingDir:    sbHint.WorkDir,
		CacheDir:      sbHint.CacheDir,
		Cache:         sbHint.Cache,
		ClientOptions: clientOpts,
		Getenv:        sbHint.Getenv,
	})
	if err == nil || !strings.Contains(err.Error(), "try: pb dep get github.com/googleapis/googleapis@latest") {
		t.Fatalf("expected actionable googleapis hint on unsatisfied import, got %v", err)
	}
	sbDeadHint := pbtest.NewSandbox(t)
	sbDeadHint.WriteFiles(t, map[string]string{
		"pb.yaml": "module: example.com/acme/deadhint\ndeps:\n  example.com/m/nonexistent: v1.0.0\n",
		"h/v1/h.proto": `syntax = "proto3";
package h.v1;
import "google/type/money.proto";
message H { google.type.Money m = 1; }
`,
	})
	_, deadErr := TidyProject(ctx, TidyOptions{
		WorkingDir:    sbDeadHint.WorkDir,
		CacheDir:      sbDeadHint.CacheDir,
		Cache:         sbDeadHint.Cache,
		ClientOptions: clientOpts,
		Getenv:        sbDeadHint.Getenv,
	})
	if deadErr == nil ||
		!strings.Contains(deadErr.Error(), "example.com/m/nonexistent") ||
		!strings.Contains(deadErr.Error(), "try: pb dep get github.com/googleapis/googleapis@latest") {
		t.Fatalf("expected deadDepErrs attribution + googleapis hint, got %v", deadErr)
	}
	if !errors.Is(deadErr, fetch.ErrVersionNotFound) && !errors.Is(deadErr, fetch.ErrOriginNotFound) {
		t.Fatalf("expected deadDepErrs error to preserve wrapped fetch sentinel, got %v", deadErr)
	}

	// 7. `dep update` updates all aliases referencing the same external ruleset module while preserving comments.
	rsProxy := pbtest.NewProxyServer(t,
		pbtest.ModuleSpec{
			Path:    "example.com/r/shared",
			Version: "v1.0.0",
			Files: map[string]string{
				"r.rules.yaml": "celEnv: 1\nrules:\n  - id: OK\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/r/shared",
			Version: "v1.2.0",
			Files: map[string]string{
				"r.rules.yaml": "celEnv: 1\nrules:\n  - id: OK\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
			},
		},
	)
	rsSB := pbtest.NewSandbox(t)
	rsSB.WriteFiles(t, map[string]string{
		"pb.yaml": `# rulesets header
module: example.com/acme/multialias
rulesets:
  # first alias
  a: example.com/r/shared@v1.0.0 # inline a
  # second alias
  b: example.com/r/shared@v1.0.0 # inline b
  # local stays untouched
  loc: ./rules
`,
		"rules/loc.rules.yaml": "celEnv: 1\nrules:\n  - id: L\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
		"acme/v1/a.proto":      "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
	})
	if err := Update(ctx, Options{
		WorkingDir:    rsSB.WorkDir,
		CacheDir:      rsSB.CacheDir,
		Cache:         rsSB.Cache,
		ClientOptions: pbtest.NewProxyChain(t, true, rsProxy),
		Getenv:        rsSB.Getenv,
	}, []string{"example.com/r/shared"}); err != nil {
		t.Fatalf("Update(multi-alias ruleset): %v", err)
	}
	rsRaw, err := os.ReadFile(filepath.Join(rsSB.WorkDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# rulesets header",
		"# first alias",
		"a: example.com/r/shared@v1.2.0 # inline a",
		"# second alias",
		"b: example.com/r/shared@v1.2.0 # inline b",
		"# local stays untouched",
		"loc: ./rules",
	} {
		if !strings.Contains(string(rsRaw), want) {
			t.Fatalf("multi-alias ruleset Update missing %q:\n%s", want, rsRaw)
		}
	}
}

func TestCrossVersionAndCrossTagProvenanceRatchetEndToEnd(t *testing.T) {
	ctx := context.Background()
	sig := provtest.New(t)
	hostPlat := runtime.GOOS + "/" + runtime.GOARCH

	const (
		ghIssuer = "https://token.actions.githubusercontent.com"
		pbSAN    = "https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main"
	)

	// 1. Build Git origin hosting `github.com/acme/signed` (v0.9.0 unsigned, v1.0.0 signed, v1.1.0 signed, v1.2.0 unsigned)
	//    and `github.com/acme/wrapper` (v1.0.0 unsigned, depending on older unsigned `github.com/acme/signed@v0.9.0`).
	gitSigned := pbtest.NewGitOrigin(t, object.SHA1)
	gitSigned.SetRepoPath("acme/signed")
	addSignedVer := func(ver string, sign bool) {
		tree := gitSigned.Repo().BuildTree(t, []pbtest.RepoFile{
			{Path: "pb.yaml", Mode: object.ModeRegular, Data: []byte("module: github.com/acme/signed\n")},
			{Path: "signed/v1/s.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage signed.v1;\nmessage S { string v = 1; }\n")},
			{Path: "rules.rules.yaml", Mode: object.ModeRegular, Data: []byte("celEnv: 1\nrules:\n  - id: S_RULE\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n")},
		})
		c := gitSigned.PersistRawCommit(t, gittest.MustUnsignedCommitBytes(tree.ID(), nil, pbtest.DefaultCommitTime, "release "+ver+"\n"))
		peeled := c.ID()
		gitSigned.SetBranch("main", c.ID())
		if sign {
			san := fmt.Sprintf("https://github.com/acme/signed/.github/workflows/release.yml@refs/tags/%s", ver)
			leaf, leafKey := sig.Leaf(t, san, ghIssuer)
			tagRaw := sig.SignedTag(t, leaf, leafKey, gittest.MustUnsignedTagBytes(c.ID(), ver, pbtest.DefaultCommitTime, ver+"\n"), provtest.TagOptions{})
			tg := gitSigned.PersistRawTag(t, tagRaw)
			gitSigned.Repo().SetRef("refs/tags/"+ver, tg.ID(), &peeled)
		} else {
			gitSigned.Repo().SetRef("refs/tags/"+ver, c.ID(), nil)
		}
	}
	addSignedVer("v0.9.0", false)
	addSignedVer("v1.0.0", true)
	addSignedVer("v1.1.0", true)

	gitWrapper := pbtest.NewGitOrigin(t, object.SHA1)
	gitWrapper.SetRepoPath("acme/wrapper")
	wTree := gitWrapper.Repo().BuildTree(t, []pbtest.RepoFile{
		{Path: "pb.yaml", Mode: object.ModeRegular, Data: []byte("module: github.com/acme/wrapper\ndeps:\n  github.com/acme/signed: v0.9.0\n")},
		{Path: "wrap/v1/w.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage wrap.v1;\nimport \"signed/v1/s.proto\";\nmessage W { signed.v1.S s = 1; }\n")},
	})
	wCommit := gitWrapper.PersistRawCommit(t, gittest.MustUnsignedCommitBytes(wTree.ID(), nil, pbtest.DefaultCommitTime, "v1.0.0\n"))
	gitWrapper.SetBranch("main", wCommit.ID())
	gitWrapper.Repo().SetRef("refs/tags/v1.0.0", wCommit.ID(), nil)

	combinedOpts := pbtest.MultiGitDirectClientOptions(t, map[string]*pbtest.GitOrigin{
		"acme/signed":  gitSigned,
		"acme/wrapper": gitWrapper,
	})
	combinedOpts.TrustedRoot = sig.TrustedRoot()

	// 2. Build OCI registry hosting official `ghcr.io/greatliontech/pb-plugins/protocolbuffers/go`
	//    with signed `:v1.36.12` and unsigned `:v1.36.13`.
	ociHandler := ocitest.NewReferrersHandler()
	ociRT := ocitest.NewHostBoundTransport("ghcr.io", ociHandler)
	plugTree1 := t.TempDir()
	pbtest.WriteFilesIn(t, plugTree1, map[string]string{"bin/gen": "#!/bin/sh\necho v1\n"})
	plugRef1 := "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12"
	pubPlug1, err := gen.PushPlugin(ctx, gen.PushPluginOptions{
		Reference:  plugRef1,
		Entrypoint: []string{"/bin/gen"},
		Platforms:  map[string]string{hostPlat: plugTree1},
		Transport:  ociRT,
		Getenv:     func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("PushPlugin(v1.36.12): %v", err)
	}
	b1 := sig.Bundle(t, pubPlug1.Digest.String(), pbSAN, ghIssuer, provtest.BundleOptions{})
	ocitest.AttachBundleReferrer(t, ociRT, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", pubPlug1.Digest, 512, b1.JSON)

	plugTree2 := t.TempDir()
	pbtest.WriteFilesIn(t, plugTree2, map[string]string{"bin/gen": "#!/bin/sh\necho v2\n"})
	plugRef2 := "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.13"
	if _, err := gen.PushPlugin(ctx, gen.PushPluginOptions{
		Reference:  plugRef2,
		Entrypoint: []string{"/bin/gen"},
		Platforms:  map[string]string{hostPlat: plugTree2},
		Transport:  ociRT,
		Getenv:     func(string) string { return "" },
	}); err != nil {
		t.Fatalf("PushPlugin(v1.36.13): %v", err)
	}

	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: github.com/acme/consumer
deps:
  github.com/acme/signed: v1.0.0
rulesets:
  s: github.com/acme/signed@v1.0.0
generate:
  plugins:
    - ref: %s
      out: gen
`, plugRef1),
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"signed/v1/s.proto\";\nmessage A { signed.v1.S s = 1; }\n",
	})

	tidyOpts := func() TidyOptions {
		return TidyOptions{
			WorkingDir:    sb.WorkDir,
			CacheDir:      sb.CacheDir,
			Cache:         sb.Cache,
			ClientOptions: combinedOpts,
			TrustedRoot:   sig.TrustedRoot(),
			OCITransport:  ociRT,
			Getenv:        sb.Getenv,
		}
	}
	depOpts := func() Options {
		return Options{
			WorkingDir:    sb.WorkDir,
			CacheDir:      sb.CacheDir,
			Cache:         sb.Cache,
			ClientOptions: combinedOpts,
			TrustedRoot:   sig.TrustedRoot(),
			OCITransport:  ociRT,
			Getenv:        sb.Getenv,
		}
	}

	// 3. Initial TidyProject with ZERO `trust:` config opportunistically verifies & locks BOTH Git module/ruleset AND pb-plugins!
	lf, err := TidyProject(ctx, tidyOpts())
	if err != nil {
		t.Fatalf("initial TidyProject: %v", err)
	}
	if len(lf.Modules) != 1 || lf.Modules[0].Provenance.Type != config.ProvGitSignedTag {
		t.Fatalf("expected verified git-signed-tag module pin, got %+v", lf.Modules)
	}
	if len(lf.Rulesets) != 1 || lf.Rulesets[0].Provenance.Type != config.ProvGitSignedTag {
		t.Fatalf("expected verified git-signed-tag ruleset pin, got %+v", lf.Rulesets)
	}
	if len(lf.Plugins) != 1 || lf.Plugins[0].Provenance.Type != config.ProvImageSignature {
		t.Fatalf("expected verified image-signature pb-plugins pin, got %+v", lf.Plugins)
	}

	// Offline `pb dep verify` passes with zero `trust:` config!
	if err := Verify(ctx, depOpts()); err != nil {
		t.Fatalf("offline Verify after opportunistic lock: %v", err)
	}

	// 4. Adding `github.com/acme/wrapper@v1.0.0` (whose pb.yaml cites older unsigned `signed@v0.9.0`) MUST SUCCEED
	//    because MVS keeps verified `signed@v1.0.0` as the selected version!
	sb.WriteFiles(t, map[string]string{
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"signed/v1/s.proto\";\nimport \"wrap/v1/w.proto\";\nmessage A { signed.v1.S s = 1; wrap.v1.W w = 2; }\n",
	})
	if err := Get(ctx, depOpts(), []string{"github.com/acme/wrapper@v1.0.0"}); err != nil {
		t.Fatalf("Get(wrapper citing superseded unsigned v0.9.0) must succeed when MVS keeps verified v1.0.0: %v", err)
	}

	// 4b. Superseded MVS edge (`signed@v0.9.0` none) alongside selected verified `signed@v1.0.0` in `pb.lock.modules`
	//     MUST NOT excuse downgrading `signed` to `v0.9.0` via `Get`, `TidyProject`, `schema.LoadWorld`, or `check.LoadRulesets`!
	manifestAtV10WithWrap, _ := os.ReadFile(filepath.Join(sb.WorkDir, "pb.yaml"))
	lockAtV10WithWrap, _ := os.ReadFile(filepath.Join(sb.WorkDir, "pb.lock"))
	parsedV10WrapLock, err := config.ParseLock(lockAtV10WithWrap)
	if err != nil {
		t.Fatalf("ParseLock(lockAtV10WithWrap): %v", err)
	}
	var sawSupersededV09None, sawSelectedV10Verified bool
	for _, mp := range parsedV10WrapLock.Modules {
		if mp.Path == "github.com/acme/signed" && mp.Version == "v0.9.0" && mp.Provenance.Type == config.ProvNone {
			sawSupersededV09None = true
		}
		if mp.Path == "github.com/acme/signed" && mp.Version == "v1.0.0" && mp.Provenance.Type == config.ProvGitSignedTag {
			sawSelectedV10Verified = true
		}
	}
	if !sawSupersededV09None || !sawSelectedV10Verified {
		t.Fatalf("expected lockAtV10WithWrap.Modules to hold BOTH superseded signed@v0.9.0 (none) AND selected signed@v1.0.0 (git-signed-tag), got %+v", parsedV10WrapLock.Modules)
	}
	if err := Get(ctx, depOpts(), []string{"github.com/acme/signed@v0.9.0"}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("Get(downgrade to superseded unsigned MVS edge v0.9.0) = %v, want ErrNoDowngrade", err)
	}
	dropFloorYAML := strings.Replace(string(manifestAtV10WithWrap), "  github.com/acme/signed: v1.0.0\n", "", 1)
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), []byte(dropFloorYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := TidyProject(ctx, tidyOpts()); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("TidyProject(dropping v1.0.0 floor to superseded unsigned v0.9.0) = %v, want ErrNoDowngrade", err)
	}
	if _, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: combinedOpts,
		Getenv:        sb.Getenv,
	}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("schema.LoadWorld(dropping v1.0.0 floor to superseded unsigned v0.9.0) = %v, want ErrNoDowngrade", err)
	}
	// Restore v1.0.0 manifest + lock before checking ruleset cross-section leakage against superseded `v0.9.0`.
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), manifestAtV10WithWrap, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.lock"), lockAtV10WithWrap, 0o644); err != nil {
		t.Fatal(err)
	}
	wAtV10, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: combinedOpts,
		Getenv:        sb.Getenv,
	})
	if err != nil {
		t.Fatalf("schema.LoadWorld(v1.0.0 with wrapper): %v", err)
	}
	if _, _, err := check.LoadRulesets(ctx, check.RulesetLoadOptions{
		World:         wAtV10,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: combinedOpts,
		Getenv:        sb.Getenv,
	}, []config.RulesetImport{{Alias: "s", Path: "github.com/acme/signed", Version: "v0.9.0"}}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("check.LoadRulesets(unsigned v0.9.0 when Modules holds superseded v0.9.0 + verified v1.0.0) = %v, want ErrNoDowngrade", err)
	}

	// 5. Bumping `github.com/acme/signed` to signed `v1.1.0` (different @refs/tags/v1.1.0 SAN) via bulk `Update(nil)` MUST SUCCEED!
	if err := Update(ctx, depOpts(), nil); err != nil {
		t.Fatalf("bulk Update(v1.0.0 -> signed v1.1.0): %v", err)
	}
	mAfterV11, _ := sb.ReadManifest(t, ".")
	if mAfterV11.Deps["github.com/acme/signed"] != "v1.1.0" || mAfterV11.Rulesets["s"].Version != "v1.1.0" {
		t.Fatalf("expected v1.1.0 after signed update, got deps=%v rulesets=%v", mAfterV11.Deps, mAfterV11.Rulesets)
	}

	// 6. Publish UNSIGNED `v1.2.0` on `github.com/acme/signed`:
	//    - bulk `Update(nil)` MUST fail `ErrNoDowngrade` AND leave `pb.yaml` restored at `v1.1.0`!
	//    - `Get("github.com/acme/signed@v1.2.0")` MUST fail `ErrNoDowngrade` AND leave `pb.yaml` restored at `v1.1.0`!
	addSignedVer("v1.2.0", false)
	manifestBeforeV12, _ := os.ReadFile(filepath.Join(sb.WorkDir, "pb.yaml"))
	if err := Update(ctx, depOpts(), nil); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("bulk Update(v1.1.0 -> unsigned v1.2.0) = %v, want ErrNoDowngrade", err)
	}
	manifestAfterBulkFail, _ := os.ReadFile(filepath.Join(sb.WorkDir, "pb.yaml"))
	if string(manifestAfterBulkFail) != string(manifestBeforeV12) {
		t.Fatalf("bulk Update failed to roll back pb.yaml on ErrNoDowngrade:\nbefore:\n%s\nafter:\n%s", manifestBeforeV12, manifestAfterBulkFail)
	}
	if err := Get(ctx, depOpts(), []string{"github.com/acme/signed@v1.2.0"}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("Get(v1.1.0 -> unsigned v1.2.0) = %v, want ErrNoDowngrade", err)
	}
	manifestAfterGetFail, _ := os.ReadFile(filepath.Join(sb.WorkDir, "pb.yaml"))
	if string(manifestAfterGetFail) != string(manifestBeforeV12) {
		t.Fatalf("Get failed to roll back pb.yaml on ErrNoDowngrade:\nbefore:\n%s\nafter:\n%s", manifestBeforeV12, manifestAfterGetFail)
	}

	// 7. Manual `pb.yaml` bump to unsigned `v1.2.0` MUST fail `ErrNoDowngrade` across `TidyProject`, `schema.LoadWorld`, AND `check.LoadRulesets`!
	bumpedYAML := strings.ReplaceAll(string(manifestBeforeV12), "v1.1.0", "v1.2.0")
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), []byte(bumpedYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := TidyProject(ctx, tidyOpts()); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("TidyProject(manual bump to unsigned v1.2.0) = %v, want ErrNoDowngrade", err)
	}
	if _, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: combinedOpts,
		Getenv:        sb.Getenv,
	}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("schema.LoadWorld(manual bump to unsigned v1.2.0) = %v, want ErrNoDowngrade", err)
	}
	// Restore deps to v1.1.0 while keeping rulesets at unsigned v1.2.0 so `check.LoadRulesets` hits the ratchet directly!
	rulesetOnlyBump := strings.Replace(string(manifestBeforeV12), "s: github.com/acme/signed@v1.1.0", "s: github.com/acme/signed@v1.2.0", 1)
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), []byte(rulesetOnlyBump), 0o644); err != nil {
		t.Fatal(err)
	}
	wForCheck, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: combinedOpts,
		Getenv:        sb.Getenv,
	})
	if err != nil {
		t.Fatalf("schema.LoadWorld for check test: %v", err)
	}
	if _, _, err := check.LoadRulesets(ctx, check.RulesetLoadOptions{
		World:         wForCheck,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: combinedOpts,
		Getenv:        sb.Getenv,
	}, []config.RulesetImport{{Alias: "s", Path: "github.com/acme/signed", Version: "v1.2.0"}}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("check.LoadRulesets(unsigned ruleset v1.2.0 after verified v1.1.0) = %v, want ErrNoDowngrade", err)
	}

	// 7b. Cross-section modules -> rulesets drop: `pb.lock` holds verified `signed@v1.1.0` in `modules` ONLY
	//     (removed from `rulesets`), user drops `signed` from `deps` and adds unsigned `signed@v1.2.0` under `rulesets:`.
	//     `check.Lint(UpdateLock: true)` MUST fail with `ErrNoDowngrade` and leave `pb.lock` untouched!
	lockBeforeV12, err := os.ReadFile(filepath.Join(sb.WorkDir, "pb.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lockV11, err := config.ParseLock(lockBeforeV12)
	if err != nil {
		t.Fatal(err)
	}
	modsOnlyLockBytes, err := config.FormatLock(&config.LockFile{
		Version: 1,
		Modules: lockV11.Modules,
		Plugins: lockV11.Plugins,
	})
	if err != nil {
		t.Fatal(err)
	}
	crossSecDir := t.TempDir()
	pbtest.WriteFilesIn(t, crossSecDir, map[string]string{
		"pb.yaml":        "module: github.com/acme/consumer\nrulesets:\n  s: github.com/acme/signed@v1.2.0\n",
		"pb.lock":        string(modsOnlyLockBytes),
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nmessage A {}\n",
	})
	if _, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    crossSecDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: combinedOpts,
		UpdateLock:    true,
		Getenv:        sb.Getenv,
	}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("check.Lint(cross-section modules->rulesets unsigned v1.2.0 after verified modules v1.1.0) = %v, want ErrNoDowngrade", err)
	}
	lockAfterCrossSec, _ := os.ReadFile(filepath.Join(crossSecDir, "pb.lock"))
	if string(modsOnlyLockBytes) != string(lockAfterCrossSec) {
		t.Fatalf("check.Lint mutated pb.lock on cross-section downgrade refusal:\nbefore:\n%s\nafter:\n%s", modsOnlyLockBytes, lockAfterCrossSec)
	}

	// 7c. OfflineOnly (`pb lsp`) rejects a corrupted same-coordinate lockfile (`modules: verified`, `rulesets: none`)!
	var verifiedV11Pin config.ModulePin
	for _, mp := range lockV11.Modules {
		if mp.Path == "github.com/acme/signed" && mp.Version == "v1.1.0" {
			verifiedV11Pin = mp
			break
		}
	}
	unsignedV11Pin := verifiedV11Pin
	unsignedV11Pin.Provenance = config.ProvenanceRecord{Type: config.ProvNone}
	corruptOfflineLock := &config.LockFile{
		Version:  1,
		Modules:  []config.ModulePin{verifiedV11Pin},
		Rulesets: []config.ModulePin{unsignedV11Pin},
	}
	if _, _, err := check.LoadRulesets(ctx, check.RulesetLoadOptions{
		World:       &schema.World{Lock: corruptOfflineLock, PreExistingLock: corruptOfflineLock},
		Cache:       sb.Cache,
		TrustedRoot: sig.TrustedRoot(),
		OfflineOnly: true,
		Getenv:      sb.Getenv,
	}, []config.RulesetImport{{Alias: "s", Path: "github.com/acme/signed", Version: "v1.1.0"}}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("check.LoadRulesets(OfflineOnly, corrupted same-coord modules=verified/rulesets=none) = %v, want ErrNoDowngrade", err)
	}

	// 7d. `dep.Verify` / `Client.VerifyLock` MUST reject a corrupted same-coordinate lockfile (`modules: verified`, `rulesets: none`)!
	corruptVerifyDir := t.TempDir()
	corruptLockBytes, err := config.FormatLock(corruptOfflineLock)
	if err != nil {
		t.Fatal(err)
	}
	pbtest.WriteFilesIn(t, corruptVerifyDir, map[string]string{
		"pb.yaml": "module: github.com/acme/corrupt\n",
		"pb.lock": string(corruptLockBytes),
	})
	if err := Verify(ctx, Options{
		WorkingDir:    corruptVerifyDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: combinedOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        sb.Getenv,
	}); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("Verify(corrupted same-coord modules=verified/rulesets=none) = %v, want ErrNoDowngrade", err)
	}

	// 7e. Ruleset upgrade -> silent rollback via `check.Lint(UpdateLock: true)`:
	//     unsigned v0.9.0 -> upgrade to signed v1.0.0 (prunes stale v0.9.0!) -> rollback to unsigned v0.9.0 MUST fail `ErrNoDowngrade`!
	rsRollbackDir := t.TempDir()
	pbtest.WriteFilesIn(t, rsRollbackDir, map[string]string{
		"pb.yaml":        "module: github.com/acme/rsrb\nrulesets:\n  s: github.com/acme/signed@v0.9.0\n",
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nmessage A {}\n",
	})
	runLintIn := func(dir string) error {
		_, lErr := check.Lint(ctx, check.LintOptions{
			WorkingDir:    dir,
			Cache:         sb.Cache,
			TrustedRoot:   sig.TrustedRoot(),
			ClientOptions: combinedOpts,
			UpdateLock:    true,
			Getenv:        sb.Getenv,
		})
		return lErr
	}
	if err := runLintIn(rsRollbackDir); err != nil {
		t.Fatalf("rsRollbackDir initial unsigned v0.9.0 Lint: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rsRollbackDir, "pb.yaml"), []byte("module: github.com/acme/rsrb\nrulesets:\n  s: github.com/acme/signed@v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runLintIn(rsRollbackDir); err != nil {
		t.Fatalf("rsRollbackDir upgrade to signed v1.0.0 Lint: %v", err)
	}
	rsLockAfterUpgrade, _ := os.ReadFile(filepath.Join(rsRollbackDir, "pb.lock"))
	if strings.Contains(string(rsLockAfterUpgrade), "v0.9.0") {
		t.Fatalf("expected stale unsigned v0.9.0 ruleset pin to be pruned on upgrade, got:\n%s", rsLockAfterUpgrade)
	}
	if err := os.WriteFile(filepath.Join(rsRollbackDir, "pb.yaml"), []byte("module: github.com/acme/rsrb\nrulesets:\n  s: github.com/acme/signed@v0.9.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runLintIn(rsRollbackDir); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("rsRollbackDir rollback signed v1.0.0 -> unsigned v0.9.0 = %v, want ErrNoDowngrade", err)
	}

	// 7f. Fresh project with NO `pb.lock` on disk declaring signed `deps` v1.1.0 and unsigned `rulesets` v1.2.0:
	//     `check.Lint` MUST succeed (matching `TidyProject` when no pre-existing `pb.lock` exists)!
	freshNoLockDir := t.TempDir()
	pbtest.WriteFilesIn(t, freshNoLockDir, map[string]string{
		"pb.yaml":        "module: github.com/acme/fresh\ndeps:\n  github.com/acme/signed: v1.1.0\nrulesets:\n  s: github.com/acme/signed@v1.2.0\n",
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"signed/v1/s.proto\";\nmessage A { signed.v1.S s = 1; }\n",
	})
	if err := runLintIn(freshNoLockDir); err != nil {
		t.Fatalf("fresh project with no pb.lock on disk should succeed in check.Lint: %v", err)
	}

	// 7g. Multi-member workspace `check.Lint(UpdateLock: true)`:
	//     member `b` (using authorized unsigned v1.2.0) MUST NOT prune member `a`'s verified v1.0.0 anchor
	//     when `a` has been edited to unresolved unsigned v0.9.0!
	wsDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work":   "use:\n  - a\n  - b\n",
		"a/pb.yaml": "module: github.com/acme/ws_a\nrulesets:\n  s: github.com/acme/signed@v1.0.0\n",
		"a/a.proto": "syntax = \"proto3\";\npackage ws.a;\nmessage A {}\n",
		"b/pb.yaml": "module: github.com/acme/ws_b\nrulesets:\n  s: github.com/acme/signed@v1.2.0\n",
		"b/b.proto": "syntax = \"proto3\";\npackage ws.b;\nmessage B {}\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    wsDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: combinedOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        sb.Getenv,
		RefreshModules: map[string]bool{
			"github.com/acme/signed@v1.2.0": true,
		},
	}); err != nil {
		t.Fatalf("wsDir initial TidyProject: %v", err)
	}
	// Edit `a/pb.yaml` to unsigned `v0.9.0`, then lint `b` ONLY -> must NOT prune verified `v1.0.0`!
	if err := os.WriteFile(filepath.Join(wsDir, "a", "pb.yaml"), []byte("module: github.com/acme/ws_a\nrulesets:\n  s: github.com/acme/signed@v0.9.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runLintIn(filepath.Join(wsDir, "b")); err != nil {
		t.Fatalf("wsDir Lint(b): %v", err)
	}
	wsLockAfterB, _ := os.ReadFile(filepath.Join(wsDir, "pb.lock"))
	if !strings.Contains(string(wsLockAfterB), "version: v1.0.0") {
		t.Fatalf("Lint(b) pruned verified v1.0.0 anchor while member a had unresolved v0.9.0:\n%s", wsLockAfterB)
	}
	if err := runLintIn(filepath.Join(wsDir, "a")); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("wsDir Lint(a, unsigned v0.9.0 after Lint(b)) = %v, want ErrNoDowngrade", err)
	}

	// 7g-ii. Multi-member workspace transitive ruleset pin preservation:
	//        member `a` imports `github.com/acme/rsa@v1.0.0` (which transitively imports `github.com/acme/signed@v1.0.0`),
	//        member `b` imports `github.com/acme/signed@v1.1.0`. Running `check.Lint(UpdateLock: true)` across the
	//        workspace MUST preserve transitive `signed@v1.0.0` so subsequent `check.Lint(Locked: true)` passes!
	gitRsA := pbtest.NewGitOrigin(t, object.SHA1)
	gitRsA.SetRepoPath("acme/rsa")
	rsATree := gitRsA.Repo().BuildTree(t, []pbtest.RepoFile{
		{Path: "pb.yaml", Mode: object.ModeRegular, Data: []byte("module: github.com/acme/rsa\n")},
		{Path: "a.rules.yaml", Mode: object.ModeRegular, Data: []byte("celEnv: 1\nimports:\n  - path: github.com/acme/signed\n    version: v1.0.0\n    alias: s\nrules: []\n")},
	})
	rsACommit := gitRsA.PersistRawCommit(t, gittest.MustUnsignedCommitBytes(rsATree.ID(), nil, pbtest.DefaultCommitTime, "v1.0.0\n"))
	gitRsA.SetBranch("main", rsACommit.ID())
	gitRsA.Repo().SetRef("refs/tags/v1.0.0", rsACommit.ID(), nil)
	wsTransOpts := pbtest.MultiGitDirectClientOptions(t, map[string]*pbtest.GitOrigin{
		"acme/signed": gitSigned,
		"acme/rsa":    gitRsA,
	})
	wsTransOpts.TrustedRoot = sig.TrustedRoot()
	wsTransDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsTransDir, map[string]string{
		"pb.work":   "use:\n  - a\n  - b\n",
		"a/pb.yaml": "module: github.com/acme/wstrans_a\nrulesets:\n  ra: github.com/acme/rsa@v1.0.0\n",
		"a/a.proto": "syntax = \"proto3\";\npackage wstrans.a;\nmessage A {}\n",
		"b/pb.yaml": "module: github.com/acme/wstrans_b\nrulesets:\n  sb: github.com/acme/signed@v1.1.0\n",
		"b/b.proto": "syntax = \"proto3\";\npackage wstrans.b;\nmessage B {}\n",
	})
	if _, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    wsTransDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: wsTransOpts,
		UpdateLock:    true,
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("wsTransDir Lint(UpdateLock: true): %v", err)
	}
	if _, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    wsTransDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: wsTransOpts,
		Locked:        true,
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("wsTransDir Lint(Locked: true) after UpdateLock (transitive ruleset pin preservation): %v", err)
	}

	// Also verify `check.Lint` with `TrustedRoot == nil` (relying on `ClientOptions.TrustedRoot`) still
	// verifies cached keyless sibling rulesets during offline pruning AND prunes stale unsigned pins!
	wsLazyDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsLazyDir, map[string]string{
		"pb.work":   "use:\n  - a\n  - b\n",
		"a/pb.yaml": "module: github.com/acme/wslazy_a\nrulesets:\n  ra: github.com/acme/rsa@v1.0.0\n",
		"a/a.proto": "syntax = \"proto3\";\npackage wslazy.a;\nmessage A {}\n",
		"b/pb.yaml": "module: github.com/acme/wslazy_b\nrulesets:\n  sb: github.com/acme/signed@v0.9.0\n",
		"b/b.proto": "syntax = \"proto3\";\npackage wslazy.b;\nmessage B {}\n",
	})
	if _, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    wsLazyDir,
		Cache:         sb.Cache,
		ClientOptions: wsTransOpts, // TrustedRoot intentionally omitted on LintOptions!
		UpdateLock:    true,
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("wsLazyDir initial Lint: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsLazyDir, "b", "pb.yaml"), []byte("module: github.com/acme/wslazy_b\nrulesets:\n  sb: github.com/acme/signed@v1.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    wsLazyDir,
		Cache:         sb.Cache,
		ClientOptions: wsTransOpts, // TrustedRoot intentionally omitted on LintOptions!
		UpdateLock:    true,
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("wsLazyDir upgrade Lint(TrustedRoot==nil): %v", err)
	}
	wsLazyLock, _ := os.ReadFile(filepath.Join(wsLazyDir, "pb.lock"))
	if strings.Contains(string(wsLazyLock), "version: v0.9.0") || !strings.Contains(string(wsLazyLock), "version: v1.0.0") || !strings.Contains(string(wsLazyLock), "version: v1.1.0") {
		t.Fatalf("expected wsLazyDir pb.lock to prune v0.9.0 while keeping v1.0.0 and v1.1.0:\n%s", wsLazyLock)
	}

	// `--config` override (with `Module != ""`, with `Module == ""`, or with a preloaded non-override `World`
	// plus local `replace:`) MUST NOT mutate `pb.lock` (preserving both `modules:` and `rulesets:` anchors)!
	cfgOvDir := t.TempDir()
	pbtest.WriteFilesIn(t, cfgOvDir, map[string]string{
		"pb.yaml":               "module: github.com/acme/cfgov\ndeps:\n  github.com/acme/signed: v1.1.0\nrulesets:\n  s: github.com/acme/signed@v1.1.0\n",
		"app/v1/a.proto":        "syntax = \"proto3\";\npackage cfgov.v1;\nimport \"signed/v1/s.proto\";\nmessage A { signed.v1.S s = 1; }\n",
		"alt/v1/b.proto":        "syntax = \"proto3\";\npackage alt.v1;\nmessage B {}\n",
		"local_rs/r.rules.yaml": "celEnv: 1\nrules: []\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    cfgOvDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: wsTransOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("cfgOvDir initial TidyProject: %v", err)
	}
	cfgOvLockBefore, err := os.ReadFile(filepath.Join(cfgOvDir, "pb.lock"))
	if err != nil {
		t.Fatal(err)
	}
	preloadedCfgWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    cfgOvDir,
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: wsTransOpts,
		Getenv:        sb.Getenv,
	})
	if err != nil {
		t.Fatalf("cfgOvDir LoadWorld: %v", err)
	}
	for _, tc := range []struct {
		name    string
		world   *schema.World
		targets []string
		cfg     *config.Manifest
	}{
		{
			name: "module_set",
			cfg: &config.Manifest{
				Module: "github.com/acme/cfgov",
				Root:   "alt",
				Rulesets: map[string]config.RulesetTarget{
					"ra": {Path: "github.com/acme/rsa", Version: "v1.0.0"},
				},
			},
		},
		{
			name:    "module_empty",
			targets: []string{filepath.Join(cfgOvDir, "alt")},
			cfg: &config.Manifest{
				Rulesets: map[string]config.RulesetTarget{
					"ra": {Path: "github.com/acme/rsa", Version: "v1.0.0"},
				},
			},
		},
		{
			name:  "preloaded_world_with_replace_override",
			world: preloadedCfgWorld,
			cfg: &config.Manifest{
				Module: "github.com/acme/cfgov",
				Replace: map[string]config.ReplaceTarget{
					"github.com/acme/signed": {Dir: "./local_rs"},
				},
				Rulesets: map[string]config.RulesetTarget{
					"ra": {Path: "github.com/acme/rsa", Version: "v1.0.0"},
				},
			},
		},
	} {
		if _, err := check.Lint(ctx, check.LintOptions{
			World:          tc.world,
			WorkingDir:     cfgOvDir,
			Targets:        tc.targets,
			ConfigOverride: tc.cfg,
			ConfigDir:      cfgOvDir,
			Cache:          sb.Cache,
			TrustedRoot:    sig.TrustedRoot(),
			ClientOptions:  wsTransOpts,
			UpdateLock:     true,
			Getenv:         sb.Getenv,
		}); err != nil {
			t.Fatalf("cfgOvDir Lint(ConfigOverride %s): %v", tc.name, err)
		}
		gotLock, _ := os.ReadFile(filepath.Join(cfgOvDir, "pb.lock"))
		if string(gotLock) != string(cfgOvLockBefore) {
			t.Fatalf("ConfigOverride %s mutated pb.lock:\nbefore:\n%s\nafter:\n%s", tc.name, cfgOvLockBefore, gotLock)
		}
	}
	// Direct `check.LoadRulesets` with `ReplacementsOverride` + `UpdateLock: true` MUST ALSO leave `pb.lock` untouched!
	if _, _, err := check.LoadRulesets(ctx, check.RulesetLoadOptions{
		World: preloadedCfgWorld,
		ReplacementsOverride: map[string]mod.ResolvedReplace{
			"github.com/acme/signed": {RawDir: "./local_rs", AbsDir: filepath.Join(cfgOvDir, "local_rs")},
		},
		Cache:         sb.Cache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: wsTransOpts,
		UpdateLock:    true,
		Getenv:        sb.Getenv,
	}, []config.RulesetImport{{Alias: "ra", Path: "github.com/acme/rsa", Version: "v1.0.0"}}); err != nil {
		t.Fatalf("direct LoadRulesets(ReplacementsOverride, UpdateLock: true): %v", err)
	}
	if gotLock, _ := os.ReadFile(filepath.Join(cfgOvDir, "pb.lock")); string(gotLock) != string(cfgOvLockBefore) {
		t.Fatalf("direct LoadRulesets(ReplacementsOverride) mutated pb.lock:\nbefore:\n%s\nafter:\n%s", cfgOvLockBefore, gotLock)
	}

	// 7h. Cross-section same-coordinate re-tag protection in `check.LoadRulesets` and `schema.LoadWorld`:
	//     when `pb.lock` pins verified `signed@v1.0.0` in ONE section, fetching the SAME coordinate in the OTHER
	//     section against a re-tagged digest MUST fail closed (never bypassing ExistingPin)!
	retagOrigin := pbtest.NewGitOrigin(t, object.SHA1)
	retagOrigin.SetRepoPath("acme/signed")
	retagTree := retagOrigin.Repo().BuildTree(t, []pbtest.RepoFile{
		{Path: "pb.yaml", Mode: object.ModeRegular, Data: []byte("module: github.com/acme/signed\n")},
		{Path: "signed/v1/s.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage signed.v1;\nmessage S { string retagged = 1; }\n")},
		{Path: "rules.rules.yaml", Mode: object.ModeRegular, Data: []byte("celEnv: 1\nrules: []\n")},
	})
	retagCommit := retagOrigin.PersistRawCommit(t, gittest.MustUnsignedCommitBytes(retagTree.ID(), nil, pbtest.DefaultCommitTime, "retag v1.0.0\n"))
	retagPeeled := retagCommit.ID()
	retagOrigin.SetBranch("main", retagCommit.ID())
	retagLeaf, retagKey := sig.Leaf(t, "https://github.com/acme/signed/.github/workflows/release.yml@refs/tags/v1.0.0", ghIssuer)
	retagTagRaw := sig.SignedTag(t, retagLeaf, retagKey, gittest.MustUnsignedTagBytes(retagCommit.ID(), "v1.0.0", pbtest.DefaultCommitTime, "retag\n"), provtest.TagOptions{})
	retagTagObj := retagOrigin.PersistRawTag(t, retagTagRaw)
	retagOrigin.Repo().SetRef("refs/tags/v1.0.0", retagTagObj.ID(), &retagPeeled)
	retagOpts := pbtest.MultiGitDirectClientOptions(t, map[string]*pbtest.GitOrigin{
		"acme/signed": retagOrigin,
	})
	retagOpts.TrustedRoot = sig.TrustedRoot()
	retagCache := pbtest.NewSandbox(t).Cache
	var verifiedV10Pin config.ModulePin
	for _, mp := range parsedV10WrapLock.Modules {
		if mp.Path == "github.com/acme/signed" && mp.Version == "v1.0.0" {
			verifiedV10Pin = mp
			break
		}
	}
	// modules -> rulesets re-tag rejected by `check.Lint`:
	modToRuleDir := t.TempDir()
	mOnlyLock, _ := config.FormatLock(&config.LockFile{Version: 1, Modules: []config.ModulePin{verifiedV10Pin}})
	pbtest.WriteFilesIn(t, modToRuleDir, map[string]string{
		"pb.yaml":        "module: github.com/acme/m2r\nrulesets:\n  s: github.com/acme/signed@v1.0.0\n",
		"pb.lock":        string(mOnlyLock),
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nmessage A {}\n",
	})
	if _, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    modToRuleDir,
		Cache:         retagCache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: retagOpts,
		Getenv:        sb.Getenv,
	}); !errors.Is(err, mod.ErrDigestMismatch) && !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("check.Lint cross-section same-coord re-tag = %v, want ErrDigestMismatch or ErrNoDowngrade", err)
	}
	// rulesets -> modules re-tag rejected by `schema.LoadWorld`:
	ruleToModDir := t.TempDir()
	rOnlyLock, _ := config.FormatLock(&config.LockFile{Version: 1, Rulesets: []config.ModulePin{verifiedV10Pin}})
	pbtest.WriteFilesIn(t, ruleToModDir, map[string]string{
		"pb.yaml":        "module: github.com/acme/r2m\ndeps:\n  github.com/acme/signed: v1.0.0\n",
		"pb.lock":        string(rOnlyLock),
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"signed/v1/s.proto\";\nmessage A { signed.v1.S s = 1; }\n",
	})
	if _, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    ruleToModDir,
		Cache:         retagCache,
		TrustedRoot:   sig.TrustedRoot(),
		ClientOptions: retagOpts,
		Getenv:        sb.Getenv,
	}); !errors.Is(err, mod.ErrDigestMismatch) && !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("schema.LoadWorld cross-section same-coord re-tag = %v, want ErrDigestMismatch or ErrNoDowngrade", err)
	}

	// 7i. Non-direct `pb dep update <transitive>@v9.9.9` MUST fail when v9.9.9 is not selected,
	//     roll back `pb.yaml` and `pb.lock` byte-for-byte, AND MUST NOT unlock re-pinning of the
	//     actual verified transitive coordinate (`signed@v1.0.0` imported via `rsa@v1.0.0`)!
	transDir := t.TempDir()
	pbtest.WriteFilesIn(t, transDir, map[string]string{
		"pb.yaml":        "module: github.com/acme/trans\nrulesets:\n  ra: github.com/acme/rsa@v1.0.0\n",
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nmessage A {}\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    transDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: wsTransOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("transDir initial TidyProject: %v", err)
	}
	transYAMLBefore, _ := os.ReadFile(filepath.Join(transDir, "pb.yaml"))
	transLockBefore, _ := os.ReadFile(filepath.Join(transDir, "pb.lock"))
	if err := Update(ctx, Options{
		WorkingDir:    transDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: wsTransOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        sb.Getenv,
	}, []string{"github.com/acme/signed@v9.9.9"}); err == nil || !strings.Contains(err.Error(), "not selected") {
		t.Fatalf("Update(non-direct unselected signed@v9.9.9) = %v, want 'not selected' error", err)
	}
	if gotYAML, _ := os.ReadFile(filepath.Join(transDir, "pb.yaml")); string(gotYAML) != string(transYAMLBefore) {
		t.Fatalf("Update(unselected signed@v9.9.9) mutated pb.yaml:\nbefore:\n%s\nafter:\n%s", transYAMLBefore, gotYAML)
	}
	if gotLock, _ := os.ReadFile(filepath.Join(transDir, "pb.lock")); string(gotLock) != string(transLockBefore) {
		t.Fatalf("Update(unselected signed@v9.9.9) mutated pb.lock:\nbefore:\n%s\nafter:\n%s", transLockBefore, gotLock)
	}
	// Against a re-tagged upstream `signed@v1.0.0` on a cold cache, passing `signed@v9.9.9` MUST fail
	// digest/provenance verification on `signed@v1.0.0` (proving `v1.0.0` was NOT unlocked)!
	retagTransOpts := pbtest.MultiGitDirectClientOptions(t, map[string]*pbtest.GitOrigin{
		"acme/signed": retagOrigin,
		"acme/rsa":    gitRsA,
	})
	retagTransOpts.TrustedRoot = sig.TrustedRoot()
	coldTransSB := pbtest.NewSandbox(t)
	if err := Update(ctx, Options{
		WorkingDir:    transDir,
		CacheDir:      coldTransSB.CacheDir,
		Cache:         coldTransSB.Cache,
		ClientOptions: retagTransOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        coldTransSB.Getenv,
	}, []string{"github.com/acme/signed@v9.9.9"}); !errors.Is(err, mod.ErrDigestMismatch) && !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("Update(signed@v9.9.9 against re-tagged signed@v1.0.0) = %v, want ErrDigestMismatch or ErrNoDowngrade", err)
	}

	// 7j. Bare direct `pb dep update github.com/acme/signed` MUST scope refresh strictly to the updated
	//     direct version (`v1.1.0`) and NOT unlock re-pinning of an untargeted transitive version (`v1.0.0` via `rsa@v1.0.0`)!
	bareScopeDir := t.TempDir()
	pbtest.WriteFilesIn(t, bareScopeDir, map[string]string{
		"pb.yaml":        "module: github.com/acme/barescope\ndeps:\n  github.com/acme/signed: v1.0.0\nrulesets:\n  ra: github.com/acme/rsa@v1.0.0\n",
		"app/v1/a.proto": "syntax = \"proto3\";\npackage app.v1;\nimport \"signed/v1/s.proto\";\nmessage A { signed.v1.S s = 1; }\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    bareScopeDir,
		CacheDir:      sb.CacheDir,
		Cache:         sb.Cache,
		ClientOptions: wsTransOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        sb.Getenv,
	}); err != nil {
		t.Fatalf("bareScopeDir initial TidyProject: %v", err)
	}
	// Build a second origin hosting valid signed `v1.1.0` (highest release) alongside re-tagged `v1.0.0`!
	bareUpdOrigin := pbtest.NewGitOrigin(t, object.SHA1)
	bareUpdOrigin.SetRepoPath("acme/signed")
	addBareVer := func(ver, msg string) {
		tr := bareUpdOrigin.Repo().BuildTree(t, []pbtest.RepoFile{
			{Path: "pb.yaml", Mode: object.ModeRegular, Data: []byte("module: github.com/acme/signed\n")},
			{Path: "signed/v1/s.proto", Mode: object.ModeRegular, Data: []byte("syntax = \"proto3\";\npackage signed.v1;\nmessage S { string " + msg + " = 1; }\n")},
			{Path: "rules.rules.yaml", Mode: object.ModeRegular, Data: []byte("celEnv: 1\nrules: []\n")},
		})
		c := bareUpdOrigin.PersistRawCommit(t, gittest.MustUnsignedCommitBytes(tr.ID(), nil, pbtest.DefaultCommitTime, ver+"\n"))
		peeled := c.ID()
		bareUpdOrigin.SetBranch("main", c.ID())
		leaf, key := sig.Leaf(t, fmt.Sprintf("https://github.com/acme/signed/.github/workflows/release.yml@refs/tags/%s", ver), ghIssuer)
		tgRaw := sig.SignedTag(t, leaf, key, gittest.MustUnsignedTagBytes(c.ID(), ver, pbtest.DefaultCommitTime, ver+"\n"), provtest.TagOptions{})
		tgObj := bareUpdOrigin.PersistRawTag(t, tgRaw)
		bareUpdOrigin.Repo().SetRef("refs/tags/"+ver, tgObj.ID(), &peeled)
	}
	addBareVer("v1.0.0", "retagged_v10")
	addBareVer("v1.1.0", "fresh_v11")
	bareUpdOpts := pbtest.MultiGitDirectClientOptions(t, map[string]*pbtest.GitOrigin{
		"acme/signed": bareUpdOrigin,
		"acme/rsa":    gitRsA,
	})
	bareUpdOpts.TrustedRoot = sig.TrustedRoot()
	bareScopeYAMLBefore, _ := os.ReadFile(filepath.Join(bareScopeDir, "pb.yaml"))
	coldBareSB := pbtest.NewSandbox(t)
	if err := Update(ctx, Options{
		WorkingDir:    bareScopeDir,
		CacheDir:      coldBareSB.CacheDir,
		Cache:         coldBareSB.Cache,
		ClientOptions: bareUpdOpts,
		TrustedRoot:   sig.TrustedRoot(),
		Getenv:        coldBareSB.Getenv,
	}, []string{"github.com/acme/signed"}); !errors.Is(err, mod.ErrDigestMismatch) && !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("bare Update(github.com/acme/signed) unlocked untargeted re-tagged transitive v1.0.0: err=%v", err)
	}
	if gotYAML, _ := os.ReadFile(filepath.Join(bareScopeDir, "pb.yaml")); string(gotYAML) != string(bareScopeYAMLBefore) {
		t.Fatalf("bare Update failed to roll back pb.yaml after transitive v1.0.0 re-tag failure:\nbefore:\n%s\nafter:\n%s", bareScopeYAMLBefore, gotYAML)
	}

	// 8. Escape hatch 1 (explicit `trust.modules` `posture: allow-unsigned` prefix rule) AND
	//    Escape hatch 2 (explicit named `pb dep update <target>`): both succeed!
	optOutYAML := bumpedYAML + "trust:\n  modules:\n    - prefix: github.com/acme/signed\n      posture: allow-unsigned\n"
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), []byte(optOutYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	lockBackupV11, _ := os.ReadFile(filepath.Join(sb.WorkDir, "pb.lock"))
	if _, err := TidyProject(ctx, tidyOpts()); err != nil {
		t.Fatalf("TidyProject with explicit allow-unsigned module prefix rule: %v", err)
	}
	// Restore verified v1.1.0 lock + manifest (without opt-out) to verify named `pb dep update <target>` escape hatch!
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.lock"), lockBackupV11, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), manifestBeforeV12, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Update(ctx, depOpts(), []string{"github.com/acme/signed@v1.2.0"}); err != nil {
		t.Fatalf("explicit named Update(signed@v1.2.0): %v", err)
	}

	// 9. Cross-tag & same-tag OCI plugin ratchet via `TidyProject` / bulk `Update(nil)` / named `Update(ref)`:
	//    `pb.lock` currently pins verified `:v1.36.12`.
	//    a) First verify cross-tag bump to unsigned `:v1.36.13` fails `TidyProject` and bulk `Update(nil)`.
	curManifestBytes, _ := os.ReadFile(filepath.Join(sb.WorkDir, "pb.yaml"))
	bumpedPlugYAML := strings.Replace(string(curManifestBytes), plugRef1, plugRef2, 1)
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), []byte(bumpedPlugYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := TidyProject(ctx, tidyOpts()); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("TidyProject(unsigned pb-plugins v1.36.13 after verified v1.36.12) = %v, want ErrNoDowngrade", err)
	}
	if err := Update(ctx, depOpts(), nil); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("bulk Update(unsigned pb-plugins v1.36.13) = %v, want ErrNoDowngrade", err)
	}
	//    b) Same-tag re-tag of `:v1.36.12` to an unsigned image MUST fail bulk `Update(nil)`,
	//       while explicit named `Update(plugRef1)` succeeds under `allow-unsigned`!
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), curManifestBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	plugTreeRetag := t.TempDir()
	pbtest.WriteFilesIn(t, plugTreeRetag, map[string]string{"bin/gen": "#!/bin/sh\necho retagged\n"})
	if _, err := gen.PushPlugin(ctx, gen.PushPluginOptions{
		Reference:  plugRef1,
		Entrypoint: []string{"/bin/gen"},
		Platforms:  map[string]string{hostPlat: plugTreeRetag},
		Force:      true,
		Transport:  ociRT,
		Getenv:     func(string) string { return "" },
	}); err != nil {
		t.Fatalf("PushPlugin(retag %s): %v", plugRef1, err)
	}
	if err := Update(ctx, depOpts(), nil); !errors.Is(err, fetch.ErrNoDowngrade) {
		t.Fatalf("bulk Update(re-tagged unsigned %s) = %v, want ErrNoDowngrade", plugRef1, err)
	}
	if err := Update(ctx, depOpts(), []string{plugRef1}); err != nil {
		t.Fatalf("explicit named Update(re-tagged %s): %v", plugRef1, err)
	}
	//    c) Also verify named `Update(plugRef2)` succeeds on cross-tag bump from verified pin!
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.lock"), lockBackupV11, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sb.WorkDir, "pb.yaml"), []byte(strings.Replace(string(manifestBeforeV12), plugRef1, plugRef2, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Update(ctx, depOpts(), []string{plugRef2}); err != nil {
		t.Fatalf("explicit named Update(%s): %v", plugRef2, err)
	}
}

type countingRoundTripper struct {
	base    http.RoundTripper
	latests atomic.Int32
}

func (c *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/@latest") {
		c.latests.Add(1)
	}
	return c.base.RoundTrip(req)
}

func TestDepHardeningTidyInputsWorkspaceGetUpdateAndInitErrors(t *testing.T) {
	ctx := context.Background()

	// 1. InitManifest outside Git repo emits command-neutral ErrNoModulePath + `pb init` hint (never `--module`).
	nonGitDir := t.TempDir()
	_, err := InitManifest(ctx, nonGitDir, "", func(string) string { return "" })
	if !errors.Is(err, fetch.ErrNoModulePath) {
		t.Fatalf("InitManifest outside git = %v, want ErrNoModulePath", err)
	}
	if strings.Contains(err.Error(), "--module") || !strings.Contains(err.Error(), "pb init <module-path>") {
		t.Fatalf("InitManifest error text should cite `pb init <module-path>` and not `--module`: %v", err)
	}

	// 2. isPrunableDeadDepErr MUST NOT treat fetch.ErrAmbiguousLayout as a prunable dead dep.
	if isPrunableDeadDepErr(fmt.Errorf("wrap: %w", fetch.ErrAmbiguousLayout)) {
		t.Fatal("ErrAmbiguousLayout must never be classified as a prunable dead dep")
	}

	// 3. `pb dep tidy` MUST fail closed on missing, corrupt, or symlinked `descriptor_set` and missing explicit `path`
	//    instead of silently pruning required external dependencies.
	extMod := mockProxyModule{
		modPath: "example.com/acme/shared",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":             "module: example.com/acme/shared\n",
			"shared/v1/ref.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage Ref {}\n",
		},
	}
	extModV2 := mockProxyModule{
		modPath: "example.com/acme/shared",
		version: "v2.0.0",
		files: map[string]string{
			"pb.yaml":             "module: example.com/acme/shared\n",
			"shared/v1/ref.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage Ref { string id = 1; }\n",
		},
	}
	_, proxyOpts := startMockModuleProxy(t, extMod, extModV2)

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string)
		yaml  string
	}{
		{
			name: "missing_descriptor_set",
			yaml: "module: github.com/acme/dsapp\ndeps:\n  example.com/acme/shared: v1.0.0\nlint:\n  inputs:\n    - descriptor_set: missing.binpb\n",
		},
		{
			name: "corrupt_descriptor_set",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "bad.binpb"), []byte{0xff, 0xff, 0xff, 0x01}, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			yaml: "module: github.com/acme/dsapp\ndeps:\n  example.com/acme/shared: v1.0.0\nlint:\n  inputs:\n    - descriptor_set: bad.binpb\n",
		},
		{
			name: "missing_explicit_path",
			yaml: "module: github.com/acme/dsapp\ndeps:\n  example.com/acme/shared: v1.0.0\nlint:\n  inputs:\n    - path: does_not_exist.proto\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			mfPath := filepath.Join(dir, "pb.yaml")
			if err := os.WriteFile(mfPath, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := TidyProject(ctx, TidyOptions{
				WorkingDir:    dir,
				CacheDir:      t.TempDir(),
				ClientOptions: proxyOpts,
				Getenv:        func(string) string { return "" },
			})
			if err == nil {
				t.Fatalf("%s: expected TidyProject to fail closed, succeeded", tc.name)
			}
			gotRaw, _ := os.ReadFile(mfPath)
			if string(gotRaw) != tc.yaml {
				t.Fatalf("%s: TidyProject mutated pb.yaml on error:\n%s", tc.name, gotRaw)
			}
		})
	}
	if runtime.GOOS != "windows" {
		dir := t.TempDir()
		realDS := filepath.Join(dir, "real.binpb")
		if err := os.WriteFile(realDS, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realDS, filepath.Join(dir, "link.binpb")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte("module: github.com/acme/dslink\nlint:\n  inputs:\n    - descriptor_set: link.binpb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := TidyProject(ctx, TidyOptions{
			WorkingDir:    dir,
			CacheDir:      t.TempDir(),
			ClientOptions: proxyOpts,
			Getenv:        func(string) string { return "" },
		}); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("symlinked descriptor_set: got %v, want symbolic link error", err)
		}
	}

	// 3b. `DownloadOnly: true` (`pb dep download`) and `Update` MUST succeed even when a
	//     manifest declares an unbuilt/missing local `descriptor_set` input (only `TidyProject`
	//     with `DownloadOnly: false` reconciles local inputs and fails closed).
	dlDir := t.TempDir()
	pbtest.WriteFilesIn(t, dlDir, map[string]string{
		"pb.yaml": "module: github.com/acme/dlapp\ndeps:\n  example.com/acme/shared: v1.0.0\nbreaking:\n  inputs:\n    - descriptor_set: dist/not_built_yet.binpb\n",
	})
	dlCache := t.TempDir()
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    dlDir,
		CacheDir:      dlCache,
		ClientOptions: proxyOpts,
		DownloadOnly:  true,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("TidyProject(DownloadOnly: true) with missing descriptor_set failed: %v", err)
	}
	if err := Update(ctx, Options{
		WorkingDir:    dlDir,
		CacheDir:      dlCache,
		ClientOptions: proxyOpts,
		Getenv:        func(string) string { return "" },
	}, nil); err != nil {
		t.Fatalf("Update with missing descriptor_set failed: %v", err)
	}
	if _, err := TidyProject(ctx, TidyOptions{
		WorkingDir:    dlDir,
		CacheDir:      dlCache,
		ClientOptions: proxyOpts,
		DownloadOnly:  false,
		Getenv:        func(string) string { return "" },
	}); err == nil {
		t.Fatal("TidyProject(DownloadOnly: false) with missing descriptor_set must fail closed")
	}

	// 3c. `walkUnitDirectClosure` MUST NOT swallow real `ensureFallbackProviders` errors (`ErrProxyOff`)
	//     encountered on an `option_dependency` during `pb dep get M@none`. With only `OptionDependency`
	//     present (`isOptional == true`), swallowing the error would allow `Get` to strip `shared` and return nil.
	optErrDir := t.TempDir()
	fdsBytes, err := proto.Marshal(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:             proto.String("audit/v1/opt.proto"),
				OptionDependency: []string{"opt/v1/custom.proto"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(optErrDir, "audit.binpb"), fdsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	optErrManifest := "module: github.com/acme/opterr\ndeps:\n  example.com/acme/shared: v1.0.0\nlint:\n  inputs:\n    - descriptor_set: audit.binpb\n"
	if err := os.WriteFile(filepath.Join(optErrDir, "pb.yaml"), []byte(optErrManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	offlineOpts := &fetch.ClientOptions{ProxySources: []fetch.ProxySource{{Kind: fetch.ProxyOff}}}
	if err := Get(ctx, Options{
		WorkingDir:    optErrDir,
		CacheDir:      t.TempDir(),
		ClientOptions: offlineOpts,
		Getenv:        func(string) string { return "" },
	}, []string{"example.com/acme/shared@none"}); !errors.Is(err, fetch.ErrProxyOff) {
		t.Fatalf("Get(@none) with option_dependency + ProxyOff = %v, want ErrProxyOff", err)
	}
	if got := string(mustReadFile(t, filepath.Join(optErrDir, "pb.yaml"))); got != optErrManifest {
		t.Fatalf("Get(@none) mutated pb.yaml after ensureFallbackProviders ErrProxyOff:\n%s", got)
	}

	// 4. Workspace `pb dep get` hardening:
	//    - blocks partial downgrade & `@none` when sibling holds higher version (leaving pb.yaml untouched!)
	//    - rejects self-dependency, duplicate args, and trailing `@`
	//    - resolves local dir-replaced module offline without network, honoring workspace floor
	wsDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work":                     "use:\n  - a\n  - b\nreplace:\n  example.com/local/dep: ./thirdparty/localdep\n",
		"a/pb.yaml":                   "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v2.0.0\n",
		"a/a.proto":                   "syntax = \"proto3\";\npackage a.v1;\nimport \"shared/v1/ref.proto\";\nmessage A { shared.v1.Ref r = 1; }\n",
		"b/pb.yaml":                   "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v2.0.0\n",
		"b/b.proto":                   "syntax = \"proto3\";\npackage b.v1;\nimport \"shared/v1/ref.proto\";\nmessage B { shared.v1.Ref r = 1; }\n",
		"thirdparty/localdep/pb.yaml": "module: example.com/local/dep\n",
		"thirdparty/localdep/l.proto": "syntax = \"proto3\";\npackage l.v1;\nmessage L {}\n",
	})
	cacheDir := t.TempDir()
	aDir := filepath.Join(wsDir, "a")
	aBefore, err := os.ReadFile(filepath.Join(aDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	// Workspace downgrade blocked by sibling `b`.
	var blocked *mod.DowngradeBlockedError
	err = Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/acme/shared@v1.0.0"})
	if !errors.As(err, &blocked) || blocked.Actual.String() != "v2.0.0" || !slices.Contains(blocked.Chain, "github.com/acme/b") {
		t.Fatalf("workspace partial downgrade = %v, want DowngradeBlockedError citing github.com/acme/b", err)
	}
	aAfter, _ := os.ReadFile(filepath.Join(aDir, "pb.yaml"))
	if string(aAfter) != string(aBefore) {
		t.Fatalf("blocked workspace downgrade mutated a/pb.yaml:\n%s", aAfter)
	}

	// Self-dep, duplicate arg (including identical args that would otherwise succeed), and trailing `@` fail with specific errors.
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"github.com/acme/a@v1.0.0"}); !errors.Is(err, config.ErrInvalidSchema) || !strings.Contains(err.Error(), "cannot depend on itself") {
		t.Fatalf("Get(self-dep) = %v, want ErrInvalidSchema + self-dep message", err)
	}
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/acme/shared@v2.0.0", "example.com/acme/shared@v2.0.0"}); err == nil || !strings.Contains(err.Error(), "duplicate module argument") {
		t.Fatalf("Get(duplicate identical args) = %v, want duplicate module argument error", err)
	}
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/acme/shared@"}); !errors.Is(err, mod.ErrInvalidVersion) {
		t.Fatalf("Get(trailing @) = %v, want ErrInvalidVersion", err)
	}

	// Local dir-replaced module resolves offline without network (`v0.0.0` when absent, workspace floor when held by sibling),
	// while explicit branch query fails with dir-replace error (not ErrProxyOff).
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: offlineOpts, Getenv: func(string) string { return "" }}, []string{"example.com/local/dep@main"}); err == nil || errors.Is(err, fetch.ErrProxyOff) || !strings.Contains(err.Error(), "replaced by local directory") {
		t.Fatalf("Get(dir-replaced@main) = %v, want local-directory error (not ErrProxyOff)", err)
	}
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/local/dep"}); err != nil {
		t.Fatalf("Get(dir-replaced without @version) failed: %v", err)
	}
	parsedA, err := config.ParseManifest(mustReadFile(t, filepath.Join(aDir, "pb.yaml")))
	if err != nil || parsedA.Deps["example.com/local/dep"] != "v0.0.0" {
		t.Fatalf("expected example.com/local/dep: v0.0.0 in a/pb.yaml, got %v (err=%v)", parsedA.Deps, err)
	}
	// When sibling `b` holds `example.com/local/dep: v1.0.0`, unversioned `Get(a, ["example.com/local/dep"])`
	// adopts the workspace floor `v1.0.0` cleanly instead of failing on synthesized `v0.0.0`, while explicit
	// `example.com/local/dep@v0.0.0` still fails as a blocked downgrade.
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/pb.yaml": "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v2.0.0\n",
		"b/pb.yaml": "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v2.0.0\n  example.com/local/dep: v1.0.0\n",
	})
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/local/dep@v0.0.0"}); !errors.As(err, &blocked) {
		t.Fatalf("Get(explicit dir-replaced@v0.0.0 below sibling v1.0.0) = %v, want DowngradeBlockedError", err)
	}
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/local/dep"}); err != nil {
		t.Fatalf("Get(unversioned dir-replaced with sibling v1.0.0 floor) failed: %v", err)
	}
	parsedA, err = config.ParseManifest(mustReadFile(t, filepath.Join(aDir, "pb.yaml")))
	if err != nil || parsedA.Deps["example.com/local/dep"] != "v1.0.0" {
		t.Fatalf("expected example.com/local/dep: v1.0.0 adopting sibling floor, got %v (err=%v)", parsedA.Deps, err)
	}

	// 4b. Multi-arg unversioned dir-replace with external dep raising floor (`<dir-replace> <ext>@v1.0.0`),
	//     and combined dead-dep removal (`<dead>@none <dir-replace>`), both resolve post-request MVS floor cleanly!
	wrapperMod := mockProxyModule{
		modPath: "example.com/acme/wrapper",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":               "module: example.com/acme/wrapper\ndeps:\n  example.com/local/dep: v2.0.0\n",
			"wrapper/v1/wrap.proto": "syntax = \"proto3\";\npackage wrapper.v1;\nimport \"l.proto\";\nmessage W { l.v1.L l = 1; }\n",
		},
	}
	_, wrapProxyOpts := startMockModuleProxy(t, extMod, extModV2, wrapperMod)
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/pb.yaml": "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v2.0.0\n",
		"b/pb.yaml": "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v2.0.0\n",
	})
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: wrapProxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/local/dep", "example.com/acme/wrapper@v1.0.0"}); err != nil {
		t.Fatalf("multi-arg Get(dir-replaced + wrapper@v1.0.0) failed: %v", err)
	}
	parsedA, err = config.ParseManifest(mustReadFile(t, filepath.Join(aDir, "pb.yaml")))
	if err != nil || parsedA.Deps["example.com/local/dep"] != "v2.0.0" || parsedA.Deps["example.com/acme/wrapper"] != "v1.0.0" {
		t.Fatalf("multi-arg Get deps = %v (err=%v), want local/dep=v2.0.0 + wrapper=v1.0.0", parsedA.Deps, err)
	}
	// Dead dep removal alongside unversioned dir-replace preserves `wrapper` and adopts `local/dep@v2.0.0`.
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/pb.yaml": "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v2.0.0\n  example.com/acme/wrapper: v1.0.0\n  example.com/dead/gone: v1.0.0\n",
	})
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: wrapProxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/dead/gone@none", "example.com/local/dep"}); err != nil {
		t.Fatalf("Get(dead@none + dir-replaced) failed: %v", err)
	}
	parsedA, err = config.ParseManifest(mustReadFile(t, filepath.Join(aDir, "pb.yaml")))
	if err != nil || parsedA.Deps["example.com/local/dep"] != "v2.0.0" || parsedA.Deps["example.com/acme/wrapper"] != "v1.0.0" {
		t.Fatalf("Get(dead@none + dir-replaced) deps = %v (err=%v), want local/dep=v2.0.0 + wrapper=v1.0.0", parsedA.Deps, err)
	}
	if _, hasDead := parsedA.Deps["example.com/dead/gone"]; hasDead {
		t.Fatalf("dead dep not removed: %v", parsedA.Deps)
	}

	// Downgrading `shared` to v1.0.0 alongside unversioned `local/dep` MUST prune unused indirect floor
	// `wrapper2@v1.0.0` (which required `shared@v2.0.0` + `local/dep@v2.0.0`) BEFORE computing `local/dep`'s
	// floor, so `a/pb.yaml` records `local/dep: v0.0.0` (NOT phantom `v2.0.0`)!
	wrapperWithShared := mockProxyModule{
		modPath: "example.com/acme/wrapper2",
		version: "v1.0.0",
		files: map[string]string{
			"pb.yaml":                "module: example.com/acme/wrapper2\ndeps:\n  example.com/acme/shared: v2.0.0\n  example.com/local/dep: v2.0.0\n",
			"wrapper2/v1/wrap.proto": "syntax = \"proto3\";\npackage wrapper2.v1;\nimport \"l.proto\";\nmessage W2 { l.v1.L l = 1; }\n",
		},
	}
	_, wrap2ProxyOpts := startMockModuleProxy(t, extMod, extModV2, wrapperWithShared)
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/pb.yaml": "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v2.0.0\n  example.com/acme/wrapper2: v1.0.0\n",
		"b/pb.yaml": "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v1.0.0\n",
	})
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: wrap2ProxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/acme/shared@v1.0.0", "example.com/local/dep"}); err != nil {
		t.Fatalf("Get(downgrade shared@v1.0.0 + unversioned local/dep) failed: %v", err)
	}
	parsedA, err = config.ParseManifest(mustReadFile(t, filepath.Join(aDir, "pb.yaml")))
	if err != nil || parsedA.Deps["example.com/acme/shared"] != "v1.0.0" || parsedA.Deps["example.com/local/dep"] != "v0.0.0" {
		t.Fatalf("Get(downgrade + local/dep) deps = %v (err=%v), want shared=v1.0.0 + local/dep=v0.0.0", parsedA.Deps, err)
	}
	if _, hasW2 := parsedA.Deps["example.com/acme/wrapper2"]; hasW2 {
		t.Fatalf("expected unused wrapper2 pruned, got %v", parsedA.Deps)
	}

	// 4c. `pb dep get` in member `a/` succeeds when unrelated sibling `b/` declares unbuilt `path:` and `descriptor_set:`
	//     inputs — including when `a/` has an unsatisfied Editions `option_dependency` OR imports a file from a second
	//     VALID `descriptor_set` on sibling `b/` — while failing closed if `a/` has an unresolved required import!
	aOptDSBytes, err := proto.Marshal(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:             proto.String("a_opt/v1/opt.proto"),
				OptionDependency: []string{"unsatisfied/v1/opt.proto"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	bValidDSBytes, err := proto.Marshal(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name: proto.String("b_valid/v1/x.proto"),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aDir, "a_opt.binpb"), aOptDSBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "b", "b_valid.binpb"), bValidDSBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/pb.yaml": "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v2.0.0\nlint:\n  inputs:\n    - descriptor_set: a_opt.binpb\n",
		"b/pb.yaml": "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v2.0.0\nlint:\n  inputs:\n    - path: unbuilt_sibling.proto\n    - descriptor_set: dist/unbuilt_sibling.binpb\n    - descriptor_set: b_valid.binpb\n",
	})
	origAProto := mustReadFile(t, filepath.Join(aDir, "a.proto"))
	// `a/` imports both `shared/v1/ref.proto` AND `b_valid/v1/x.proto` (from sibling `b`'s valid descriptor_set,
	// after sibling `b`'s preceding unbuilt `lint.inputs` descriptor_set AND `a`'s unsatisfied `OptionDependency`)!
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/a.proto": "syntax = \"proto3\";\npackage a.v1;\nimport \"shared/v1/ref.proto\";\nimport \"b_valid/v1/x.proto\";\nmessage A { shared.v1.Ref r = 1; }\n",
	})
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/local/dep@v1.0.0"}); err != nil {
		t.Fatalf("Get(a/) should succeed with unsatisfied optDep + sibling valid DS + sibling unbuilt DS/path, got: %v", err)
	}
	// Negative control: unresolved REQUIRED import in `a/` surfaces sibling `b/`'s deferred missing descriptor_set error.
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/a.proto": "syntax = \"proto3\";\npackage a.v1;\nimport \"shared/v1/ref.proto\";\nimport \"missing_from_b_ds/v1/x.proto\";\nmessage A { shared.v1.Ref r = 1; }\n",
	})
	if err := Get(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/local/dep@v1.0.0"}); err == nil || !strings.Contains(err.Error(), "unbuilt_sibling.binpb") {
		t.Fatalf("Get(a/) with unresolved import + missing sibling descriptor_set = %v, want sibling descriptor_set error", err)
	}
	if err := os.WriteFile(filepath.Join(aDir, "a.proto"), origAProto, 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. `pb dep update` hardening:
	//    - memoizes `Latest` across workspace members (1 HTTP `/@latest` call for shared dep across a + b)
	//    - rejects plugin removed from manifest even if present in pb.lock
	//    - routes `:tag@sha256:...` to ValidateOCIPluginRef
	//    - rejects trailing `@`
	// First lower both members to v1.0.0 and write a lockfile with a stale removed plugin entry.
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"a/pb.yaml": "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v1.0.0\n",
		"b/pb.yaml": "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v1.0.0\n",
	})
	if _, err := TidyProject(ctx, TidyOptions{WorkingDir: wsDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}); err != nil {
		t.Fatalf("TidyProject(wsDir): %v", err)
	}
	lf, err := config.ParseLock(mustReadFile(t, filepath.Join(wsDir, "pb.lock")))
	if err != nil {
		t.Fatal(err)
	}
	lf.Plugins = append(lf.Plugins, config.PluginPin{
		Ref:        "ghcr.io/acme/removed:v1.0.0",
		Scheme:     "oci",
		Digest:     "sha256:" + strings.Repeat("d", 64),
		Provenance: config.ProvenanceRecord{Type: config.ProvNone},
	})
	lfBytes, err := config.FormatLock(lf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "pb.lock"), lfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Removed plugin in pb.lock MUST be rejected by targeted Update.
	if err := Update(ctx, Options{WorkingDir: wsDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"ghcr.io/acme/removed:v1.0.0"}); err == nil || !strings.Contains(err.Error(), "not a declared generate plugin") {
		t.Fatalf("Update(removed lock plugin) = %v, want undeclared plugin error", err)
	}
	// Sibling member's declared plugin MUST remain updatable when running `pb dep update <plugin>` from inside member `a/`.
	sibOCIHandler := ocitest.NewReferrersHandler()
	sibOCIRT := ocitest.NewHostBoundTransport("oci.pb.invalid", sibOCIHandler)
	sibPlugRef := "oci.pb.invalid/acme/sibgen:v1.0.0"
	sibPlugTree := t.TempDir()
	pbtest.WriteFilesIn(t, sibPlugTree, map[string]string{"bin/gen": "#!/bin/sh\n"})
	if _, err := gen.PushPlugin(ctx, gen.PushPluginOptions{
		Reference:  sibPlugRef,
		Entrypoint: []string{"/bin/gen"},
		Platforms:  map[string]string{runtime.GOOS + "/" + runtime.GOARCH: sibPlugTree},
		Transport:  sibOCIRT,
		Getenv:     func(string) string { return "" },
	}); err != nil {
		t.Fatalf("PushPlugin(sibPlugRef): %v", err)
	}
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"b/pb.yaml": "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v1.0.0\ngenerate:\n  plugins:\n    - ref: " + sibPlugRef + "\n      out: gen\n",
	})
	if err := Update(ctx, Options{WorkingDir: aDir, CacheDir: cacheDir, ClientOptions: proxyOpts, OCITransport: sibOCIRT, Getenv: func(string) string { return "" }}, []string{sibPlugRef}); err != nil {
		t.Fatalf("Update from member a/ for plugin declared in sibling b/ failed: %v", err)
	}
	// Restore b/pb.yaml without plugin before the bulk Update test below.
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"b/pb.yaml": "module: github.com/acme/b\ndeps:\n  example.com/acme/shared: v1.0.0\n",
	})
	// `:tag@sha256:...` routes to ValidateOCIPluginRef (mentioning `@digest`, not module path).
	if err := Update(ctx, Options{WorkingDir: wsDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"ghcr.io/acme/p:v1.0.0@sha256:" + strings.Repeat("a", 64)}); err == nil || !strings.Contains(err.Error(), "@digest") {
		t.Fatalf("Update(plugin:tag@sha256) = %v, want OCI @digest validation error", err)
	}
	// Trailing `@` fails closed.
	if err := Update(ctx, Options{WorkingDir: wsDir, CacheDir: cacheDir, ClientOptions: proxyOpts, Getenv: func(string) string { return "" }}, []string{"example.com/acme/shared@"}); !errors.Is(err, mod.ErrInvalidVersion) {
		t.Fatalf("Update(trailing @) = %v, want ErrInvalidVersion", err)
	}

	// Bulk Update memoizes Latest across workspace members `a` and `b`.
	counter := &countingRoundTripper{base: proxyOpts.HTTPClient.Transport}
	countedOpts := *proxyOpts
	countedOpts.HTTPClient = &http.Client{Transport: counter}
	if err := Update(ctx, Options{WorkingDir: wsDir, CacheDir: cacheDir, ClientOptions: &countedOpts, Getenv: func(string) string { return "" }}, nil); err != nil {
		t.Fatalf("bulk Update(wsDir): %v", err)
	}
	if got := counter.latests.Load(); got != 1 {
		t.Fatalf("bulk Update called /@latest %d times for 1 shared dep across 2 workspace members, want 1", got)
	}
	for _, mem := range []string{"a", "b"} {
		pm, err := config.ParseManifest(mustReadFile(t, filepath.Join(wsDir, mem, "pb.yaml")))
		if err != nil || pm.Deps["example.com/acme/shared"] != "v2.0.0" {
			t.Fatalf("%s/pb.yaml after bulk Update = %v (err=%v), want v2.0.0", mem, pm.Deps, err)
		}
	}
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
