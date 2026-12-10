package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
	"github.com/greatliontech/pb/internal/schema"
)

type completionResult struct {
	values    []string          // completion values with descriptions stripped
	raw       []string          // raw lines (`value` or `value\tdesc`)
	descs     map[string]string // value -> description (if present)
	directive cobra.ShellCompDirective
}

func runComplete(t *testing.T, workDir string, envMap map[string]string, clientOpts *fetch.ClientOptions, ociRT http.RoundTripper, args ...string) completionResult {
	t.Helper()
	fullArgs := append([]string{cobra.ShellCompRequestCmd}, args...)
	res := execCLI(t, workDir, envMap, "", clientOpts, ociRT, fullArgs...)
	if res.code != 0 {
		t.Fatalf("pb %v: exit=%d stdout=%q stderr=%q", fullArgs, res.code, res.stdout, res.stderr)
	}
	lines := strings.Split(strings.TrimRight(res.stdout, "\r\n"), "\n")
	if len(lines) == 0 {
		t.Fatalf("pb %v: empty __complete output", fullArgs)
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	if !strings.HasPrefix(last, ":") {
		t.Fatalf("pb %v: missing directive line in output %q", fullArgs, res.stdout)
	}
	dirNum, err := strconv.Atoi(strings.TrimPrefix(last, ":"))
	if err != nil {
		t.Fatalf("pb %v: invalid directive %q: %v", fullArgs, last, err)
	}
	out := completionResult{
		descs:     make(map[string]string),
		directive: cobra.ShellCompDirective(dirNum),
	}
	for _, line := range lines[:len(lines)-1] {
		if line == "" {
			continue
		}
		out.raw = append(out.raw, line)
		val, desc, hasDesc := strings.Cut(line, "\t")
		out.values = append(out.values, val)
		if hasDesc {
			out.descs[val] = desc
		}
	}
	return out
}

type failRoundTripper struct {
	calls atomic.Int64
}

func (f *failRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	return nil, http.ErrHandlerTimeout
}

func initGitRepoWithRefs(t *testing.T, dir, originURL string) {
	t.Helper()
	pbtest.InitGitRepoWithOrigin(t, dir, originURL)
	ctx := context.Background()
	layout, err := git.Discover(ctx, dir, git.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("git.Discover: %v", err)
	}
	repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("layout.Open: %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	tr := gittest.PersistTree(t, repo.Objects(), repo.Format(), []gittest.File{
		{Path: "README.md", Mode: object.ModeRegular, Data: []byte("hello\n")},
	})
	ident := object.Identity{
		Name:  "PB",
		Email: "pb@example.test",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	c, err := object.NewCommit(ctx, repo.Format(), object.CommitSpec{
		Tree:      tr,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := repo.Objects().Persist(ctx, c); err != nil {
		t.Fatalf("Persist commit: %v", err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := repo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, Old: reference.ExpectAny(), New: reference.SetDirect(c.ID())},
			{Name: reference.MustNewName("refs/heads/release/v1"), Old: reference.ExpectAny(), New: reference.SetDirect(c.ID())},
			{Name: reference.MustNewName("refs/tags/v1.0.0"), Old: reference.ExpectAny(), New: reference.SetDirect(c.ID())},
			{Name: reference.MustNewName("refs/tags/v1.1.0"), Old: reference.ExpectAny(), New: reference.SetDirect(c.ID())},
			{Name: reference.MustNewName("refs/remotes/origin/main"), Old: reference.ExpectAny(), New: reference.SetDirect(c.ID())},
			{Name: reference.MustNewName("refs/remotes/origin/HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(reference.MustNewName("refs/remotes/origin/main")), NoDeref: true},
			{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef), NoDeref: true},
		},
	}); err != nil {
		t.Fatalf("RawReferences.Update: %v", err)
	}
}

func TestCompletionStaticEnumsFileFiltersAndNoArgs(t *testing.T) {
	tmp := t.TempDir()

	// 1. Static enum flags + prefix filtering.
	enumCases := []struct {
		name string
		args []string
		want []string
	}{
		{"lint format all", []string{"lint", "--format", ""}, []string{"text", "json"}},
		{"lint format prefix", []string{"lint", "--format", "j"}, []string{"json"}},
		{"breaking format", []string{"breaking", "--format", ""}, []string{"text", "json"}},
		{"breaking format prefix", []string{"breaking", "--format", "t"}, []string{"text"}},
		{"generate format all", []string{"generate", "--format", ""}, []string{"text", "json"}},
		{"generate format prefix", []string{"generate", "--format", "j"}, []string{"json"}},
		{"convert from", []string{"convert", "--from", ""}, []string{"bin", "json", "textproto"}},
		{"convert to prefix", []string{"convert", "--to", "te"}, []string{"textproto"}},
		{"generate runner", []string{"generate", "--runner", ""}, []string{"auto", "native", "docker", "podman"}},
		{"generate runner prefix", []string{"generate", "--runner", "d"}, []string{"docker"}},
		{"generate plugin-pull", []string{"generate", "--plugin-pull", ""}, []string{"if-not-present", "always", "never"}},
		{"generate plugin-pull prefix", []string{"generate", "--plugin-pull", "n"}, []string{"never"}},
		{"fmt stdin-name", []string{"fmt", "--stdin-name", "pb."}, []string{"pb.yaml", "pb.work"}},
		{"completion shell", []string{"completion", ""}, []string{"bash", "zsh", "fish", "powershell"}},
		{"completion shell prefix", []string{"completion", "z"}, []string{"zsh"}},
		{"completion second arg empty", []string{"completion", "zsh", ""}, nil},
	}
	for _, tc := range enumCases {
		t.Run(tc.name, func(t *testing.T) {
			got := runComplete(t, tmp, nil, nil, nil, tc.args...)
			if got.directive != cobra.ShellCompDirectiveNoFileComp {
				t.Fatalf("directive = %v, want NoFileComp", got.directive)
			}
			if !slices.Equal(got.values, tc.want) {
				t.Fatalf("values = %v, want %v", got.values, tc.want)
			}
		})
	}
	genFmtComp := runComplete(t, tmp, nil, nil, nil, "generate", "--format", "")
	if genFmtComp.descs["text"] != "drift summary or unified diffs on stdout" ||
		genFmtComp.descs["json"] != "NDJSON drift records on stdout" {
		t.Fatalf("generate --format descriptions = %v, want stdout drift descriptions", genFmtComp.descs)
	}

	// 2. Typed file and directory filter flags/args.
	filterCases := []struct {
		name     string
		args     []string
		wantDir  cobra.ShellCompDirective
		wantExts []string
	}{
		{"build -o binpb", []string{"build", "-o", ""}, cobra.ShellCompDirectiveFilterFileExt, []string{"binpb"}},
		{"build -I dir", []string{"build", "-I", ""}, cobra.ShellCompDirectiveFilterDirs, nil},
		{"build --config yaml", []string{"build", "--config", ""}, cobra.ShellCompDirectiveFilterFileExt, []string{"yaml", "yml"}},
		{"convert --descriptor-set", []string{"convert", "--descriptor-set", ""}, cobra.ShellCompDirectiveFilterFileExt, []string{"binpb"}},
		{"export arg 0 dir", []string{"export", ""}, cobra.ShellCompDirectiveFilterDirs, nil},
		{"export arg 1 proto", []string{"export", "out", ""}, cobra.ShellCompDirectiveFilterFileExt, []string{"proto"}},
		{"fmt paths", []string{"fmt", ""}, cobra.ShellCompDirectiveFilterFileExt, []string{"proto", "yaml", "work"}},
		{"migrate --dir", []string{"migrate", "--dir", ""}, cobra.ShellCompDirectiveFilterDirs, nil},
		{"lsp -I dir", []string{"lsp", "-I", ""}, cobra.ShellCompDirectiveFilterDirs, nil},
		{"lsp --config", []string{"lsp", "--config", ""}, cobra.ShellCompDirectiveFilterFileExt, []string{"yaml", "yml"}},
		{"plugin build --out", []string{"plugin", "build", "--out", ""}, cobra.ShellCompDirectiveFilterDirs, nil},
		{"plugin push --from", []string{"plugin", "push", "--from", ""}, cobra.ShellCompDirectiveFilterDirs, nil},
	}
	for _, tc := range filterCases {
		t.Run(tc.name, func(t *testing.T) {
			got := runComplete(t, tmp, nil, nil, nil, tc.args...)
			if got.directive != tc.wantDir {
				t.Fatalf("directive = %v, want %v (values=%v)", got.directive, tc.wantDir, got.values)
			}
			if !slices.Equal(got.values, tc.wantExts) {
				t.Fatalf("values = %v, want %v", got.values, tc.wantExts)
			}
		})
	}

	// 3. NoArgs commands and non-file string flags return NoFileComp with empty values.
	noArgsCases := [][]string{
		{"clean", ""},
		{"version", ""},
		{"lsp", ""},
		{"migrate", ""},
		{"dep", "tidy", ""},
		{"dep", "download", ""},
		{"dep", "verify", ""},
		{"dep", "graph", ""},
		{"plugin", "build", "--out", "dist", ""},
		{"migrate", "--dep", ""},
		{"migrate", "--plugin", ""},
		{"plugin", "build", "--entrypoint", ""},
		{"plugin", "build", "--executable", ""},
	}
	for _, args := range noArgsCases {
		got := runComplete(t, tmp, nil, nil, nil, args...)
		if got.directive != cobra.ShellCompDirectiveNoFileComp || len(got.values) != 0 {
			t.Fatalf("pb __complete %v: got values=%v directive=%v, want empty + NoFileComp", args, got.values, got.directive)
		}
	}
}

func TestCompletionProjectJobsDepsPluginsAndZeroNetwork(t *testing.T) {
	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": `module: github.com/acme/orders
root: proto
deps:
  github.com/acme/common: v1.2.0
  github.com/acme/forked: v0.1.0
  github.com/acme/localdep: v0.0.0-20250101000000-0123456789ab
replace:
  github.com/acme/forked: github.com/acme/forked-v2@v0.2.0
  github.com/acme/localdep: ./vendor/localdep
rulesets:
  local: ./rules
  pb: github.com/greatliontech/pb-rules@v0.1.1
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
      out: gen/go
  jobs:
    go:
      plugins:
        - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
          out: gen/go
        - ref: ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.1
          out: gen/go
    ts:
      plugins:
        - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.11.0
          out: gen/ts
`,
		"alt.pb.yaml": `module: github.com/acme/alt
generate:
  jobs:
    rust:
      plugins:
        - ref: ghcr.io/acme/protoc-gen-rust:v0.5.0
          out: gen/rust
`,
		"bin/protoc-gen-go":       "",
		"dist/linux_amd64/keep":   "",
		"dist/darwin_arm64/keep":  "",
		"vendor/localdep/pb.yaml": "module: github.com/acme/localdep\n",
	})
	sumA := sha256.Sum256([]byte("common-1.2.0"))
	sumA2 := sha256.Sum256([]byte("common-1.10.0"))
	sumB := sha256.Sum256([]byte("transitive"))
	sumFork := sha256.Sum256([]byte("forked-v2"))
	pbtest.WriteFullLockFile(t, filepath.Join(projDir, "pb.lock"),
		[]config.ModulePin{
			{
				Path:       "github.com/acme/common",
				Version:    "v1.10.0",
				Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumA2[:]),
				Provenance: config.ProvenanceRecord{Type: config.ProvNone},
			},
			{
				Path:       "github.com/acme/common",
				Version:    "v1.2.0",
				Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumA[:]),
				Provenance: config.ProvenanceRecord{Type: config.ProvNone},
			},
			{
				// Realistic fork replacement coordinate in pb.lock (not a logical build-list module path).
				Path:       "github.com/acme/forked-v2",
				Version:    "v0.2.0",
				Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumFork[:]),
				Provenance: config.ProvenanceRecord{Type: config.ProvNone},
			},
			{
				Path:       "github.com/acme/transitive",
				Version:    "v0.9.0",
				Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumB[:]),
				Provenance: config.ProvenanceRecord{Type: config.ProvNone},
			},
		},
		[]config.PluginPin{
			{
				Ref:        "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11",
				Scheme:     "oci",
				Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				Provenance: config.ProvenanceRecord{Type: config.ProvNone},
			},
		},
	)

	// Poison every network transport and proxy URL to guarantee 0 network calls.
	netGuard := &failRoundTripper{}
	poisonEnv := map[string]string{
		"PBPROXY": "https://unreachable.invalid",
	}
	poisonClientOpts := &fetch.ClientOptions{
		HTTPClient: &http.Client{Transport: netGuard},
	}

	// 1. generate --job (default manifest, dedup, --all-jobs suppression, --config override).
	jobsAll := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "generate", "--job", "")
	if !slices.Equal(jobsAll.values, []string{"go", "ts"}) || jobsAll.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("generate --job: got %v (%v), want [go ts]", jobsAll.values, jobsAll.directive)
	}
	jobsDedup := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "generate", "--job", "go", "--job", "")
	if !slices.Equal(jobsDedup.values, []string{"ts"}) {
		t.Fatalf("generate --job dedup: got %v, want [ts]", jobsDedup.values)
	}
	jobsWithAllFlag := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "generate", "--all-jobs", "--job", "")
	if len(jobsWithAllFlag.values) != 0 {
		t.Fatalf("generate --all-jobs --job: got %v, want empty", jobsWithAllFlag.values)
	}
	jobsOverride := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "generate", "--config", "alt.pb.yaml", "--job", "")
	if !slices.Equal(jobsOverride.values, []string{"rust"}) {
		t.Fatalf("generate --config --job: got %v, want [rust]", jobsOverride.values)
	}
	// Missing --config must not fall back to ambient wd pb.yaml.
	jobsBadConfig := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "generate", "--config", "missing.yaml", "--job", "")
	if len(jobsBadConfig.values) != 0 {
		t.Fatalf("generate --config missing.yaml --job: got %v, want empty", jobsBadConfig.values)
	}
	// Explicit -I without --config enters manifest-free mode (no ambient pb.yaml jobs).
	jobsInclude := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "generate", "-I", "proto", "--job", "")
	if len(jobsInclude.values) != 0 {
		t.Fatalf("generate -I --job: got %v, want empty", jobsInclude.values)
	}

	// 2. generate --plugin-override (before '=', dedup, and local path after '=').
	ovRefs := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "generate", "--plugin-override", "")
	wantRefs := []string{
		"ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.11.0=",
		"ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.1=",
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11=",
	}
	if !slices.Equal(ovRefs.values, wantRefs) || ovRefs.directive != (cobra.ShellCompDirectiveNoSpace|cobra.ShellCompDirectiveNoFileComp) {
		t.Fatalf("plugin-override refs: got %v (%v), want %v", ovRefs.values, ovRefs.directive, wantRefs)
	}
	ovDedup := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"generate",
		"--plugin-override", "ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.11.0=./bin/es",
		"--plugin-override", "ghcr.io/greatliontech/pb-plugins/g",
	)
	if !slices.Equal(ovDedup.values, []string{"ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.1="}) {
		t.Fatalf("plugin-override dedup+prefix: got %v", ovDedup.values)
	}
	ovPathDir := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"generate", "--plugin-override", "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11=bi",
	)
	if !slices.Equal(ovPathDir.values, []string{"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11=bin/"}) ||
		ovPathDir.directive != (cobra.ShellCompDirectiveNoSpace|cobra.ShellCompDirectiveNoFileComp) {
		t.Fatalf("plugin-override rhs dir: got %v (%v)", ovPathDir.values, ovPathDir.directive)
	}
	ovPathFile := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"generate", "--plugin-override", "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11=bin/protoc",
	)
	if !slices.Equal(ovPathFile.values, []string{"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11=bin/protoc-gen-go"}) ||
		ovPathFile.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("plugin-override rhs file: got %v (%v)", ovPathFile.values, ovPathFile.directive)
	}

	// 3. export --exclude: only non-replaced external dependencies (excludes owned, dir-replaced, fork-replaced, fork target pins, and already-passed).
	exAll := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "export", "../out", "--exclude", "")
	if !slices.Equal(exAll.values, []string{"github.com/acme/common", "github.com/acme/transitive"}) {
		t.Fatalf("export --exclude: got %v, want [common transitive]", exAll.values)
	}
	if exAll.descs["github.com/acme/common"] != "external dependency (v1.10.0)" {
		t.Fatalf("export --exclude SemVer max desc = %q, want v1.10.0", exAll.descs["github.com/acme/common"])
	}
	exDedup := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "export", "../out", "--exclude", "github.com/acme/common", "--exclude", "")
	if !slices.Equal(exDedup.values, []string{"github.com/acme/transitive"}) {
		t.Fatalf("export --exclude dedup: got %v, want [transitive]", exDedup.values)
	}
	// --config alt.pb.yaml in a sibling directory without pb.lock must not leak wd's pb.lock.
	altCfgDir := filepath.Join(projDir, "altcfg")
	pbtest.WriteFilesIn(t, altCfgDir, map[string]string{
		"alt.pb.yaml": "module: github.com/acme/alt\n",
	})
	exAltCfg := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "export", "../out", "--config", "altcfg/alt.pb.yaml", "--exclude", "")
	if len(exAltCfg.values) != 0 {
		t.Fatalf("export --config altcfg/alt.pb.yaml --exclude leaked wd lock: %v", exAltCfg.values)
	}
	// -I manifest-free mode must not suggest ambient excludes.
	exManifestFree := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "export", "../out", "-I", "proto", "--exclude", "")
	if len(exManifestFree.values) != 0 {
		t.Fatalf("export -I --exclude: got %v, want empty", exManifestFree.values)
	}

	// 4. dep why (arg 0 only; includes lock + direct + owned; excludes fork-only target pin; arg 1+ empty).
	why0 := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "why", "")
	for _, want := range []string{"github.com/acme/common", "github.com/acme/transitive", "github.com/acme/orders"} {
		if !slices.Contains(why0.values, want) {
			t.Fatalf("dep why missing %q in %v", want, why0.values)
		}
	}
	if slices.Contains(why0.values, "github.com/acme/forked-v2") {
		t.Fatalf("dep why should omit fork-only replacement target: %v", why0.values)
	}
	if why0.descs["github.com/acme/common"] != "pinned v1.10.0" {
		t.Fatalf("dep why SemVer max desc = %q, want pinned v1.10.0", why0.descs["github.com/acme/common"])
	}
	why1 := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "why", "github.com/acme/common", "")
	if len(why1.values) != 0 || why1.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("dep why arg 1: got %v (%v), want empty", why1.values, why1.directive)
	}

	// 5. dep get (existing modules + @latest/@none/@current + dedup; omits fork-only target pin).
	getMods := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "get", "github.com/acme/common@latest", "")
	if slices.Contains(getMods.values, "github.com/acme/common") ||
		slices.Contains(getMods.values, "github.com/acme/forked-v2") ||
		!slices.Contains(getMods.values, "github.com/acme/transitive") {
		t.Fatalf("dep get dedup: got %v", getMods.values)
	}
	getAt := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "get", "github.com/acme/common@")
	if !slices.Equal(getAt.values, []string{
		"github.com/acme/common@latest",
		"github.com/acme/common@none",
		"github.com/acme/common@v1.2.0",
	}) {
		t.Fatalf("dep get @: got %v", getAt.values)
	}

	// 6. dep update (direct deps + external rulesets + OCI plugins; omits local ./rules, dir-replaced deps, fork targets, and already-passed).
	upd := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "update", "github.com/acme/common", "")
	for _, forbidden := range []string{"github.com/acme/common", "./rules", "github.com/acme/localdep", "github.com/acme/forked-v2"} {
		if slices.Contains(upd.values, forbidden) {
			t.Fatalf("dep update should omit %q: %v", forbidden, upd.values)
		}
	}
	for _, want := range []string{
		"github.com/acme/forked",
		"github.com/greatliontech/pb-rules",
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11",
		"ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.1",
	} {
		if !slices.Contains(upd.values, want) {
			t.Fatalf("dep update missing %q in %v", want, upd.values)
		}
	}
	updAt := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "update", "github.com/greatliontech/pb-rules@")
	if !slices.Equal(updAt.values, []string{"github.com/greatliontech/pb-rules@latest"}) {
		t.Fatalf("dep update @: got %v", updAt.values)
	}

	// 6b. dep outdated --format completes text/json and positional args refuse file completions.
	depSubs := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "")
	if !slices.Contains(depSubs.values, "outdated") {
		t.Fatalf("dep subcommands missing outdated: %v", depSubs.values)
	}
	outFmt := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "outdated", "--format", "")
	if !slices.Equal(outFmt.values, []string{"text", "json"}) || outFmt.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("dep outdated --format: got %v (%v)", outFmt.values, outFmt.directive)
	}
	if outFmt.descs["text"] == "" || outFmt.descs["json"] == "" {
		t.Fatalf("dep outdated --format missing descriptions: %v", outFmt.descs)
	}
	outFmtJ := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "outdated", "--format", "j")
	if !slices.Equal(outFmtJ.values, []string{"json"}) || outFmtJ.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("dep outdated --format j: got %v (%v)", outFmtJ.values, outFmtJ.directive)
	}
	outPos := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "dep", "outdated", "")
	if len(outPos.values) != 0 || outPos.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("dep outdated positional arg: got %v (%v), want empty NoFileComp", outPos.values, outPos.directive)
	}

	// 7. plugin build/push --platform & --base & plugin push <ref> (including empty key rejection and '.'/'..' traversal).
	platEmptyKey := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "plugin", "build", "--out", "dist", "--platform", "=")
	if len(platEmptyKey.values) != 0 || platEmptyKey.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("plugin --platform '=' empty key: got %v (%v), want empty NoFileComp", platEmptyKey.values, platEmptyKey.directive)
	}
	platDotDot := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "plugin", "build", "--out", "dist", "--platform", "linux/amd64=..")
	if !slices.Equal(platDotDot.values, []string{"linux/amd64=../"}) ||
		platDotDot.directive != (cobra.ShellCompDirectiveNoSpace|cobra.ShellCompDirectiveNoFileComp) {
		t.Fatalf("plugin --platform '..': got %v (%v)", platDotDot.values, platDotDot.directive)
	}
	platDot := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "plugin", "build", "--out", "dist", "--platform", "linux/amd64=.")
	if !slices.Contains(platDot.values, "linux/amd64=./") || !slices.Contains(platDot.values, "linux/amd64=../") {
		t.Fatalf("plugin --platform '.': got %v", platDot.values)
	}
	platInit := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "plugin", "build", "--out", "dist", "--platform", "lin")
	if !slices.Equal(platInit.values, []string{"linux/amd64=", "linux/arm64="}) ||
		platInit.directive != (cobra.ShellCompDirectiveNoSpace|cobra.ShellCompDirectiveNoFileComp) {
		t.Fatalf("plugin --platform prefix: got %v (%v)", platInit.values, platInit.directive)
	}
	platDedup := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"plugin", "build", "--out", "dist", "--platform", "linux/amd64=./dist/linux_amd64", "--platform", "lin",
	)
	if !slices.Equal(platDedup.values, []string{"linux/arm64="}) {
		t.Fatalf("plugin --platform dedup: got %v", platDedup.values)
	}
	platDir := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"plugin", "build", "--out", "dist", "--platform", "linux/amd64=dist/",
	)
	if !slices.Equal(platDir.values, []string{"linux/amd64=dist/darwin_arm64/", "linux/amd64=dist/linux_amd64/"}) ||
		platDir.directive != (cobra.ShellCompDirectiveNoSpace|cobra.ShellCompDirectiveNoFileComp) {
		t.Fatalf("plugin --platform rhs dirs: got %v (%v)", platDir.values, platDir.directive)
	}
	baseAfterEq := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"plugin", "build", "--out", "dist", "--base", "linux/amd64=",
	)
	if len(baseAfterEq.values) != 0 || baseAfterEq.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("plugin --base after '=': got %v (%v)", baseAfterEq.values, baseAfterEq.directive)
	}
	baseAfterDefault := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"plugin", "build", "--out", "dist", "--base", "gcr.io/distroless/cc@sha256:0123", "--base", "linux/",
	)
	if !slices.Contains(baseAfterDefault.values, "linux/amd64=") || !slices.Contains(baseAfterDefault.values, "linux/arm64=") {
		t.Fatalf("plugin --base after unprefixed default base: got %v, want linux/* platform override completions", baseAfterDefault.values)
	}
	baseAfterUnprefixedPlat := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"plugin", "build", "--out", "dist", "--base", "linux/amd64", "--base", "linux/",
	)
	if !slices.Contains(baseAfterUnprefixedPlat.values, "linux/amd64=") {
		t.Fatalf("plugin --base without '=' falsely suppressed linux/amd64=: got %v", baseAfterUnprefixedPlat.values)
	}
	baseAfterDefaultAndOverride := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard,
		"plugin", "build", "--out", "dist",
		"--base", "gcr.io/distroless/cc@sha256:0123",
		"--base", "linux/amd64=gcr.io/alt@sha256:4567",
		"--base", "linux/",
	)
	if !slices.Equal(baseAfterDefaultAndOverride.values, []string{"linux/arm64="}) {
		t.Fatalf("plugin --base dedup with default + linux/amd64 override: got %v, want [linux/arm64=]", baseAfterDefaultAndOverride.values)
	}
	pushRef := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "plugin", "push", "ghcr.io/greatliontech/pb-plugins/grpc")
	if !slices.Equal(pushRef.values, []string{"ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.1"}) {
		t.Fatalf("plugin push <ref>: got %v", pushRef.values)
	}
	pushRefArg1 := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "plugin", "push", "ghcr.io/acme/foo:v1", "")
	if len(pushRefArg1.values) != 0 || pushRefArg1.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("plugin push arg 1: got %v (%v)", pushRefArg1.values, pushRefArg1.directive)
	}
	pushWithFrom := runComplete(t, projDir, poisonEnv, poisonClientOpts, netGuard, "plugin", "push", "--from", "./dist", "--platform", "")
	if len(pushWithFrom.values) != 0 {
		t.Fatalf("plugin push --from --platform: got %v, want empty", pushWithFrom.values)
	}

	// Same-path transitive version override (`replace: trans -> trans@v0.9.1`) remains visible in
	// dep why/get/update, while a fork-replaced ruleset target in pb.lock.rulesets is hidden from dep update.
	overrideDir := t.TempDir()
	pbtest.WriteFilesIn(t, overrideDir, map[string]string{
		"pb.yaml": `module: github.com/acme/app
replace:
  github.com/acme/trans: github.com/acme/trans@v0.9.1
  github.com/acme/rules: github.com/acme/rules-fork@v1.0.0
rulesets:
  r: github.com/acme/rules@v1.0.0
`,
	})
	sumT := sha256.Sum256([]byte("trans"))
	sumRF := sha256.Sum256([]byte("rules-fork"))
	lockBytes, err := config.FormatLock(&config.LockFile{
		Version: 1,
		Modules: []config.ModulePin{{
			Path:       "github.com/acme/trans",
			Version:    "v0.9.1",
			Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumT[:]),
			Provenance: config.ProvenanceRecord{Type: config.ProvNone},
		}},
		Rulesets: []config.ModulePin{{
			Path:       "github.com/acme/rules-fork",
			Version:    "v1.0.0",
			Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumRF[:]),
			Provenance: config.ProvenanceRecord{Type: config.ProvNone},
		}},
	})
	if err != nil {
		t.Fatalf("FormatLock: %v", err)
	}
	if err := os.WriteFile(filepath.Join(overrideDir, "pb.lock"), lockBytes, 0o644); err != nil {
		t.Fatalf("WriteFile pb.lock: %v", err)
	}
	for _, cmdArgs := range [][]string{
		{"dep", "why", ""},
		{"dep", "get", ""},
		{"dep", "update", ""},
	} {
		got := runComplete(t, overrideDir, poisonEnv, poisonClientOpts, netGuard, cmdArgs...)
		if !slices.Contains(got.values, "github.com/acme/trans") {
			t.Fatalf("%v dropped same-path transitive version override: %v", cmdArgs, got.values)
		}
	}
	updRuleFork := runComplete(t, overrideDir, poisonEnv, poisonClientOpts, netGuard, "dep", "update", "")
	if slices.Contains(updRuleFork.values, "github.com/acme/rules-fork") {
		t.Fatalf("dep update leaked fork-replaced ruleset target from pb.lock.rulesets: %v", updRuleFork.values)
	}
	if !slices.Contains(updRuleFork.values, "github.com/acme/rules") {
		t.Fatalf("dep update missing logical ruleset path: %v", updRuleFork.values)
	}

	if got := netGuard.calls.Load(); got != 0 {
		t.Fatalf("completion initiated %d network request(s); must be strictly offline", got)
	}
}

func TestCompletionGitRefsAndOriginDerivation(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepoWithRefs(t, repoDir, "https://github.com/acme/orders.git")
	pbtest.WriteFilesIn(t, repoDir, map[string]string{
		"pb.yaml":  "module: github.com/acme/orders\n",
		"sub/keep": "",
	})

	// 1. breaking --against: absent pb.lock must NOT suggest "pinned", while listing HEAD, branches, tags, remote branches (omitting origin/HEAD) with Default directive.
	againstNoLock := runComplete(t, repoDir, nil, nil, nil, "breaking", "--against", "")
	if againstNoLock.directive != cobra.ShellCompDirectiveDefault {
		t.Fatalf("breaking --against directive = %v, want Default", againstNoLock.directive)
	}
	if slices.Contains(againstNoLock.values, "pinned") {
		t.Fatalf("breaking --against without pb.lock should not suggest 'pinned': %v", againstNoLock.values)
	}
	for _, want := range []string{"HEAD", "main", "release/v1", "v1.0.0", "v1.1.0", "origin/main"} {
		if !slices.Contains(againstNoLock.values, want) {
			t.Fatalf("breaking --against missing %q in %v", want, againstNoLock.values)
		}
	}
	if slices.Contains(againstNoLock.values, "origin/HEAD") {
		t.Fatalf("breaking --against should omit remote symbolic origin/HEAD: %v", againstNoLock.values)
	}

	// When pb.lock pins only another module (not active m.Module), "pinned" must still be omitted.
	sumOther := sha256.Sum256([]byte("other"))
	pbtest.WriteFullLockFile(t, filepath.Join(repoDir, "pb.lock"), []config.ModulePin{{
		Path:       "github.com/acme/other",
		Version:    "v1.0.0",
		Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumOther[:]),
		Provenance: config.ProvenanceRecord{Type: config.ProvNone},
	}}, nil)
	againstOtherLock := runComplete(t, repoDir, nil, nil, nil, "breaking", "--against", "")
	if slices.Contains(againstOtherLock.values, "pinned") {
		t.Fatalf("breaking --against with unpinned active module should not suggest 'pinned': %v", againstOtherLock.values)
	}

	// When pb.lock pins the active module AND a Git branch is also literally named "pinned",
	// "pinned" is suggested exactly once (no duplicate).
	sumOrders := sha256.Sum256([]byte("orders"))
	pbtest.WriteFullLockFile(t, filepath.Join(repoDir, "pb.lock"), []config.ModulePin{{
		Path:       "github.com/acme/orders",
		Version:    "v1.0.0",
		Digest:     "h1:" + base64.StdEncoding.EncodeToString(sumOrders[:]),
		Provenance: config.ProvenanceRecord{Type: config.ProvNone},
	}}, nil)
	{
		ctx := context.Background()
		gl, err := git.Discover(ctx, repoDir, git.DefaultDiscoverOptions())
		if err != nil {
			t.Fatalf("git.Discover: %v", err)
		}
		gr, err := gl.Open(ctx, gitdir.DefaultOpenOptions())
		if err != nil {
			t.Fatalf("gl.Open: %v", err)
		}
		headRes, err := reference.Resolve(ctx, gr.References(), reference.MustNewName("HEAD"))
		if err != nil {
			_ = gitdir.Close(gr)
			t.Fatalf("resolve HEAD: %v", err)
		}
		if _, err := gr.RawReferences().Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("refs/heads/pinned"), Old: reference.ExpectAny(), New: reference.SetDirect(headRes.ID)},
			},
		}); err != nil {
			_ = gitdir.Close(gr)
			t.Fatalf("create branch pinned: %v", err)
		}
		_ = gitdir.Close(gr)
	}
	againstPinned := runComplete(t, repoDir, nil, nil, nil, "breaking", "--against", "")
	pinnedCount := 0
	for _, v := range againstPinned.values {
		if v == "pinned" {
			pinnedCount++
		}
	}
	if pinnedCount != 1 {
		t.Fatalf("breaking --against 'pinned' count = %d (want 1) in %v", pinnedCount, againstPinned.values)
	}

	// Prefix filter for local file path returns empty + Default directive so shell completes files/dirs.
	againstFile := runComplete(t, repoDir, nil, nil, nil, "breaking", "--against", "./")
	if len(againstFile.values) != 0 || againstFile.directive != cobra.ShellCompDirectiveDefault {
		t.Fatalf("breaking --against './': got %v (%v), want empty + Default", againstFile.values, againstFile.directive)
	}

	// 2. init and migrate --module derive Git origin (including subdirectory path).
	subDir := filepath.Join(repoDir, "sub")
	initComp := runComplete(t, subDir, nil, nil, nil, "init", "")
	if !slices.Equal(initComp.values, []string{"github.com/acme/orders/sub"}) || initComp.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("init origin completion: got %v (%v)", initComp.values, initComp.directive)
	}
	initArg1 := runComplete(t, subDir, nil, nil, nil, "init", "github.com/acme/orders/sub", "")
	if len(initArg1.values) != 0 {
		t.Fatalf("init arg 1 should be empty: %v", initArg1.values)
	}
	migMod := runComplete(t, subDir, nil, nil, nil, "migrate", "--module", "")
	if !slices.Equal(migMod.values, []string{"github.com/acme/orders/sub"}) {
		t.Fatalf("migrate --module completion: got %v", migMod.values)
	}
}

func TestCompletionConvertTypeAndTestRule(t *testing.T) {
	projDir := t.TempDir()
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml": `module: github.com/acme/orders
root: proto
rulesets:
  acme: ./rules
`,
		"proto/acme/orders/v1/order.proto": `edition = "2023";
package acme.orders.v1;

message Order {
  message LineItem {
    string sku = 1;
  }
  string id = 1;
  repeated LineItem items = 2;
}
`,
		// Broken sibling .proto must not break completion of valid sibling declarations.
		"proto/acme/orders/v1/wip.proto": `edition = "2023";
package acme.orders.v1;
message Incomplete { string x = ; }
`,
		"rules/style.rules.yaml": `celEnv: 1
rules:
  - id: ORDER_ID_STRING
    kind: lint
    target: field
    severity: error
    cel: "true"
    message: "ok"
  - id: ORDER_NO_DELETE
    kind: breaking
    target: field
    severity: error
    cel: "true"
    message: "ok"
`,
		// Malformed sibling rule file must not break completion of valid sibling rules.
		"rules/broken.rules.yaml": "celEnv: [not valid\n",
	})

	// Write a pre-compiled FileDescriptorSet containing a map entry that must be skipped.
	mapEntryTrue := true
	fds := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    proto.String("billing/v1/invoice.proto"),
				Package: proto.String("acme.billing.v1"),
				MessageType: []*descriptorpb.DescriptorProto{
					{
						Name: proto.String("Invoice"),
						NestedType: []*descriptorpb.DescriptorProto{
							{Name: proto.String("Line")},
							{
								Name:    proto.String("LabelsEntry"),
								Options: &descriptorpb.MessageOptions{MapEntry: &mapEntryTrue},
							},
						},
					},
				},
			},
		},
	}
	fdsRaw, err := proto.Marshal(fds)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "billing.binpb"), fdsRaw, 0o644); err != nil {
		t.Fatalf("WriteFile billing.binpb: %v", err)
	}

	// 1. convert --type from local .proto files (offline, resilient to wip.proto).
	convLocal := runComplete(t, projDir, nil, nil, nil, "convert", "--type", "")
	for _, want := range []string{"acme.orders.v1.Order", "acme.orders.v1.Order.LineItem"} {
		if !slices.Contains(convLocal.values, want) {
			t.Fatalf("convert --type local missing %q in %v", want, convLocal.values)
		}
	}
	if slices.Contains(convLocal.values, "google.protobuf.Timestamp") {
		t.Fatalf("convert --type should not include WKTs unless prefix starts with google.protobuf.: %v", convLocal.values)
	}

	// 2. convert --type with google.protobuf. prefix includes embedded WKTs.
	convWKT := runComplete(t, projDir, nil, nil, nil, "convert", "--type", "google.protobuf.Time")
	if !slices.Equal(convWKT.values, []string{"google.protobuf.Timestamp"}) {
		t.Fatalf("convert --type WKT: got %v, want [google.protobuf.Timestamp]", convWKT.values)
	}

	// 3. convert --descriptor-set --type reads .binpb via isolated unmarshaling and skips synthetic map entries;
	// convert positional args before required flags preserve NoFileComp, after required flags filter .proto,
	// and with --descriptor-set suppress positional targets.
	convDS := runComplete(t, projDir, nil, nil, nil, "convert", "--descriptor-set", "billing.binpb", "--type", "")
	if !slices.Equal(convDS.values, []string{"acme.billing.v1.Invoice", "acme.billing.v1.Invoice.Line"}) {
		t.Fatalf("convert --descriptor-set --type: got %v", convDS.values)
	}
	convBeforeReq := runComplete(t, projDir, nil, nil, nil, "convert", "")
	if convBeforeReq.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("convert '' before required flags directive = %v, want NoFileComp (values=%v)", convBeforeReq.directive, convBeforeReq.values)
	}
	for _, wantFlag := range []string{"--from", "--to", "--type"} {
		if !slices.Contains(convBeforeReq.values, wantFlag) {
			t.Fatalf("convert '' before required flags missing %q in %v", wantFlag, convBeforeReq.values)
		}
	}
	convAfterReq := runComplete(t, projDir, nil, nil, nil, "convert", "--type", "acme.orders.v1.Order", "--from", "bin", "--to", "json", "")
	if convAfterReq.directive != cobra.ShellCompDirectiveFilterFileExt || !slices.Equal(convAfterReq.values, []string{"proto"}) {
		t.Fatalf("convert '' after required flags: got %v (%v), want [proto] FilterFileExt", convAfterReq.values, convAfterReq.directive)
	}
	convWithDSArgs := runComplete(t, projDir, nil, nil, nil, "convert", "--descriptor-set", "billing.binpb", "--type", "acme.billing.v1.Invoice", "--from", "bin", "--to", "json", "")
	if convWithDSArgs.directive != cobra.ShellCompDirectiveNoFileComp || len(convWithDSArgs.values) != 0 {
		t.Fatalf("convert --descriptor-set positional args: got %v (%v), want empty NoFileComp", convWithDSArgs.values, convWithDSArgs.directive)
	}
	// Missing --config on convert --type and test --rule must not fall back to ambient wd.
	if got := runComplete(t, projDir, nil, nil, nil, "convert", "--config", "missing.yaml", "--type", ""); len(got.values) != 0 {
		t.Fatalf("convert --config missing.yaml --type: got %v, want empty", got.values)
	}
	if got := runComplete(t, projDir, nil, nil, nil, "test", "--config", "missing.yaml", "--rule", ""); len(got.values) != 0 {
		t.Fatalf("test --config missing.yaml --rule: got %v, want empty", got.values)
	}

	// Context cancellation stops ListMessageNames and ListTestRuleIDs promptly.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if names, _ := schema.ListMessageNames(canceledCtx, schema.ListMessageNamesOptions{
		World: schema.WorldOptions{WorkingDir: projDir},
	}); len(names) != 0 {
		t.Fatalf("ListMessageNames with canceled ctx returned %v, want empty", names)
	}
	if _, err := check.ListTestRuleIDs(canceledCtx, check.TestOptions{WorkingDir: projDir}); err == nil {
		t.Fatalf("ListTestRuleIDs with canceled ctx succeeded, want error")
	}

	// 4. test --rule discovers local *.rules.yaml IDs, deduplicates, and ignores broken sibling rule files.
	rulesAll := runComplete(t, projDir, nil, nil, nil, "test", "--rule", "")
	if !slices.Equal(rulesAll.values, []string{"ORDER_ID_STRING", "ORDER_NO_DELETE"}) {
		t.Fatalf("test --rule: got %v", rulesAll.values)
	}
	if rulesAll.descs["ORDER_ID_STRING"] != "lint (field)" {
		t.Fatalf("test --rule desc = %q, want %q", rulesAll.descs["ORDER_ID_STRING"], "lint (field)")
	}
	rulesDedup := runComplete(t, projDir, nil, nil, nil, "test", "--rule", "ORDER_ID_STRING", "--rule", "")
	if !slices.Equal(rulesDedup.values, []string{"ORDER_NO_DELETE"}) {
		t.Fatalf("test --rule dedup: got %v, want [ORDER_NO_DELETE]", rulesDedup.values)
	}
}

func TestCompletionWorkspaceTargetsAndDegradation(t *testing.T) {
	wsDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsDir, map[string]string{
		"pb.work": "use:\n  - apis/orders\n  - apis/payments\n",
		"apis/orders/pb.yaml": `module: github.com/acme/orders
generate:
  jobs:
    orders_go:
      plugins:
        - ref: ghcr.io/acme/protoc-gen-go:v1.0.0
          out: gen/go
`,
		"apis/payments/pb.yaml": `module: github.com/acme/payments
generate:
  jobs:
    payments_ts:
      plugins:
        - ref: ghcr.io/acme/protoc-gen-ts:v1.0.0
          out: gen/ts
`,
		"apis/orders/order.proto":     "edition = \"2023\";\npackage acme.orders.v1;\nmessage Order {}\n",
		"apis/payments/payment.proto": "edition = \"2023\";\npackage acme.payments.v1;\nmessage Payment {}\n",
	})

	// At workspace root: suggests ONLY valid relative member dirs (never module paths), and every
	// completed value executes cleanly with pb ls-files and pb build.
	offlineEnv := map[string]string{"PBPROXY": "off"}
	wsRootTargets := runComplete(t, wsDir, offlineEnv, nil, nil, "build", "")
	wantRoot := []string{"apis/orders", "apis/payments"}
	if !slices.Equal(wsRootTargets.values, wantRoot) || wsRootTargets.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("workspace root targets: got %v (%v), want %v", wsRootTargets.values, wsRootTargets.directive, wantRoot)
	}
	for _, target := range wsRootTargets.values {
		lsRes := execCLI(t, wsDir, offlineEnv, "", nil, nil, "ls-files", target)
		if lsRes.code != 0 {
			t.Fatalf("pb ls-files %s (completed target) failed: code=%d stderr=%q", target, lsRes.code, lsRes.stderr)
		}
		buildRes := execCLI(t, wsDir, offlineEnv, "", nil, nil, "build", "-o", "-", target)
		if buildRes.code != 0 {
			t.Fatalf("pb build -o - %s (completed target) failed: code=%d stderr=%q", target, buildRes.code, buildRes.stderr)
		}
	}
	// Normalized deduplication omits already-supplied member targets even when spelled ./apis/orders/.
	wsDedup := runComplete(t, wsDir, offlineEnv, nil, nil, "build", "./apis/orders/", "")
	if !slices.Equal(wsDedup.values, []string{"apis/payments"}) {
		t.Fatalf("workspace target normalized dedup: got %v, want [apis/payments]", wsDedup.values)
	}
	// Explicit -I in workspace root enters manifest-free mode and falls back to .proto files.
	wsInclude := runComplete(t, wsDir, offlineEnv, nil, nil, "build", "-I", "apis/orders", "")
	if wsInclude.directive != cobra.ShellCompDirectiveFilterFileExt || !slices.Equal(wsInclude.values, []string{"proto"}) {
		t.Fatalf("workspace -I target: got %v (%v), want [proto] FilterFileExt", wsInclude.values, wsInclude.directive)
	}

	// Drilling into a member directory falls back to .proto file/dir completion.
	wsDrill := runComplete(t, wsDir, offlineEnv, nil, nil, "build", "apis/orders/")
	if wsDrill.directive != cobra.ShellCompDirectiveFilterFileExt || !slices.Equal(wsDrill.values, []string{"proto"}) {
		t.Fatalf("workspace subdir drill: got %v (%v), want [proto] FilterFileExt", wsDrill.values, wsDrill.directive)
	}

	// Inside a specific member directory: falls back to local .proto files (never bogus module paths),
	// generate --job scopes to active member, and dep update omits sibling unpinned deps.
	ordersDir := filepath.Join(wsDir, "apis", "orders")
	inMemberEmpty := runComplete(t, ordersDir, offlineEnv, nil, nil, "build", "")
	if inMemberEmpty.directive != cobra.ShellCompDirectiveFilterFileExt || !slices.Equal(inMemberEmpty.values, []string{"proto"}) {
		t.Fatalf("inside member empty target: got %v (%v)", inMemberEmpty.values, inMemberEmpty.directive)
	}
	inMemberMod := runComplete(t, ordersDir, offlineEnv, nil, nil, "build", "github.com/acme/")
	if inMemberMod.directive != cobra.ShellCompDirectiveFilterFileExt || !slices.Equal(inMemberMod.values, []string{"proto"}) {
		t.Fatalf("inside member module-like prefix should fall back to FilterFileExt, got %v (%v)", inMemberMod.values, inMemberMod.directive)
	}
	rootJobs := runComplete(t, wsDir, offlineEnv, nil, nil, "generate", "--job", "")
	if !slices.Equal(rootJobs.values, []string{"orders_go", "payments_ts"}) {
		t.Fatalf("workspace root generate --job: got %v", rootJobs.values)
	}
	memberJobs := runComplete(t, ordersDir, offlineEnv, nil, nil, "generate", "--job", "")
	if !slices.Equal(memberJobs.values, []string{"orders_go"}) {
		t.Fatalf("workspace member generate --job: got %v", memberJobs.values)
	}

	// Separate workspace with sibling-only unpinned dep: dep update inside apis/orders omits it,
	// while dep update at workspace root includes it.
	wsDepDir := t.TempDir()
	pbtest.WriteFilesIn(t, wsDepDir, map[string]string{
		"pb.work":               "use:\n  - apis/orders\n  - apis/payments\n",
		"apis/orders/pb.yaml":   "module: github.com/acme/orders\n",
		"apis/payments/pb.yaml": "module: github.com/acme/payments\ndeps:\n  github.com/acme/payments-only-dep: v0.1.0\n",
	})
	memberUpd := runComplete(t, filepath.Join(wsDepDir, "apis", "orders"), offlineEnv, nil, nil, "dep", "update", "")
	if slices.Contains(memberUpd.values, "github.com/acme/payments-only-dep") {
		t.Fatalf("workspace member dep update should omit sibling unpinned dep: %v", memberUpd.values)
	}
	rootUpd := runComplete(t, wsDepDir, offlineEnv, nil, nil, "dep", "update", "")
	if !slices.Contains(rootUpd.values, "github.com/acme/payments-only-dep") {
		t.Fatalf("workspace root dep update should include member direct dep: %v", rootUpd.values)
	}

	// Graceful degradation on broken pb.yaml / broken pb.lock / outside project / no Git.
	brokenDir := t.TempDir()
	pbtest.WriteFilesIn(t, brokenDir, map[string]string{
		"pb.yaml": "module: [unterminated\n",
		"pb.lock": "version: notanumber\n",
	})
	for _, args := range [][]string{
		{"generate", "--job", ""},
		{"generate", "--plugin-override", ""},
		{"dep", "why", ""},
		{"dep", "update", ""},
		{"dep", "get", ""},
		{"export", "out", "--exclude", ""},
		{"convert", "--type", ""},
		{"test", "--rule", ""},
		{"init", ""},
	} {
		got := runComplete(t, brokenDir, nil, nil, nil, args...)
		if len(got.values) != 0 || got.directive != cobra.ShellCompDirectiveNoFileComp {
			t.Fatalf("degraded %v: got %v (%v), want empty NoFileComp", args, got.values, got.directive)
		}
	}
	// Outside any Git repo and with broken pb.yaml, breaking --against still allows file/dir fallback.
	noGitAgainst := runComplete(t, brokenDir, nil, nil, nil, "breaking", "--against", "")
	if len(noGitAgainst.values) != 0 || noGitAgainst.directive != cobra.ShellCompDirectiveDefault {
		t.Fatalf("degraded breaking --against: got %v (%v), want empty Default", noGitAgainst.values, noGitAgainst.directive)
	}

	// Workspace with "." in use: empty target falls back to .proto files so root files aren't hidden,
	// while typing a member prefix still completes workspace members.
	dotWsDir := t.TempDir()
	pbtest.WriteFilesIn(t, dotWsDir, map[string]string{
		"pb.work":       "use:\n  - .\n  - sub\n",
		"pb.yaml":       "module: github.com/acme/root\n",
		"root.proto":    "edition = \"2023\";\npackage acme.root.v1;\nmessage RootMsg {}\n",
		"sub/pb.yaml":   "module: github.com/acme/sub\n",
		"sub/sub.proto": "edition = \"2023\";\npackage acme.sub.v1;\nmessage SubMsg {}\n",
	})
	dotEmpty := runComplete(t, dotWsDir, nil, nil, nil, "build", "")
	if dotEmpty.directive != cobra.ShellCompDirectiveFilterFileExt || !slices.Equal(dotEmpty.values, []string{"proto"}) {
		t.Fatalf("dot workspace empty target: got %v (%v), want [proto] FilterFileExt", dotEmpty.values, dotEmpty.directive)
	}
	dotPrefix := runComplete(t, dotWsDir, nil, nil, nil, "build", "s")
	if !slices.Equal(dotPrefix.values, []string{"sub"}) || dotPrefix.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("dot workspace prefix target: got %v (%v), want [sub]", dotPrefix.values, dotPrefix.directive)
	}

	// Unborn Git repo (zero commits) must not suggest broken HEAD.
	unbornDir := t.TempDir()
	pbtest.InitGitRepoWithOrigin(t, unbornDir, "https://github.com/acme/empty.git")
	unbornAgainst := runComplete(t, unbornDir, nil, nil, nil, "breaking", "--against", "")
	if slices.Contains(unbornAgainst.values, "HEAD") {
		t.Fatalf("unborn repo should not suggest HEAD: %v", unbornAgainst.values)
	}

	// Manifest-free -I convert --type and explicit rules dir test --rule, plus brand-new dep get @.
	mfDir := t.TempDir()
	pbtest.WriteFilesIn(t, mfDir, map[string]string{
		"proto/demo/v1/demo.proto": "edition = \"2023\";\npackage demo.v1;\nmessage Ping {}\n",
		"rules/demo.rules.yaml": `celEnv: 1
rules:
  - id: DEMO_RULE
    kind: lint
    target: file
    severity: error
    cel: "true"
    message: "ok"
`,
	})
	mfType := runComplete(t, mfDir, nil, nil, nil, "convert", "-I", "proto", "--type", "")
	if !slices.Equal(mfType.values, []string{"demo.v1.Ping"}) {
		t.Fatalf("manifest-free convert -I --type: got %v, want [demo.v1.Ping]", mfType.values)
	}
	mfRule := runComplete(t, mfDir, nil, nil, nil, "test", "rules", "--rule", "")
	if !slices.Equal(mfRule.values, []string{"DEMO_RULE"}) {
		t.Fatalf("manifest-free test --rule: got %v, want [DEMO_RULE]", mfRule.values)
	}
	brandNewGet := runComplete(t, mfDir, nil, nil, nil, "dep", "get", "github.com/googleapis/googleapis@")
	if !slices.Equal(brandNewGet.values, []string{
		"github.com/googleapis/googleapis@latest",
		"github.com/googleapis/googleapis@none",
	}) {
		t.Fatalf("brand-new dep get @: got %v", brandNewGet.values)
	}

	// Verify generated completion scripts for all 4 shells invoke dynamic __complete,
	// and verify the patched Bash v2 special-char handler handles both ':' and '=' cleanly.
	var bashScript string
	for _, sh := range []string{"bash", "zsh", "fish", "powershell"} {
		res := execCLI(t, mfDir, nil, "", nil, nil, "completion", sh)
		if res.code != 0 || !strings.Contains(res.stdout, cobra.ShellCompRequestCmd) {
			t.Fatalf("pb completion %s: code=%d missing %q", sh, res.code, cobra.ShellCompRequestCmd)
		}
		if sh == "bash" {
			bashScript = res.stdout
		}
	}
	if !strings.Contains(bashScript, "__pb_handle_special_chars") {
		t.Fatalf("bash completion script missing patched __pb_handle_special_chars helper")
	}
	if bashBin, err := exec.LookPath("bash"); err == nil {
		scriptPath := filepath.Join(mfDir, "pb.bash")
		if err := os.WriteFile(scriptPath, []byte(bashScript), 0o644); err != nil {
			t.Fatalf("write pb.bash: %v", err)
		}
		checkCmd := exec.Command(bashBin, "-euc", `
			source "$1"
			COMP_WORDBREAKS=$' \t\n"\'><=;|&(:'
			COMPREPLY=("ghcr.io/acme/go:v1.0.0=bin/")
			__pb_handle_special_chars "ghcr.io/acme/go:v1.0.0=bi"
			[[ "${COMPREPLY[0]}" == "bin/" ]] || { echo "got: ${COMPREPLY[0]}" >&2; exit 1; }

			COMPREPLY=("ghcr.io/acme/go:v1.0.0=")
			__pb_handle_special_chars "ghcr.io/acme/go:v1"
			[[ "${COMPREPLY[0]}" == "v1.0.0=" ]] || { echo "got: ${COMPREPLY[0]}" >&2; exit 1; }

			COMPREPLY=("linux/amd64=dist/linux_amd64/")
			__pb_handle_special_chars "linux/amd64=dist/"
			[[ "${COMPREPLY[0]}" == "dist/linux_amd64/" ]] || { echo "got: ${COMPREPLY[0]}" >&2; exit 1; }
		`, "_", scriptPath)
		if out, err := checkCmd.CombinedOutput(); err != nil {
			t.Fatalf("bash __pb_handle_special_chars check failed: %v\n%s", err, out)
		}
	}
}
