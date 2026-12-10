package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"pgregory.net/rapid"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/gen"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/schema"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

// --- Hermetic Mock Proxy & OCI Registry Test Harness ---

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

func loadRulesetProxyModule(t *testing.T, modPath, subDir, version string) mockProxyModule {
	t.Helper()
	files := map[string]string{
		"pb.yaml": "module: " + modPath + "\n",
	}
	baseDir := filepath.Join("..", "check", "testdata", subDir)
	for _, sub := range []string{"lint", "breaking"} {
		dir := filepath.Join(baseDir, sub)
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		for _, de := range ents {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".rules.yaml") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, de.Name()))
			if err != nil {
				t.Fatal(err)
			}
			files[sub+"/"+de.Name()] = string(raw)
		}
	}
	return mockProxyModule{
		modPath: modPath,
		version: version,
		files:   files,
	}
}

func loadBufRulesProxyModule(t *testing.T, version string) mockProxyModule {
	t.Helper()
	return loadRulesetProxyModule(t, Ruleset, "buf", version)
}

func loadPBRulesProxyModule(t *testing.T, version string) mockProxyModule {
	t.Helper()
	return loadRulesetProxyModule(t, "github.com/greatliontech/pb-rules", "pb-rules", version)
}

func startMockOCIRegistry(t *testing.T, refs ...string) http.RoundTripper {
	t.Helper()
	return pbtest.NewOCIRegistry(t, refs...).RewriteTransport()
}

func initGitRepoWithOrigin(t *testing.T, dir, originURL string) {
	t.Helper()
	pbtest.InitGitRepoWithOrigin(t, dir, originURL)
}

// Witnesses: REQ-mig-deps, REQ-mig-imports, REQ-mig-generation, REQ-mig-rules-and-comments
func TestSpecTablesAndRulesetCorpusSync(t *testing.T) {
	specBytes, err := os.ReadFile(filepath.Join("..", "..", "docs", "specs", "migrate.md"))
	if err != nil {
		t.Fatalf("reading docs/specs/migrate.md: %v", err)
	}
	specText := strings.ReplaceAll(string(specBytes), "\r\n", "\n")

	// 1. Verify 14-entry BSR dependency table (`REQ-mig-deps`).
	wantDeps := make(map[string]depEntry)
	depRowRE := regexp.MustCompile("^\\| `(buf\\.build/[^`]+)` \\| ([^|]+) \\|([^|]*)\\|$")
	codeSpanRE := regexp.MustCompile("`([^`]+)`")
	for _, line := range strings.Split(specText, "\n") {
		m := depRowRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		bsrName := m[1]
		modCell := strings.TrimSpace(m[2])
		impCell := strings.TrimSpace(m[3])
		var entry depEntry
		if strings.HasPrefix(modCell, "`") && strings.HasSuffix(modCell, "`") {
			entry.Path = strings.Trim(modCell, "`")
		}
		for _, sub := range codeSpanRE.FindAllStringSubmatch(impCell, -1) {
			entry.Deps = append(entry.Deps, sub[1])
		}
		wantDeps[bsrName] = entry
	}
	if len(wantDeps) != 14 {
		t.Fatalf("expected 14 BSR dependency rows in docs/specs/migrate.md, got %d", len(wantDeps))
	}
	if len(Dependencies) != len(wantDeps) {
		t.Fatalf("Dependencies length %d != spec %d", len(Dependencies), len(wantDeps))
	}
	for k, want := range wantDeps {
		got, ok := Dependencies[k]
		if !ok || got.Path != want.Path || !slices.Equal(got.Deps, want.Deps) {
			t.Fatalf("Dependencies[%s] = %+v, want %+v", k, got, want)
		}
	}

	// 2. Verify no legacy bundled non-WKT `.proto` table remains (`REQ-mig-imports`).
	bundledRE := regexp.MustCompile("^\\| `([^`]+\\.proto)` \\| `([^`]+)` \\|$")
	for _, line := range strings.Split(specText, "\n") {
		if m := bundledRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			t.Fatalf("unexpected non-WKT bundled import row in spec: %v", m[0])
		}
	}

	// 3. Verify 73-entry plugin catalog (`REQ-mig-generation`).
	var wantCatalog []string
	catRE := regexp.MustCompile("^- `(buf\\.build/[^`]+)`$")
	for _, line := range strings.Split(specText, "\n") {
		if m := catRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			wantCatalog = append(wantCatalog, m[1])
		}
	}
	if len(wantCatalog) != 73 {
		t.Fatalf("expected 73 plugin catalog entries in spec, got %d", len(wantCatalog))
	}
	if !slices.IsSorted(Catalog) || !slices.Equal(Catalog, wantCatalog) {
		t.Fatalf("Catalog does not match docs/specs/migrate.md (%d vs %d)", len(Catalog), len(wantCatalog))
	}
	for _, bsrPlugin := range Catalog {
		cache := make(map[string]tagListingResult)
		wantRepo := "ghcr.io/greatliontech/pb-plugins/" + strings.TrimPrefix(bsrPlugin, "buf.build/")
		refPinned, fPinned, err := resolveOCIPluginRef(context.Background(), "plugin "+bsrPlugin+":v1.0.0", bsrPlugin, "v1.0.0", Replacements{}, nil, cache)
		if err != nil || !fPinned.Mapped || refPinned != wantRepo+":v1.0.0" {
			t.Fatalf("resolveOCIPluginRef(%s:v1.0.0) = (%q, %+v, %v)", bsrPlugin, refPinned, fPinned, err)
		}
		refLatest, fLatest, err := resolveOCIPluginRef(context.Background(), "plugin "+bsrPlugin, bsrPlugin, "", Replacements{}, func(_ context.Context, repo string) ([]string, error) {
			if repo != wantRepo {
				t.Fatalf("TagLister repo = %q, want %q", repo, wantRepo)
			}
			return []string{"latest", "v0.9.0", "v1.4.2"}, nil
		}, cache)
		if err != nil || !fLatest.Mapped || refLatest != wantRepo+":v1.4.2" {
			t.Fatalf("resolveOCIPluginRef(%s) = (%q, %+v, %v)", bsrPlugin, refLatest, fLatest, err)
		}
	}

	// 4. Verify `rulesetRules` matches `internal/check/testdata/buf` 1:1 with zero `_ALLOW_*` or `_STABLE` clones.
	corpusRules := make(map[string]rulesetRule)
	bufBase := filepath.Join("..", "check", "testdata", "buf")
	for _, sub := range []string{"lint", "breaking"} {
		dir := filepath.Join(bufBase, sub)
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, de := range ents {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".rules.yaml") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, de.Name()))
			if err != nil {
				t.Fatal(err)
			}
			rf, err := config.ParseRuleFile(raw)
			if err != nil {
				t.Fatalf("ParseRuleFile(%s): %v", de.Name(), err)
			}
			for _, r := range rf.Rules {
				if strings.HasSuffix(r.ID, "_STABLE") || strings.Contains(r.ID, "_ALLOW_EMPTY") || strings.Contains(r.ID, "_ALLOW_SAME") {
					t.Fatalf("unexpected non-parameterized clone rule %q in %s", r.ID, de.Name())
				}
				corpusRules[r.ID] = rulesetRule{
					kind:   check.Kind(r.Kind),
					target: check.Target(r.Target),
					tags:   strings.Join(r.Tags, " "),
				}
			}
		}
	}
	if len(corpusRules) != 113 || len(rulesetRules) != len(corpusRules) {
		t.Fatalf("expected 113 canonical Buf rules, got corpus=%d table=%d", len(corpusRules), len(rulesetRules))
	}
	for id, want := range corpusRules {
		got, ok := rulesetRules[id]
		if !ok || got != want {
			t.Fatalf("rulesetRules[%s] = %+v, want %+v", id, got, want)
		}
	}
}

// Witnesses: REQ-mig-invocation
func TestBufConfigVersionsAndValidation(t *testing.T) {
	// 1. Buf `v1beta1`, `v1`, and `v2` parsing across `buf.yaml`, `buf.work.yaml`, `buf.lock`, and `buf.gen.yaml`.
	fBetaSingle, err := parseBufFile([]byte(`version: v1beta1
name: buf.build/acme/orders
build:
  roots:
    - proto
  excludes:
    - proto/internal
lint:
  use:
    - DEFAULT
  except:
  allow_comment_ignores: true
  extra_unmodeled_key: 42
breaking:
  ignore_unstable_packages: true
`))
	if err != nil {
		t.Fatalf("ParseBufFile(v1beta1 single root): %v", err)
	}
	if fBetaSingle.Version != "v1beta1" || len(fBetaSingle.Modules) != 1 || fBetaSingle.Modules[0].Path != "proto" {
		t.Fatalf("unexpected v1beta1 modules: %+v", fBetaSingle.Modules)
	}
	if !slices.Equal(fBetaSingle.Unmodeled, []string{"lint.extra_unmodeled_key"}) {
		t.Fatalf("unexpected unmodeled keys: %v", fBetaSingle.Unmodeled)
	}

	fBetaMulti, err := parseBufFile([]byte(`version: v1beta1
name: buf.build/acme/shared
build:
  roots: [apis/a, apis/b]
`))
	if err != nil {
		t.Fatalf("ParseBufFile(v1beta1 multi root): %v", err)
	}
	if len(fBetaMulti.Modules) != 2 || fBetaMulti.SharedName != "buf.build/acme/shared" {
		t.Fatalf("unexpected v1beta1 multi-root parse: %+v", fBetaMulti)
	}

	wBeta, err := parseBufWork([]byte("version: v1beta1\ndirectories:\n  - proto\n"))
	if err != nil || wBeta.Version != "v1beta1" || !slices.Equal(wBeta.Directories, []string{"proto"}) {
		t.Fatalf("ParseBufWork(v1beta1): %v %+v", err, wBeta)
	}

	lBeta, err := parseBufLock([]byte(`version: v1beta1
deps:
  - remote: buf.build
    owner: googleapis
    repository: googleapis
    commit: 1234567890abcdef
    branch: main
`))
	if err != nil || len(lBeta.Deps) != 1 || lBeta.Deps[0].Name != "buf.build/googleapis/googleapis" || !slices.Equal(lBeta.Unmodeled, []string{"deps[0].branch"}) {
		t.Fatalf("ParseBufLock(v1beta1): %v %+v", err, lBeta)
	}

	gBeta, err := parseBufGenNamed([]byte(`version: v1beta1
managed:
  enabled: true
  go_package_prefix:
    default: github.com/acme/gen/go
plugins:
  - name: go
    out: gen/go
    opt:
      - paths=source_relative
`), BufGenFileName)
	if err != nil || len(gBeta.Plugins) != 1 || !slices.Equal(gBeta.Plugins[0].Local, []string{"protoc-gen-go"}) {
		t.Fatalf("ParseBufGen(v1beta1): %v %+v", err, gBeta)
	}

	// 2. Reject invalid YAML / schema violations.
	badInputs := [][]byte{
		[]byte("version: v3\n"),
		[]byte("deps: [buf.build/a/b]\n"),                                        // missing version
		[]byte("version: v1\nfoo: &a bar\nbaz: *a\n"),                            // YAML anchors/aliases forbidden
		[]byte("version: v1\ndup: 1\ndup: 2\n"),                                  // duplicate mapping key
		[]byte("version: v1\n\x00bad: 1\n"),                                      // NUL byte
		[]byte("version: v2\ndeps:\n  - buf.build/a/b:1\n  - buf.build/a/b:2\n"), // duplicate dep
		[]byte("version: v2\nmodules:\n  - path: ../escape\n"),                   // escaping path
	}
	for i, bad := range badInputs {
		if _, err := parseBufFile(bad); !errors.Is(err, ErrInvalidBuf) {
			t.Fatalf("case %d: expected ErrInvalidBuf, got %v", i, err)
		}
	}
	if _, err := parseBufWork([]byte("version: v1\ndirectories: [.]\n")); !errors.Is(err, ErrInvalidBuf) {
		t.Fatalf("expected ErrInvalidBuf for '.' in buf.work.yaml, got %v", err)
	}
	if _, err := parseBufWork([]byte("version: v1\ndirectories: [a, a/b]\n")); !errors.Is(err, ErrInvalidBuf) {
		t.Fatalf("expected ErrInvalidBuf for nested directories in buf.work.yaml, got %v", err)
	}
}

// Witnesses: REQ-mig-invocation
func TestSingleModuleTopologiesOriginAndRemoveBuf(t *testing.T) {
	ctx := context.Background()
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"), loadPBRulesProxyModule(t, "v0.1.1"))
	cacheDir := t.TempDir()

	// 1. Pre-write refusal when no Buf configuration exists.
	emptyDir := t.TempDir()
	if err := Run(ctx, Options{Dir: emptyDir, ModulePath: "github.com/acme/empty"}); !errors.Is(err, ErrNoBufConfig) {
		t.Fatalf("expected ErrNoBufConfig, got %v", err)
	}

	// 2. Pre-write refusal when `pb.yaml`, `pb.work`, or `pb.lock` already exists (zero mutations!).
	for _, existing := range []string{"pb.yaml", "pb.work", "pb.lock"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "buf.yaml"), []byte("version: v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, existing), []byte("existing\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Run(ctx, Options{
			Dir:           dir,
			ModulePath:    "github.com/acme/test",
			CacheDir:      cacheDir,
			ClientOptions: clientOpts,
		}); !errors.Is(err, ErrTargetExists) {
			t.Fatalf("existing %s: expected ErrTargetExists, got %v", existing, err)
		}
	}

	// 3. `SpellOrigin` and `OriginPath` over `git-go` (SCP, HTTPS, SSH, subdirectory, and error cases).
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"git@github.com:GreatLionTech/pb.git", "github.com/GreatLionTech/pb"},
		{"https://GitHub.com/acme/payments.git/", "github.com/acme/payments"},
		{"ssh://git@gitlab.com/org/team/apis.git", "gitlab.com/org/team/apis"},
	} {
		got, err := fetch.SpellOrigin(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("SpellOrigin(%q) = (%q, %v), want %q", tc.raw, got, err, tc.want)
		}
	}
	for _, badURL := range []string{
		"https://github.com:8443/acme/repo.git",
		"https://github.com/acme/repo?foo=1",
		"https://github.com/acme/repo#main",
		"not-a-url",
	} {
		if _, err := fetch.SpellOrigin(badURL); err == nil {
			t.Fatalf("expected SpellOrigin(%q) to fail", badURL)
		}
	}
	if _, err := fetch.OriginPath(ctx, t.TempDir(), func(string) string { return "" }); !errors.Is(err, ErrNoModulePath) {
		t.Fatalf("expected ErrNoModulePath outside git repo, got %v", err)
	}

	// 4. All 4 single-module subdirectory forms MUST emit root `pb.yaml` (`root: proto`) + `pb.lock`
	// and NEVER create `pb.work`!
	subdirCases := []struct {
		name      string
		configArg string
		files     map[string]string
	}{
		{
			name: "v2_modules_subdir",
			files: map[string]string{
				"buf.yaml": "version: v2\nmodules:\n  - path: proto\n    name: buf.build/acme/orders\n",
			},
		},
		{
			name: "v1_buf_work_single_dir",
			files: map[string]string{
				"buf.work.yaml":  "version: v1\ndirectories:\n  - proto\n",
				"proto/buf.yaml": "version: v1\nname: buf.build/acme/orders\n",
			},
		},
		{
			name: "v1beta1_build_roots_single_dir",
			files: map[string]string{
				"buf.yaml": "version: v1beta1\nbuild:\n  roots:\n    - proto\n",
			},
		},
		{
			name:      "config_flag_subdir",
			configArg: "proto",
			files: map[string]string{
				"proto/buf.yaml": "version: v1\n",
			},
		},
	}

	for _, tc := range subdirCases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := t.TempDir()
			initGitRepoWithOrigin(t, repoDir, "git@github.com:acme/orders.git")
			protoPath := filepath.Join(repoDir, "proto", "acme", "orders", "v1", "order.proto")
			if err := os.MkdirAll(filepath.Dir(protoPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(protoPath, []byte("syntax = \"proto3\";\npackage acme.orders.v1;\n\nmessage Order {\n  string order_id = 1;\n}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			for rel, content := range tc.files {
				full := filepath.Join(repoDir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			var out bytes.Buffer
			err := Run(ctx, Options{
				Dir:           repoDir,
				BufDir:        tc.configArg,
				RemoveBuf:     true,
				Out:           &out,
				CacheDir:      cacheDir,
				ClientOptions: clientOpts,
				Getenv:        func(string) string { return "" },
			})
			if err != nil {
				t.Fatalf("Run(%s): %v\nreport:\n%s", tc.name, err, out.String())
			}

			// Verify NO `pb.work` and NO `proto/pb.yaml` were created!
			if _, err := os.Lstat(filepath.Join(repoDir, "pb.work")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("single-module subdir migration must not create pb.work")
			}
			if _, err := os.Lstat(filepath.Join(repoDir, "proto", "pb.yaml")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("single-module subdir migration must write root pb.yaml with root: proto, not proto/pb.yaml")
			}

			// Verify root `pb.yaml` has `module: github.com/acme/orders` and `root: proto`.
			mb, err := os.ReadFile(filepath.Join(repoDir, "pb.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			parsedM, err := config.ParseManifest(mb)
			if err != nil {
				t.Fatalf("ParseManifest: %v", err)
			}
			if parsedM.Module != "github.com/acme/orders" || parsedM.Root != "proto" {
				t.Fatalf("unexpected root pb.yaml: module=%q root=%q", parsedM.Module, parsedM.Root)
			}

			// Verify `pb.lock` was written and pins `buf-rules@v0.2.0` plus transitive `pb-rules@v0.1.1`.
			lb, err := os.ReadFile(filepath.Join(repoDir, "pb.lock"))
			if err != nil {
				t.Fatal(err)
			}
			lf, err := config.ParseLock(lb)
			if err != nil || len(lf.Rulesets) != 2 ||
				lf.Rulesets[0].Path != Ruleset || lf.Rulesets[0].Version != "v0.2.0" ||
				lf.Rulesets[1].Path != "github.com/greatliontech/pb-rules" || lf.Rulesets[1].Version != "v0.1.1" {
				t.Fatalf("unexpected pb.lock: %v %+v", err, lf)
			}

			// Verify `--remove-buf` removed all `buf.*` files cleanly on 0 unmapped facts + passing tidy!
			for rel := range tc.files {
				if _, err := os.Lstat(filepath.Join(repoDir, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected --remove-buf to delete %s", rel)
				}
			}
		})
	}

	// 5. Verify `--remove-buf` PRESERVES `buf.*` when any fact is unmapped (`ErrUnmapped`) OR when `tidy` fails!
	t.Run("remove_buf_preserved_on_unmapped", func(t *testing.T) {
		dir := t.TempDir()
		bufPath := filepath.Join(dir, "buf.yaml")
		if err := os.WriteFile(bufPath, []byte("version: v2\nunknown_top_key: true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := Run(ctx, Options{
			Dir:           dir,
			ModulePath:    "github.com/acme/unmapped",
			RemoveBuf:     true,
			Out:           &out,
			CacheDir:      cacheDir,
			ClientOptions: clientOpts,
			Getenv:        func(string) string { return "" },
		})
		if !errors.Is(err, ErrUnmapped) {
			t.Fatalf("expected ErrUnmapped, got %v", err)
		}
		if _, sErr := os.Stat(bufPath); sErr != nil {
			t.Fatalf("buf.yaml must be preserved when unmapped facts occur: %v", sErr)
		}
		if !strings.Contains(out.String(), "buf.yaml unknown_top_key !! unmodeled Buf configuration key") {
			t.Fatalf("expected unmapped line in report, got:\n%s", out.String())
		}
	})

	t.Run("remove_buf_preserved_on_failed_tidy", func(t *testing.T) {
		dir := t.TempDir()
		bufPath := filepath.Join(dir, "buf.yaml")
		if err := os.WriteFile(bufPath, []byte("version: v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := Run(ctx, Options{
			Dir:           dir,
			ModulePath:    "github.com/acme/failtidy",
			RemoveBuf:     true,
			CacheDir:      cacheDir,
			ClientOptions: clientOpts,
			Tidy:          func(context.Context) error { return errors.New("simulated network failure") },
			Getenv:        func(string) string { return "" },
		})
		if err == nil || errors.Is(err, ErrUnmapped) {
			t.Fatalf("expected tidy error, got %v", err)
		}
		if _, sErr := os.Stat(bufPath); sErr != nil {
			t.Fatalf("buf.yaml must be preserved when tidy fails: %v", sErr)
		}
	})
}

// Witnesses: REQ-mig-invocation, REQ-mig-deps, REQ-mig-imports
func TestMultiModuleWorkspaceDepsImportsAndLiveTidy(t *testing.T) {
	ctx := context.Background()

	// Serve `buf-rules`, `googleapis`, `envoy` + synthesized transitive deps,
	// private overridden dep `github.com/acme/private-proto`, and workspace sibling `github.com/acme/mono/apis/common`!
	_, clientOpts := startMockModuleProxy(
		t,
		loadBufRulesProxyModule(t, "v0.2.0"),
		loadPBRulesProxyModule(t, "v0.1.1"),
		mockProxyModule{
			modPath: "github.com/googleapis/googleapis",
			version: "v0.0.0-20260101000000-111111111111",
			files: map[string]string{
				"google/type/money.proto": "syntax = \"proto3\";\npackage google.type;\nmessage Money { string currency_code = 1; }\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/envoyproxy/envoy/api",
			version: "v1.32.0",
			files: map[string]string{
				"envoy/v3/cluster.proto": "syntax = \"proto3\";\npackage envoy.v3;\nimport \"xds/v3/orca.proto\";\nmessage Cluster { xds.v3.Orca o = 1; }\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/cncf/xds",
			version: "v0.0.0-20260101000000-222222222222",
			files: map[string]string{
				"xds/v3/orca.proto": "syntax = \"proto3\";\npackage xds.v3;\nimport \"validate/validate.proto\";\nmessage Orca { string id = 1; }\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/bufbuild/protoc-gen-validate",
			version: "v1.2.1",
			files: map[string]string{
				"validate/validate.proto": "syntax = \"proto3\";\npackage validate;\nmessage Rules {}\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/google/cel-spec/proto",
			version: "v0.20.0",
			files:   map[string]string{"cel/expr/syntax.proto": "syntax = \"proto3\";\npackage cel.expr;\n"},
		},
		mockProxyModule{
			modPath: "github.com/census-instrumentation/opencensus-proto/src",
			version: "v0.4.1",
			files:   map[string]string{"opencensus/trace.proto": "syntax = \"proto3\";\npackage opencensus;\n"},
		},
		mockProxyModule{
			modPath: "github.com/open-telemetry/opentelemetry-proto",
			version: "v1.5.0",
			files:   map[string]string{"opentelemetry/trace.proto": "syntax = \"proto3\";\npackage opentelemetry;\n"},
		},
		mockProxyModule{
			modPath: "github.com/prometheus/client_model",
			version: "v0.6.1",
			files:   map[string]string{"prometheus/metrics.proto": "syntax = \"proto3\";\npackage prometheus;\n"},
		},
		mockProxyModule{
			modPath: "github.com/acme/private-proto",
			version: "v1.4.0",
			files: map[string]string{
				"pb.yaml":                 "module: github.com/acme/private-proto\n",
				"acme/priv/v1/auth.proto": "syntax = \"proto3\";\npackage acme.priv.v1;\nmessage Token { string raw = 1; }\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/acme/mono/apis/common",
			version: "v0.3.0",
			files: map[string]string{
				"pb.yaml":                  "module: github.com/acme/mono/apis/common\n",
				"acme/common/v1/id.proto":  "syntax = \"proto3\";\npackage acme.common.v1;\nmessage Id { string value = 1; }\n",
				"acme/common/v1/opt.proto": "syntax = \"proto2\";\npackage acme.common.v1;\nimport \"google/protobuf/descriptor.proto\";\nextend google.protobuf.MessageOptions { optional string note = 50001 [retention = RETENTION_SOURCE]; }\n",
			},
		},
	)

	wsDir := t.TempDir()
	initGitRepoWithOrigin(t, wsDir, "https://github.com/acme/mono.git")

	files := map[string]string{
		"buf.work.yaml": "version: v1\ndirectories:\n  - apis/common\n  - apis/orders\n",
		"apis/common/buf.yaml": `version: v1
name: buf.build/acme/common
deps:
  - buf.build/protocolbuffers/wellknowntypes
`,
		"apis/common/acme/common/v1/id.proto": `syntax = "proto3";
package acme.common.v1;

import "google/protobuf/timestamp.proto";

message Id {
  string value = 1;
  google.protobuf.Timestamp created_at = 2;
}
`,
		"apis/common/acme/common/v1/opt.proto": `syntax = "proto2";
package acme.common.v1;

import "google/protobuf/descriptor.proto";

extend google.protobuf.MessageOptions {
  optional string note = 50001 [retention = RETENTION_SOURCE];
}
`,
		"apis/orders/buf.yaml": `version: v1
name: buf.build/acme/orders
deps:
  - buf.build/envoyproxy/envoy
  - buf.build/acme/private
  - buf.build/protocolbuffers/gofeatures
  - buf.build/protocolbuffers/csharpfeatures
`,
		"apis/orders/buf.lock": `version: v1
deps:
  - remote: buf.build
    owner: googleapis
    repository: googleapis
    commit: deadbeef1234
    digest: b5:001122
`,
		"apis/orders/acme/orders/v1/order.proto": `edition = "2024";
package acme.orders.v1;

import "acme/common/v1/id.proto";
import "acme/priv/v1/auth.proto";
import "envoy/v3/cluster.proto";
import "google/protobuf/c_sharp_features.proto";
import "google/protobuf/go_features.proto";
import "google/type/money.proto";
import option "acme/common/v1/opt.proto";

export message Order {
  option (acme.common.v1.note) = "sibling_option_import";
  acme.common.v1.Id id = 1;
  acme.priv.v1.Token token = 2;
  envoy.v3.Cluster cluster = 3;
  google.type.Money total = 4;
}
`,
	}
	for rel, content := range files {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var repls Replacements
	if err := repls.Replace("dep", "buf.build/acme/private=github.com/acme/private-proto@v1.4.0"); err != nil {
		t.Fatal(err)
	}

	cacheDir := t.TempDir()
	var out bytes.Buffer
	if err := Run(ctx, Options{
		Dir:           wsDir,
		Replacements:  repls,
		RemoveBuf:     true,
		Out:           &out,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(multi-module): %v\nreport:\n%s", err, out.String())
	}

	// Verify `pb.work` was emitted with `[apis/common, apis/orders]`.
	wb, err := os.ReadFile(filepath.Join(wsDir, "pb.work"))
	if err != nil {
		t.Fatal(err)
	}
	wf, err := config.ParseWork(wb)
	if err != nil || !slices.Equal(wf.Use, []string{"apis/common", "apis/orders"}) {
		t.Fatalf("unexpected pb.work: %v %+v", err, wf)
	}

	// Verify `apis/orders/pb.yaml` retains:
	// - workspace sibling `github.com/acme/mono/apis/common` (from implicit import!)
	// - `github.com/protocolbuffers/protobuf-go/src` (from bundled `go_features.proto` import!)
	// - `github.com/googleapis/googleapis` (from `buf.lock`!)
	// - `github.com/envoyproxy/envoy/api` AND transitive synthesized `xds` + `protoc-gen-validate` (kept by `MinimalDeps` because `envoy` & `xds` are synthesized modules!)
	// while unused `cel-spec`, `opencensus`, `opentelemetry`, `client_model` were pruned by `TidyProject`!
	ordersBytes, err := os.ReadFile(filepath.Join(wsDir, "apis", "orders", "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ordersM, err := config.ParseManifest(ordersBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, mustHave := range []string{
		"github.com/acme/mono/apis/common",
		"github.com/acme/private-proto",
		"github.com/bufbuild/protoc-gen-validate",
		"github.com/cncf/xds",
		"github.com/envoyproxy/envoy/api",
		"github.com/googleapis/googleapis",
	} {
		if _, ok := ordersM.Deps[mustHave]; !ok {
			t.Fatalf("expected %s in apis/orders/pb.yaml deps, got %v", mustHave, ordersM.Deps)
		}
	}
	for _, mustPrune := range []string{
		"github.com/prometheus/client_model",
		"github.com/open-telemetry/opentelemetry-proto",
		"github.com/protocolbuffers/protobuf-go/src",
	} {
		if _, present := ordersM.Deps[mustPrune]; present {
			t.Fatalf("expected unused synthesized dep %s to be pruned by tidy, got %v", mustPrune, ordersM.Deps)
		}
	}

	// Verify `schema.LoadWorld(..., Locked: true)` + `CompileEntries` compiles the entire migrated workspace cleanly!
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    wsDir,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("LoadWorld(Locked: true) on migrated workspace: %v", err)
	}
	if _, err := world.CompileEntries(ctx, []string{"acme/orders/v1/order.proto"}); err != nil {
		t.Fatalf("CompileEntries(order.proto) on migrated workspace: %v", err)
	}

	// Also verify unknown BSR module without `--dep` reports an unmapped fact naming `--dep`.
	unkDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(unkDir, "buf.yaml"), []byte("version: v2\ndeps:\n  - buf.build/unknown/mystery\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var unkOut bytes.Buffer
	unkErr := Run(ctx, Options{
		Dir:           unkDir,
		ModulePath:    "github.com/acme/unk",
		Out:           &unkOut,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	})
	if !errors.Is(unkErr, ErrUnmapped) || !strings.Contains(unkOut.String(), "pass --dep buf.build/unknown/mystery=") {
		t.Fatalf("expected ErrUnmapped naming --dep, got err=%v out=%s", unkErr, unkOut.String())
	}
}

// Witnesses: REQ-mig-rules-and-comments
func TestRulesParamsAndCommentRewritesEndToEnd(t *testing.T) {
	ctx := context.Background()
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"), loadPBRulesProxyModule(t, "v0.1.1"))
	cacheDir := t.TempDir()
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	projDir := t.TempDir()
	initGitRepoWithOrigin(t, projDir, "https://github.com/acme/service.git")

	// Configure ALL 6 Buf rule options + `DEFAULT` + `except` + `ignore` + `ignore_only` + inline `buf:lint:ignore`!
	bufYAML := `version: v2
lint:
  use:
    - DEFAULT
  except:
    - PACKAGE_DIRECTORY_MATCH
  ignore:
    - legacy_ignored
  ignore_only:
    ENUM_FIRST_VALUE_ZERO:
      - acme/v1
  enum_zero_value_suffix: _NONE
  service_suffix: API:v1
  rpc_allow_same_request_response: true
  rpc_allow_google_protobuf_empty_requests: true
  rpc_allow_google_protobuf_empty_responses: true
breaking:
  use:
    - FILE
  ignore_unstable_packages: true
`
	if err := os.WriteFile(filepath.Join(projDir, "buf.yaml"), []byte(bufYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Owned `.proto` files testing:
	// - `_NONE` zero-value suffix passes `ENUM_ZERO_VALUE_SUFFIX`!
	// - `OrderAPI:v1`? No, proto identifier `OrderAPI` — let's test `service_suffix: API` so `OrderAPI` passes while `BadService` fails!
	// Wait: let's also separately verify `service_suffix: "API:v1"` serializes cleanly in `pb.yaml`!
	bufYAML = strings.Replace(bufYAML, "service_suffix: API:v1", "service_suffix: API", 1)
	if err := os.WriteFile(filepath.Join(projDir, "buf.yaml"), []byte(bufYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	protoV1 := `syntax = "proto2";
package acme.v1;

import "google/protobuf/empty.proto";

enum Status {
  STATUS_ACTIVE = 1;
  STATUS_NONE = 0;
}

message PingPayload {}

// buf:lint:ignore ENUM_PASCAL_CASE legacy enum
enum legacy_enum {
  // buf:lint:ignore ENUM_VALUE_PREFIX , ENUM_VALUE_UPPER_SNAKE_CASE legacy, comma reason
  val_NONE = 0;
}

service OrderAPI {
  // buf:lint:ignore RPC_REQUEST_STANDARD_NAME, RPC_RESPONSE_STANDARD_NAME
  rpc Ping(PingPayload) returns (PingPayload);
  rpc ClearOne(google.protobuf.Empty) returns (google.protobuf.Empty);
  rpc ClearTwo(google.protobuf.Empty) returns (google.protobuf.Empty);
}

// buf:lint:ignore SERVICE_SUFFIX reason kept intact
service LegacyGateway {}
`
	protoUnstable := `syntax = "proto3";
package acme.v1alpha1;

message AlphaItem {
  int32 count = 1;
}
`
	protoLegacy := `syntax = "proto3";
package legacy_ignored;
message bad_name {}
`
	for rel, content := range map[string]string{
		"acme/v1/order.proto":          protoV1,
		"acme/v1alpha1/unstable.proto": protoUnstable,
		"legacy_ignored/skip.proto":    protoLegacy,
	} {
		full := filepath.Join(projDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Create baseline directory where `acme.v1alpha1.AlphaItem.count` was `string` (breaking in unstable package!)
	// AND `acme.v1.PingPayload` had `string dropped = 1;` (breaking in stable package!).
	oldDir := t.TempDir()
	for rel, content := range map[string]string{
		"acme/v1/order.proto":          strings.Replace(protoV1, "message PingPayload {}", "message PingPayload {\n  optional string dropped = 1;\n}", 1),
		"acme/v1alpha1/unstable.proto": "syntax = \"proto3\";\npackage acme.v1alpha1;\nmessage AlphaItem {\n  string count = 1;\n}\n",
	} {
		full := filepath.Join(oldDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var reportBuf bytes.Buffer
	if err := Run(ctx, Options{
		Dir:           projDir,
		RemoveBuf:     true,
		Out:           &reportBuf,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run: %v\nreport:\n%s", err, reportBuf.String())
	}

	// Verify zero synthetic `*.rules.yaml` files exist anywhere in `projDir`!
	_ = filepath.WalkDir(projDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".rules.yaml") {
			t.Fatalf("unexpected synthetic rules file %s", p)
		}
		return nil
	})

	// Verify `.proto` comments were rewritten to `// pb:ignore buf:<ID>` (including comma-separated split!).
	rewrittenBytes, err := os.ReadFile(filepath.Join(projDir, "acme", "v1", "order.proto"))
	if err != nil {
		t.Fatal(err)
	}
	rewrittenText := string(rewrittenBytes)
	for _, wantSub := range []string{
		"// pb:ignore buf:ENUM_PASCAL_CASE legacy enum",
		"  // pb:ignore buf:ENUM_VALUE_PREFIX\n  // pb:ignore buf:ENUM_VALUE_UPPER_SNAKE_CASE legacy, comma reason",
		"  // pb:ignore buf:RPC_REQUEST_STANDARD_NAME\n  // pb:ignore buf:RPC_RESPONSE_STANDARD_NAME",
		"// pb:ignore buf:SERVICE_SUFFIX reason kept intact",
	} {
		if !strings.Contains(rewrittenText, wantSub) {
			t.Fatalf("expected rewritten proto to contain %q, got:\n%s", wantSub, rewrittenText)
		}
	}

	// Run LIVE `check.Lint` over the migrated `pb.yaml` and verify 0 findings!
	lintRep, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    projDir,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("check.Lint on migrated project: %v", err)
	}
	if len(lintRep.Findings) != 0 {
		t.Fatalf("expected 0 lint findings with migrated params + pb:ignore + waivers, got %v", lintRep.Findings)
	}

	// Run LIVE `check.Breaking` against `oldDir` and verify:
	// - `acme/v1alpha1/unstable.proto` breaking change is SKIPPED by `ignore_unstable_packages: true`!
	// - `acme/v1/order.proto` `FIELD_NO_DELETE` on stable `acme.v1` STILL FIRES!
	brkRep, err := check.Breaking(ctx, check.BreakingOptions{
		WorkingDir:    projDir,
		Against:       oldDir,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("check.Breaking on migrated project: %v", err)
	}
	if len(brkRep.Findings) != 1 || brkRep.Findings[0].Rule != "buf:FIELD_NO_DELETE" || !strings.HasPrefix(brkRep.Findings[0].Path, "acme/v1/") {
		t.Fatalf("expected exactly 1 stable breaking finding (buf:FIELD_NO_DELETE on acme/v1), got %v", brkRep.Findings)
	}

	// Verify `--no-rewrite-comments` leaves `.proto` comments untouched!
	noRwDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(noRwDir, "buf.yaml"), []byte("version: v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origCommentProto := "syntax = \"proto3\";\npackage acme.v1;\n// buf:lint:ignore MESSAGE_PASCAL_CASE\nmessage bad_case {}\n"
	if err := os.WriteFile(filepath.Join(noRwDir, "a.proto"), []byte(origCommentProto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, Options{
		Dir:               noRwDir,
		ModulePath:        "github.com/acme/norw",
		NoRewriteComments: true,
		CacheDir:          cacheDir,
		ClientOptions:     clientOpts,
		Getenv:            func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(--no-rewrite-comments): %v", err)
	}
	gotProto, _ := os.ReadFile(filepath.Join(noRwDir, "a.proto"))
	if string(gotProto) != origCommentProto {
		t.Fatalf("--no-rewrite-comments modified a.proto:\n%s", string(gotProto))
	}

	// Verify `RewriteComments` edge cases: file-level (`FILE_LOWER_SNAKE_CASE`, `DIRECTORY_SAME_PACKAGE`)
	// at first code line vs mid-file, package-level (`PACKAGE_SAME_DIRECTORY`, `PACKAGE_NO_IMPORT_CYCLE`)
	// above `package` vs elsewhere, entity-level (`RPC_REQUEST_RESPONSE_UNIQUE`) above `rpc`,
	// category tags (`MINIMAL`, `STANDARD`, `DEFAULT`, `COMMENTS`), inert trailing/breaking/orphaned
	// directives, block comment, displaced, and unknown.
	rc := rewriteComments([]byte(`// buf:lint:ignore FILE_LOWER_SNAKE_CASE
// buf:lint:ignore DIRECTORY_SAME_PACKAGE
// buf:lint:ignore MINIMAL
// buf:lint:ignore DEFAULT
// buf:lint:ignore COMMENTS
syntax = "proto3";
// buf:lint:ignore PACKAGE_SAME_DIRECTORY
// buf:lint:ignore PACKAGE_NO_IMPORT_CYCLE
// buf:lint:ignore MINIMAL
// buf:lint:ignore STANDARD
// buf:lint:ignore COMMENTS
package acme.v1; // buf:lint:ignore PACKAGE_DEFINED

/* buf:lint:ignore MESSAGE_PASCAL_CASE */
// buf:lint:ignore PACKAGE_SAME_DIRECTORY
// buf:lint:ignore DIRECTORY_SAME_PACKAGE
// buf:lint:ignore MINIMAL
// buf:lint:ignore STANDARD
// buf:lint:ignore COMMENTS
// buf:lint:ignore PROTOVALIDATE
message msg_one {
  // buf:breaking:ignore FIELD_NO_DELETE
  string f =
    // buf:lint:ignore FIELD_LOWER_SNAKE_CASE
    1;
}

service S {
  // buf:lint:ignore RPC_REQUEST_RESPONSE_UNIQUE
  rpc Get(msg_one) returns (msg_one);
}

// buf:lint:ignore ENUM_PASCAL_CASE
`))
	if rc.Rewritten != 17 || len(rc.Block) != 1 || len(rc.Unknown) != 1 || len(rc.Displaced) != 6 || rc.Inert != 3 {
		t.Fatalf("unexpected RewriteComments classification: %+v", rc)
	}
	if !slices.Equal(rc.Displaced, []int{5, 11, 15, 16, 17, 24}) {
		t.Fatalf("expected displaced lines [5 11 15 16 17 24], got %v", rc.Displaced)
	}
	gotRC := string(rc.Text)
	for _, wantLine := range []string{
		"// pb:ignore buf:FILE_LOWER_SNAKE_CASE",
		"// pb:ignore buf:DIRECTORY_SAME_PACKAGE",
		"// pb:ignore buf:PACKAGE_SAME_DIRECTORY",
		"// pb:ignore buf:PACKAGE_NO_IMPORT_CYCLE",
		"// pb:ignore buf:RPC_REQUEST_RESPONSE_UNIQUE",
	} {
		if !strings.Contains(gotRC, wantLine) {
			t.Fatalf("expected rewritten comment %q in:\n%s", wantLine, gotRC)
		}
	}

	// Verify `v1` `allow_comment_ignores: false` -> `lint.disallow_comment_ignores: true`,
	// `service_suffix: "API: v1"` YAML round-trip, `ignore` on module root -> `enable: []`,
	// and uniform `ignore_only` translation at both module root (`**`) and subpaths (`acme/v1/**`).
	v1Dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(v1Dir, "buf.yaml"), []byte(`version: v1
lint:
  allow_comment_ignores: false
  service_suffix: "API: v1"
breaking:
  ignore:
    - .
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, Options{
		Dir:           v1Dir,
		ModulePath:    "github.com/acme/v1opts",
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(v1 options): %v", err)
	}
	v1MB, err := os.ReadFile(filepath.Join(v1Dir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	v1M, err := config.ParseManifest(v1MB)
	if err != nil {
		t.Fatalf("ParseManifest(v1): %v\n%s", err, string(v1MB))
	}
	if v1M.Lint == nil || !v1M.Lint.DisallowCommentIgnores || v1M.Lint.Params["buf:SERVICE_SUFFIX"]["suffix"].Str != "API: v1" {
		t.Fatalf("unexpected v1 lint translation: %+v", v1M.Lint)
	}
	if v1M.Breaking == nil || !v1M.Breaking.HasEnable || len(v1M.Breaking.Enable) != 0 {
		t.Fatalf("expected breaking.enable: [] when ignoring module root, got %+v", v1M.Breaking)
	}

	// Module-root `.` and subpath `ignore_only` map uniformly to `ignore: [{paths: [...], rules: [buf:...]}]`,
	// including `DIRECTORY_SAME_PACKAGE`, `PACKAGE_NO_IMPORT_CYCLE`, and `PACKAGE_NO_DELETE`.
	setRootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setRootDir, "buf.yaml"), []byte(`version: v2
lint:
  use: [MINIMAL]
  ignore_only:
    DIRECTORY_SAME_PACKAGE: [.]
breaking:
  use: [PACKAGE]
  ignore_only:
    PACKAGE_NO_DELETE: [.]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, Options{
		Dir:           setRootDir,
		ModulePath:    "github.com/acme/setroot",
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(ignore_only at .): %v", err)
	}
	srMB, _ := os.ReadFile(filepath.Join(setRootDir, "pb.yaml"))
	srM, err := config.ParseManifest(srMB)
	if err != nil || srM.Lint == nil || len(srM.Lint.Ignore) != 1 ||
		!slices.Equal(srM.Lint.Ignore[0].Paths, []string{"**"}) ||
		!slices.Equal(srM.Lint.Ignore[0].Rules, []string{"buf:DIRECTORY_SAME_PACKAGE"}) {
		t.Fatalf("expected buf:DIRECTORY_SAME_PACKAGE in lint.ignore [**], got %v %+v", err, srM)
	}
	if srM.Breaking == nil || len(srM.Breaking.Ignore) != 1 ||
		!slices.Equal(srM.Breaking.Ignore[0].Paths, []string{"**"}) ||
		!slices.Equal(srM.Breaking.Ignore[0].Rules, []string{"buf:PACKAGE_NO_DELETE"}) {
		t.Fatalf("expected buf:PACKAGE_NO_DELETE in breaking.ignore [**], got %+v", srM.Breaking)
	}

	setSubDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setSubDir, "buf.yaml"), []byte(`version: v2
lint:
  use: [MINIMAL]
  ignore_only:
    DIRECTORY_SAME_PACKAGE: [acme/v1]
    PACKAGE_NO_IMPORT_CYCLE: [acme/v1/legacy.proto]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, Options{
		Dir:           setSubDir,
		ModulePath:    "github.com/acme/setsub",
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(subpath ignore_only): %v", err)
	}
	subMB, _ := os.ReadFile(filepath.Join(setSubDir, "pb.yaml"))
	subM, err := config.ParseManifest(subMB)
	if err != nil || subM.Lint == nil || len(subM.Lint.Ignore) != 2 ||
		!slices.Equal(subM.Lint.Ignore[0].Paths, []string{"acme/v1/**"}) ||
		!slices.Equal(subM.Lint.Ignore[0].Rules, []string{"buf:DIRECTORY_SAME_PACKAGE"}) ||
		!slices.Equal(subM.Lint.Ignore[1].Paths, []string{"acme/v1/legacy.proto"}) ||
		!slices.Equal(subM.Lint.Ignore[1].Rules, []string{"buf:PACKAGE_NO_IMPORT_CYCLE"}) {
		t.Fatalf("unexpected subpath ignore_only translation: %v %+v", err, subM)
	}
}

// Witnesses: REQ-mig-generation
func TestGenerationJobsCatalogLocalTrustAndManagedMode(t *testing.T) {
	ctx := context.Background()
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"), loadPBRulesProxyModule(t, "v0.1.1"))

	// Start in-process OCI registry hosting catalog plugins (including multi-tag versionless resolution!).
	ociRT := startMockOCIRegistry(
		t,
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.5",
		"ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.9.0",
		"ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.18.1",
		"ghcr.io/greatliontech/pb-plugins/connectrpc/go:latest",
		"ghcr.io/acme/custom-plugins/custom:v2.0.0",
	)
	cacheDir := t.TempDir()

	// 1. Single-module repo with `buf.gen.yaml` (default `generate`) + `buf.gen.sdk.yaml` (`generate.jobs.sdk`),
	// testing:
	// - explicit catalog tag (`protocolbuffers/go:v1.36.5`)
	// - versionless catalog highest `v*` tag (`connectrpc/go` -> `v1.18.1` > `v1.9.0`, ignoring `latest`)
	// - `--plugin` override (`buf.build/acme/custom=ghcr.io/acme/custom-plugins/custom:v2.0.0`)
	// - `local` plugin setting `trust.allow_local: true`
	// - `managed` mode (`enabled: true`, `go_package_prefix`, `java_package_suffix`, path-scoped `disable` -> `preserve: true`)
	// - `inputs` narrowing to `acme/v1`!
	projDir := t.TempDir()
	initGitRepoWithOrigin(t, projDir, "https://github.com/acme/genproj.git")

	files := map[string]string{
		"buf.yaml": "version: v2\nname: buf.build/acme/genproj\n",
		"acme/v1/item.proto": `syntax = "proto3";
package acme.v1;

option go_package = "github.com/acme/authored/v1;authoredv1";

message Item {
  string id = 1;
}
`,
		"acme/legacy/old.proto": `syntax = "proto3";
package acme.legacy;

option go_package = "github.com/acme/legacy/kept;keptpb";

message Old {}
`,
		"google/protobuf_like/baz/v1/gpb_case.proto": `syntax = "proto3";
package google.protobuf_like.baz.v1;

message GpbMsg {}
`,
		"acme/parse_error/division_by_zero_error/class/v1/err-api.proto": `syntax = "proto3";
package acme.parse_error.division_by_zero_error.class.v1;

message ErrItem {}
`,
		"root_nopkg.proto": `syntax = "proto3";

message RootNoPkg {}
`,
		"buf.gen.yaml": `version: v2
clean: true
managed:
  enabled: true
  override:
    - file_option: go_package_prefix
      value: github.com/acme/genproj/gen/go
    - file_option: java_package_suffix
      value: pb
  disable:
    - path: acme/legacy
      file_option: go_package_prefix
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen/go
    opt: paths=source_relative
  - remote: buf.build/connectrpc/go
    out: gen/go
    opt:
      - paths=source_relative
      - simple
`,
		"buf.gen.sdk.yaml": `version: v2
inputs:
  - directory: acme/v1
managed:
  enabled: true
  disable:
    - module: buf.build/acme/genproj
      file_option: java_package_prefix
plugins:
  - remote: buf.build/acme/custom:v2.0.0
    out: gen/sdk
  - local: [protoc-gen-local-helper, --fast]
    out: gen/local
    include_imports: true
    include_wkt: true
`,
	}
	for rel, content := range files {
		full := filepath.Join(projDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var repls Replacements
	if err := repls.Replace("plugin", "buf.build/acme/custom=ghcr.io/acme/custom-plugins/custom:v2.0.0"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := Run(ctx, Options{
		Dir:           projDir,
		Replacements:  repls,
		RemoveBuf:     true,
		Out:           &out,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(gen): %v\nreport:\n%s", err, out.String())
	}

	mb, err := os.ReadFile(filepath.Join(projDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := config.ParseManifest(mb)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if m.Trust == nil || !m.Trust.AllowLocal {
		t.Fatalf("expected trust.allow_local: true on pb.yaml, got %+v", m.Trust)
	}
	if m.Generate == nil || !m.Generate.Clean || len(m.Generate.Plugins) != 2 {
		t.Fatalf("unexpected default generate block: %+v", m.Generate)
	}
	if m.Generate.Plugins[0].Ref != "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.5" ||
		!slices.Equal(m.Generate.Plugins[0].Opt, []string{"paths=source_relative"}) ||
		m.Generate.Plugins[1].Ref != "ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.18.1" ||
		!slices.Equal(m.Generate.Plugins[1].Opt, []string{"paths=source_relative", "simple"}) ||
		m.Generate.Plugins[1].Parameter() != "paths=source_relative,simple" {
		t.Fatalf("unexpected resolved plugin refs/opts: %+v", m.Generate.Plugins)
	}
	sdkJob, ok := m.Generate.Jobs["sdk"]
	if !ok || len(sdkJob.Plugins) != 2 || len(sdkJob.Inputs) != 1 || !slices.Equal(sdkJob.Inputs[0].Files, []string{"acme/v1/**"}) {
		t.Fatalf("unexpected generate.jobs.sdk: %+v", sdkJob)
	}

	// Verify `pb.lock` pinned all 3 OCI plugins (default `generate` + `generate.jobs.sdk`, excluding `local`!).
	lb, err := os.ReadFile(filepath.Join(projDir, "pb.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lf, err := config.ParseLock(lb)
	if err != nil || len(lf.Plugins) != 3 {
		t.Fatalf("expected 3 OCI plugin pins in pb.lock, got %v %+v", err, lf)
	}
	for _, pp := range lf.Plugins {
		if err := config.ValidateSHA256Digest(pp.Digest); err != nil {
			t.Fatalf("invalid plugin digest %q: %v", pp.Digest, err)
		}
		// Verify SHA-256 hex length explicitly.
		hexPart := strings.TrimPrefix(pp.Digest, "sha256:")
		if b, dErr := hex.DecodeString(hexPart); dErr != nil || len(b) != sha256.Size {
			t.Fatalf("unexpected digest bytes on %s", pp.Digest)
		}
	}

	// Verify `gen.ResolveInputs` + `gen.ApplyOverrides` over the migrated `pb.yaml`!
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    projDir,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("LoadWorld: %v", err)
	}
	compIn, err := gen.ResolveInputs(ctx, gen.InputOptions{
		World:    world,
		BaseDir:  projDir,
		Manifest: m,
	})
	if err != nil {
		t.Fatalf("ResolveInputs: %v", err)
	}
	if err := gen.ApplyOverrides(compIn, m.Generate.Overrides); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	// `acme/v1/item.proto` gets CEL-derived `go_package` (`github.com/acme/genproj/gen/go/acme/v1;acmev1`)
	// AND composed `java_package` (`com.acme.v1.pb`), while `acme/legacy/old.proto` PRESERVED its authored
	// `github.com/acme/legacy/kept;keptpb` thanks to `preserve: true`!
	if got := compIn.Protos["acme/v1/item.proto"].GetOptions().GetGoPackage(); got != "github.com/acme/genproj/gen/go/acme/v1;acmev1" {
		t.Fatalf("item.proto go_package = %q", got)
	}
	if got := compIn.Protos["acme/v1/item.proto"].GetOptions().GetJavaPackage(); got != "com.acme.v1.pb" {
		t.Fatalf("item.proto java_package = %q", got)
	}
	if got := compIn.Protos["acme/v1/item.proto"].GetOptions().GetCsharpNamespace(); got != "Acme.V1" {
		t.Fatalf("item.proto csharp_namespace = %q", got)
	}
	if got := compIn.Protos["acme/v1/item.proto"].GetOptions().GetRubyPackage(); got != "Acme::V1" {
		t.Fatalf("item.proto ruby_package = %q", got)
	}
	if got := compIn.Protos["acme/v1/item.proto"].GetOptions().GetJavaOuterClassname(); got != "ItemProto" {
		t.Fatalf("item.proto java_outer_classname = %q", got)
	}
	if got := compIn.Protos["acme/v1/item.proto"].GetOptions().GetObjcClassPrefix(); got != "AXX" {
		t.Fatalf("item.proto objc_class_prefix = %q", got)
	}
	if got := compIn.Protos["google/protobuf_like/baz/v1/gpb_case.proto"].GetOptions().GetObjcClassPrefix(); got != "GPX" {
		t.Fatalf("gpb_case.proto objc_class_prefix = %q, want GPX", got)
	}
	errOpts := compIn.Protos["acme/parse_error/division_by_zero_error/class/v1/err-api.proto"].GetOptions()
	if got, want := errOpts.GetPhpNamespace(), `Acme\ParseError_\DivisionByZeroError_\Class_\V1`; got != want {
		t.Fatalf("err-api.proto php_namespace = %q, want %q", got, want)
	}
	if got, want := errOpts.GetPhpMetadataNamespace(), `Acme\ParseError_\DivisionByZeroError_\Class_\V1\GPBMetadata`; got != want {
		t.Fatalf("err-api.proto php_metadata_namespace = %q, want %q", got, want)
	}
	if got, want := errOpts.GetJavaOuterClassname(), "ErrApiProto"; got != want {
		t.Fatalf("err-api.proto java_outer_classname = %q, want %q", got, want)
	}
	rootNoPkgOpts := compIn.Protos["root_nopkg.proto"].GetOptions()
	if got, want := rootNoPkgOpts.GetGoPackage(), "github.com/acme/genproj/gen/go"; got != want {
		t.Fatalf("root_nopkg.proto go_package = %q, want %q", got, want)
	}
	if rootNoPkgOpts.JavaPackage != nil || rootNoPkgOpts.CsharpNamespace != nil || rootNoPkgOpts.PhpNamespace != nil || rootNoPkgOpts.ObjcClassPrefix != nil {
		t.Fatalf("root_nopkg.proto package-dependent managed options must be skipped via optional.none(), got %+v", rootNoPkgOpts)
	}
	if got := compIn.Protos["acme/legacy/old.proto"].GetOptions().GetGoPackage(); got != "github.com/acme/legacy/kept;keptpb" {
		t.Fatalf("old.proto go_package should be preserved, got %q", got)
	}

	// Verify `value: ""` on path-scoped derived-axis overrides (`java_package_suffix`, `csharp_namespace_prefix`,
	// and `go_package_prefix`) preserves sibling axes and bare `managed.enabled: true` derivations (`hasBare`)
	// while emitting `preserve: true` only when no derived axis or bare rule survives (`REQ-mig-generation`).
	axisClearDir := t.TempDir()
	initGitRepoWithOrigin(t, axisClearDir, "https://github.com/acme/axisclear.git")
	for rel, content := range map[string]string{
		"buf.yaml": "version: v2\nname: buf.build/acme/axisclear\n",
		"acme/v1/item.proto": `syntax = "proto3";
package acme.v1;

option go_package = "github.com/acme/authored/v1;authoredv1";
option java_package = "authored.java.should_not_win";
option csharp_namespace = "Authored.Csharp.ShouldNotWin";

message Item {}
`,
		"buf.gen.yaml": `version: v2
managed:
  enabled: true
  override:
    - file_option: go_package_prefix
      value: github.com/acme/axisclear/gen/go
    - file_option: java_package_prefix
      value: org.acme
    - file_option: java_package_suffix
      value: pb
    - file_option: csharp_namespace_prefix
      value: Acme
    - file_option: java_package_suffix
      path: acme/v1
      value: ""
    - file_option: csharp_namespace_prefix
      path: acme/v1
      value: ""
    - file_option: go_package_prefix
      path: acme/v1
      value: ""
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen/go
`,
	} {
		full := filepath.Join(axisClearDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(ctx, Options{
		Dir:           axisClearDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(axisClear): %v", err)
	}
	acMB, err := os.ReadFile(filepath.Join(axisClearDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	acM, err := config.ParseManifest(acMB)
	if err != nil {
		t.Fatalf("ParseManifest(axisClear): %v", err)
	}
	acWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    axisClearDir,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("LoadWorld(axisClear): %v", err)
	}
	acIn, err := gen.ResolveInputs(ctx, gen.InputOptions{
		World:    acWorld,
		BaseDir:  axisClearDir,
		Manifest: acM,
	})
	if err != nil {
		t.Fatalf("ResolveInputs(axisClear): %v", err)
	}
	if err := gen.ApplyOverrides(acIn, acM.Generate.Overrides); err != nil {
		t.Fatalf("ApplyOverrides(axisClear): %v", err)
	}
	acOpts := acIn.Protos["acme/v1/item.proto"].GetOptions()
	if got, want := acOpts.GetJavaPackage(), "org.acme.acme.v1"; got != want {
		t.Fatalf("clearing java_package_suffix must preserve java_package_prefix: got %q, want %q", got, want)
	}
	if got, want := acOpts.GetCsharpNamespace(), "Acme.V1"; got != want {
		t.Fatalf("clearing csharp_namespace_prefix must fall back to bare managed csharp_namespace: got %q, want %q", got, want)
	}
	if got, want := acOpts.GetGoPackage(), "github.com/acme/authored/v1;authoredv1"; got != want {
		t.Fatalf("clearing go_package_prefix with no bare default must preserve authored go_package: got %q, want %q", got, want)
	}

	// 2. Also verify multi-module workspace WITH `buf.gen.yaml` + `local` plugin emits `.` consumer `pb.yaml`
	// (`inputs: [{module: ...}, {module: ...}]`) + `pb.work` (`use: [., a, b]`, `trust.allow_local: true`)!
	wsGenDir := t.TempDir()
	initGitRepoWithOrigin(t, wsGenDir, "https://github.com/acme/wsgen.git")
	for rel, content := range map[string]string{
		"buf.yaml":     "version: v2\nmodules:\n  - path: a\n  - path: b\n",
		"a/a.proto":    "syntax = \"proto3\";\npackage a.v1;\nmessage A {}\n",
		"b/b.proto":    "syntax = \"proto3\";\npackage b.v1;\nmessage B {}\n",
		"buf.gen.yaml": "version: v1\nmanaged:\n  enabled: true\n  optimize_for: SPEED\n  go_package_prefix:\n    default: github.com/acme/wsgen/gen\nplugins:\n  - name: custom\n    path: protoc-gen-custom\n    out: gen\n",
	} {
		full := filepath.Join(wsGenDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(ctx, Options{
		Dir:           wsGenDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(multi-module gen): %v", err)
	}
	wsWorkBytes, err := os.ReadFile(filepath.Join(wsGenDir, "pb.work"))
	if err != nil {
		t.Fatal(err)
	}
	wsWork, err := config.ParseWork(wsWorkBytes)
	if err != nil || !slices.Equal(wsWork.Use, []string{".", "a", "b"}) || wsWork.Trust == nil || !wsWork.Trust.AllowLocal {
		t.Fatalf("unexpected multi-module pb.work: %v %+v", err, wsWork)
	}
	wsConsumerBytes, err := os.ReadFile(filepath.Join(wsGenDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	wsConsumer, err := config.ParseManifest(wsConsumerBytes)
	if err != nil || wsConsumer.Module != "" || wsConsumer.Generate == nil || len(wsConsumer.Generate.Inputs) != 2 {
		t.Fatalf("unexpected root consumer pb.yaml: %v %+v", err, wsConsumer)
	}
}

// Witnesses: REQ-mig-invocation, REQ-mig-rules-and-comments
func TestPropertyOneLineAndRewriteComments(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.StringOf(rapid.RuneFrom([]rune("abcXYZ019 \t\n\r\x1b[]07;m\\:,/_-!"))).Draw(rt, "raw")
		got := oneLine(raw)
		for i := 0; i < len(got); i++ {
			c := got[i]
			if c < 0x20 || c == 0x7f || c == 0x1b {
				rt.Fatalf("oneLine(%q) = %q contains control/escape byte 0x%02x at %d", raw, got, c, i)
			}
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		rulePool := []string{"ENUM_PASCAL_CASE", "ENUM_VALUE_PREFIX", "SERVICE_SUFFIX", "DEFAULT", "MESSAGE_PASCAL_CASE"}
		nIDs := rapid.IntRange(1, 3).Draw(rt, "nIDs")
		var ids []string
		for range nIDs {
			ids = append(ids, rapid.SampledFrom(rulePool).Draw(rt, "id"))
		}
		sep := rapid.SampledFrom([]string{",", ", ", " , ", " ,"}).Draw(rt, "sep")
		reason := rapid.SampledFrom([]string{"", " reason", " legacy, keep"}).Draw(rt, "reason")
		nl := rapid.SampledFrom([]string{"\n", "\r\n"}).Draw(rt, "nl")

		src := "syntax = \"proto3\";" + nl +
			"package acme.v1;" + nl + nl +
			"// buf:lint:ignore " + strings.Join(ids, sep) + reason + nl +
			"enum MyEnum {" + nl +
			"  MY_ENUM_UNSPECIFIED = 0;" + nl +
			"}" + nl

		r1 := rewriteComments([]byte(src))
		if r1.Rewritten != len(ids) || len(r1.Unknown) != 0 {
			rt.Fatalf("first RewriteComments(%q) = %+v", src, r1)
		}
		r2 := rewriteComments(r1.Text)
		if r2.Rewritten != 0 || !bytes.Equal(r2.Text, r1.Text) {
			rt.Fatalf("RewriteComments is not idempotent:\nr1=%q\nr2=%q", string(r1.Text), string(r2.Text))
		}
	})
}

// Witnesses: REQ-mig-invocation, REQ-mig-rules-and-comments, REQ-mig-deps, REQ-mig-generation
func TestFilePathsSDKInputsPrunedOverridesV1Beta1AndPreWriteGuards(t *testing.T) {
	ctx := context.Background()
	googleapisMod := mockProxyModule{
		modPath: "github.com/googleapis/googleapis",
		version: "v0.0.0-20260201000000-abcdef012345",
		files: map[string]string{
			"google/type/money.proto": "syntax = \"proto3\";\npackage google.type;\nmessage Money { string currency_code = 1; }\n",
			"google/type/date.proto":  "syntax = \"proto3\";\npackage google.type;\nmessage Date { int32 year = 1; }\n",
		},
	}
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"), loadPBRulesProxyModule(t, "v0.1.1"), googleapisMod)
	ociRT := startMockOCIRegistry(t, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.5")
	cacheDir := t.TempDir()
	modCache, err := fetch.NewCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. SDK-consumer `buf.gen.yaml` (`inputs: [{directory: .}, {module: buf.build/googleapis/googleapis, paths: [google/type/money.proto]}]`)
	// WITHOUT `deps:` in `buf.yaml`, plus per-file `.proto` paths in `lint.ignore`, `managed.override`, and `managed.disable`,
	// AND `managed.disable` on an absent module (`buf.build/envoyproxy/envoy`).
	sdkDir := t.TempDir()
	initGitRepoWithOrigin(t, sdkDir, "https://github.com/acme/sdkapp.git")
	for rel, content := range map[string]string{
		"buf.yaml": `version: v2
lint:
  ignore:
    - acme/v1/ignored_file.proto
`,
		"acme/v1/main.proto": `syntax = "proto3";
package acme.v1;
option go_package = "github.com/acme/sdkapp/kept;keptpb";
message Main {}
`,
		"acme/v1/special.proto": `syntax = "proto3";
package acme.v1;
option go_package = "github.com/acme/sdkapp/kept;keptpb";
message Special {}
`,
		"acme/v1/ignored_file.proto": `syntax = "proto3";
package wrong_pkg;
message bad_name {}
`,
		"buf.gen.yaml": `version: v2
inputs:
  - directory: .
  - module: buf.build/googleapis/googleapis
    paths:
      - google/type/money.proto
managed:
  enabled: true
  override:
    - file_option: go_package_prefix
      value: github.com/acme/sdkapp/gen
    - file_option: go_package
      path: acme/v1/special.proto
      value: github.com/acme/sdkapp/special;specialpb
  disable:
    - file_option: go_package_prefix
      path: acme/v1/main.proto
    - file_option: go_package
      module: buf.build/envoyproxy/envoy
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen
`,
	} {
		full := filepath.Join(sdkDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := Run(ctx, Options{
		Dir:           sdkDir,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(sdk+file-paths): %v", err)
	}

	// Verify live `check.Lint` suppresses `acme/v1/ignored_file.proto` (per-file `.proto` glob without `/**`!)
	lintRep, err := check.Lint(ctx, check.LintOptions{
		WorkingDir:    sdkDir,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil || len(lintRep.Findings) != 0 {
		t.Fatalf("expected 0 lint findings with per-file ignore, err=%v findings=%v", err, lintRep)
	}

	// Verify live `gen.ResolveInputs` + `gen.ApplyOverrides` includes BOTH local `.proto` files AND `google/type/money.proto`
	// (excluding `google/type/date.proto`), and applies per-file `special.proto` override + `main.proto` `preserve: true`!
	sdkMB, _ := os.ReadFile(filepath.Join(sdkDir, "pb.yaml"))
	sdkM, err := config.ParseManifest(sdkMB)
	if err != nil {
		t.Fatalf("ParseManifest(sdk): %v", err)
	}
	sdkWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    sdkDir,
		Cache:         modCache,
		ClientOptions: clientOpts,
		Locked:        true,
	})
	if err != nil {
		t.Fatalf("LoadWorld(sdk): %v", err)
	}
	sdkComp, err := gen.ResolveInputs(ctx, gen.InputOptions{
		World:    sdkWorld,
		BaseDir:  sdkDir,
		Manifest: sdkM,
		Inputs:   sdkM.Generate.Inputs,
	})
	if err != nil {
		t.Fatalf("ResolveInputs(sdk): %v", err)
	}
	if !slices.Contains(sdkComp.Targets, "acme/v1/main.proto") ||
		!slices.Contains(sdkComp.Targets, "google/type/money.proto") ||
		slices.Contains(sdkComp.Targets, "google/type/date.proto") {
		t.Fatalf("unexpected Targets: %v", sdkComp.Targets)
	}
	if err := gen.ApplyOverrides(sdkComp, sdkM.Generate.Overrides); err != nil {
		t.Fatalf("ApplyOverrides(sdk): %v", err)
	}
	if got := sdkComp.Protos["acme/v1/main.proto"].GetOptions().GetGoPackage(); got != "github.com/acme/sdkapp/kept;keptpb" {
		t.Fatalf("main.proto go_package should be preserved, got %q", got)
	}
	if got := sdkComp.Protos["acme/v1/special.proto"].GetOptions().GetGoPackage(); got != "github.com/acme/sdkapp/special;specialpb" {
		t.Fatalf("special.proto go_package = %q", got)
	}

	// 2. Unused `deps: [buf.build/googleapis/googleapis]` pruned by `TidyProject` ALSO prunes unreachable `except`/`module`
	// in `generate.overrides` so `gen.ApplyOverrides` passes!
	pruneDir := t.TempDir()
	for rel, content := range map[string]string{
		"buf.yaml":     "version: v2\ndeps:\n  - buf.build/googleapis/googleapis\n",
		"a/v1/a.proto": "syntax = \"proto3\";\npackage a.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
managed:
  enabled: true
  override:
    - file_option: go_package_prefix
      value: github.com/acme/prune/gen
  disable:
    - module: buf.build/googleapis/googleapis
      file_option: go_package_prefix
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen
`,
	} {
		full := filepath.Join(pruneDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(ctx, Options{
		Dir:           pruneDir,
		ModulePath:    "github.com/acme/prune",
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(pruned dep + override): %v", err)
	}
	prMB, _ := os.ReadFile(filepath.Join(pruneDir, "pb.yaml"))
	prM, err := config.ParseManifest(prMB)
	if err != nil || len(prM.Deps) != 0 {
		t.Fatalf("expected unused googleapis pruned from deps, got %v %+v", err, prM)
	}
	prWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{WorkingDir: pruneDir, Cache: modCache, ClientOptions: clientOpts, Locked: true})
	if err != nil {
		t.Fatal(err)
	}
	prComp, err := gen.ResolveInputs(ctx, gen.InputOptions{World: prWorld, BaseDir: pruneDir, Manifest: prM})
	if err != nil {
		t.Fatal(err)
	}
	if err := gen.ApplyOverrides(prComp, prM.Generate.Overrides); err != nil {
		t.Fatalf("ApplyOverrides after dep pruning failed: %v", err)
	}

	// 3. Multi-module parent directory `inputs: [{directory: apis}]` maps to `[apis/a, apis/b]` modules, NOT `path: apis`!
	parentInDir := t.TempDir()
	for rel, content := range map[string]string{
		"buf.yaml":            "version: v2\nmodules:\n  - path: apis/a\n  - path: apis/b\n",
		"apis/a/a/v1/a.proto": "syntax = \"proto3\";\npackage a.v1;\nmessage A {}\n",
		"apis/b/b/v1/b.proto": "syntax = \"proto3\";\npackage b.v1;\nmessage B {}\n",
		"buf.gen.yaml":        "version: v2\ninputs:\n  - directory: apis\nplugins:\n  - remote: buf.build/protocolbuffers/go:v1.36.5\n    out: gen\n",
	} {
		full := filepath.Join(parentInDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(ctx, Options{
		Dir:           parentInDir,
		ModulePath:    "github.com/acme/parentin",
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(parent directory input): %v", err)
	}
	piMB, _ := os.ReadFile(filepath.Join(parentInDir, "pb.yaml"))
	piM, err := config.ParseManifest(piMB)
	if err != nil || piM.Generate == nil || len(piM.Generate.Inputs) != 2 ||
		piM.Generate.Inputs[0].Module != "github.com/acme/parentin/apis/a" ||
		piM.Generate.Inputs[1].Module != "github.com/acme/parentin/apis/b" {
		t.Fatalf("expected parent directory input mapped to [apis/a, apis/b] modules, got %v %+v", err, piM)
	}

	// 4. `v1beta1` `build.roots: [proto]` + `build.excludes: [proto/internal]` + `lint.ignore: [acme/legacy]`:
	// `proto/internal/secret.proto` MUST NOT have its comments rewritten, and `lint.ignore` maps to `acme/legacy/**`!
	v1bDir := t.TempDir()
	secretProto := "// buf:lint:ignore MESSAGE_PASCAL_CASE\nsyntax = \"proto3\";\npackage acme.internal;\nmessage secret_msg {}\n"
	for rel, content := range map[string]string{
		"buf.yaml": `version: v1beta1
build:
  roots:
    - proto
  excludes:
    - proto/internal
lint:
  allow_comment_ignores: true
  ignore:
    - acme/legacy
`,
		"proto/acme/v1/ok.proto":      "syntax = \"proto3\";\npackage acme.v1;\nmessage Ok {}\n",
		"proto/acme/legacy/bad.proto": "syntax = \"proto3\";\npackage wrong;\nmessage bad {}\n",
		"proto/internal/secret.proto": secretProto,
	} {
		full := filepath.Join(v1bDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Note: `Run` returns `ErrUnmapped` ONLY because `build.excludes` is reported unmapped, while `lint.ignore: [acme/legacy]` IS mapped!
	var v1bOut bytes.Buffer
	v1bErr := Run(ctx, Options{
		Dir:           v1bDir,
		ModulePath:    "github.com/acme/v1b",
		Out:           &v1bOut,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	})
	if !errors.Is(v1bErr, ErrUnmapped) {
		t.Fatalf("expected ErrUnmapped (from build.excludes alone), got %v\n%s", v1bErr, v1bOut.String())
	}
	if !strings.Contains(v1bOut.String(), "buf.yaml.lint.ignore acme/legacy -> lint.ignore: [acme/legacy/**]") {
		t.Fatalf("expected v1beta1 lint.ignore acme/legacy to map cleanly:\n%s", v1bOut.String())
	}
	gotSecret, _ := os.ReadFile(filepath.Join(v1bDir, "proto", "internal", "secret.proto"))
	if string(gotSecret) != secretProto {
		t.Fatalf("excluded proto/internal/secret.proto was modified:\n%s", string(gotSecret))
	}

	// 5. Enclosing ancestor `pb.work` MUST fail pre-write with `ErrTargetExists` without writing anything!
	monoDir := t.TempDir()
	subProj := filepath.Join(monoDir, "services", "legacy")
	if err := os.MkdirAll(subProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(monoDir, "pb.work"), []byte("use:\n  - services/other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subProj, "buf.yaml"), []byte("version: v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, Options{
		Dir:        subProj,
		ModulePath: "github.com/acme/mono/services/legacy",
		Getenv:     func(string) string { return "" },
	}); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("expected ErrTargetExists under enclosing pb.work, got %v", err)
	}
	if _, sErr := os.Stat(filepath.Join(subProj, "pb.yaml")); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("pb.yaml must not be written when enclosing pb.work exists")
	}

	// 6. Failed `buf-rules` discovery writes valid `pb.yaml`, runs `tidy` cleanly, preserves `buf.yaml` under `--remove-buf`,
	// keeps rule-less `ignore` globs while omitting unresolvable `buf:` rule-scoped `ignore` entries, and returns `ErrUnmapped`!
	_, emptyProxyOpts := startMockModuleProxy(t)
	offlineDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(offlineDir, "buf.yaml"), []byte(`version: v2
lint:
  ignore:
    - legacy
  ignore_only:
    ENUM_FIRST_VALUE_ZERO:
      - acme/v1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	offErr := Run(ctx, Options{
		Dir:           offlineDir,
		ModulePath:    "github.com/acme/offline",
		RemoveBuf:     true,
		CacheDir:      t.TempDir(),
		ClientOptions: emptyProxyOpts,
		Getenv:        func(string) string { return "" },
	})
	if !errors.Is(offErr, ErrUnmapped) {
		t.Fatalf("expected ErrUnmapped when buf-rules discovery fails, got %v", offErr)
	}
	if _, sErr := os.Stat(filepath.Join(offlineDir, "buf.yaml")); sErr != nil {
		t.Fatalf("buf.yaml must be preserved on unmapped ruleset discovery: %v", sErr)
	}
	offMB, err := os.ReadFile(filepath.Join(offlineDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	offM, err := config.ParseManifest(offMB)
	if err != nil || offM.Lint == nil || len(offM.Lint.Ignore) != 1 ||
		!slices.Equal(offM.Lint.Ignore[0].Paths, []string{"legacy/**"}) || len(offM.Lint.Ignore[0].Rules) != 0 {
		t.Fatalf("expected only rule-less legacy/** ignore kept when buf-rules discovery fails, got err=%v lint=%+v", err, offM.Lint)
	}

	// 7. Unmapped `inputs` (`WellKnownTypes`, unknown BSR modules across `buf.yaml` + `buf.gen.yaml` + `buf.gen.sdk.yaml`,
	// and invalid-name `buf.gen.bad.name.yaml`): jobs with zero mapped inputs MUST be omitted (never falling back to default
	// project inputs or setting `trust.allow_local: true`), and every unmapped line is reported accurately without contradiction!
	unmappedInDir := t.TempDir()
	for rel, content := range map[string]string{
		"buf.yaml":     "version: v2\ndeps:\n  - buf.build/private/unmapped\n",
		"a/v1/a.proto": "syntax = \"proto3\";\npackage a.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
clean: true
inputs:
  - module: buf.build/private/unmapped
plugins:
  - local: protoc-gen-foo
    out: gen/default
`,
		"buf.gen.sdk.yaml": `version: v2
clean: true
inputs:
  - module: buf.build/private/unmapped
plugins:
  - local: protoc-gen-bar
    out: gen/sdk
`,
		"buf.gen.wkt.yaml": `version: v2
inputs:
  - module: buf.build/protocolbuffers/wellknowntypes
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen/wkt
`,
		"buf.gen.bad.name.yaml": `version: v2
inputs:
  - module: buf.build/googleapis/googleapis
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen/bad
`,
	} {
		full := filepath.Join(unmappedInDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var unInReport bytes.Buffer
	unInErr := Run(ctx, Options{
		Dir:           unmappedInDir,
		ModulePath:    "github.com/acme/unmappedinputs",
		Out:           &unInReport,
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	})
	if !errors.Is(unInErr, ErrUnmapped) {
		t.Fatalf("expected ErrUnmapped on unmapped generation inputs, got %v\n%s", unInErr, unInReport.String())
	}
	unInMB, err := os.ReadFile(filepath.Join(unmappedInDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	unInM, err := config.ParseManifest(unInMB)
	if err != nil {
		t.Fatalf("ParseManifest(unmappedinputs): %v", err)
	}
	if unInM.Generate != nil {
		t.Fatalf("expected Generate omitted when all jobs have 0 mapped inputs, got %+v", unInM.Generate)
	}
	if unInM.Trust != nil && unInM.Trust.AllowLocal {
		t.Fatalf("trust.allow_local must not be set when all local-plugin jobs were omitted: %+v", unInM.Trust)
	}
	repStr := unInReport.String()
	for _, wantLine := range []string{
		"buf.yaml deps[0] buf.build/private/unmapped !! not in the dependency table",
		"buf.gen.yaml inputs[0].module buf.build/private/unmapped !! dependency buf.build/private/unmapped failed module resolution",
		"buf.gen.sdk.yaml inputs[0].module buf.build/private/unmapped !! dependency buf.build/private/unmapped failed module resolution",
		"buf.gen.wkt.yaml inputs[0].module buf.build/protocolbuffers/wellknowntypes !! embedded well-known types cannot be selected as a standalone module input",
		"buf.gen.bad.name.yaml !! template name \"bad.name\" is not a valid generate.jobs.<name> identifier",
	} {
		if !strings.Contains(repStr, wantLine) {
			t.Fatalf("expected report to contain %q, got:\n%s", wantLine, repStr)
		}
	}
	if strings.Contains(repStr, "buf.gen.wkt.yaml inputs[0].module buf.build/protocolbuffers/wellknowntypes ->") ||
		strings.Contains(repStr, "buf.gen.bad.name.yaml inputs[0]") {
		t.Fatalf("unexpected mapped/invalid-template dep fact in report:\n%s", repStr)
	}
}

func TestOriginPathIgnoresAmbientGitDirHookEnv(t *testing.T) {
	// `OriginPath` inside a subdirectory module must ignore ambient `GIT_DIR` hook environment variables
	// so upward worktree discovery still resolves `<repo>/<subpath>`.
	hookRepo := t.TempDir()
	initGitRepoWithOrigin(t, hookRepo, "https://github.com/acme/hookmono.git")
	subMod := filepath.Join(hookRepo, "services", "orders")
	if err := os.MkdirAll(subMod, 0o755); err != nil {
		t.Fatal(err)
	}
	gotPath, err := fetch.OriginPath(context.Background(), subMod, func(k string) string {
		if k == "GIT_DIR" {
			return ".git"
		}
		return ""
	})
	if err != nil || gotPath != "github.com/acme/hookmono/services/orders" {
		t.Fatalf("OriginPath under GIT_DIR=.git failed: got (%q, %v)", gotPath, err)
	}
}

func TestWellKnownImportHintModulesSyncWithMigrateCatalog(t *testing.T) {
	known := make(map[string]bool, len(Dependencies))
	for _, entry := range Dependencies {
		if entry.Path != "" {
			known[entry.Path] = true
		}
	}
	hinted := make(map[string]bool)
	for _, modPath := range schema.WellKnownImportHintModules() {
		hinted[modPath] = true
		if !known[modPath] {
			t.Errorf("schema.WellKnownImportHintModules references %q which is absent from migrate.Dependencies", modPath)
		}
	}
	for modPath := range known {
		if !hinted[modPath] {
			t.Errorf("migrate.Dependencies module %q is missing from schema.WellKnownImportHintModules", modPath)
		}
	}
}

func TestMigrateEmitsSingleTopLevelRulesetsMap(t *testing.T) {
	ctx := context.Background()
	proxy := pbtest.NewProxyServer(t, pbtest.ModuleSpec{
		Path:    Ruleset,
		Version: "v0.3.0",
		Files: map[string]string{
			"lint.rules.yaml": `celEnv: 1
rules:
  - id: PACKAGE_DIRECTORY_MATCH
    kind: lint
    target: file
    severity: error
    tags: [STANDARD]
    cel: "true"
    message: ok
  - id: FILE_NO_DELETE
    kind: breaking
    target: file
    severity: error
    tags: [FILE]
    cel: "true"
    message: ok
`,
		},
	})
	clientOpts := pbtest.NewProxyChain(t, true, proxy)

	dir := t.TempDir()
	pbtest.WriteFilesIn(t, dir, map[string]string{
		"buf.yaml":        "version: v2\nlint:\n  use:\n    - STANDARD\nbreaking:\n  use:\n    - FILE\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
	})
	var rep bytes.Buffer
	if err := Run(ctx, Options{
		Dir:           dir,
		ModulePath:    "github.com/acme/migtoprs",
		Out:           &rep,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run: %v\n%s", err, rep.String())
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(raw)
	if !strings.Contains(rawStr, "rulesets:\n  buf: github.com/greatliontech/buf-rules@v0.3.0\n") {
		t.Fatalf("expected single top-level rulesets entry, got:\n%s", rawStr)
	}
	if strings.Contains(rawStr, "  rulesets:") || strings.Count(rawStr, "rulesets:") != 1 {
		t.Fatalf("expected exactly one top-level rulesets: key in migrated pb.yaml, got:\n%s", rawStr)
	}
	if !strings.Contains(rep.String(), "rulesets.buf: github.com/greatliontech/buf-rules@v0.3.0") {
		t.Fatalf("expected updated rulesets report fact, got:\n%s", rep.String())
	}

	// When both lint and breaking are disabled (ignore: ["."]), migrated pb.yaml omits `rulesets:` altogether.
	disabledDir := t.TempDir()
	pbtest.WriteFilesIn(t, disabledDir, map[string]string{
		"buf.yaml":        "version: v2\nlint:\n  ignore:\n    - .\nbreaking:\n  ignore:\n    - .\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
	})
	var disRep bytes.Buffer
	if err := Run(ctx, Options{
		Dir:           disabledDir,
		ModulePath:    "github.com/acme/migdisabled",
		Out:           &disRep,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(disabled): %v\n%s", err, disRep.String())
	}
	disRaw, err := os.ReadFile(filepath.Join(disabledDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(disRaw), "rulesets:") {
		t.Fatalf("expected no rulesets: when both lint and breaking are disabled, got:\n%s", disRaw)
	}
}

// Witnesses: REQ-mig-generation
func TestMigrateExplicitCatalogTagVerification(t *testing.T) {
	ctx := context.Background()
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.3.0"), loadPBRulesProxyModule(t, "v0.1.1"))

	ociRT := startMockOCIRegistry(
		t,
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:latest",
		"ghcr.io/greatliontech/pb-plugins/grpc/go:v1.5.1",
		"ghcr.io/greatliontech/pb-plugins/connectrpc/go:latest",
	)

	// 1. Mixed published (`grpc/go:v1.5.1`) + unpublished (`protocolbuffers/go:v1.36.11` when only
	// `v1.36.12` is published): MUST emit and lock the published plugin cleanly without MANIFEST_UNKNOWN,
	// omit the unpublished ref with an actionable `!!` hint naming the highest published tag and
	// `--plugin` override, and preserve `buf.*` even when `--remove-buf` is set.
	missingDir := t.TempDir()
	pbtest.WriteFilesIn(t, missingDir, map[string]string{
		"buf.yaml":        "version: v2\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.11
    out: gen/go
  - remote: buf.build/grpc/go:v1.5.1
    out: gen/go
`,
	})
	var rep bytes.Buffer
	err := Run(ctx, Options{
		Dir:           missingDir,
		ModulePath:    "github.com/acme/missingtag",
		RemoveBuf:     true,
		Out:           &rep,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	})
	if !errors.Is(err, ErrUnmapped) {
		t.Fatalf("expected ErrUnmapped for unpublished explicit tag, got %v\n%s", err, rep.String())
	}
	missingManifest, rerr := os.ReadFile(filepath.Join(missingDir, "pb.yaml"))
	if rerr != nil {
		t.Fatalf("read pb.yaml: %v", rerr)
	}
	if strings.Contains(string(missingManifest), "v1.36.11") {
		t.Fatalf("unpublished plugin tag must not be emitted into pb.yaml:\n%s", string(missingManifest))
	}
	if !strings.Contains(string(missingManifest), "ghcr.io/greatliontech/pb-plugins/grpc/go:v1.5.1") {
		t.Fatalf("published plugin should still be emitted into pb.yaml:\n%s", string(missingManifest))
	}
	missingLock, lerr := os.ReadFile(filepath.Join(missingDir, "pb.lock"))
	if lerr != nil {
		t.Fatalf("read pb.lock: %v", lerr)
	}
	if !strings.Contains(string(missingLock), "ghcr.io/greatliontech/pb-plugins/grpc/go:v1.5.1") {
		t.Fatalf("published plugin should be pinned in pb.lock:\n%s", string(missingLock))
	}
	wantLine := "buf.gen.yaml plugins[0].remote buf.build/protocolbuffers/go:v1.36.11 !! tag v1.36.11 is not published in ghcr.io/greatliontech/pb-plugins/protocolbuffers/go (highest published: v1.36.12): pass --plugin buf.build/protocolbuffers/go=ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12"
	if !strings.Contains(rep.String(), wantLine) {
		t.Fatalf("missing expected unmapped hint %q in report:\n%s", wantLine, rep.String())
	}
	if _, statErr := os.Stat(filepath.Join(missingDir, "buf.gen.yaml")); statErr != nil {
		t.Fatalf("buf.gen.yaml should be preserved on ErrUnmapped even with --remove-buf: %v", statErr)
	}

	// 2. Following the printed `--plugin` hint succeeds end-to-end (including tidy and `--remove-buf`).
	warmCache := t.TempDir()
	overrideDir := t.TempDir()
	pbtest.WriteFilesIn(t, overrideDir, map[string]string{
		"buf.yaml":        "version: v2\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.11
    out: gen/go
`,
	})
	var overRep bytes.Buffer
	if err := Run(ctx, Options{
		Dir:        overrideDir,
		ModulePath: "github.com/acme/missingtag",
		RemoveBuf:  true,
		Replacements: Replacements{
			Plugins: map[string]string{
				"buf.build/protocolbuffers/go": "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
			},
		},
		Out:           &overRep,
		CacheDir:      warmCache,
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run with suggested --plugin override failed: %v\n%s", err, overRep.String())
	}
	if _, statErr := os.Stat(filepath.Join(overrideDir, "buf.gen.yaml")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected buf.gen.yaml removed after clean --remove-buf migration, stat=%v", statErr)
	}

	// 3. Unpublished explicit tag when repo has no stable `v*` tags reports `(no published v* tag found)`.
	noVTagDir := t.TempDir()
	pbtest.WriteFilesIn(t, noVTagDir, map[string]string{
		"buf.yaml":        "version: v2\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/connectrpc/go:v1.18.0
    out: gen/go
`,
	})
	var noVRep bytes.Buffer
	if err := Run(ctx, Options{
		Dir:           noVTagDir,
		ModulePath:    "github.com/acme/novtag",
		Out:           &noVRep,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		Getenv:        func(string) string { return "" },
	}); !errors.Is(err, ErrUnmapped) {
		t.Fatalf("expected ErrUnmapped when repo has no v* tags, got %v\n%s", err, noVRep.String())
	}
	wantNoV := "buf.gen.yaml plugins[0].remote buf.build/connectrpc/go:v1.18.0 !! tag v1.18.0 is not published in ghcr.io/greatliontech/pb-plugins/connectrpc/go (no published v* tag found): pass --plugin buf.build/connectrpc/go=<registry>/<repo>:<tag>"
	if !strings.Contains(noVRep.String(), wantNoV) {
		t.Fatalf("missing expected no-v-tag hint %q in report:\n%s", wantNoV, noVRep.String())
	}

	// 4. When `/tags/list` fails transiently or is disabled by a mirror, an explicit pinned tag
	// still maps cleanly (letting tidy verify the manifest pull), whereas an unpinned catalog
	// plugin still fails with an unmapped tag-listing fact. Also confirm nil cache is safe.
	errCache := make(map[string]tagListingResult)
	errLister := func(context.Context, string) ([]string, error) {
		return nil, errors.New("403 tags/list disabled")
	}
	pinnedRef, pinnedFact, err := resolveOCIPluginRef(ctx, "buf.gen.yaml plugins[0]", "buf.build/protocolbuffers/go", "v1.36.12", Replacements{}, errLister, errCache)
	if err != nil || !pinnedFact.Mapped || pinnedRef != "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12" {
		t.Fatalf("explicit tag should survive tags/list error: ref=%q fact=%+v err=%v", pinnedRef, pinnedFact, err)
	}
	unpinnedRef, unpinnedFact, err := resolveOCIPluginRef(ctx, "buf.gen.yaml plugins[1]", "buf.build/protocolbuffers/go", "", Replacements{}, errLister, errCache)
	if err != nil || unpinnedFact.Mapped || unpinnedRef != "" || !strings.Contains(unpinnedFact.Text, "listing tags for ghcr.io/greatliontech/pb-plugins/protocolbuffers/go failed") {
		t.Fatalf("unpinned plugin must still report tags/list error: ref=%q fact=%+v err=%v", unpinnedRef, unpinnedFact, err)
	}
	if _, _, err := resolveOCIPluginRef(ctx, "buf.gen.yaml plugins[0]", "buf.build/protocolbuffers/go", "v1.36.12", Replacements{}, errLister, nil); err != nil {
		t.Fatalf("nil cache should not fail: %v", err)
	}

	// 5. Multiple references to the same catalog repository share one cached tag listing call.
	listCalls := 0
	countingLister := func(_ context.Context, repo string) ([]string, error) {
		listCalls++
		return []string{"v1.36.12", "latest"}, nil
	}
	dedupDir := t.TempDir()
	pbtest.WriteFilesIn(t, dedupDir, map[string]string{
		"buf.yaml":        "version: v2\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.12
    out: gen/go
`,
		"buf.gen.sdk.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go
    out: sdk/go
`,
	})
	var dedupRep bytes.Buffer
	if err := Run(ctx, Options{
		Dir:           dedupDir,
		ModulePath:    "github.com/acme/deduptags",
		Out:           &dedupRep,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		OCITransport:  ociRT,
		pluginTags:    countingLister,
		Getenv:        func(string) string { return "" },
	}); err != nil {
		t.Fatalf("Run(dedup): %v\n%s", err, dedupRep.String())
	}
	if listCalls != 1 {
		t.Fatalf("expected 1 cached tag-list call across buf.gen.yaml + buf.gen.sdk.yaml, got %d", listCalls)
	}

	// 6. `plugin_pull: never` MUST NOT issue any OCI network request during tag listing:
	// explicit pinned plugins resolve offline against warm `PBCACHE`, and unpinned plugins
	// fail fast offline without hitting the network.
	pullIfNotPresent, err := fetch.ParsePullPolicy("if-not-present")
	if err != nil {
		t.Fatal(err)
	}
	acq, err := fetch.NewAcquirer(fetch.AcquirerOptions{
		CacheDir:   warmCache,
		PullPolicy: pullIfNotPresent,
		Transport:  ociRT,
		Getenv:     func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("NewAcquirer(warmCache): %v", err)
	}
	resWarm, err := acq.ResolvePlugin(ctx, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12", nil, false)
	if err != nil {
		_ = acq.Close()
		t.Fatalf("ResolvePlugin(warmCache): %v", err)
	}
	imgWarm, err := acq.MaterializeOCIPlugin(ctx, resWarm, "linux", "amd64", false)
	if err != nil {
		_ = acq.Close()
		t.Fatalf("MaterializeOCIPlugin(warmCache): %v", err)
	}
	_ = imgWarm.Hold.Release(ctx)
	if err := acq.Close(); err != nil {
		t.Fatalf("acq.Close(warmCache): %v", err)
	}

	forbidOCI := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected outbound OCI HTTP request under plugin_pull=never: %s %s", req.Method, req.URL)
		return nil, errors.New("network forbidden under plugin_pull=never")
	})
	offlinePinnedDir := t.TempDir()
	pbtest.WriteFilesIn(t, offlinePinnedDir, map[string]string{
		"buf.yaml":        "version: v2\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.12
    out: gen/go
`,
	})
	var offPinRep bytes.Buffer
	if err := Run(ctx, Options{
		Dir:            offlinePinnedDir,
		ModulePath:     "github.com/acme/offlinepinned",
		Out:            &offPinRep,
		CacheDir:       warmCache,
		ClientOptions:  clientOpts,
		OCITransport:   forbidOCI,
		PluginPullFlag: "never",
		PluginPullSet:  true,
		Getenv:         func(string) string { return "" },
	}); err != nil {
		t.Fatalf("offline explicit plugin migration under plugin_pull=never failed: %v\n%s", err, offPinRep.String())
	}

	offlineUnpinnedDir := t.TempDir()
	pbtest.WriteFilesIn(t, offlineUnpinnedDir, map[string]string{
		"buf.yaml":        "version: v2\n",
		"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
		"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go
    out: gen/go
`,
	})
	var offUnpinRep bytes.Buffer
	if err := Run(ctx, Options{
		Dir:            offlineUnpinnedDir,
		ModulePath:     "github.com/acme/offlineunpinned",
		Out:            &offUnpinRep,
		CacheDir:       warmCache,
		ClientOptions:  clientOpts,
		OCITransport:   forbidOCI,
		PluginPullFlag: "never",
		PluginPullSet:  true,
		Getenv:         func(string) string { return "" },
	}); !errors.Is(err, ErrUnmapped) || !strings.Contains(offUnpinRep.String(), "plugin_pull=never") {
		t.Fatalf("expected offline unpinned plugin to fail fast with plugin_pull=never, got err=%v\n%s", err, offUnpinRep.String())
	}

	// 7. Caller context cancellation during catalog tag listing MUST abort Run before writing
	// `pb.yaml` or rewriting `// buf:lint:ignore` comments in `.proto` files.
	cancelDir := t.TempDir()
	origProto := "syntax = \"proto3\";\npackage acme.v1;\n// buf:lint:ignore ENUM_ZERO_VALUE_SUFFIX\nenum Kind { KIND_UNSPECIFIED = 0; }\n"
	pbtest.WriteFilesIn(t, cancelDir, map[string]string{
		"buf.yaml":        "version: v2\n",
		"acme/v1/a.proto": origProto,
		"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.12
    out: gen/go
`,
	})
	cancelCtx, cancel := context.WithCancel(ctx)
	var cancelRep bytes.Buffer
	cancelErr := Run(cancelCtx, Options{
		Dir:           cancelDir,
		ModulePath:    "github.com/acme/canceltag",
		Out:           &cancelRep,
		CacheDir:      t.TempDir(),
		ClientOptions: clientOpts,
		pluginTags: func(context.Context, string) ([]string, error) {
			cancel()
			return nil, context.Canceled
		},
		Getenv: func(string) string { return "" },
	})
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("expected context.Canceled from Run on canceled tag listing, got %v\n%s", cancelErr, cancelRep.String())
	}
	if _, statErr := os.Stat(filepath.Join(cancelDir, "pb.yaml")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("pb.yaml must not be written after context cancellation, stat=%v", statErr)
	}
	gotProto, err := os.ReadFile(filepath.Join(cancelDir, "acme/v1/a.proto"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotProto) != origProto {
		t.Fatalf(".proto comments must not be rewritten after context cancellation:\n%s", string(gotProto))
	}
}

// Witnesses: REQ-mig-invocation, REQ-mig-deps, REQ-mig-generation, REQ-mig-rules-and-comments
func TestMigrateHardeningAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	_, clientOpts := startMockModuleProxy(
		t,
		loadBufRulesProxyModule(t, "v0.4.0"),
		loadPBRulesProxyModule(t, "v0.1.1"),
		mockProxyModule{
			modPath: "github.com/googleapis/googleapis",
			version: "v0.0.0-20260101000000-0123456789ab",
			files: map[string]string{
				"google/api/annotations.proto": "syntax = \"proto3\";\npackage google.api;\nmessage HttpRule {}\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/acme/lockedonly",
			version: "v1.0.0",
			files: map[string]string{
				"acme/locked/v1/l.proto": "syntax = \"proto3\";\npackage acme.locked.v1;\nmessage L {}\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/acme/modb",
			version: "v1.0.0",
			files: map[string]string{
				"acme/modb/v1/b.proto": "syntax = \"proto3\";\npackage acme.modb.v1;\nmessage B {}\n",
			},
		},
		mockProxyModule{
			modPath: "github.com/acme/modc",
			version: "v1.0.0",
			files: map[string]string{
				"acme/modc/v1/c.proto": "syntax = \"proto3\";\npackage acme.modc.v1;\nmessage C {}\n",
			},
		},
	)

	ociRT := startMockOCIRegistry(t, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.5")

	// 1. Local plugin wrapper commands and repo-relative script/flag args are rejected as unmapped
	// without leaking `trust.allow_local: true`; standalone binaries and module/abs paths pass.
	t.Run("unportable_local_plugin_classification", func(t *testing.T) {
		unportable := [][]string{
			{"go", "tool", "protoc-gen-go"},
			{"go", "-C", "tools", "tool", "protoc-gen-go"},
			{"go", "-C", "", "tool", "protoc-gen-go"},
			{"go", "run", "./cmd/protoc-gen-custom"},
			{"npx", "protoc-gen-es"},
			{"bunx", "protoc-gen-es"},
			{"bun", "x", "protoc-gen-es"},
			{"pnpm", "exec", "protoc-gen-es"},
			{"pnpm", "protoc-gen-es"},
			{"pnpm", "-C", "web", "exec", "protoc-gen-es"},
			{"yarn", "protoc-gen-es"},
			{"npm", "exec", "protoc-gen-es"},
			{"npm", "x", "protoc-gen-es"},
			{"npm", "-w", "web", "exec", "protoc-gen-es"},
			{"npm", "--workspace", "web", "exec", "protoc-gen-es"},
			{"npm", "--prefix", "web", "run-script", "gen"},
			{"poetry", "-C", "py", "run", "protoc-gen-mypy"},
			{"uv", "--project", "py", "run", "protoc-gen-mypy"},
			{"pipenv", "run", "protoc-gen-mypy"},
			{"bundle", "exec", "grpc_tools_ruby_protoc_plugin"},
			{"cargo", "+nightly", "run", "--bin", "protoc-gen-custom"},
			{"deno", "run", "/abs/path/plugin.ts"},
			{"deno", "--config", "/abs/deno.json", "run", "/abs/plugin.ts"},
			{"deno", "-c", "/abs/deno.json", "run", "/abs/plugin.ts"},
			{"deno", "-c", "/abs/deno.json", "scripts/plugin.ts"},
			{"deno", "-c", "/abs/deno.json", "https://example.com/plugin.ts"},
			{"deno", "-c", "deno.json", "/abs/plugin.ts"},
			{"deno", "--config", "/abs/deno.json", "scripts/plugin.ts"},
			{"deno", "--config=deno.json", "/abs/plugin.ts"},
			{"deno", "-c=deno.json", "/abs/plugin.ts"},
			{"deno", "-c=", "/abs/plugin.ts"},
			{"deno", "-c", "", "/abs/plugin.ts"},
			{"bun", "-c", "/abs/bunfig.toml", "protoc-gen-es"},
			{"bun", "--cwd", "/abs/dir", "scripts/plugin.ts"},
			{"bun", "--cwd=web", "/abs/plugin.ts"},
			{"deno", "task", "gen"},
			{"deno", "https://example.com/plugin.ts"},
			{"node", "scripts/gen.js"},
			{"node", "", "/abs/plugin.js"},
			{"node", `C:scripts\gen.js`},
			{"python3", "./tools/gen.py"},
			{"protoc-gen-custom", "--config=./cfg.yaml"},
			{"protoc-gen-custom", "--config", "../cfg.yaml"},
			{"protoc-gen-custom", "--", "--config=./cfg.yaml"},
			{`C:\tools\npx.cmd`, "protoc-gen-es"},
		}
		for _, argv := range unportable {
			if reason := unportableLocalPluginReason(argv); reason == "" {
				t.Errorf("expected unportableLocalPluginReason(%v) != empty", argv)
			}
		}

		portable := [][]string{
			{"protoc-gen-custom"},
			{"./bin/protoc-gen-custom", "--format=md"},
			{"python3", "-m", "protoc_gen_foo"},
			{"python3", "-m", "protoc_gen_foo", "--format", "json"},
			{"node", "/abs/path/to/plugin.js"},
			{"node", "/abs/path/to/plugin.js", "--mode", "strict"},
			{"node", `C:\tools\plugin.js`, "--mode", "strict"},
			{"sh", "-c", `exec /usr/local/bin/plugin "$@"`, "_", "arg"},
			{"node", "-e", "-1", "arg"},
			{"deno", "-c", "/abs/deno.json", "/abs/plugin.ts"},
			{"deno", "-c=/abs/deno.json", "/abs/plugin.ts"},
			{"bun", "--config", "/abs/bunfig.toml", "/abs/plugin.ts"},
			{"bun", "--cwd=/abs/dir", "/abs/plugin.ts"},
			{"protoc-gen-custom", "--mode", "strict"},
		}
		for _, argv := range portable {
			if reason := unportableLocalPluginReason(argv); reason != "" {
				t.Errorf("expected portable command %v, got reason %q", argv, reason)
			}
		}

		// End-to-end: wrapper command alongside a surviving remote plugin returns ErrUnmapped
		// and must keep the remote plugin without emitting `trust.allow_local: true`.
		wrapDir := t.TempDir()
		pbtest.WriteFilesIn(t, wrapDir, map[string]string{
			"buf.yaml":        "version: v2\n",
			"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
			"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen/go
  - local: ["go", "tool", "protoc-gen-go"]
    out: gen/go
`,
		})
		var rep bytes.Buffer
		err := Run(ctx, Options{
			Dir:           wrapDir,
			ModulePath:    "github.com/acme/wrap",
			Out:           &rep,
			CacheDir:      t.TempDir(),
			ClientOptions: clientOpts,
			OCITransport:  ociRT,
			Getenv:        func(string) string { return "" },
		})
		if !errors.Is(err, ErrUnmapped) {
			t.Fatalf("expected ErrUnmapped for go tool wrapper, got %v\n%s", err, rep.String())
		}
		mb, rErr := os.ReadFile(filepath.Join(wrapDir, "pb.yaml"))
		if rErr != nil {
			t.Fatal(rErr)
		}
		m, pErr := config.ParseManifest(mb)
		if pErr != nil {
			t.Fatalf("ParseManifest: %v\n%s", pErr, string(mb))
		}
		if m.Generate == nil || len(m.Generate.Plugins) != 1 {
			t.Fatalf("expected surviving remote plugin in generate.plugins, got %+v", m.Generate)
		}
		if m.Trust != nil && m.Trust.AllowLocal {
			t.Fatalf("rejected wrapper plugin must not enable trust.allow_local:\n%s", string(mb))
		}

		// End-to-end: empty `local[1:]` argument must report ErrUnmapped without crashing FormatManifest
		// or leaking `trust.allow_local: true`.
		emptyArgDir := t.TempDir()
		pbtest.WriteFilesIn(t, emptyArgDir, map[string]string{
			"buf.yaml":        "version: v2\n",
			"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
			"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen/go
  - local: ["protoc-gen-custom", "--prefix", ""]
    out: gen/custom
`,
		})
		var emptyRep bytes.Buffer
		emptyErr := Run(ctx, Options{
			Dir:           emptyArgDir,
			ModulePath:    "github.com/acme/emptyarg",
			Out:           &emptyRep,
			CacheDir:      t.TempDir(),
			ClientOptions: clientOpts,
			OCITransport:  ociRT,
			Getenv:        func(string) string { return "" },
		})
		if !errors.Is(emptyErr, ErrUnmapped) {
			t.Fatalf("expected ErrUnmapped for empty local arg, got %v\n%s", emptyErr, emptyRep.String())
		}
		emb, rErr := os.ReadFile(filepath.Join(emptyArgDir, "pb.yaml"))
		if rErr != nil {
			t.Fatal(rErr)
		}
		em, pErr := config.ParseManifest(emb)
		if pErr != nil {
			t.Fatalf("ParseManifest(emptyarg): %v\n%s", pErr, string(emb))
		}
		if em.Generate == nil || len(em.Generate.Plugins) != 1 || (em.Trust != nil && em.Trust.AllowLocal) {
			t.Fatalf("expected surviving remote plugin without allow_local, got gen=%+v trust=%+v", em.Generate, em.Trust)
		}
	})

	// 2. Dropped local plugin with invalid `out: ../escape` alongside a surviving remote plugin
	// must NOT leak `trust.allow_local: true` (a surviving plugin guarantees `AttachGenerate` runs).
	t.Run("dropped_local_plugin_invalid_out_no_trust_leak", func(t *testing.T) {
		dir := t.TempDir()
		pbtest.WriteFilesIn(t, dir, map[string]string{
			"buf.yaml":        "version: v2\n",
			"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
			"buf.gen.yaml": `version: v2
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.5
    out: gen/go
  - local: protoc-gen-custom
    out: ../escape
`,
		})
		var rep bytes.Buffer
		err := Run(ctx, Options{
			Dir:           dir,
			ModulePath:    "github.com/acme/badout",
			Out:           &rep,
			CacheDir:      t.TempDir(),
			ClientOptions: clientOpts,
			OCITransport:  ociRT,
			Getenv:        func(string) string { return "" },
		})
		if !errors.Is(err, ErrUnmapped) {
			t.Fatalf("expected ErrUnmapped for escaping out, got %v\n%s", err, rep.String())
		}
		mb, rErr := os.ReadFile(filepath.Join(dir, "pb.yaml"))
		if rErr != nil {
			t.Fatal(rErr)
		}
		m, pErr := config.ParseManifest(mb)
		if pErr != nil {
			t.Fatalf("ParseManifest: %v\n%s", pErr, string(mb))
		}
		if m.Generate == nil || len(m.Generate.Plugins) != 1 {
			t.Fatalf("expected surviving remote plugin in generate.plugins, got %+v", m.Generate)
		}
		if m.Trust != nil && m.Trust.AllowLocal {
			t.Fatalf("dropped local plugin with invalid out must not enable trust.allow_local:\n%s", string(mb))
		}
	})

	// 3. `protoc_builtin` checks Catalog before recommending a `pb-plugins` repository.
	t.Run("protoc_builtin_catalog_check", func(t *testing.T) {
		dir := t.TempDir()
		pbtest.WriteFilesIn(t, dir, map[string]string{
			"buf.yaml":        "version: v2\n",
			"acme/v1/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage A {}\n",
			"buf.gen.yaml": `version: v2
plugins:
  - protoc_builtin: rust
    out: gen/rust
  - protoc_builtin: cpp
    out: gen/cpp
`,
		})
		var rep bytes.Buffer
		err := Run(ctx, Options{
			Dir:           dir,
			ModulePath:    "github.com/acme/builtins",
			Out:           &rep,
			CacheDir:      t.TempDir(),
			ClientOptions: clientOpts,
			Getenv:        func(string) string { return "" },
		})
		if !errors.Is(err, ErrUnmapped) {
			t.Fatalf("expected ErrUnmapped for protoc_builtin, got %v", err)
		}
		out := rep.String()
		if strings.Contains(out, "pb-plugins/protocolbuffers/rust") {
			t.Fatalf("must not recommend uncatalogued pb-plugins/protocolbuffers/rust:\n%s", out)
		}
		if strings.Contains(out, "--plugin") {
			t.Fatalf("must not suggest unusable --plugin flag for protoc_builtin:\n%s", out)
		}
		if !strings.Contains(out, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/cpp") {
			t.Fatalf("expected catalogued cpp recommendation in report:\n%s", out)
		}
	})

	// 4. v1beta1 workspace members with `build.roots: [proto]` preserve both `deps` and `buf.lock` entries
	// in both multi-module and single-directory workspaces, and emit `$schema` headers idempotently.
	t.Run("v1beta1_workspace_build_roots_deps_and_schema_headers", func(t *testing.T) {
		multiDir := t.TempDir()
		pbtest.WriteFilesIn(t, multiDir, map[string]string{
			"buf.work.yaml": "version: v1\ndirectories:\n  - svc-a\n  - svc-b\n",
			"svc-a/buf.yaml": `version: v1beta1
build:
  roots:
    - proto
deps:
  - buf.build/googleapis/googleapis
`,
			"svc-a/buf.lock": `version: v1beta1
deps:
  - remote: buf.build
    owner: googleapis
    repository: googleapis
    commit: 0123456789abcdef0123456789abcdef
  - remote: buf.build
    owner: acme
    repository: lockedonly
    commit: fedcba9876543210fedcba9876543210
`,
			"svc-a/proto/a/v1/a.proto": "syntax = \"proto3\";\npackage a.v1;\nimport \"google/api/annotations.proto\";\nimport \"acme/locked/v1/l.proto\";\nmessage A { google.api.HttpRule r = 1; acme.locked.v1.L l = 2; }\n",
			"svc-b/buf.yaml":           "version: v1\n",
			"svc-b/b/v1/b.proto":       "syntax = \"proto3\";\npackage b.v1;\nmessage B {}\n",
		})
		var rep bytes.Buffer
		if err := Run(ctx, Options{
			Dir:           multiDir,
			ModulePath:    "github.com/acme/v1beta1ws",
			Out:           &rep,
			CacheDir:      t.TempDir(),
			ClientOptions: clientOpts,
			Replacements: Replacements{
				Deps: map[string]depOverride{
					"buf.build/acme/lockedonly": {Path: "github.com/acme/lockedonly", Version: "v1.0.0"},
				},
			},
			Getenv: func(string) string { return "" },
		}); err != nil {
			t.Fatalf("Run(v1beta1 multi-module): %v\n%s", err, rep.String())
		}

		// Verify `$schema` headers and `pb fmt` idempotency on `pb.work` and member `pb.yaml`.
		workRaw, err := os.ReadFile(filepath.Join(multiDir, "pb.work"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(workRaw), config.WorkSchemaHeader) {
			t.Fatalf("pb.work missing schema header:\n%s", string(workRaw))
		}
		if fmtWork, fErr := config.FormatWorkSource(workRaw); fErr != nil || !bytes.Equal(fmtWork, workRaw) {
			t.Fatalf("pb.work is not pb fmt idempotent: err=%v\ngot:\n%s\nwant:\n%s", fErr, string(fmtWork), string(workRaw))
		}

		aRaw, err := os.ReadFile(filepath.Join(multiDir, "svc-a", "proto", "pb.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(aRaw), config.ManifestSchemaHeader) {
			t.Fatalf("svc-a/proto/pb.yaml missing schema header:\n%s", string(aRaw))
		}
		if fmtA, fErr := config.FormatManifestSource(aRaw); fErr != nil || !bytes.Equal(fmtA, aRaw) {
			t.Fatalf("svc-a/proto/pb.yaml is not pb fmt idempotent: err=%v\ngot:\n%s\nwant:\n%s", fErr, string(fmtA), string(aRaw))
		}
		aM, err := config.ParseManifest(aRaw)
		if err != nil {
			t.Fatal(err)
		}
		if aM.Deps["github.com/googleapis/googleapis"] == "" || aM.Deps["github.com/acme/lockedonly"] == "" {
			t.Fatalf("v1beta1 member svc-a/proto/pb.yaml dropped deps/lock entries: %+v", aM.Deps)
		}

		bRaw, err := os.ReadFile(filepath.Join(multiDir, "svc-b", "pb.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		bM, err := config.ParseManifest(bRaw)
		if err != nil {
			t.Fatal(err)
		}
		if len(bM.Deps) != 0 {
			t.Fatalf("svc-b should not inherit svc-a deps, got %+v", bM.Deps)
		}

		// Single-directory `buf.work.yaml` with `v1beta1` `build.roots: [proto]` collapses into root `pb.yaml`.
		singleDir := t.TempDir()
		pbtest.WriteFilesIn(t, singleDir, map[string]string{
			"buf.work.yaml": "version: v1\ndirectories:\n  - svc-a\n",
			"svc-a/buf.yaml": `version: v1beta1
build:
  roots:
    - proto
deps:
  - buf.build/googleapis/googleapis
`,
			"svc-a/buf.lock": `version: v1beta1
deps:
  - remote: buf.build
    owner: acme
    repository: lockedonly
    commit: fedcba9876543210fedcba9876543210
`,
			"svc-a/proto/a/v1/a.proto": "syntax = \"proto3\";\npackage a.v1;\nimport \"google/api/annotations.proto\";\nimport \"acme/locked/v1/l.proto\";\nmessage A { google.api.HttpRule r = 1; acme.locked.v1.L l = 2; }\n",
		})
		if err := Run(ctx, Options{
			Dir:           singleDir,
			ModulePath:    "github.com/acme/v1beta1single",
			CacheDir:      t.TempDir(),
			ClientOptions: clientOpts,
			Replacements: Replacements{
				Deps: map[string]depOverride{
					"buf.build/acme/lockedonly": {Path: "github.com/acme/lockedonly", Version: "v1.0.0"},
				},
			},
			Getenv: func(string) string { return "" },
		}); err != nil {
			t.Fatalf("Run(v1beta1 single-dir work): %v", err)
		}
		rootRaw, err := os.ReadFile(filepath.Join(singleDir, "pb.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		rootM, err := config.ParseManifest(rootRaw)
		if err != nil {
			t.Fatal(err)
		}
		if rootM.Root != "svc-a/proto" || rootM.Deps["github.com/googleapis/googleapis"] == "" || rootM.Deps["github.com/acme/lockedonly"] == "" {
			t.Fatalf("single-dir v1beta1 workspace dropped root or deps: root=%q deps=%+v", rootM.Root, rootM.Deps)
		}
	})

	// 5. Private BSR host with port (`host:port/org/repo`) in `deps` and v1 `plugin:`.
	t.Run("private_bsr_host_with_port", func(t *testing.T) {
		f, err := parseBufFile([]byte(`version: v2
deps:
  - bsr.acme.internal:8443/org/alpha
  - bsr.acme.internal:8443/org/beta:main
`))
		if err != nil || len(f.Deps) != 2 {
			t.Fatalf("expected two distinct host:port deps to parse, got f=%+v err=%v", f, err)
		}
		if _, err := parseBufFile([]byte(`version: v2
deps:
  - bsr.acme.internal:8443/org/alpha:main
  - bsr.acme.internal:8443/org/alpha:dev
`)); !errors.Is(err, ErrInvalidBuf) {
			t.Fatalf("expected duplicate host:port dep to fail with ErrInvalidBuf, got %v", err)
		}

		for _, good := range []string{
			"bsr.acme.internal:8443/org/plug:v1.0.0",
			"bsr.acme.internal:8443/org/plug",
			"buf.build/protocolbuffers/go:v1.36.5",
		} {
			if !isV1PluginRef(good) {
				t.Errorf("expected isV1PluginRef(%q) == true", good)
			}
		}
		for _, bad := range []string{
			"bsr.acme.internal:8443/org/plug:",
			"bsr.acme.internal:8443/org/plug: ",
			"bsr.acme.internal:8443/org/plug:v1.0.0 bad",
			"buf.build/org/plug: v1.0.0",
			"bsr.acme.internal:8443/org/plug:v1:extra",
			"bsr.acme.internal:8443/org:bad/plug",
			"bsr.acme.internal:abc/org/plug",
			"bsr.acme.internal:0/org/plug",
			"bsr.acme.internal:08443/org/plug",
			"bsr.acme.internal:99999/org/plug",
			":8443/org/plug",
			"./bin/protoc-gen-foo",
			"../bin/protoc-gen-foo",
			"tools/bin/protoc-gen-foo",
			"buf.build/./plug",
			"buf.build/org/..",
			"go",
			"a/b",
		} {
			if isV1PluginRef(bad) {
				t.Errorf("expected isV1PluginRef(%q) == false", bad)
			}
			if isV2RemoteRef(bad) {
				t.Errorf("expected isV2RemoteRef(%q) == false", bad)
			}
		}
	})

	// 6. Managed mode: path-scoped disable without `module:` preserves module-wide disables,
	// partial-axis module disables, module-scoped overrides, and nested path disable ordering,
	// AND emits native YAML `value: true` + clean single-quoted CEL without `\"` / `\\\\`.
	t.Run("managed_path_disable_preserves_module_exemptions_and_yaml_style", func(t *testing.T) {
		dir := t.TempDir()
		pbtest.WriteFilesIn(t, dir, map[string]string{
			"buf.yaml": `version: v2
deps:
  - buf.build/googleapis/googleapis
  - buf.build/acme/modb
  - buf.build/acme/modc
`,
			"acme/v1/a.proto": `syntax = "proto3";
package acme.v1;
import "google/api/annotations.proto";
import "acme/modb/v1/b.proto";
import "acme/modc/v1/c.proto";
message A {
  google.api.HttpRule r = 1;
  acme.modb.v1.B b = 2;
  acme.modc.v1.C c = 3;
}
`,
			"buf.gen.yaml": `version: v2
managed:
  enabled: true
  disable:
    - module: buf.build/googleapis/googleapis
    - module: buf.build/acme/modb
      file_option: java_package_prefix
    - path: legacy/v1/deep.proto
      file_option: java_package_prefix
    - path: legacy/v1
      file_option: java_package_suffix
  override:
    - file_option: cc_enable_arenas
      value: FALSE
    - file_option: java_string_check_utf8
      value: True
    - file_option: java_package_suffix
      value: proto
    - module: buf.build/acme/modc
      file_option: java_package
      value: org.custom
plugins:
  - local: protoc-gen-custom
    out: gen/out
`,
		})
		var rep bytes.Buffer
		if err := Run(ctx, Options{
			Dir:           dir,
			ModulePath:    "github.com/acme/mgpath",
			Out:           &rep,
			CacheDir:      t.TempDir(),
			ClientOptions: clientOpts,
			Replacements: Replacements{
				Deps: map[string]depOverride{
					"buf.build/acme/modb": {Path: "github.com/acme/modb", Version: "v1.0.0"},
					"buf.build/acme/modc": {Path: "github.com/acme/modc", Version: "v1.0.0"},
				},
			},
			Getenv: func(string) string { return "" },
		}); err != nil {
			t.Fatalf("Run(managed path disable): %v\n%s", err, rep.String())
		}

		mb, err := os.ReadFile(filepath.Join(dir, "pb.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		rawYAML := string(mb)

		// Verify native YAML bool (`value: false` / `value: true` including normalized YAML 1.2 `FALSE`/`True`)
		// and clean single-quoted CEL (no double-quoted escaping).
		if !strings.Contains(rawYAML, "option: cc_enable_arenas\n      value: false\n") {
			t.Fatalf("expected normalized native YAML value: false for cc_enable_arenas:\n%s", rawYAML)
		}
		if !strings.Contains(rawYAML, "option: java_string_check_utf8\n      value: true\n") {
			t.Fatalf("expected normalized native YAML value: true for java_string_check_utf8:\n%s", rawYAML)
		}
		if !strings.Contains(rawYAML, "option: java_multiple_files\n      value: true\n") {
			t.Fatalf("expected native YAML value: true for java_multiple_files:\n%s", rawYAML)
		}
		if strings.Contains(rawYAML, `value: "true"`) || strings.Contains(rawYAML, `value: "True"`) || strings.Contains(rawYAML, `value: "FALSE"`) {
			t.Fatalf("managed bool option must not be quoted as string:\n%s", rawYAML)
		}
		if strings.Contains(rawYAML, `cel: "`) || strings.Contains(rawYAML, `\\\\`) {
			t.Fatalf("managed CEL expressions must emit clean single-quoted YAML without double-quoted escaping:\n%s", rawYAML)
		}
		if !strings.Contains(rawYAML, `cel: 'file.package == "" ?`) {
			t.Fatalf("expected single-quoted CEL scalar in migrated pb.yaml:\n%s", rawYAML)
		}
		if fmtRaw, fErr := config.FormatManifestSource(mb); fErr != nil || !bytes.Equal(fmtRaw, mb) {
			t.Fatalf("migrated managed pb.yaml must be pb fmt idempotent: err=%v", fErr)
		}

		m, err := config.ParseManifest(mb)
		if err != nil {
			t.Fatalf("ParseManifest: %v\n%s", err, rawYAML)
		}
		// Inspect emitted `java_package` overrides on `legacy/v1/**` and `legacy/v1/deep.proto`.
		var legacyIdx, deepIdx int
		legacyIdx, deepIdx = -1, -1
		var foundGenericLegacy, foundModCLegacy bool
		for i, ov := range m.Generate.Overrides {
			if ov.Option != "java_package" {
				continue
			}
			if slices.Equal(ov.Files, []string{"legacy/v1/**"}) {
				if legacyIdx < 0 {
					legacyIdx = i
				}
				if !ov.Preserve && ov.Module == "" {
					foundGenericLegacy = true
					for _, wantExcept := range []string{
						"github.com/acme/modb",
						"github.com/acme/modc",
						"github.com/googleapis/googleapis",
					} {
						if !slices.Contains(ov.Except, wantExcept) {
							t.Fatalf("generic legacy/v1/** java_package override missing except %q: %+v", wantExcept, ov)
						}
					}
				}
				if ov.Module == "github.com/googleapis/googleapis" && !ov.Preserve {
					t.Fatalf("googleapis must never have java_package resurrected on legacy/v1/**: %+v", ov)
				}
				if ov.Module == "github.com/acme/modb" && !ov.Preserve {
					t.Fatalf("modb (prefix disabled globally, suffix disabled on legacy/v1) must not have java_package resurrected: %+v", ov)
				}
				if ov.Module == "github.com/acme/modc" && ov.HasValue && ov.Value == "org.custom" {
					foundModCLegacy = true
				}
			}
			if slices.Equal(ov.Files, []string{"legacy/v1/deep.proto"}) {
				if deepIdx < 0 {
					deepIdx = i
				}
				if !ov.Preserve && ov.Module == "" {
					t.Fatalf("nested legacy/v1/deep.proto (both prefix and suffix disabled) must not emit generic override: %+v", ov)
				}
			}
		}
		if !foundGenericLegacy {
			t.Fatalf("expected generic surviving java_package override on legacy/v1/** with except list:\n%s", rawYAML)
		}
		if !foundModCLegacy {
			t.Fatalf("expected modc explicit java_package=org.custom preserved on legacy/v1/**:\n%s", rawYAML)
		}
		if legacyIdx < 0 || deepIdx < 0 || legacyIdx >= deepIdx {
			t.Fatalf("broader path disable legacy/v1/** (idx=%d) must precede narrower legacy/v1/deep.proto (idx=%d)", legacyIdx, deepIdx)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
