package dep

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Witnesses: REQ-mod-minimal-deps
func TestOutdatedModulesRulesetsAndPlugins(t *testing.T) {
	ctx := context.Background()

	_, clientOpts := startMockModuleProxy(t,
		mockProxyModule{
			modPath: "example.com/acme/alpha",
			version: "v1.0.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/alpha\n", "alpha/v1/a.proto": "syntax = \"proto3\";\npackage alpha.v1;\nmessage A {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/alpha",
			version: "v1.2.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/alpha\n", "alpha/v1/a.proto": "syntax = \"proto3\";\npackage alpha.v1;\nmessage A {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/beta",
			version: "v2.0.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/beta\n", "beta/v1/b.proto": "syntax = \"proto3\";\npackage beta.v1;\nmessage B {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/ahead",
			version: "v1.2.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/ahead\n", "ahead/v1/h.proto": "syntax = \"proto3\";\npackage ahead.v1;\nmessage H {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/rules-old",
			version: "v0.1.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/rules-old\n", "r.rules.yaml": "celEnv: 1\nrules: []\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/rules-old",
			version: "v0.2.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/rules-old\n", "r.rules.yaml": "celEnv: 1\nrules: []\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/rules-cur",
			version: "v0.3.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/rules-cur\n", "r.rules.yaml": "celEnv: 1\nrules: []\n"},
		},
	)

	ociReg := pbtest.NewOCIRegistry(t,
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11",
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:latest",
		"ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0",
		"ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.2",
		"ghcr.io/greatliontech/pb-plugins/bufbuild/es:latest",
	)
	baseLister := fetch.NewOCITagLister(ociReg.RewriteTransport(), nil, func(string) string { return "" })
	listCalls := make(map[string]int)
	countingLister := func(ctx context.Context, repo string) ([]string, error) {
		listCalls[repo]++
		return baseLister(ctx, repo)
	}

	dir := t.TempDir()
	manifestSrc := `module: github.com/acme/app
deps:
  example.com/acme/alpha: v1.0.0
  example.com/acme/beta: v2.0.0
  example.com/acme/ahead: v1.3.0-rc.1
rulesets:
  old: example.com/acme/rules-old@v0.1.0
  cur: example.com/acme/rules-cur@v0.3.0
  local: ./rules
trust:
  allow_local: true
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
      out: gen/go
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
    - ref: ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.2-rc.1
      out: gen/go
    - ref: ghcr.io/greatliontech/pb-plugins/grpc/go:v2.0.0-rc.1
      out: gen/go2
    - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.16.0
      out: gen/ts
    - ref: ghcr.io/acme/floating/plugin:latest
      out: gen/floating
    - local: protoc-gen-local
      out: gen/local
  jobs:
    sdk:
      plugins:
        - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
          out: sdk/go
        - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
          out: sdk/go-cur
`
	pbtest.WriteFilesIn(t, dir, map[string]string{
		"pb.yaml":            manifestSrc,
		"rules/r.rules.yaml": "celEnv: 1\nrules: []\n",
		"acme/v1/a.proto":    "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
	})

	items, err := Outdated(ctx, Options{
		WorkingDir:    dir,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		OCITagLister:  countingLister,
		Getenv:        func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("Outdated: %v", err)
	}

	want := []OutdatedItem{
		{Kind: OutdatedKindModule, Name: "example.com/acme/ahead", Current: "v1.3.0-rc.1", Latest: "v1.2.0", Outdated: false},
		{Kind: OutdatedKindModule, Name: "example.com/acme/alpha", Current: "v1.0.0", Latest: "v1.2.0", Outdated: true},
		{Kind: OutdatedKindModule, Name: "example.com/acme/beta", Current: "v2.0.0", Latest: "v2.0.0", Outdated: false},
		{Kind: OutdatedKindRuleset, Name: "example.com/acme/rules-cur", Current: "v0.3.0", Latest: "v0.3.0", Outdated: false},
		{Kind: OutdatedKindRuleset, Name: "example.com/acme/rules-old", Current: "v0.1.0", Latest: "v0.2.0", Outdated: true},
		{Kind: OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/bufbuild/es", Current: "v2.16.0", Latest: "", Outdated: false},
		{Kind: OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/connectrpc/go", Current: "v1.21.0", Latest: "v1.21.0", Outdated: false},
		{Kind: OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/grpc/go", Current: "v1.6.2-rc.1", Latest: "v1.6.2", Outdated: true},
		{Kind: OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/grpc/go", Current: "v2.0.0-rc.1", Latest: "v1.6.2", Outdated: false},
		{Kind: OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", Current: "v1.36.11", Latest: "v1.36.12", Outdated: true},
		{Kind: OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", Current: "v1.36.12", Latest: "v1.36.12", Outdated: false},
	}
	if !slices.Equal(items, want) {
		t.Fatalf("Outdated items mismatch:\ngot:  %+v\nwant: %+v", items, want)
	}

	// Verify per-repo tag listing deduplication and that non-version `:latest` repo was never queried.
	for _, repo := range []string{
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go",
		"ghcr.io/greatliontech/pb-plugins/connectrpc/go",
		"ghcr.io/greatliontech/pb-plugins/grpc/go",
		"ghcr.io/greatliontech/pb-plugins/bufbuild/es",
	} {
		if listCalls[repo] != 1 {
			t.Fatalf("expected exactly 1 tag-list call for %s, got %d", repo, listCalls[repo])
		}
	}
	if listCalls["ghcr.io/acme/floating/plugin"] != 0 {
		t.Fatalf("non-version tag repo should not be queried, got %d calls", listCalls["ghcr.io/acme/floating/plugin"])
	}

	// Strictly read-only: pb.yaml byte-identical and missing pb.lock must NOT be created.
	gotManifest, err := os.ReadFile(filepath.Join(dir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotManifest) != manifestSrc {
		t.Fatalf("Outdated mutated pb.yaml")
	}
	if _, err := os.Lstat(filepath.Join(dir, config.LockFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Outdated created pb.lock unexpectedly: err=%v", err)
	}
}

// Witnesses: REQ-mod-minimal-deps
func TestOutdatedWorkspaceScopingAndReplacements(t *testing.T) {
	ctx := context.Background()

	proxy, clientOpts := startMockModuleProxy(t,
		mockProxyModule{
			modPath: "example.com/acme/shared",
			version: "v1.2.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/shared\n", "shared/v1/s.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage S {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/shared",
			version: "v1.10.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/shared\n", "shared/v1/s.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage S {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/shared",
			version: "v1.12.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/shared\n", "shared/v1/s.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage S {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/onlyb",
			version: "v0.4.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/onlyb\n", "onlyb/v1/b.proto": "syntax = \"proto3\";\npackage onlyb.v1;\nmessage B {}\n"},
		},
		mockProxyModule{
			modPath: "example.com/acme/onlyb",
			version: "v0.5.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/onlyb\n", "onlyb/v1/b.proto": "syntax = \"proto3\";\npackage onlyb.v1;\nmessage B {}\n"},
		},
	)

	ociReg := pbtest.NewOCIRegistry(t, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12")

	wsDir := t.TempDir()
	workSrc := `use:
  - .
  - apis/a
  - apis/b
replace:
  example.com/acme/dir-replaced: ./localdep
  example.com/acme/fork-replaced: example.com/acme/fork@v1.0.0
  example.com/acme/rules-dir-replaced: ./localrules
  example.com/acme/rules-fork-replaced: example.com/acme/rules-fork@v0.5.0
`
	lockSrc := "version: 1\n"
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work":                 workSrc,
		"pb.lock":                 lockSrc,
		"pb.yaml":                 "generate:\n  inputs:\n    - module: github.com/acme/a\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11\n      out: gen/go\n",
		"localdep/pb.yaml":        "module: example.com/acme/dir-replaced\n",
		"localdep/l/v1/l.proto":   "syntax = \"proto3\";\npackage l.v1;\nmessage L {}\n",
		"localrules/pb.yaml":      "module: example.com/acme/rules-dir-replaced\n",
		"localrules/r.rules.yaml": "celEnv: 1\nrules: []\n",
		"apis/a/pb.yaml":          "module: github.com/acme/a\ndeps:\n  example.com/acme/shared: v1.10.0\n  example.com/acme/dir-replaced: v0.1.0\n  example.com/acme/fork-replaced: v0.1.0\nrulesets:\n  dirrep: example.com/acme/rules-dir-replaced\n  forkrep: example.com/acme/rules-fork-replaced@v0.1.0\n",
		"apis/a/a/v1/a.proto":     "syntax = \"proto3\";\npackage a.v1;\nmessage A {}\n",
		"apis/a/a.rules.yaml":     "celEnv: 1\nrules: []\n",
		"apis/b/pb.yaml":          "module: github.com/acme/b\ndeps:\n  github.com/acme/a: v0.0.0\n  example.com/acme/shared: v1.2.0\n  example.com/acme/onlyb: v0.4.0\nrulesets:\n  owned: github.com/acme/a\n",
		"apis/b/b/v1/b.proto":     "syntax = \"proto3\";\npackage b.v1;\nmessage B {}\n",
	})

	// Workspace root checks all members (including `.` consumer pb.yaml), skips owned siblings
	// and replaced modules/rulesets, deduplicates upstream queries, and sorts distinct versions
	// in SemVer order (v1.2.0 before v1.10.0, opposite of lexical order).
	proxy.ResetRequests()
	rootItems, err := Outdated(ctx, Options{
		WorkingDir:    wsDir,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		OCITransport:  ociReg.RewriteTransport(),
		Getenv:        func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("Outdated(workspace root): %v", err)
	}
	wantRoot := []OutdatedItem{
		{Kind: OutdatedKindModule, Name: "example.com/acme/onlyb", Current: "v0.4.0", Latest: "v0.5.0", Outdated: true},
		{Kind: OutdatedKindModule, Name: "example.com/acme/shared", Current: "v1.2.0", Latest: "v1.12.0", Outdated: true},
		{Kind: OutdatedKindModule, Name: "example.com/acme/shared", Current: "v1.10.0", Latest: "v1.12.0", Outdated: true},
		{Kind: OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", Current: "v1.36.11", Latest: "v1.36.12", Outdated: true},
	}
	if !slices.Equal(rootItems, wantRoot) {
		t.Fatalf("workspace root Outdated mismatch:\ngot:  %+v\nwant: %+v", rootItems, wantRoot)
	}

	// Verify latestModCache deduplicated upstream `@latest` calls for `example.com/acme/shared`.
	sharedReqs := 0
	for _, r := range proxy.Requests() {
		if strings.Contains(r, "example.com/acme/shared") {
			sharedReqs++
		}
	}
	if sharedReqs != 1 {
		t.Fatalf("expected exactly 1 proxy query for example.com/acme/shared across 2 members, got %d (%v)", sharedReqs, proxy.Requests())
	}

	// Verify pb.work and pre-existing pb.lock stayed byte-identical.
	if gotWork, err := os.ReadFile(filepath.Join(wsDir, "pb.work")); err != nil || string(gotWork) != workSrc {
		t.Fatalf("pb.work modified during Outdated")
	}
	if gotLock, err := os.ReadFile(filepath.Join(wsDir, "pb.lock")); err != nil || string(gotLock) != lockSrc {
		t.Fatalf("pre-existing pb.lock modified during Outdated")
	}

	// Member subdir `apis/a` checks ONLY `apis/a`, omitting `.`'s plugin and `apis/b`'s deps.
	aItems, err := Outdated(ctx, Options{
		WorkingDir:    filepath.Join(wsDir, "apis/a"),
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("Outdated(apis/a): %v", err)
	}
	wantA := []OutdatedItem{
		{Kind: OutdatedKindModule, Name: "example.com/acme/shared", Current: "v1.10.0", Latest: "v1.12.0", Outdated: true},
	}
	if !slices.Equal(aItems, wantA) {
		t.Fatalf("member apis/a Outdated mismatch:\ngot:  %+v\nwant: %+v", aItems, wantA)
	}
}

// Witnesses: REQ-mod-minimal-deps
func TestOutdatedEmptyOfflineAndCancellation(t *testing.T) {
	ctx := context.Background()

	forbidNet := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected outbound HTTP request: %s %s", req.Method, req.URL)
		return nil, errors.New("network forbidden")
	})

	// 1. Empty manifest (no deps/rulesets/plugins) makes 0 network calls even under PBPROXY=off & PBPLUGINPULL=never.
	emptyDir := t.TempDir()
	pbtest.WriteFilesIn(t, emptyDir, map[string]string{
		"pb.yaml": "module: github.com/acme/empty\n",
	})
	items, err := Outdated(ctx, Options{
		WorkingDir:   emptyDir,
		CacheDir:     t.TempDir(),
		OCITransport: forbidNet,
		Getenv: func(k string) string {
			switch k {
			case "PBPROXY":
				return "off"
			case "PBPLUGINPULL":
				return "never"
			default:
				return ""
			}
		},
	})
	if err != nil || len(items) != 0 {
		t.Fatalf("empty manifest Outdated = (%+v, %v), want (nil, nil)", items, err)
	}

	// 2. Invalid PBPLUGINPULL fails closed even on empty manifest.
	if _, err := Outdated(ctx, Options{
		WorkingDir: emptyDir,
		CacheDir:   t.TempDir(),
		Getenv: func(k string) string {
			if k == "PBPLUGINPULL" {
				return "bogus"
			}
			return ""
		},
	}); err == nil {
		t.Fatal("expected invalid PBPLUGINPULL to fail closed")
	}

	// 3. Version-tagged OCI plugin under PBPLUGINPULL=never fails fast with zero outbound OCI requests.
	pluginOnlyDir := t.TempDir()
	pbtest.WriteFilesIn(t, pluginOnlyDir, map[string]string{
		"pb.yaml": "module: github.com/acme/plugonly\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11\n      out: gen/go\n",
	})
	if _, err := Outdated(ctx, Options{
		WorkingDir:   pluginOnlyDir,
		CacheDir:     t.TempDir(),
		OCITransport: forbidNet,
		Getenv: func(k string) string {
			if k == "PBPLUGINPULL" {
				return "never"
			}
			return ""
		},
	}); err == nil || !strings.Contains(err.Error(), "plugin_pull=never") {
		t.Fatalf("expected plugin_pull=never error, got %v", err)
	}

	// 4. Plugin-only repo under PBPROXY=off still checks OCI plugins cleanly!
	ociReg := pbtest.NewOCIRegistry(t, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12")
	plugItems, err := Outdated(ctx, Options{
		WorkingDir:   pluginOnlyDir,
		CacheDir:     t.TempDir(),
		OCITransport: ociReg.RewriteTransport(),
		Getenv: func(k string) string {
			if k == "PBPROXY" {
				return "off"
			}
			return ""
		},
	})
	if err != nil || len(plugItems) != 1 || !plugItems[0].Outdated || plugItems[0].Latest != "v1.36.12" {
		t.Fatalf("plugin-only under PBPROXY=off = (%+v, %v), want 1 outdated -> v1.36.12", plugItems, err)
	}

	// 5. Module-only repo under PBPLUGINPULL=never checks Git/proxy modules cleanly without failing on plugin_pull=never,
	// whereas PBPROXY=off fails closed.
	_, clientOpts := startMockModuleProxy(t,
		mockProxyModule{
			modPath: "example.com/acme/m",
			version: "v1.1.0",
			files:   map[string]string{"pb.yaml": "module: example.com/acme/m\n", "m/v1/m.proto": "syntax = \"proto3\";\npackage m.v1;\nmessage M {}\n"},
		},
	)
	modOnlyDir := t.TempDir()
	pbtest.WriteFilesIn(t, modOnlyDir, map[string]string{
		"pb.yaml": "module: github.com/acme/modonly\ndeps:\n  example.com/acme/m: v1.0.0\n",
	})
	modItems, err := Outdated(ctx, Options{
		WorkingDir:    modOnlyDir,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		OCITransport:  forbidNet,
		Getenv: func(k string) string {
			if k == "PBPLUGINPULL" {
				return "never"
			}
			return ""
		},
	})
	if err != nil || len(modItems) != 1 || !modItems[0].Outdated || modItems[0].Latest != "v1.1.0" {
		t.Fatalf("module-only under PBPLUGINPULL=never = (%+v, %v), want 1 outdated -> v1.1.0", modItems, err)
	}
	if _, err := Outdated(ctx, Options{
		WorkingDir: modOnlyDir,
		CacheDir:   t.TempDir(),
		ClientOptions: &fetch.ClientOptions{
			HTTPClient: &http.Client{Transport: forbidNet},
		},
		Getenv: func(k string) string {
			if k == "PBPROXY" {
				return "off"
			}
			return ""
		},
	}); !errors.Is(err, fetch.ErrProxyOff) {
		t.Fatalf("expected PBPROXY=off to fail closed with ErrProxyOff, got %v", err)
	}

	// 6. Unversioned external ruleset (neither local, owned, nor replaced) MUST fail closed
	// before making any network calls instead of emitting an empty Current version.
	unverRSDir := t.TempDir()
	pbtest.WriteFilesIn(t, unverRSDir, map[string]string{
		"pb.yaml": "module: github.com/acme/unverrs\nrulesets:\n  ext: example.com/acme/unversioned-rules\n",
	})
	if _, err := Outdated(ctx, Options{
		WorkingDir: unverRSDir,
		CacheDir:   t.TempDir(),
		ClientOptions: &fetch.ClientOptions{
			HTTPClient: &http.Client{Transport: forbidNet},
		},
		OCITransport: forbidNet,
		Getenv:       func(string) string { return "" },
	}); err == nil || !strings.Contains(err.Error(), "requires an explicit version") {
		t.Fatalf("expected unversioned external ruleset to fail closed, got %v", err)
	}

	// 7. Canceled context aborts immediately with context.Canceled.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Outdated(cancelCtx, Options{
		WorkingDir:   pluginOnlyDir,
		CacheDir:     t.TempDir(),
		OCITransport: forbidNet,
		Getenv:       func(string) string { return "" },
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestOutdatedPropertyInvariants(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	cacheDir := filepath.Join(baseTmp, "cache")
	rapid.Check(t, func(rt *rapid.T) {
		dir, err := os.MkdirTemp(baseTmp, "prop-*")
		if err != nil {
			rt.Fatal(err)
		}
		defer os.RemoveAll(dir)

		// Generate 1-3 plugin repos with 1-4 random tags each (including noise/prerelease).
		nRepos := rapid.IntRange(1, 3).Draw(rt, "nRepos")
		repoTags := make(map[string][]string, nRepos)
		repos := make([]string, nRepos)
		for i := range nRepos {
			repo := fmt.Sprintf("ghcr.io/acme/plugins/p%d", i)
			repos[i] = repo
			nTags := rapid.IntRange(1, 4).Draw(rt, fmt.Sprintf("nTags_%d", i))
			tags := make([]string, nTags)
			for j := range nTags {
				switch rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("tagKind_%d_%d", i, j)) {
				case 0:
					tags[j] = fmt.Sprintf("v%d.%d.%d", rapid.IntRange(0, 3).Draw(rt, "maj"), rapid.IntRange(0, 5).Draw(rt, "min"), rapid.IntRange(0, 5).Draw(rt, "pat"))
				case 1:
					tags[j] = fmt.Sprintf("v%d.%d.%d-rc.%d", rapid.IntRange(0, 3).Draw(rt, "pmaj"), rapid.IntRange(0, 5).Draw(rt, "pmin"), rapid.IntRange(0, 5).Draw(rt, "ppat"), rapid.IntRange(1, 3).Draw(rt, "rc"))
				default:
					tags[j] = rapid.SampledFrom([]string{"latest", "main", "sha256-deadbeef.sig"}).Draw(rt, "noise")
				}
			}
			repoTags[repo] = tags
		}

		// Build a manifest referencing plugins across default + optional job, including duplicates and `:latest`.
		var sb strings.Builder
		sb.WriteString("module: github.com/acme/propoutdated\ngenerate:\n  plugins:\n")
		nPlugs := rapid.IntRange(1, 5).Draw(rt, "nPlugs")
		for i := range nPlugs {
			repo := rapid.SampledFrom(repos).Draw(rt, fmt.Sprintf("plugRepo_%d", i))
			var tag string
			switch rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("curKind_%d", i)) {
			case 0:
				tag = fmt.Sprintf("v%d.%d.%d", rapid.IntRange(0, 3).Draw(rt, "cmaj"), rapid.IntRange(0, 5).Draw(rt, "cmin"), rapid.IntRange(0, 5).Draw(rt, "cpat"))
			case 1:
				tag = fmt.Sprintf("v%d.%d.%d-rc.1", rapid.IntRange(0, 3).Draw(rt, "cpmaj"), rapid.IntRange(0, 5).Draw(rt, "cpmin"), rapid.IntRange(0, 5).Draw(rt, "cppat"))
			default:
				tag = "latest"
			}
			fmt.Fprintf(&sb, "    - ref: %s:%s\n      out: gen/p%d\n", repo, tag, i)
		}
		manifestRaw := sb.String()
		if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte(manifestRaw), 0o644); err != nil {
			rt.Fatal(err)
		}

		calls := make(map[string]int)
		items, err := Outdated(context.Background(), Options{
			WorkingDir: dir,
			CacheDir:   cacheDir,
			OCITagLister: func(_ context.Context, repo string) ([]string, error) {
				calls[repo]++
				return repoTags[repo], nil
			},
			Getenv: func(string) string { return "" },
		})
		if err != nil {
			rt.Fatalf("Outdated: %v", err)
		}

		// 1. At most 1 listing call per repository.
		for repo, count := range calls {
			if count > 1 {
				rt.Fatalf("duplicate tag listing calls for %s: %d", repo, count)
			}
		}

		// 2. Strictly sorted and deduplicated; non-version tags absent; non-downgrade invariant holds.
		for i, it := range items {
			if it.Kind != OutdatedKindPlugin {
				rt.Fatalf("unexpected kind %q", it.Kind)
			}
			if !fetch.IsPluginVersionTag(it.Current) {
				rt.Fatalf("non-version tag leaked into results: %+v", it)
			}
			wantLatest := fetch.HighestPluginVersionTag(repoTags[it.Name])
			if it.Latest != wantLatest {
				rt.Fatalf("Latest for %s = %q, want %q", it.Name, it.Latest, wantLatest)
			}
			wantOutdated := fetch.ShouldAdvancePluginTag(it.Current, wantLatest)
			if it.Outdated != wantOutdated {
				rt.Fatalf("Outdated for %s (%s -> %s) = %v, want %v", it.Name, it.Current, wantLatest, it.Outdated, wantOutdated)
			}
			if it.Outdated {
				if cmpRes, ok := fetch.ComparePluginVersionTag(it.Latest, it.Current); !ok || cmpRes <= 0 {
					rt.Fatalf("non-downgrade violation: %+v", it)
				}
			}
			if i > 0 {
				prev := items[i-1]
				if prev.Name > it.Name {
					rt.Fatalf("unsorted names: %q > %q", prev.Name, it.Name)
				}
				if prev.Name == it.Name {
					c := compareOutdatedVersions(it.Kind, prev.Current, it.Current)
					if c >= 0 {
						rt.Fatalf("duplicate or unsorted versions for %s: %q >= %q", it.Name, prev.Current, it.Current)
					}
				}
			}
		}

		// 3. Strictly read-only.
		after, err := os.ReadFile(filepath.Join(dir, "pb.yaml"))
		if err != nil || string(after) != manifestRaw {
			rt.Fatalf("manifest modified during Outdated")
		}
		if _, err := os.Lstat(filepath.Join(dir, config.LockFileName)); !errors.Is(err, os.ErrNotExist) {
			rt.Fatalf("pb.lock created during Outdated: %v", err)
		}

		// Touch mod.ParseVersion invariant check on non-downgrade helper for module versions too.
		v1, _ := mod.ParseVersion("v1.0.0")
		if shouldAdvanceVersion("v1.0.0", v1) || shouldAdvanceVersion("v1.1.0-rc.1", v1) {
			rt.Fatal("shouldAdvanceVersion violated non-downgrade")
		}
	})
}
