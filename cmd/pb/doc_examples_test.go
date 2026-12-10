package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	git "github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"

	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
	"github.com/greatliontech/pb/internal/pbtest/ocitest"
)

func initEmptyGitRepo(t *testing.T, repoDir string) {
	t.Helper()
	repo, err := git.Init(t.Context(), repoDir, git.DefaultInitOptions())
	if err != nil {
		t.Fatalf("git.Init: %v", err)
	}
	if err := gitdir.Close(repo); err != nil {
		t.Fatalf("gitdir.Close: %v", err)
	}
}

func commitMainBranch(t *testing.T, repoDir string, files map[string]string) {
	t.Helper()
	ctx := t.Context()
	repo, err := git.Open(ctx, filepath.Join(repoDir, ".git"), git.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("git.Open: %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	gFiles := make([]gittest.File, 0, len(files))
	for rel, content := range files {
		gFiles = append(gFiles, gittest.File{
			Path: rel,
			Mode: object.ModeRegular,
			Data: []byte(content),
		})
	}
	tree := gittest.PersistTree(t, repo.Objects(), repo.Format(), gFiles)
	ident := object.Identity{
		Name:  "PB Test",
		Email: "pb@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	cm, err := object.NewCommit(ctx, repo.Format(), object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Initial orders schema\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := repo.Objects().Persist(ctx, cm); err != nil {
		t.Fatalf("Persist(commit): %v", err)
	}
	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := repo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, Old: reference.ExpectAny(), New: reference.SetDirect(cm.ID())},
			{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef), NoDeref: true},
		},
	}); err != nil {
		t.Fatalf("RawReferences.Update: %v", err)
	}
}

func isolatedCLIEnvMap(t *testing.T) map[string]string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdgCfg := filepath.Join(root, "xdg-config")
	xdgCache := filepath.Join(root, "xdg-cache")
	appData := filepath.Join(root, "appdata")
	localAppData := filepath.Join(root, "localappdata")
	progData := filepath.Join(root, "programdata")
	pbCache := filepath.Join(root, "pbcache")
	for _, d := range []string{home, xdgCfg, xdgCache, appData, localAppData, progData, pbCache} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"XDG_CONFIG_HOME": xdgCfg,
		"XDG_CACHE_HOME":  xdgCache,
		"APPDATA":         appData,
		"AppData":         appData,
		"LOCALAPPDATA":    localAppData,
		"LocalAppData":    localAppData,
		"ProgramData":     progData,
		"PROGRAMDATA":     progData,
		"PBCACHE":         pbCache,
	}
}

func TestGuidesAndReadmeSnippetsLinksAndRuleSuites(t *testing.T) {
	t.Parallel()

	readmePath, readmeRaw := readRepoDoc(t, "README.md")
	docsIndexPath, docsIndexRaw := readRepoDoc(t, "docs/README.md")

	verifyMarkdownRelativeLinks(t, readmePath, readmeRaw)
	verifyMarkdownRelativeLinks(t, docsIndexPath, docsIndexRaw)
	readmeSnips := verifyMarkdownTitledSnippets(t, readmePath, readmeRaw, true)
	if len(readmeSnips) == 0 {
		t.Fatal("expected at least one verified titled snippet in README.md")
	}

	guidesDir := filepath.Join("..", "..", "docs", "guides")
	entries, err := os.ReadDir(guidesDir)
	if err != nil {
		t.Fatalf("reading %s: %v", guidesDir, err)
	}

	var guideFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			guideFiles = append(guideFiles, e.Name())
		}
	}
	slices.Sort(guideFiles)
	wantGuides := []string{
		"code-generation-and-plugins.md",
		"compiling-and-payloads.md",
		"concepts.md",
		"editors-and-ci.md",
		"getting-started.md",
		"lint-breaking-and-rules.md",
		"migrating-from-buf.md",
		"modules-and-workspaces.md",
		"private-origins-and-registries.md",
		"provenance-and-trust.md",
		"troubleshooting.md",
	}
	if !slices.Equal(guideFiles, wantGuides) {
		t.Fatalf("docs/guides/*.md = %v, want %v", guideFiles, wantGuides)
	}

	var lintGuideSnips []titledFenceSnippet
	totalGuideSnips := 0
	for _, name := range guideFiles {
		if !strings.Contains(docsIndexRaw, "guides/"+name) {
			t.Errorf("docs/README.md does not link to guides/%s", name)
		}
		if !strings.Contains(readmeRaw, "docs/guides/"+name) {
			t.Errorf("README.md does not link to docs/guides/%s", name)
		}
		gPath, gRaw := readRepoDoc(t, "docs/guides/"+name)
		verifyMarkdownRelativeLinks(t, gPath, gRaw)
		snips := verifyMarkdownTitledSnippets(t, gPath, gRaw, true)
		if name == "lint-breaking-and-rules.md" {
			lintGuideSnips = snips
		}
		totalGuideSnips += len(snips)
		if strings.Contains(gRaw, "pb migrate --config") {
			t.Errorf("%s documents removed flag 'pb migrate --config'", gPath)
		}
	}
	if totalGuideSnips < 12 {
		t.Fatalf("expected at least 12 verified titled snippets across docs/guides/*.md, got %d", totalGuideSnips)
	}

	// Execute `rules/acme.rules.yaml` + `rules/acme.test.yaml` + `rules/acme_test.proto`
	// from `docs/guides/lint-breaking-and-rules.md` through the real `pb test` CLI command!
	suiteDir := t.TempDir()
	envMap := isolatedCLIEnvMap(t)
	wroteRuleSuite := 0
	for _, sn := range lintGuideSnips {
		if sn.title == "rules/acme.rules.yaml" || sn.title == "rules/acme.test.yaml" || sn.title == "rules/acme_test.proto" {
			dst := filepath.Join(suiteDir, filepath.FromSlash(sn.title))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte(sn.body), 0o644); err != nil {
				t.Fatal(err)
			}
			wroteRuleSuite++
		}
	}
	if wroteRuleSuite != 3 {
		t.Fatalf("expected rules/acme.rules.yaml, rules/acme.test.yaml, and rules/acme_test.proto in lint-breaking-and-rules.md, got %d", wroteRuleSuite)
	}
	res := execCLI(t, suiteDir, envMap, "", nil, nil, "test", "./rules")
	if res.code != 0 || !strings.Contains(res.stdout, "3 passed") {
		t.Fatalf("pb test ./rules on lint-breaking-and-rules.md fixtures failed: code=%d stdout=%q stderr=%q",
			res.code, res.stdout, res.stderr)
	}
}

func TestDocumentedEndToEndWorkflows(t *testing.T) {
	t.Parallel()

	// Load the real vendored `pb-rules` corpus so `getting-started.md` executes against all 83 rules
	// and `buf-rules@v0.3.0` exercises transitive `pb-rules@v0.1.1` lockfile pinning offline.
	rawPBRules, err := readTestdataRulesetFiles("pb-rules")
	if err != nil {
		t.Fatalf("readTestdataRulesetFiles(pb-rules): %v", err)
	}
	pbRuleFiles := map[string]string{
		"pb.yaml": "module: github.com/greatliontech/pb-rules\n",
	}
	for k, v := range rawPBRules {
		pbRuleFiles[k] = string(v)
	}

	// Pre-populate a hermetic module proxy serving `github.com/greatliontech/pb-rules@v0.1.1`,
	// `github.com/greatliontech/buf-rules@v0.3.0`,
	// `github.com/bufbuild/protovalidate/proto/protovalidate@v0.10.0`,
	// `github.com/googleapis/googleapis@v0.0.0-20260115120000-0123456789ab`, and
	// `github.com/acme/common@v1.3.0` so documented workflows execute with zero external network I/O.
	_, clientOpts := startTestModuleProxy(t, map[string][]pbtest.ModuleSpec{
		"github.com/greatliontech/pb-rules": {
			buildProxyModuleVer(t, "github.com/greatliontech/pb-rules", "v0.1.1", pbRuleFiles),
		},
		"github.com/greatliontech/buf-rules": {
			buildProxyModuleVer(t, "github.com/greatliontech/buf-rules", "v0.3.0", map[string]string{
				"pb.yaml": "module: github.com/greatliontech/buf-rules\n",
				"buf.rules.yaml": `celEnv: 1
imports:
  - path: github.com/greatliontech/pb-rules
    version: v0.1.1
    alias: core
rules:
  - id: FIELD_LOWER_SNAKE_CASE
    kind: lint
    target: field
    severity: error
    tags:
      - STANDARD
    cel: field.name == case(field.name, "snake")
    message:
      cel: "\"field \" + field.name + \" must be lower_snake_case\""
  - id: ENUM_ZERO_VALUE_SUFFIX
    kind: lint
    target: enum-value
    severity: error
    tags:
      - STANDARD
    params:
      - name: suffix
        type: string
        default: _UNSPECIFIED
    cel: core.enumZeroValueSuffix(enumValue, params.suffix)
    message:
      cel: "\"zero enum value \" + enumValue.name + \" must end with \" + params.suffix"
  - id: FILE_NO_DELETE
    kind: breaking
    target: file
    severity: error
    tags:
      - FILE
    params:
      - name: ignore_unstable_packages
        type: bool
        default: false
    cel: new != null
    message:
      cel: "\"file \" + old.name + \" was deleted\""
`,
			}),
		},
		"github.com/bufbuild/protovalidate/proto/protovalidate": {
			buildProxyModuleVer(t, "github.com/bufbuild/protovalidate/proto/protovalidate", "v0.10.0", map[string]string{
				"pb.yaml": "module: github.com/bufbuild/protovalidate/proto/protovalidate\n",
				"buf/validate/validate.proto": `syntax = "proto3";

package buf.validate;
`,
			}),
		},
		"github.com/googleapis/googleapis": {
			buildProxyModuleVer(t, "github.com/googleapis/googleapis", "v0.0.0-20260115120000-0123456789ab", map[string]string{
				"google/type/money.proto": `syntax = "proto3";

package google.type;

message Money {
  string currency_code = 1;
}
`,
			}),
		},
		"github.com/acme/common": {
			buildProxyModuleVer(t, "github.com/acme/common", "v1.3.0", map[string]string{
				"pb.yaml": "module: github.com/acme/common\n",
				"acme/common/v1/money.proto": `syntax = "proto3";

package acme.common.v1;

message Money {
  string currency_code = 1;
  int64 units = 2;
}
`,
			}),
		},
	})

	// 1. Getting Started linear workflow: `pb init` -> `root: proto` -> `pb fmt` -> `pb ls-files` ->
	//    `pb build` -> `pb convert` -> `pb dep get` + `pb dep verify` -> Step 5 `pb.yaml` (`breaking.against: main`) ->
	//    `pb dep tidy` -> `pb lint` -> initial `main` Git commit -> `pb breaking` -> `pb export`.
	t.Run("getting_started_linear_walkthrough", func(t *testing.T) {
		dir := t.TempDir()
		envMap := isolatedCLIEnvMap(t)

		initEmptyGitRepo(t, dir)
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "init", "github.com/acme/orders"); r.code != 0 {
			t.Fatalf("pb init failed: %+v", r)
		}
		_, gsRaw := readRepoDoc(t, "docs/guides/getting-started.md")
		gsSnips := extractFenceSnippets(t, "getting-started.md", gsRaw, false)
		var orderProto, step5PBYAML, localFixRules string
		for _, sn := range gsSnips {
			if sn.title == "proto/acme/orders/v1/order.proto" {
				orderProto = sn.body
			}
			if sn.title == "pb.yaml" && strings.Contains(sn.body, "against: main") {
				step5PBYAML = sn.body
			}
			if sn.title == "rules/local_fix.rules.yaml" {
				localFixRules = sn.body
			}
		}
		if orderProto == "" || step5PBYAML == "" || localFixRules == "" {
			t.Fatal("missing expected order.proto, step 5 pb.yaml, or rules/local_fix.rules.yaml snippet in getting-started.md")
		}
		if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte("module: github.com/acme/orders\nroot: proto\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		protoFile := filepath.Join(dir, "proto", "acme", "orders", "v1", "order.proto")
		if err := os.MkdirAll(filepath.Dir(protoFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(protoFile, []byte(orderProto), 0o644); err != nil {
			t.Fatal(err)
		}

		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "fmt", "--check"); r.code != 0 {
			t.Fatalf("pb fmt --check failed: %+v", r)
		}
		lsRes := execCLI(t, dir, envMap, "", clientOpts, nil, "ls-files")
		if lsRes.code != 0 || strings.TrimSpace(lsRes.stdout) != "proto/acme/orders/v1/order.proto" {
			t.Fatalf("pb ls-files = %+v", lsRes)
		}
		binpbPath := filepath.Join(dir, "orders.binpb")
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "build", "-o", binpbPath); r.code != 0 {
			t.Fatalf("pb build failed: %+v", r)
		}
		toBin := execCLI(t, dir, envMap, `{"orderId":"ord_1","totalCents":"4200"}`, clientOpts, nil,
			"convert", "--descriptor-set", binpbPath, "--type", "acme.orders.v1.Order", "--from", "json", "--to", "bin")
		if toBin.code != 0 || len(toBin.stdout) == 0 {
			t.Fatalf("pb convert json->bin failed: %+v", toBin)
		}
		toJSON := execCLI(t, dir, envMap, toBin.stdout, clientOpts, nil,
			"convert", "--descriptor-set", binpbPath, "--type", "acme.orders.v1.Order", "--from", "bin", "--to", "json")
		if toJSON.code != 0 || !strings.Contains(toJSON.stdout, "ord_1") {
			t.Fatalf("pb convert bin->json failed: %+v", toJSON)
		}

		// Step 4: `pb dep get` + `pb dep verify`.
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "dep", "get", "github.com/bufbuild/protovalidate/proto/protovalidate@latest"); r.code != 0 {
			t.Fatalf("pb dep get failed: %+v", r)
		}
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "dep", "verify"); r.code != 0 {
			t.Fatalf("pb dep verify failed: %+v", r)
		}

		// Step 5: write Step 5 `pb.yaml` (`breaking.against: main`), run `pb dep tidy` + `pb lint` BEFORE any commit,
		// commit baseline on `main` via in-process `gittest`, and run `pb breaking`!
		if err := os.WriteFile(filepath.Join(dir, "pb.yaml"), []byte(step5PBYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "dep", "tidy"); r.code != 0 {
			t.Fatalf("pb dep tidy (step 5) failed: %+v", r)
		}
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "lint"); r.code != 0 {
			t.Fatalf("pb lint before initial commit failed: %+v", r)
		}
		pbBytes, _ := os.ReadFile(filepath.Join(dir, "pb.yaml"))
		lockBytes, _ := os.ReadFile(filepath.Join(dir, "pb.lock"))
		if !strings.Contains(string(lockBytes), "path: github.com/greatliontech/pb-rules") || !strings.Contains(string(lockBytes), "version: v0.1.1") {
			t.Fatalf("expected pb.lock to pin pb-rules@v0.1.1, got:\n%s", lockBytes)
		}

		// Negative + `--fix` probe proving `pb-rules@v0.1.1` rules actually execute and auto-fix on the project.
		violatingOrderProto := strings.Replace(orderProto, "string order_id = 1;", "string orderID = 1;", 1)
		if err := os.WriteFile(protoFile, []byte(violatingOrderProto), 0o644); err != nil {
			t.Fatal(err)
		}
		if badRes := execCLI(t, dir, envMap, "", clientOpts, nil, "lint"); badRes.code == 0 || !strings.Contains(badRes.stderr, "pb:FIELD_LOWER_SNAKE_CASE") {
			t.Fatalf("expected pb lint to report pb:FIELD_LOWER_SNAKE_CASE on violating order.proto, got: %+v", badRes)
		}
		if fixRes := execCLI(t, dir, envMap, "", clientOpts, nil, "lint", "--fix"); fixRes.code != 0 {
			t.Fatalf("expected pb lint --fix to fix pb:FIELD_LOWER_SNAKE_CASE, got: %+v", fixRes)
		}
		repairedProto, err := os.ReadFile(protoFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(repairedProto) != orderProto {
			t.Fatalf("expected pb lint --fix to restore canonical order.proto:\ngot:\n%s\nwant:\n%s", repairedProto, orderProto)
		}
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "lint"); r.code != 0 {
			t.Fatalf("pb lint after --fix failed: %+v", r)
		}

		commitMainBranch(t, dir, map[string]string{
			"pb.yaml":                          string(pbBytes),
			"pb.lock":                          string(lockBytes),
			"proto/acme/orders/v1/order.proto": orderProto,
		})
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "breaking"); r.code != 0 {
			t.Fatalf("pb breaking against main failed: %+v", r)
		}

		exportDir := filepath.Join(t.TempDir(), "exported-proto")
		if r := execCLI(t, dir, envMap, "", clientOpts, nil, "export", exportDir); r.code != 0 {
			t.Fatalf("pb export failed: %+v", r)
		}
		if _, err := os.Stat(filepath.Join(exportDir, "acme", "orders", "v1", "order.proto")); err != nil {
			t.Fatalf("expected exported order.proto: %v", err)
		}

		// Execute the `rules/local_fix.rules.yaml` quick-fix snippet from `getting-started.md` via `pb lint --fix`.
		fixDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(fixDir, "rules"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(fixDir, "proto", "acme", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fixDir, "rules", "local_fix.rules.yaml"), []byte(localFixRules), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fixDir, "pb.yaml"), []byte("module: github.com/acme/fix\nroot: proto\nrulesets:\n  local: ./rules\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		badProto := filepath.Join(fixDir, "proto", "acme", "v1", "bad.proto")
		if err := os.WriteFile(badProto, []byte("edition = \"2023\";\n\npackage acme.v1;\n\nmessage Bad {\n  string orderID = 1;\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := execCLI(t, fixDir, envMap, "", clientOpts, nil, "lint", "--fix"); r.code != 0 {
			t.Fatalf("pb lint --fix on getting-started.md local_fix.rules.yaml failed: %+v", r)
		}
		fixedBytes, err := os.ReadFile(badProto)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(fixedBytes), "string order_id = 1;") {
			t.Fatalf("expected pb lint --fix to rewrite orderID -> order_id, got:\n%s", fixedBytes)
		}
	})

	// 2. Exact `migrating-from-buf.md` Before & After parity (both raw `migrated/pb.yaml` and pruned `pb.yaml`) + `--dir proto --remove-buf` comment rewrite!
	t.Run("buf_migrate_exact_guide_example_and_subdir", func(t *testing.T) {
		_, migRaw := readRepoDoc(t, "docs/guides/migrating-from-buf.md")
		migSnips := extractFenceSnippets(t, "migrating-from-buf.md", migRaw, false)
		var guideBufYAML, guideBufGenYAML, wantPrunedPBYAML, wantMigratedPBYAML string
		for _, sn := range migSnips {
			switch sn.title {
			case "buf.yaml":
				guideBufYAML = sn.body
			case "buf.gen.yaml":
				guideBufGenYAML = sn.body
			case "pb.yaml":
				wantPrunedPBYAML = sn.body
			case "migrated/pb.yaml":
				wantMigratedPBYAML = sn.body
			}
		}
		if guideBufYAML == "" || guideBufGenYAML == "" || wantPrunedPBYAML == "" || wantMigratedPBYAML == "" {
			t.Fatal("missing buf.yaml, buf.gen.yaml, pb.yaml, or migrated/pb.yaml snippet in migrating-from-buf.md")
		}

		reg := ocitest.NewRegistry(
			t,
			"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
			"ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0",
		)

		exDir := t.TempDir()
		envMap := isolatedCLIEnvMap(t)
		initEmptyGitRepo(t, exDir)
		if err := os.MkdirAll(filepath.Join(exDir, "proto", "acme", "orders", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(exDir, "buf.yaml"), []byte(guideBufYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(exDir, "buf.gen.yaml"), []byte(guideBufGenYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		srcProto := `syntax = "proto3";

package acme.orders.v1;

import "buf/validate/validate.proto";
import "google/type/money.proto";

enum OrderState {
  ORDER_STATE_UNKNOWN = 0;
}

message Order {
  // buf:lint:ignore FIELD_LOWER_SNAKE_CASE
  string orderID = 1;
  google.type.Money total = 2;
}
`
		protoPath := filepath.Join(exDir, "proto", "acme", "orders", "v1", "order.proto")
		if err := os.WriteFile(protoPath, []byte(srcProto), 0o644); err != nil {
			t.Fatal(err)
		}

		migRes := execCLI(t, exDir, envMap, "", clientOpts, reg.RewriteTransport(),
			"migrate", "--module", "github.com/acme/orders", "--remove-buf")
		if migRes.code != 0 {
			t.Fatalf("pb migrate on migrating-from-buf.md example failed: %+v", migRes)
		}
		gotPBYAMLBytes, err := os.ReadFile(filepath.Join(exDir, "pb.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotPBYAMLBytes) != wantMigratedPBYAML {
			t.Fatalf("migrating-from-buf.md migrated/pb.yaml drifted from actual pb migrate output:\ngot:\n%s\nwant:\n%s",
				string(gotPBYAMLBytes), wantMigratedPBYAML)
		}
		rewritten, err := os.ReadFile(protoPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rewritten), "// pb:ignore buf:FIELD_LOWER_SNAKE_CASE") {
			t.Fatalf("expected // pb:ignore rewrite in order.proto, got:\n%s", rewritten)
		}

		// Verify the pruned Go + Connect `pb.yaml` showcase in `migrating-from-buf.md` reconciles and checks cleanly!
		if err := os.WriteFile(filepath.Join(exDir, "pb.yaml"), []byte(wantPrunedPBYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := execCLI(t, exDir, envMap, "", clientOpts, reg.RewriteTransport(), "dep", "tidy"); r.code != 0 {
			t.Fatalf("pb dep tidy on pruned migrating-from-buf.md pb.yaml failed: %+v", r)
		}
		lockBytes, err := os.ReadFile(filepath.Join(exDir, "pb.lock"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(lockBytes), "github.com/greatliontech/buf-rules") || !strings.Contains(string(lockBytes), "github.com/greatliontech/pb-rules") {
			t.Fatalf("expected pb.lock to pin both buf-rules and transitive pb-rules, got:\n%s", lockBytes)
		}
		commitMainBranch(t, exDir, map[string]string{
			"pb.yaml":                          wantPrunedPBYAML,
			"pb.lock":                          string(lockBytes),
			"proto/acme/orders/v1/order.proto": string(rewritten),
		})
		if r := execCLI(t, exDir, envMap, "", clientOpts, reg.RewriteTransport(), "lint", "--locked"); r.code != 0 {
			t.Fatalf("pb lint --locked on pruned migrating-from-buf.md pb.yaml failed: %+v", r)
		}
		if r := execCLI(t, exDir, envMap, "", clientOpts, reg.RewriteTransport(), "breaking", "--locked"); r.code != 0 {
			t.Fatalf("pb breaking --locked on pruned migrating-from-buf.md pb.yaml failed: %+v", r)
		}

		// Also verify `pb migrate --dir subdir` when buf.yaml lives in a subdirectory.
		subRepoDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(subRepoDir, "proto", "acme", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subRepoDir, "proto", "buf.yaml"), []byte("version: v2\nlint:\n  use:\n    - STANDARD\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subRepoDir, "proto", "acme", "v1", "ping.proto"), []byte("syntax = \"proto3\";\n\npackage acme.v1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := execCLI(t, subRepoDir, isolatedCLIEnvMap(t), "", clientOpts, nil,
			"migrate", "--dir", "proto", "--module", "github.com/acme/ping", "--remove-buf"); r.code != 0 {
			t.Fatalf("pb migrate --dir proto failed: %+v", r)
		}
		if _, err := os.Stat(filepath.Join(subRepoDir, "proto", "buf.yaml")); !os.IsNotExist(err) {
			t.Fatalf("expected --remove-buf to delete proto/buf.yaml, stat err=%v", err)
		}
	})

	// 3. Multi-module `pb.work` workspace + `.proto`-less consumer manifest + `pb dep` lifecycle.
	t.Run("workspace_and_consumer_manifest", func(t *testing.T) {
		wsDir := t.TempDir()
		envMap := isolatedCLIEnvMap(t)
		ordersDir := filepath.Join(wsDir, "apis", "orders", "acme", "orders", "v1")
		checkoutDir := filepath.Join(wsDir, "services", "checkout")
		if err := os.MkdirAll(ordersDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(checkoutDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "pb.work"), []byte("use:\n  - apis/orders\n  - services/checkout\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "apis", "orders", "pb.yaml"), []byte("module: github.com/acme/orders\ndeps:\n  github.com/acme/common: v1.3.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ordersDir, "order.proto"), []byte(`syntax = "proto3";

package acme.orders.v1;

import "acme/common/v1/money.proto";

message Order {
  acme.common.v1.Money total = 1;
}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		// Consumer project without `module:`, selecting `github.com/acme/orders` in `lint.inputs`!
		if err := os.WriteFile(filepath.Join(checkoutDir, "pb.yaml"), []byte(`deps:
  github.com/acme/orders: v0.1.0
lint:
  inputs:
    - module: github.com/acme/orders
`), 0o644); err != nil {
			t.Fatal(err)
		}

		if r := execCLI(t, wsDir, envMap, "", clientOpts, nil, "dep", "tidy"); r.code != 0 {
			t.Fatalf("pb dep tidy failed: %+v", r)
		}
		if r := execCLI(t, wsDir, envMap, "", clientOpts, nil, "dep", "tidy", "--locked"); r.code != 0 {
			t.Fatalf("pb dep tidy --locked failed: %+v", r)
		}
		if r := execCLI(t, wsDir, envMap, "", clientOpts, nil, "dep", "verify"); r.code != 0 {
			t.Fatalf("pb dep verify failed: %+v", r)
		}
		whyRes := execCLI(t, wsDir, envMap, "", clientOpts, nil, "dep", "why", "--locked", "github.com/acme/common")
		if whyRes.code != 0 || !strings.Contains(whyRes.stdout, "github.com/acme/orders") {
			t.Fatalf("pb dep why failed: %+v", whyRes)
		}
		if r := execCLI(t, checkoutDir, envMap, "", clientOpts, nil, "lint", "--locked"); r.code != 0 {
			t.Fatalf("consumer pb lint --locked failed: %+v", r)
		}
	})

	// 4. `compiling-and-payloads.md` workflows: `pb build` flags, `.binpb` `descriptor_set` consumer manifest,
	//    `pb convert` (`json` -> `bin` -> `textproto` + `--allow-unknown`), `pb export --all --exclude`, and `-I` mode.
	t.Run("compiling_and_payloads_workflows", func(t *testing.T) {
		_, cpRaw := readRepoDoc(t, "docs/guides/compiling-and-payloads.md")
		cpSnips := extractFenceSnippets(t, "compiling-and-payloads.md", cpRaw, false)
		var consumerBinpbYAML string
		for _, sn := range cpSnips {
			if sn.title == "pb.yaml" && strings.Contains(sn.body, "descriptor_set:") {
				consumerBinpbYAML = sn.body
			}
		}
		if consumerBinpbYAML == "" {
			t.Fatal("expected descriptor_set consumer pb.yaml snippet in compiling-and-payloads.md")
		}

		srcDir := t.TempDir()
		envMap := isolatedCLIEnvMap(t)
		protoDir := filepath.Join(srcDir, "proto", "acme", "orders", "v1")
		if err := os.MkdirAll(protoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "pb.yaml"), []byte(`module: github.com/acme/orders
root: proto
deps:
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(protoDir, "order.proto"), []byte(`syntax = "proto3";

package acme.orders.v1;

import "google/type/money.proto";

message Order {
  string order_id = 1;
  int64 total_cents = 2;
  google.type.Money total = 3;
}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := execCLI(t, srcDir, envMap, "", clientOpts, nil, "dep", "tidy"); r.code != 0 {
			t.Fatalf("pb dep tidy failed: %+v", r)
		}

		// `pb build` requires the output parent directory (`mkdir -p build` in `compiling-and-payloads.md`) to exist first.
		fullBinpb := filepath.Join(srcDir, "build", "orders.binpb")
		if r := execCLI(t, srcDir, envMap, "", clientOpts, nil, "build", "-o", fullBinpb); r.code == 0 {
			t.Fatal("expected pb build -o build/orders.binpb to fail before mkdir -p build")
		}
		if err := os.MkdirAll(filepath.Dir(fullBinpb), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"build", "-o", fullBinpb},
			{"build", "--exclude-source-info", "-o", filepath.Join(srcDir, "build", "orders-runtime.binpb")},
			{"build", "--exclude-imports", "-o", filepath.Join(srcDir, "build", "orders-owned.binpb")},
			{"build", "--retain-options", "-o", filepath.Join(srcDir, "build", "orders-full.binpb")},
		} {
			if r := execCLI(t, srcDir, envMap, "", clientOpts, nil, args...); r.code != 0 {
				t.Fatalf("pb %v failed: %+v", args, r)
			}
		}

		// `pb convert` `json -> bin -> textproto` + `--allow-unknown`.
		reqBin := filepath.Join(srcDir, "request.bin")
		if r := execCLI(t, srcDir, envMap, `{"orderId":"ord_42","totalCents":"9900"}`, clientOpts, nil,
			"convert", "--type", "acme.orders.v1.Order", "--from", "json", "--to", "bin", "-o", reqBin); r.code != 0 {
			t.Fatalf("pb convert json->bin failed: %+v", r)
		}
		txtRes := execCLI(t, srcDir, envMap, "", clientOpts, nil,
			"convert", "--descriptor-set", fullBinpb, "--type", "acme.orders.v1.Order",
			"--from", "bin", "--to", "textproto", "--allow-unknown", "--input", reqBin)
		if txtRes.code != 0 || !strings.Contains(txtRes.stdout, "ord_42") {
			t.Fatalf("pb convert bin->textproto failed: %+v", txtRes)
		}

		// `pb export --all --exclude github.com/googleapis/googleapis`.
		expDir := filepath.Join(t.TempDir(), "proto-bundle")
		if r := execCLI(t, srcDir, envMap, "", clientOpts, nil,
			"export", "--all", "--exclude", "github.com/googleapis/googleapis", expDir); r.code != 0 {
			t.Fatalf("pb export --all --exclude failed: %+v", r)
		}
		if _, err := os.Stat(filepath.Join(expDir, "acme", "orders", "v1", "order.proto")); err != nil {
			t.Fatalf("expected exported order.proto: %v", err)
		}
		if _, err := os.Stat(filepath.Join(expDir, "google", "type", "money.proto")); !os.IsNotExist(err) {
			t.Fatalf("expected googleapis excluded from export, stat err=%v", err)
		}

		// Consumer project loading `./vendor/upstream-api.binpb` from `compiling-and-payloads.md`.
		consumerDir := t.TempDir()
		vendorBinpb := filepath.Join(consumerDir, "vendor", "upstream-api.binpb")
		if err := os.MkdirAll(filepath.Dir(vendorBinpb), 0o755); err != nil {
			t.Fatal(err)
		}
		binpbBytes, err := os.ReadFile(fullBinpb)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vendorBinpb, binpbBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(consumerDir, "pb.yaml"), []byte(consumerBinpbYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		reg := ocitest.NewRegistry(t, "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12")
		if r := execCLI(t, consumerDir, envMap, "", clientOpts, reg.RewriteTransport(), "dep", "tidy"); r.code != 0 {
			t.Fatalf("pb dep tidy on descriptor_set consumer failed: %+v", r)
		}
		if r := execCLI(t, consumerDir, envMap, "", clientOpts, reg.RewriteTransport(), "build", "-o", filepath.Join(consumerDir, "out.binpb")); r.code != 0 {
			t.Fatalf("pb build on descriptor_set consumer failed: %+v", r)
		}

		// Manifest-free `-I` mode `ls-files` + `convert`.
		adhocDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(adhocDir, "proto", "acme", "v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(adhocDir, "proto", "acme", "v1", "service.proto"), []byte(`syntax = "proto3";

package acme.v1;

message Ping {}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := execCLI(t, adhocDir, envMap, `{}`, nil, nil,
			"convert", "-I", "./proto", "--type", "acme.v1.Ping", "--from", "json", "--to", "bin"); r.code != 0 {
			t.Fatalf("manifest-free -I pb convert failed: %+v", r)
		}
	})
}
