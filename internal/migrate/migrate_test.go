package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/greatliontech/git-go"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	cfgsettings "github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/gitdir"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/gen"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

// --- Hermetic Mock Proxy & OCI Registry Test Harness ---

type mockProxyModule struct {
	modPath string
	version string
	files   map[string]string // archive-relative path -> content
	root    string
}

func startMockModuleProxy(t *testing.T, modules ...mockProxyModule) (*httptest.Server, *fetch.ClientOptions) {
	t.Helper()
	type stored struct {
		ver     mod.Version
		infoRaw []byte
		modRaw  []byte
		zipRaw  []byte
	}
	byEscPath := make(map[string][]stored)

	for _, m := range modules {
		ver, err := mod.ParseVersion(m.version)
		if err != nil {
			t.Fatalf("ParseVersion(%s): %v", m.version, err)
		}
		normRoot := m.root
		if normRoot == "" {
			normRoot = "."
		}
		var archFiles []mod.ArchiveFile
		var modBytes []byte
		hasMod := false
		for p, content := range m.files {
			raw := []byte(content)
			if p == "pb.yaml" {
				hasMod = true
				modBytes = raw
			}
			archFiles = append(archFiles, mod.ArchiveFile{
				Path: p,
				Kind: mod.KindFile,
				Data: raw,
			})
		}
		if !hasMod {
			modBytes = []byte("module: " + m.modPath + "\n")
		}
		var zipBuf bytes.Buffer
		if _, err := mod.WriteZip(&zipBuf, archFiles, normRoot); err != nil {
			t.Fatalf("WriteZip(%s@%s): %v", m.modPath, m.version, err)
		}
		infoBytes, err := json.Marshal(map[string]string{
			"Version": ver.String(),
			"Time":    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
		escPath, err := mod.EscapePath(m.modPath)
		if err != nil {
			t.Fatal(err)
		}
		byEscPath[escPath] = append(byEscPath[escPath], stored{
			ver:     ver,
			infoRaw: infoBytes,
			modRaw:  modBytes,
			zipRaw:  zipBuf.Bytes(),
		})
	}

	for k := range byEscPath {
		slices.SortFunc(byEscPath[k], func(a, b stored) int {
			return mod.Compare(a.ver, b.ver)
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if before, ok := strings.CutSuffix(p, "/@latest"); ok {
			items := byEscPath[before]
			if len(items) == 0 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(items[len(items)-1].infoRaw)
			return
		}
		if before, ok := strings.CutSuffix(p, "/@v/list"); ok {
			items := byEscPath[before]
			if len(items) == 0 {
				http.NotFound(w, r)
				return
			}
			var lines []string
			for _, it := range items {
				lines = append(lines, it.ver.String())
			}
			_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
			return
		}
		idx := strings.Index(p, "/@v/")
		if idx < 0 {
			http.NotFound(w, r)
			return
		}
		escMod := p[:idx]
		rest := p[idx+len("/@v/"):]
		items := byEscPath[escMod]
		for _, it := range items {
			escVer, _ := mod.EscapePath(it.ver.String())
			switch rest {
			case escVer + ".info":
				_, _ = w.Write(it.infoRaw)
				return
			case escVer + ".mod":
				_, _ = w.Write(it.modRaw)
				return
			case escVer + ".zip":
				_, _ = w.Write(it.zipRaw)
				return
			case escVer + ".prov":
				http.NotFound(w, r)
				return
			}
		}
		http.NotFound(w, r)
	})

	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	srcs, err := fetch.ParseProxyList(srv.URL + ",off")
	if err != nil {
		t.Fatal(err)
	}
	return srv, &fetch.ClientOptions{
		ProxySources: srcs,
		HTTPClient:   srv.Client(),
	}
}

func loadBufRulesProxyModule(t *testing.T, version string) mockProxyModule {
	t.Helper()
	files := map[string]string{
		"pb.yaml": "module: " + Ruleset + "\n",
	}
	baseDir := filepath.Join("..", "check", "testdata", "buf")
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
		modPath: Ruleset,
		version: version,
		files:   files,
	}
}

// rewriteHostTransport redirects any outbound HTTPS/HTTP request (e.g. `ghcr.io`) to a local `httptest.Server`.
type rewriteHostTransport struct {
	targetScheme string
	targetHost   string
	base         http.RoundTripper
}

func (rt *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.targetScheme
	clone.URL.Host = rt.targetHost
	clone.Host = rt.targetHost
	return rt.base.RoundTrip(clone)
}

func startMockOCIRegistry(t *testing.T, refs ...string) http.RoundTripper {
	t.Helper()
	regSrv := httptest.NewServer(registry.New())
	t.Cleanup(regSrv.Close)

	host := strings.TrimPrefix(regSrv.URL, "http://")
	rt := &rewriteHostTransport{
		targetScheme: "http",
		targetHost:   host,
		base:         regSrv.Client().Transport,
	}

	idx := mutate.IndexMediaType(empty.Index, "application/vnd.oci.image.index.v1+json")
	imgCfg, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{
		OS:           "linux",
		Architecture: "amd64",
		Config:       v1.Config{Entrypoint: []string{"/plugin"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
		Add: imgCfg,
		Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
		},
	})

	for _, refStr := range refs {
		parsedRef, err := name.ParseReference(refStr, name.StrictValidation)
		if err != nil {
			t.Fatalf("ParseReference(%s): %v", refStr, err)
		}
		if err := remote.WriteIndex(parsedRef, idx, remote.WithTransport(rt)); err != nil {
			t.Fatalf("WriteIndex(%s): %v", refStr, err)
		}
	}
	return rt
}

func initGitRepoWithOrigin(t *testing.T, dir, originURL string) {
	t.Helper()
	ctx := context.Background()
	repo, err := git.Init(ctx, dir, git.DefaultInitOptions())
	if err != nil {
		t.Fatalf("git.Init: %v", err)
	}
	_ = gitdir.Close(repo)

	store := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir: filepath.Join(dir, ".git"),
		GitDir:    filepath.Join(dir, ".git"),
	})
	if err := store.AddRemoteConfig(ctx, cfgsettings.AddRemoteConfigRequest{
		Name:      "origin",
		URL:       originURL,
		WaitBound: 5 * time.Second,
	}); err != nil {
		t.Fatalf("AddRemoteConfig: %v", err)
	}
}

// Witnesses: REQ-mig-deps, REQ-mig-imports, REQ-mig-generation, REQ-mig-rules-and-comments
func TestSpecTablesAndRulesetCorpusSync(t *testing.T) {
	specBytes, err := os.ReadFile(filepath.Join("..", "..", "docs", "specs", "migrate.md"))
	if err != nil {
		t.Fatalf("reading docs/specs/migrate.md: %v", err)
	}
	specText := strings.ReplaceAll(string(specBytes), "\r\n", "\n")

	// 1. Verify 12-entry BSR dependency table (`REQ-mig-deps`).
	wantDeps := make(map[string]DepEntry)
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
		var entry DepEntry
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

	// 3. Verify 71-entry plugin catalog (`REQ-mig-generation`).
	var wantCatalog []string
	catRE := regexp.MustCompile("^- `(buf\\.build/[^`]+)`$")
	for _, line := range strings.Split(specText, "\n") {
		if m := catRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			wantCatalog = append(wantCatalog, m[1])
		}
	}
	if len(wantCatalog) != 71 {
		t.Fatalf("expected 71 plugin catalog entries in spec, got %d", len(wantCatalog))
	}
	if !slices.IsSorted(Catalog) || !slices.Equal(Catalog, wantCatalog) {
		t.Fatalf("Catalog does not match docs/specs/migrate.md (%d vs %d)", len(Catalog), len(wantCatalog))
	}
	for _, bsrPlugin := range Catalog {
		cache := make(map[string]tagListingResult)
		wantRepo := "ghcr.io/greatliontech/pb-plugins/" + strings.TrimPrefix(bsrPlugin, "buf.build/")
		refPinned, fPinned := resolveOCIPluginRef(context.Background(), "plugin "+bsrPlugin+":v1.0.0", bsrPlugin, "v1.0.0", Replacements{}, nil, cache)
		if !fPinned.Mapped || refPinned != wantRepo+":v1.0.0" {
			t.Fatalf("resolveOCIPluginRef(%s:v1.0.0) = (%q, %+v)", bsrPlugin, refPinned, fPinned)
		}
		refLatest, fLatest := resolveOCIPluginRef(context.Background(), "plugin "+bsrPlugin, bsrPlugin, "", Replacements{}, func(_ context.Context, repo string) ([]string, error) {
			if repo != wantRepo {
				t.Fatalf("TagLister repo = %q, want %q", repo, wantRepo)
			}
			return []string{"latest", "v0.9.0", "v1.4.2"}, nil
		}, cache)
		if !fLatest.Mapped || refLatest != wantRepo+":v1.4.2" {
			t.Fatalf("resolveOCIPluginRef(%s) = (%q, %+v)", bsrPlugin, refLatest, fLatest)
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
	fBetaSingle, err := ParseBufFile([]byte(`version: v1beta1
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

	fBetaMulti, err := ParseBufFile([]byte(`version: v1beta1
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

	wBeta, err := ParseBufWork([]byte("version: v1beta1\ndirectories:\n  - proto\n"))
	if err != nil || wBeta.Version != "v1beta1" || !slices.Equal(wBeta.Directories, []string{"proto"}) {
		t.Fatalf("ParseBufWork(v1beta1): %v %+v", err, wBeta)
	}

	lBeta, err := ParseBufLock([]byte(`version: v1beta1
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

	gBeta, err := ParseBufGenNamed([]byte(`version: v1beta1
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
		if _, err := ParseBufFile(bad); !errors.Is(err, ErrInvalidBuf) {
			t.Fatalf("case %d: expected ErrInvalidBuf, got %v", i, err)
		}
	}
	if _, err := ParseBufWork([]byte("version: v1\ndirectories: [.]\n")); !errors.Is(err, ErrInvalidBuf) {
		t.Fatalf("expected ErrInvalidBuf for '.' in buf.work.yaml, got %v", err)
	}
	if _, err := ParseBufWork([]byte("version: v1\ndirectories: [a, a/b]\n")); !errors.Is(err, ErrInvalidBuf) {
		t.Fatalf("expected ErrInvalidBuf for nested directories in buf.work.yaml, got %v", err)
	}
}

// Witnesses: REQ-mig-invocation
func TestSingleModuleTopologiesOriginAndRemoveBuf(t *testing.T) {
	ctx := context.Background()
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"))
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
		got, err := SpellOrigin(tc.raw)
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
		if _, err := SpellOrigin(badURL); err == nil {
			t.Fatalf("expected SpellOrigin(%q) to fail", badURL)
		}
	}
	if _, err := OriginPath(ctx, t.TempDir(), func(string) string { return "" }); !errors.Is(err, ErrNoModulePath) {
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
				Config:        tc.configArg,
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

			// Verify `pb.lock` was written and pins `buf-rules@v0.2.0`.
			lb, err := os.ReadFile(filepath.Join(repoDir, "pb.lock"))
			if err != nil {
				t.Fatal(err)
			}
			lf, err := config.ParseLock(lb)
			if err != nil || len(lf.Rulesets) != 1 || lf.Rulesets[0].Path != Ruleset {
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
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"))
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

	// Verify `v1` `allow_comment_ignores: false` -> `lint.disallow_comment_ignores: true` + comments untouched,
	// and `RewriteComments` edge cases (inert trailing/breaking, block comment, displaced, unplaced, unknown).
	rc := RewriteComments([]byte(`// buf:lint:ignore FILE_LOWER_SNAKE_CASE
syntax = "proto3";
package acme.v1; // buf:lint:ignore PACKAGE_DEFINED

/* buf:lint:ignore MESSAGE_PASCAL_CASE */
// buf:lint:ignore PACKAGE_SAME_DIRECTORY
// buf:lint:ignore PROTOVALIDATE
message msg_one {
  // buf:breaking:ignore FIELD_NO_DELETE
  string f =
    // buf:lint:ignore FIELD_LOWER_SNAKE_CASE
    1;
}

// buf:lint:ignore ENUM_PASCAL_CASE
`))
	if rc.Rewritten != 3 || len(rc.Block) != 1 || len(rc.Unplaced) != 1 || len(rc.Unknown) != 1 || len(rc.Displaced) != 1 || rc.Inert != 3 {
		t.Fatalf("unexpected RewriteComments classification: %+v", rc)
	}

	// Verify `v1` `allow_comment_ignores: false` -> `lint.disallow_comment_ignores: true`,
	// `service_suffix: "API: v1"` YAML round-trip, `ignore` on module root -> `enable: []`,
	// and `ignore_only` on `TargetSet` rule (`PACKAGE_NO_DELETE`) at module root (`exclude`) vs subpath (`ErrUnmapped`).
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

	// Subpath `ignore_only` on `DIRECTORY_SAME_PACKAGE` (`TargetSet`) reports unmapped (`ErrUnmapped`),
	// whereas module-root `.` maps `TargetSet` to `exclude` and `TargetPackage` (`PACKAGE_NO_DELETE`) to `ignore: [{paths: [**], rules: [buf:PACKAGE_NO_DELETE]}]`.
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
		t.Fatalf("Run(TargetSet/TargetPackage at .): %v", err)
	}
	srMB, _ := os.ReadFile(filepath.Join(setRootDir, "pb.yaml"))
	srM, err := config.ParseManifest(srMB)
	if err != nil || srM.Lint == nil || !slices.Contains(srM.Lint.Exclude, "buf:DIRECTORY_SAME_PACKAGE") {
		t.Fatalf("expected buf:DIRECTORY_SAME_PACKAGE in lint.exclude, got %v %+v", err, srM)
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
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, Options{
		Dir:           setSubDir,
		ModulePath:    "github.com/acme/setsub",
		CacheDir:      cacheDir,
		ClientOptions: clientOpts,
		Getenv:        func(string) string { return "" },
	}); !errors.Is(err, ErrUnmapped) {
		t.Fatalf("expected ErrUnmapped for subpath ignore_only on TargetSet rule, got %v", err)
	}
}

// Witnesses: REQ-mig-generation
func TestGenerationJobsCatalogLocalTrustAndManagedMode(t *testing.T) {
	ctx := context.Background()
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"))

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
    opt: paths=source_relative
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
		m.Generate.Plugins[1].Ref != "ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.18.1" {
		t.Fatalf("unexpected resolved plugin refs: %+v", m.Generate.Plugins)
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

		r1 := RewriteComments([]byte(src))
		if r1.Rewritten != len(ids) || len(r1.Unknown) != 0 {
			rt.Fatalf("first RewriteComments(%q) = %+v", src, r1)
		}
		r2 := RewriteComments(r1.Text)
		if r2.Rewritten != 0 || !bytes.Equal(r2.Text, r1.Text) {
			rt.Fatalf("RewriteComments is not idempotent:\nr1=%q\nr2=%q", string(r1.Text), string(r2.Text))
		}
	})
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

	// Also verify when ONE external module (`fork-api` / combined module) serves as BOTH a `.proto` dep AND a ruleset
	// importing `base-rules@v0.3.0` transitively: `extCache` MUST still scan its `*.rules.yaml` and pin `base-rules`!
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
	_, clientOpts := startMockModuleProxy(t, loadBufRulesProxyModule(t, "v0.2.0"), googleapisMod)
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

	// `OriginPath` inside a subdirectory module must ignore ambient `GIT_DIR` hook environment variables
	// so upward worktree discovery still resolves `<repo>/<subpath>`.
	hookRepo := t.TempDir()
	initGitRepoWithOrigin(t, hookRepo, "https://github.com/acme/hookmono.git")
	subMod := filepath.Join(hookRepo, "services", "orders")
	if err := os.MkdirAll(subMod, 0o755); err != nil {
		t.Fatal(err)
	}
	gotPath, err := OriginPath(context.Background(), subMod, func(k string) string {
		if k == "GIT_DIR" {
			return ".git"
		}
		return ""
	})
	if err != nil || gotPath != "github.com/acme/hookmono/services/orders" {
		t.Fatalf("OriginPath under GIT_DIR=.git failed: got (%q, %v)", gotPath, err)
	}
}
