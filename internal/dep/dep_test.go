package dep

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/schema"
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
lint:
  rulesets:
    - path: github.com/acme/top-rules
      version: v0.1.0
      alias: top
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
lint:
  rulesets:
    - path: github.com/acme/combined
      version: v1.0.0
      alias: comb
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
lint:
  rulesets:
    - path: ./local-rules
      alias: loc
    - path: example.com/local/rep
      version: v0.1.0
      alias: lrep
    - path: example.com/acme/combined
      version: v1.0.0
      alias: comb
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
lint:
  rulesets:
    - path: example.com/rules/badlocal
      version: v0.1.0
      alias: bad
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

	// Default `root: .` with `lint.rulesets: [{alias: r, path: ./rules}]` where `rules/a.rules.yaml`
	// imports `./helper` (`rules/helper/h.rules.yaml`), which in turn imports `example.com/rules/ext@v1.0.0`.
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: example.com/acme/defaultroot
trust:
  posture: allow-unsigned
lint:
  rulesets:
    - alias: r
      path: ./rules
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
