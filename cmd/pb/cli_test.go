package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/lsp/jsonrpc2"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/ocifs"
	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/dep"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/gen"
	"github.com/greatliontech/pb/internal/pbtest"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

type cliResult struct {
	code   int
	stdout string
	stderr string
}

func execCLI(t *testing.T, workDir string, envMap map[string]string, stdin string, clientOpts *fetch.ClientOptions, ociRT http.RoundTripper, args ...string) cliResult {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	isolatedHome := t.TempDir()
	getenv := func(k string) string {
		if v, ok := envMap[k]; ok {
			return v
		}
		switch k {
		case "HOME", "USERPROFILE":
			return isolatedHome
		case "XDG_CACHE_HOME", "LocalAppData":
			return filepath.Join(isolatedHome, "cache")
		case "XDG_CONFIG_HOME", "AppData":
			return filepath.Join(isolatedHome, "config")
		}
		return ""
	}
	env := &cliEnv{
		workDir:      workDir,
		getenv:       getenv,
		stdin:        strings.NewReader(stdin),
		stdout:       &outBuf,
		stderr:       &errBuf,
		clientOpts:   clientOpts,
		ociTransport: ociRT,
	}
	code := runCLI(context.Background(), env, args)
	return cliResult{
		code:   code,
		stdout: outBuf.String(),
		stderr: errBuf.String(),
	}
}

func buildProxyModuleVer(_ *testing.T, modPath, verStr string, files map[string]string) pbtest.ModuleSpec {
	_, hasMod := files[config.ManifestFileName]
	return pbtest.ModuleSpec{
		Path:        modPath,
		Version:     verStr,
		Synthesized: !hasMod,
		Files:       files,
	}
}

func startTestModuleProxy(t *testing.T, catalog map[string][]pbtest.ModuleSpec) (*pbtest.ProxyServer, *fetch.ClientOptions) {
	t.Helper()
	var specs []pbtest.ModuleSpec
	for _, vers := range catalog {
		specs = append(specs, vers...)
	}
	srv := pbtest.NewProxyServer(t, specs...)
	return srv, pbtest.NewProxyChain(t, true, srv)
}

// TestCommandSurfaceAndLifecycle verifies `REQ-cli-command-surface`:
//   - Complete subcommand surface
//   - `pb init [<module-path>]` (explicit, Git `origin` derivation, and existing-`pb.yaml` refusal)
//   - `pb version` and `pb completion {bash, zsh, fish, powershell}`
//   - `pb dep {get, update, outdated, tidy, download, verify, graph, why}` and `--locked`
//   - `pb plugin {build, push}` and `pb clean [--modcache] [--plugincache]` respecting active `ocifs` holds
//   - `pb lsp` clean stdio lifecycle
func TestCommandSurfaceAndLifecycle(t *testing.T) {
	baseTmp := t.TempDir()
	cacheDir := filepath.Join(baseTmp, "cache")
	cfgHome := filepath.Join(baseTmp, "config")
	baseEnv := map[string]string{
		"PBCACHE":         cacheDir,
		"XDG_CACHE_HOME":  filepath.Join(baseTmp, "xdg_cache"),
		"XDG_CONFIG_HOME": cfgHome,
		"HOME":            baseTmp,
	}

	// 1. Verify complete top-level and nested command tree.
	root := rootCmdWithEnv(nil)
	for _, wantCmd := range [][]string{
		{"init"}, {"migrate"}, {"build"}, {"generate"}, {"lint"},
		{"breaking"}, {"check"}, {"fmt"}, {"test"}, {"export"},
		{"convert"}, {"ls-files"},
		{"dep", "get"}, {"dep", "update"}, {"dep", "outdated"}, {"dep", "tidy"},
		{"dep", "download"}, {"dep", "verify"}, {"dep", "graph"}, {"dep", "why"},
		{"plugin", "build"}, {"plugin", "push"},
		{"lsp"}, {"clean"}, {"version"}, {"completion"},
	} {
		found, _, err := root.Find(wantCmd)
		if err != nil || found == nil || found.Name() != wantCmd[len(wantCmd)-1] {
			t.Fatalf("missing command %v: found=%v err=%v", wantCmd, found, err)
		}
	}

	// 2. `pb version` and `pb completion {bash, zsh, fish, powershell}`.
	verRes := execCLI(t, baseTmp, baseEnv, "", nil, nil, "version")
	if verRes.code != 0 || !strings.HasPrefix(verRes.stdout, "pb ") {
		t.Fatalf("pb version: %+v", verRes)
	}
	for _, sh := range []string{"bash", "zsh", "fish", "powershell"} {
		compRes := execCLI(t, baseTmp, baseEnv, "", nil, nil, "completion", sh)
		if compRes.code != 0 || len(compRes.stdout) == 0 {
			t.Fatalf("pb completion %s: code=%d err=%q", sh, compRes.code, compRes.stderr)
		}
	}
	badComp := execCLI(t, baseTmp, baseEnv, "", nil, nil, "completion", "tcsh")
	if badComp.code == 0 || badComp.stderr == "" {
		t.Fatalf("expected non-zero exit for invalid shell, got %+v", badComp)
	}

	// 3. `pb init [<module-path>]`: explicit, refusal when `pb.yaml` exists, and Git `origin` derivation!
	explicitDir := filepath.Join(baseTmp, "init_explicit")
	_ = os.MkdirAll(explicitDir, 0o755)
	r1 := execCLI(t, explicitDir, baseEnv, "", nil, nil, "init", "github.com/acme/explicit")
	if r1.code != 0 {
		t.Fatalf("pb init explicit failed: %+v", r1)
	}
	rawM, _ := os.ReadFile(filepath.Join(explicitDir, "pb.yaml"))
	if string(rawM) != config.ManifestSchemaHeader+"module: github.com/acme/explicit\n" {
		t.Fatalf("pb.yaml = %q, want canonical module header with $schema", string(rawM))
	}
	// Second `pb init` must fail closed!
	rDup := execCLI(t, explicitDir, baseEnv, "", nil, nil, "init", "github.com/acme/explicit")
	if rDup.code == 0 || !strings.Contains(rDup.stderr, "already exists") {
		t.Fatalf("expected duplicate pb init to fail, got %+v", rDup)
	}

	gitRepoDir := filepath.Join(baseTmp, "git_origin_repo")
	pbtest.InitGitRepoWithOrigin(t, gitRepoDir, "https://github.com/acme/mono.git")
	subModDir := filepath.Join(gitRepoDir, "apis", "payments")
	_ = os.MkdirAll(subModDir, 0o755)
	rOrigin := execCLI(t, subModDir, baseEnv, "", nil, nil, "init")
	if rOrigin.code != 0 {
		t.Fatalf("pb init from Git origin failed: %+v", rOrigin)
	}
	derivedBytes, _ := os.ReadFile(filepath.Join(subModDir, "pb.yaml"))
	if string(derivedBytes) != config.ManifestSchemaHeader+"module: github.com/acme/mono/apis/payments\n" {
		t.Fatalf("derived pb.yaml = %q, want github.com/acme/mono/apis/payments with $schema", string(derivedBytes))
	}

	// 4. `pb dep {get, graph, why, update, download, verify, tidy}` + `--locked`.
	_, proxyOpts := startTestModuleProxy(t, map[string][]pbtest.ModuleSpec{
		"example.com/acme/base": {
			buildProxyModuleVer(t, "example.com/acme/base", "v0.5.0", map[string]string{
				"pb.yaml":            "module: example.com/acme/base\n",
				"base/v1/base.proto": "syntax = \"proto3\";\npackage base.v1;\nmessage Base {}\n",
			}),
		},
		"example.com/acme/common": {
			buildProxyModuleVer(t, "example.com/acme/common", "v1.0.0", map[string]string{
				"pb.yaml":              "module: example.com/acme/common\ndeps:\n  example.com/acme/base: v0.5.0\n",
				"common/v1/item.proto": "syntax = \"proto3\";\npackage common.v1;\nimport \"base/v1/base.proto\";\nmessage Item { base.v1.Base b = 1; }\n",
			}),
			buildProxyModuleVer(t, "example.com/acme/common", "v1.1.0", map[string]string{
				"pb.yaml":              "module: example.com/acme/common\ndeps:\n  example.com/acme/base: v0.5.0\n",
				"common/v1/item.proto": "syntax = \"proto3\";\npackage common.v1;\nimport \"base/v1/base.proto\";\nmessage Item { base.v1.Base b = 1; string extra = 2; }\n",
			}),
		},
	})

	appDir := filepath.Join(baseTmp, "dep_app")
	_ = os.MkdirAll(filepath.Join(appDir, "app/v1"), 0o755)
	_ = os.WriteFile(filepath.Join(appDir, "pb.yaml"), []byte("module: github.com/acme/app\n"), 0o644)
	_ = os.WriteFile(filepath.Join(appDir, "app/v1/app.proto"), []byte("syntax = \"proto3\";\npackage app.v1;\nimport \"common/v1/item.proto\";\nmessage App { common.v1.Item item = 1; }\n"), 0o644)

	getRes := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "dep", "get", "example.com/acme/common@v1.0.0")
	if getRes.code != 0 {
		t.Fatalf("pb dep get v1.0.0: %+v", getRes)
	}

	graphRes := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "dep", "graph", "--locked")
	if graphRes.code != 0 || !strings.Contains(graphRes.stdout, "github.com/acme/app example.com/acme/common@v1.0.0") {
		t.Fatalf("pb dep graph: %+v", graphRes)
	}

	whyRes := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "dep", "why", "example.com/acme/base", "--locked")
	if whyRes.code != 0 || strings.TrimSpace(whyRes.stdout) != "github.com/acme/app -> example.com/acme/common@v1.0.0 -> example.com/acme/base@v0.5.0" {
		t.Fatalf("pb dep why: %+v", whyRes)
	}

	updRes := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "dep", "update")
	if updRes.code != 0 {
		t.Fatalf("pb dep update: %+v", updRes)
	}
	updManifest, _ := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	if !strings.Contains(string(updManifest), "example.com/acme/common: v1.1.0") {
		t.Fatalf("expected v1.1.0 after pb dep update, got:\n%s", string(updManifest))
	}

	dlRes := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "dep", "download", "--locked")
	if dlRes.code != 0 {
		t.Fatalf("pb dep download --locked: %+v", dlRes)
	}
	verLockRes := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "dep", "verify")
	if verLockRes.code != 0 || !strings.Contains(verLockRes.stdout, "verified") {
		t.Fatalf("pb dep verify: %+v", verLockRes)
	}

	// Removing `pb.lock` MUST cause `--locked` to fail closed!
	lockBackup, _ := os.ReadFile(filepath.Join(appDir, "pb.lock"))
	_ = os.Remove(filepath.Join(appDir, "pb.lock"))
	lockedFail := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "build", "--locked")
	if lockedFail.code == 0 {
		t.Fatalf("expected --locked to fail when pb.lock is missing, got %+v", lockedFail)
	}
	_ = os.WriteFile(filepath.Join(appDir, "pb.lock"), lockBackup, 0o644)

	// Drop import in `app.proto`, run `pb dep tidy`, and verify `deps` is emptied!
	_ = os.WriteFile(filepath.Join(appDir, "app/v1/app.proto"), []byte("syntax = \"proto3\";\npackage app.v1;\nmessage App { string name = 1; }\n"), 0o644)
	tidyRes := execCLI(t, appDir, baseEnv, "", proxyOpts, nil, "dep", "tidy")
	if tidyRes.code != 0 {
		t.Fatalf("pb dep tidy: %+v", tidyRes)
	}
	tidiedManifest, _ := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	if strings.Contains(string(tidiedManifest), "example.com/acme/common") {
		t.Fatalf("expected tidy to prune unused dep, got:\n%s", string(tidiedManifest))
	}

	// 5. `pb plugin {build, push}` + `pb clean [--modcache] [--plugincache]` respecting active `ocifs.Hold`!
	rootfs := filepath.Join(baseTmp, "plugin_rootfs")
	_ = os.MkdirAll(filepath.Join(rootfs, "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(rootfs, "bin/protoc-gen-demo"), []byte("#!/bin/sh\n"), 0o755)
	layoutOut := filepath.Join(baseTmp, "plugin_layout")

	pBuild := execCLI(t, baseTmp, baseEnv, "", nil, nil,
		"plugin", "build",
		"--out", layoutOut,
		"--entrypoint", "/bin/protoc-gen-demo",
		"--executable", "bin/protoc-gen-demo",
		"--platform", "linux/amd64="+rootfs,
		"--platform", "linux/arm64="+rootfs,
		"--platform", "darwin/amd64="+rootfs,
		"--platform", "darwin/arm64="+rootfs,
		"--platform", "windows/amd64="+rootfs,
		"--platform", "windows/arm64="+rootfs,
	)
	if pBuild.code != 0 || !strings.HasPrefix(strings.TrimSpace(pBuild.stdout), "sha256:") {
		t.Fatalf("pb plugin build: %+v", pBuild)
	}

	ociReg := pbtest.NewOCIRegistry(t)
	pluginRef := ociReg.Host() + "/acme/demo:v1.0.0"

	pPush := execCLI(t, baseTmp, baseEnv, "", nil, ociReg.DirectTransport(),
		"plugin", "push", pluginRef, "--from", layoutOut,
	)
	if pPush.code != 0 || !strings.HasPrefix(strings.TrimSpace(pPush.stdout), pluginRef+"@sha256:") {
		t.Fatalf("pb plugin push: %+v", pPush)
	}

	// Pull and hold the image in `fetch.PluginOCIDir(cacheDir)` via `ocifs.Hold`, then verify `pb clean --plugincache`
	// respects the active hold lease while `pb clean --modcache` cleans only modules!
	ociDir := fetch.PluginOCIDir(cacheDir)
	ofs, err := ocifs.New(ocifs.WithWorkDir(ociDir), ocifs.WithTransport(ociReg.DirectTransport()))
	if err != nil {
		t.Fatalf("ocifs.New: %v", err)
	}
	pulledImg, err := ofs.Pull(context.Background(), pluginRef)
	if err != nil {
		t.Fatalf("ofs.Pull: %v", err)
	}
	hold, err := ofs.Hold(context.Background(), pulledImg)
	if err != nil {
		t.Fatalf("ofs.Hold: %v", err)
	}

	// `--modcache` cleans cached modules (`example.com/...`) while keeping `plugins/` intact.
	cMod := execCLI(t, baseTmp, baseEnv, "", nil, nil, "clean", "--modcache")
	if cMod.code != 0 {
		t.Fatalf("pb clean --modcache: %+v", cMod)
	}
	if _, stErr := os.Stat(filepath.Join(cacheDir, "example.com")); !os.IsNotExist(stErr) {
		t.Fatalf("expected example.com module cache removed by --modcache")
	}
	if _, stErr := os.Stat(ociDir); stErr != nil {
		t.Fatalf("expected OCI plugin store preserved by --modcache: %v", stErr)
	}

	// `--plugincache` while `hold` is active MUST keep the OCI plugin store intact!
	cPlugHeld := execCLI(t, baseTmp, baseEnv, "", nil, nil, "clean", "--plugincache")
	if cPlugHeld.code != 0 {
		t.Fatalf("pb clean --plugincache (held): %+v", cPlugHeld)
	}
	if _, stErr := os.Stat(ociDir); stErr != nil {
		t.Fatalf("expected held plugin cache preserved while Hold is active: %v", stErr)
	}

	// Release `hold` and close `ofs`, then run `pb clean` (defaulting to both caches) -> `plugins` removed!
	_ = hold.Release(context.Background())
	_ = ofs.Close()
	cAll := execCLI(t, baseTmp, baseEnv, "", nil, nil, "clean")
	if cAll.code != 0 {
		t.Fatalf("pb clean: %+v", cAll)
	}
	if _, stErr := os.Stat(filepath.Join(cacheDir, "plugins")); !os.IsNotExist(stErr) {
		t.Fatalf("expected plugins cache removed after releasing Hold")
	}

	// 6. `pb lsp` over stdio (`Initialize` -> `Shutdown` -> `Exit` returning exit code 0).
	cInR, cInW := io.Pipe()
	cOutR, cOutW := io.Pipe()
	lspDone := make(chan int, 1)
	go func() {
		env := &cliEnv{
			workDir: explicitDir,
			getenv:  func(k string) string { return baseEnv[k] },
			stdin:   cInR,
			stdout:  cOutW,
			stderr:  io.Discard,
		}
		code := runCLI(context.Background(), env, []string{"lsp"})
		_ = cOutW.Close()
		lspDone <- code
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientStream := jsonrpc2.NewStream(pipeRWC{Reader: cOutR, Writer: cInW})
	_, _, srvPeer := protocol.NewClient(ctx, protocol.UnimplementedClient{}, clientStream)
	if _, err := srvPeer.Initialize(ctx, &protocol.InitializeParams{}); err != nil {
		t.Fatalf("pb lsp Initialize: %v", err)
	}
	if err := srvPeer.Shutdown(ctx); err != nil {
		t.Fatalf("pb lsp Shutdown: %v", err)
	}
	if err := srvPeer.Exit(ctx); err != nil {
		t.Fatalf("pb lsp Exit: %v", err)
	}
	_ = cInW.Close()
	if code := <-lspDone; code != 0 {
		t.Fatalf("pb lsp exit code = %d, want 0", code)
	}
}

type pipeRWC struct {
	io.Reader
	io.Writer
}

func (p pipeRWC) Close() error { return nil }

// TestDefaultTargetsStreamsAndExitCodes verifies `REQ-cli-default-targets`:
//   - Absent explicit target args, `pb fmt` targets `.` (current directory subtree only),
//     whereas `pb build`, `pb generate`, `pb lint`, `pb breaking`, `pb check`, `pb test`,
//     `pb export`, and `pb ls-files` target the enclosing module (or all `use` members at a
//     `pb.work` root, or `.` under `-I` in manifest-free mode).
//   - Primary output is written to stdout, diagnostics/errors to stderr, exiting 0 on success
//     and non-zero on failure.
func TestDefaultTargetsStreamsAndExitCodes(t *testing.T) {
	baseTmp := t.TempDir()
	baseEnv := map[string]string{
		"PBCACHE":         filepath.Join(baseTmp, "cache"),
		"XDG_CACHE_HOME":  filepath.Join(baseTmp, "xdg_cache"),
		"XDG_CONFIG_HOME": filepath.Join(baseTmp, "xdg_config"),
		"HOME":            baseTmp,
	}

	// --- Part 1: Enclosing module vs `pb fmt` `.` subtree ---
	modDir := filepath.Join(baseTmp, "enclosing_mod")
	subA := filepath.Join(modDir, "a/v1")
	subB := filepath.Join(modDir, "b/v1")
	rulesDir := filepath.Join(modDir, "rules")
	oldDir := filepath.Join(baseTmp, "old_baseline")
	for _, d := range []string{subA, subB, rulesDir, filepath.Join(oldDir, "a/v1"), filepath.Join(oldDir, "b/v1")} {
		_ = os.MkdirAll(d, 0o755)
	}

	_ = os.WriteFile(filepath.Join(modDir, "pb.yaml"), []byte(`module: github.com/acme/enclosing
rulesets:
  r: ./rules
`), 0o644)
	_ = os.WriteFile(filepath.Join(rulesDir, "r.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: NO_BAD_MSG
    kind: lint
    target: message
    severity: error
    cel: message.name != "BadMsg"
    message: BadMsg is forbidden
    fix:
      replacement_cel: '"GoodMsg"'
  - id: NO_MSG_DELETE
    kind: breaking
    target: message
    severity: error
    cel: new != null
    message: message deleted
`), 0o644)
	_ = os.WriteFile(filepath.Join(rulesDir, "r.test.yaml"), []byte(`rules:
  - NO_BAD_MSG
cases:
  - name: flags_bad
    files:
      t.proto: |
        syntax = "proto3";
        message BadMsg {}
    want:
      - rule: NO_BAD_MSG
        path: t.proto
        line: 2
        message: BadMsg is forbidden
`), 0o644)

	unfmtA := "syntax=\"proto3\";\npackage a.v1;\nmessage   Alpha{string   id=1;}\n"
	unfmtB := "syntax=\"proto3\";\npackage b.v1;\nmessage   Beta{string   id=1;}\n"
	_ = os.WriteFile(filepath.Join(subA, "a.proto"), []byte(unfmtA), 0o644)
	_ = os.WriteFile(filepath.Join(subB, "b.proto"), []byte(unfmtB), 0o644)
	_ = os.WriteFile(filepath.Join(oldDir, "a/v1/a.proto"), []byte(unfmtA), 0o644)
	_ = os.WriteFile(filepath.Join(oldDir, "b/v1/b.proto"), []byte(unfmtB), 0o644)
	_ = os.WriteFile(filepath.Join(oldDir, "b/v1/deleted.proto"), []byte("syntax = \"proto3\";\npackage b.v1;\nmessage Removed {}\n"), 0o644)

	// Invoke `pb fmt --exit-code` and `pb fmt -w` inside `subA`:
	// ONLY `subA/a.proto` must be formatted; `subB/b.proto` MUST remain untouched!
	fmtChk := execCLI(t, subA, baseEnv, "", nil, nil, "fmt", "--exit-code")
	if fmtChk.code == 0 {
		t.Fatalf("expected pb fmt --exit-code to return 1 on unformatted subA")
	}
	fmtWrite := execCLI(t, subA, baseEnv, "", nil, nil, "fmt", "-w")
	if fmtWrite.code != 0 {
		t.Fatalf("pb fmt -w in subA: %+v", fmtWrite)
	}
	gotB, _ := os.ReadFile(filepath.Join(subB, "b.proto"))
	if string(gotB) != unfmtB {
		t.Fatalf("pb fmt in subA touched sibling subB/b.proto! got %q", string(gotB))
	}

	// Conversely, `pb ls-files`, `pb build`, `pb test`, `pb export`, `pb breaking`, and `pb lint`
	// invoked from `subA` MUST target the WHOLE enclosing module (`a/v1/a.proto` AND `b/v1/b.proto`)!
	lsRes := execCLI(t, subA, baseEnv, "", nil, nil, "ls-files")
	if lsRes.code != 0 || !strings.Contains(lsRes.stdout, "a.proto") || !strings.Contains(lsRes.stdout, "../b/v1/b.proto") {
		t.Fatalf("pb ls-files from subA did not list whole enclosing module: %+v", lsRes)
	}

	bldRes := execCLI(t, subA, baseEnv, "", nil, nil, "build")
	if bldRes.code != 0 || len(bldRes.stdout) == 0 || bldRes.stderr != "" {
		t.Fatalf("pb build from subA: code=%d outLen=%d err=%q", bldRes.code, len(bldRes.stdout), bldRes.stderr)
	}

	tstRes := execCLI(t, subA, baseEnv, "", nil, nil, "test")
	if tstRes.code != 0 || !strings.Contains(tstRes.stdout, "1 passed") || tstRes.stderr != "" {
		t.Fatalf("pb test from subA: %+v", tstRes)
	}

	expOut := filepath.Join(baseTmp, "exported_mod")
	expRes := execCLI(t, subA, baseEnv, "", nil, nil, "export", expOut)
	if expRes.code != 0 {
		t.Fatalf("pb export from subA: %+v", expRes)
	}
	if _, err := os.Stat(filepath.Join(expOut, "b/v1/b.proto")); err != nil {
		t.Fatalf("pb export from subA missed sibling b/v1/b.proto: %v", err)
	}

	// Breaking check from `subA` against `oldDir` MUST catch `Removed` deleted from `b/v1/deleted.proto` on stderr and exit 1!
	brkRes := execCLI(t, subA, baseEnv, "", nil, nil, "breaking", "--against", oldDir)
	if brkRes.code == 0 || brkRes.stdout != "" || !strings.Contains(brkRes.stderr, "NO_MSG_DELETE") {
		t.Fatalf("pb breaking from subA: %+v", brkRes)
	}

	// Put `BadMsg` into `subB/b.proto` and run `pb lint` from `subA` -> fails on stderr, then `pb lint --fix` fixes `subB/b.proto`!
	_ = os.WriteFile(filepath.Join(subB, "b.proto"), []byte("syntax = \"proto3\";\npackage b.v1;\n\nmessage BadMsg {\n  string id = 1;\n}\n"), 0o644)
	lintFail := execCLI(t, subA, baseEnv, "", nil, nil, "lint")
	if lintFail.code == 0 || lintFail.stdout != "" || !strings.Contains(lintFail.stderr, "NO_BAD_MSG") {
		t.Fatalf("pb lint from subA missed BadMsg in subB: %+v", lintFail)
	}
	lintFix := execCLI(t, subA, baseEnv, "", nil, nil, "lint", "--fix")
	if lintFix.code != 0 {
		t.Fatalf("pb lint --fix from subA: %+v", lintFix)
	}
	fixedB, _ := os.ReadFile(filepath.Join(subB, "b.proto"))
	if !strings.Contains(string(fixedB), "message GoodMsg") {
		t.Fatalf("pb lint --fix did not rewrite subB/b.proto: %q", string(fixedB))
	}

	// `pb convert` json -> bin -> textproto round-trip on stdin/stdout!
	toBin := execCLI(t, modDir, baseEnv, `{"id":"abc-123"}`, nil, nil,
		"convert", "--type", "a.v1.Alpha", "--from", "json", "--to", "bin")
	if toBin.code != 0 || len(toBin.stdout) == 0 || toBin.stderr != "" {
		t.Fatalf("pb convert json->bin: %+v", toBin)
	}
	toTxt := execCLI(t, modDir, baseEnv, toBin.stdout, nil, nil,
		"convert", "--type", "a.v1.Alpha", "--from", "bin", "--to", "textproto")
	if toTxt.code != 0 || !strings.Contains(toTxt.stdout, `id: "abc-123"`) {
		t.Fatalf("pb convert bin->textproto: %+v", toTxt)
	}

	// --- Part 2: `pb.work` root targets ALL `use` members ---
	wsDir := filepath.Join(baseTmp, "workspace_root")
	_ = os.MkdirAll(filepath.Join(wsDir, "m1"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "m2"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "pb.work"), []byte("use:\n  - m1\n  - m2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "m1/pb.yaml"), []byte("module: github.com/acme/m1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "m1/m1.proto"), []byte("syntax = \"proto3\";\npackage m1.v1;\nmessage M1 {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "m2/pb.yaml"), []byte("module: github.com/acme/m2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "m2/m2.proto"), []byte("syntax = \"proto3\";\npackage m2.v1;\nmessage M2 {}\n"), 0o644)

	wsLS := execCLI(t, wsDir, baseEnv, "", nil, nil, "ls-files")
	if wsLS.code != 0 || !strings.Contains(wsLS.stdout, "m1/m1.proto") || !strings.Contains(wsLS.stdout, "m2/m2.proto") {
		t.Fatalf("pb ls-files at pb.work root did not target all use members: %+v", wsLS)
	}
	wsCheck := execCLI(t, wsDir, baseEnv, "", nil, nil, "check")
	if wsCheck.code != 0 {
		t.Fatalf("pb check at pb.work root: %+v", wsCheck)
	}

	// --- Part 3: Manifest-free `-I` and `--config <path>` ---
	mfDir := filepath.Join(baseTmp, "manifest_free")
	incRoot := filepath.Join(baseTmp, "shared_inc")
	_ = os.MkdirAll(mfDir, 0o755)
	_ = os.MkdirAll(incRoot, 0o755)
	_ = os.WriteFile(filepath.Join(incRoot, "shared.proto"), []byte("syntax = \"proto3\";\npackage shared.v1;\nmessage Shared {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(mfDir, "leaf.proto"), []byte("syntax = \"proto3\";\npackage leaf.v1;\nimport \"shared.proto\";\nmessage BadMsg { shared.v1.Shared s = 1; }\n"), 0o644)
	cfgFile := filepath.Join(baseTmp, "external_cfg.yaml")
	_ = os.WriteFile(cfgFile, fmt.Appendf(nil, "rulesets:\n  r: %s\n", filepath.ToSlash(rulesDir)), 0o644)

	mfLint := execCLI(t, mfDir, baseEnv, "", nil, nil,
		"lint", "-I", mfDir, "--include", incRoot, "--config", cfgFile)
	if mfLint.code == 0 || !strings.Contains(mfLint.stderr, "NO_BAD_MSG") {
		t.Fatalf("manifest-free pb lint with -I / --include and --config failed: %+v", mfLint)
	}

	// Verify `--format json` on `pb lint`, `pb breaking`, and `pb check`, and rejection of removed `--error-format` and `--proto_path`!
	mfLintJSON := execCLI(t, mfDir, baseEnv, "", nil, nil,
		"lint", "--include", mfDir, "--include", incRoot, "--config", cfgFile, "--format", "json")
	if mfLintJSON.code == 0 || !strings.Contains(mfLintJSON.stdout, `"rule":"r:NO_BAD_MSG"`) || mfLintJSON.stderr != "" {
		t.Fatalf("pb lint --format json failed: %+v", mfLintJSON)
	}
	mfCheckJSON := execCLI(t, mfDir, baseEnv, "", nil, nil,
		"check", "--include", mfDir, "--include", incRoot, "--config", cfgFile, "--format", "json")
	if mfCheckJSON.code == 0 || !strings.Contains(mfCheckJSON.stdout, `"rule":"r:NO_BAD_MSG"`) || mfCheckJSON.stderr != "" {
		t.Fatalf("pb check --format json failed: %+v", mfCheckJSON)
	}
	brkJSON := execCLI(t, subA, baseEnv, "", nil, nil,
		"breaking", "--against", oldDir, "--format", "json")
	if brkJSON.code == 0 || !strings.Contains(brkJSON.stdout, `"rule":"r:NO_MSG_DELETE"`) || brkJSON.stderr != "" {
		t.Fatalf("pb breaking --format json failed: %+v", brkJSON)
	}
	if badFmt := execCLI(t, mfDir, baseEnv, "", nil, nil, "lint", "--format", "xml"); badFmt.code == 0 || !strings.Contains(badFmt.stderr, "invalid --format") {
		t.Fatalf("expected invalid --format error, got %+v", badFmt)
	}
	if oldErrFmt := execCLI(t, mfDir, baseEnv, "", nil, nil, "lint", "--error-format", "json"); oldErrFmt.code == 0 || !strings.Contains(oldErrFmt.stderr, "unknown flag: --error-format") {
		t.Fatalf("expected removed --error-format flag to be rejected, got %+v", oldErrFmt)
	}
	if oldProtoPath := execCLI(t, mfDir, baseEnv, "", nil, nil, "build", "--proto_path", mfDir); oldProtoPath.code == 0 || !strings.Contains(oldProtoPath.stderr, "unknown flag: --proto_path") {
		t.Fatalf("expected removed --proto_path flag to be rejected, got %+v", oldProtoPath)
	}

	// Verify `pb build` strips RETENTION_SOURCE options by default while `pb build --retain-options` preserves them!
	retDir := filepath.Join(baseTmp, "ret_build")
	if err := os.MkdirAll(retDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(retDir, "ret.proto"), []byte(`syntax = "proto2";
package ret.v1;
import "google/protobuf/descriptor.proto";
extend google.protobuf.MessageOptions {
  optional string src_only = 50088 [retention = RETENTION_SOURCE];
}
message RetMsg {
  option (ret.v1.src_only) = "cli_retain_marker";
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	bldStripped := execCLI(t, retDir, baseEnv, "", nil, nil, "build", "--include", retDir)
	if bldStripped.code != 0 || strings.Contains(bldStripped.stdout, "cli_retain_marker") {
		t.Fatalf("pb build without --retain-options leaked RETENTION_SOURCE marker: code=%d", bldStripped.code)
	}
	bldRetained := execCLI(t, retDir, baseEnv, "", nil, nil, "build", "--include", retDir, "--retain-options")
	if bldRetained.code != 0 || !strings.Contains(bldRetained.stdout, "cli_retain_marker") {
		t.Fatalf("pb build --retain-options missed RETENTION_SOURCE marker: code=%d err=%q", bldRetained.code, bldRetained.stderr)
	}

	// `pb test --config <cfgFile>` in manifest-free mode!
	mfTest := execCLI(t, mfDir, baseEnv, "", nil, nil,
		"test", "--include", mfDir, "--config", cfgFile)
	if mfTest.code != 0 || !strings.Contains(mfTest.stdout, "1 passed") {
		t.Fatalf("manifest-free pb test --config failed: %+v", mfTest)
	}
}

func TestDepGetWorkspaceSiblingsReplaceRootAndDepUpdateScoping(t *testing.T) {
	baseTmp := t.TempDir()
	cacheDir := filepath.Join(baseTmp, "cache")
	cfgFile := filepath.Join(baseTmp, "config.yaml")

	catalog := map[string][]pbtest.ModuleSpec{
		"example.com/ext/money": {
			buildProxyModuleVer(t, "example.com/ext/money", "v1.0.0", map[string]string{
				"pb.yaml":              "module: example.com/ext/money\n",
				"money/v1/money.proto": "syntax = \"proto3\";\npackage money.v1;\nmessage Money { int64 units = 1; }\n",
			}),
			buildProxyModuleVer(t, "example.com/ext/money", "v1.1.0", map[string]string{
				"pb.yaml":              "module: example.com/ext/money\n",
				"money/v1/money.proto": "syntax = \"proto3\";\npackage money.v1;\nmessage Money { int64 units = 1; int32 nanos = 2; }\n",
			}),
		},
		"example.com/mirror/pinned": {
			buildProxyModuleVer(t, "example.com/mirror/pinned", "v0.4.0", map[string]string{
				"pb.yaml":          "module: example.com/mirror/pinned\n",
				"pin/v1/pin.proto": "syntax = \"proto3\";\npackage pin.v1;\nmessage Pin {}\n",
			}),
		},
		"example.com/rules/unsigned": {
			buildProxyModuleVer(t, "example.com/rules/unsigned", "v0.1.0", map[string]string{
				"pb.yaml": "module: example.com/rules/unsigned\n",
				"lint.rules.yaml": `celEnv: 1
rules:
  - id: ALWAYS_OK
    kind: lint
    target: file
    cel: "true"
    message: ok
`,
			}),
		},
	}
	proxySrv, clientOpts := startTestModuleProxy(t, catalog)
	_ = os.WriteFile(cfgFile, fmt.Appendf(nil, "proxy: %s\n", proxySrv.URL()), 0o644)
	envMap := map[string]string{
		"PBCACHE":  cacheDir,
		"PBCONFIG": cfgFile,
	}

	// Local `replace` target with `root: proto`!
	localRepDir := filepath.Join(baseTmp, "vendor_geo")
	_ = os.MkdirAll(filepath.Join(localRepDir, "proto/geo/v1"), 0o755)
	_ = os.WriteFile(filepath.Join(localRepDir, "pb.yaml"), []byte("module: example.com/ext/geo\nroot: proto\n"), 0o644)
	_ = os.WriteFile(filepath.Join(localRepDir, "proto/geo/v1/latlng.proto"), []byte("syntax = \"proto3\";\npackage geo.v1;\nmessage LatLng {}\n"), 0o644)

	// Workspace with `common` and `app`, plus both directory and `<mod>@<ver>` replacements!
	wsDir := filepath.Join(baseTmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "common/common/v1"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "app/app/v1"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "pb.work"), []byte(`use:
  - common
  - app
replace:
  example.com/dead/pinned: example.com/mirror/pinned@v0.4.0
  example.com/ext/geo: ../vendor_geo
`), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "common/pb.yaml"), []byte("module: github.com/acme/common\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "common/common/v1/id.proto"), []byte("syntax = \"proto3\";\npackage common.v1;\nmessage ID { string val = 1; }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "app/pb.yaml"), []byte(`module: github.com/acme/app
deps:
  example.com/dead/pinned: v0.4.0
  example.com/ext/geo: v0.1.0
  github.com/acme/common: v0.1.0
`), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "app/app/v1/svc.proto"), []byte(`syntax = "proto3";
package app.v1;
import "common/v1/id.proto";
import "geo/v1/latlng.proto";
import "pin/v1/pin.proto";
message Req {
  common.v1.ID id = 1;
  geo.v1.LatLng loc = 2;
  pin.v1.Pin p = 3;
}
`), 0o644)

	// 1. `pb dep get example.com/ext/money@v1.0.0` inside `app/` MUST preserve `github.com/acme/common` AND `example.com/ext/geo`!
	appDir := filepath.Join(wsDir, "app")
	resGet := execCLI(t, appDir, envMap, "", clientOpts, nil, "dep", "get", "example.com/ext/money@v1.0.0")
	if resGet.code != 0 {
		t.Fatalf("pb dep get money@v1.0.0 failed: %+v", resGet)
	}
	rawAppM, _ := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	parsedAppM, err := config.ParseManifest(rawAppM)
	if err != nil {
		t.Fatal(err)
	}
	for _, mustKeep := range []string{"github.com/acme/common", "example.com/ext/geo", "example.com/dead/pinned", "example.com/ext/money"} {
		if _, ok := parsedAppM.Deps[mustKeep]; !ok {
			t.Fatalf("pb dep get dropped required dependency %q from app/pb.yaml:\n%s", mustKeep, rawAppM)
		}
	}

	// `pb dep get github.com/acme/common@none` MUST fail because `app/v1/svc.proto` directly imports `common/v1/id.proto`!
	resNone := execCLI(t, appDir, envMap, "", clientOpts, nil, "dep", "get", "github.com/acme/common@none")
	if resNone.code == 0 {
		t.Fatalf("expected pb dep get github.com/acme/common@none to fail while imported, got %+v", resNone)
	}

	// 2. No-args `pb dep update` advances `money` `v1.0.0 -> v1.1.0` while skipping `<mod>@<ver>`-replaced `example.com/dead/pinned`!
	resUp := execCLI(t, appDir, envMap, "", clientOpts, nil, "dep", "update")
	if resUp.code != 0 {
		t.Fatalf("pb dep update (no-args) failed: %+v", resUp)
	}
	rawAfterUp, _ := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	parsedAfterUp, _ := config.ParseManifest(rawAfterUp)
	if parsedAfterUp.Deps["example.com/ext/money"] != "v1.1.0" {
		t.Fatalf("expected money@v1.1.0 after pb dep update, got %v", parsedAfterUp.Deps)
	}

	// Undeclared plugin in `pb dep update` MUST fail non-zero!
	resBadPlugin := execCLI(t, appDir, envMap, "", clientOpts, nil, "dep", "update", "ghcr.io/acme/undeclared:v1.0.0")
	if resBadPlugin.code == 0 {
		t.Fatal("expected pb dep update on undeclared plugin ref to exit non-zero")
	}

	// Corrupt `pb.lock` MUST abort `pb dep get` and `pb dep update` BEFORE mutating `pb.yaml`!
	manifestBeforeCorrupt, err := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	lockBackup, err := os.ReadFile(filepath.Join(wsDir, "pb.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "pb.lock"), []byte("version: [corrupt-yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resCorruptGet := execCLI(t, appDir, envMap, "", clientOpts, nil, "dep", "get", "example.com/ext/money@v1.0.0")
	if resCorruptGet.code == 0 {
		t.Fatalf("expected pb dep get to fail on corrupt pb.lock, got %+v", resCorruptGet)
	}
	manifestAfterCorruptGet, _ := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	if !bytes.Equal(manifestBeforeCorrupt, manifestAfterCorruptGet) {
		t.Fatalf("pb dep get mutated pb.yaml despite corrupt pb.lock:\nbefore:\n%s\nafter:\n%s", manifestBeforeCorrupt, manifestAfterCorruptGet)
	}
	resCorruptUp := execCLI(t, appDir, envMap, "", clientOpts, nil, "dep", "update", "example.com/ext/money@v1.0.0")
	if resCorruptUp.code == 0 {
		t.Fatalf("expected pb dep update to fail on corrupt pb.lock, got %+v", resCorruptUp)
	}
	manifestAfterCorruptUp, _ := os.ReadFile(filepath.Join(appDir, "pb.yaml"))
	if !bytes.Equal(manifestBeforeCorrupt, manifestAfterCorruptUp) {
		t.Fatalf("pb dep update mutated pb.yaml despite corrupt pb.lock:\nbefore:\n%s\nafter:\n%s", manifestBeforeCorrupt, manifestAfterCorruptUp)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "pb.lock"), lockBackup, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. `--config <strict.yaml>` with `trust: { posture: require-provenance }` MUST reject unsigned external ruleset in `pb lint --config`!
	strictCfg := filepath.Join(baseTmp, "strict_trust.yaml")
	_ = os.WriteFile(strictCfg, []byte(`trust:
  posture: require-provenance
rulesets:
  u: example.com/rules/unsigned@v0.1.0
`), 0o644)
	resStrict := execCLI(t, filepath.Join(wsDir, "common"), envMap, "", clientOpts, nil, "lint", "--config", strictCfg)
	if resStrict.code == 0 {
		t.Fatal("expected pb lint --config with require-provenance to reject unsigned external ruleset")
	}
}

func TestConfigOverrideEndToEndAcrossAllCommands(t *testing.T) {
	sb := pbtest.NewSandbox(t)
	envMap := sb.EnvMap()

	// Proxy serves:
	//   - `example.com/ext/dep@v1.0.0`
	//   - `example.com/acme/custom@v1.0.0` (baseline with an extra `Removed` message AND requiring `example.com/ext/localdep@v1.0.0`,
	//     which is NOT on the proxy and MUST resolve via `replace` in `custom.pb.yaml`!).
	extDepSpec := pbtest.ModuleSpec{
		Path:    "example.com/ext/dep",
		Version: "v1.0.0",
		Files: map[string]string{
			"ext/v1/dep.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage Dep { string tag = 1; }\n",
		},
	}
	remoteRulesSpec := pbtest.ModuleSpec{
		Path:    "example.com/rules/remote",
		Version: "v1.0.0",
		Files: map[string]string{
			"r.rules.yaml": `celEnv: 1
rules:
  - id: REMOTE_MSG_HAS_FIELDS
    kind: lint
    target: message
    severity: error
    cel: message.field.size() > 0
    message: message must declare at least one field
  - id: REMOTE_NO_MESSAGE_DELETE
    kind: breaking
    target: message
    severity: error
    cel: new != null
    message: message was deleted
`,
		},
	}
	suiteOnlyRulesSpec := pbtest.ModuleSpec{
		Path:    "example.com/rules/suiteonly",
		Version: "v1.0.0",
		Files: map[string]string{
			"s.rules.yaml": "celEnv: 1\nrules: []\n",
		},
	}
	proxy := pbtest.NewProxyServer(t,
		extDepSpec,
		pbtest.ModuleSpec{
			Path:    "example.com/acme/custom",
			Version: "v1.0.0",
			Root:    "proto",
			Deps: map[string]string{
				"example.com/ext/dep":      "v1.0.0",
				"example.com/ext/localdep": "v1.0.0",
			},
			Files: map[string]string{
				"proto/acme/v1/item.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"ext/v1/dep.proto\";\nimport \"local/v1/local.proto\";\nmessage Item { string id = 1; ext.v1.Dep dep = 2; local.v1.Loc loc = 3; }\nmessage RemovedInHead {}\n",
			},
		},
		remoteRulesSpec,
		suiteOnlyRulesSpec,
	)
	clientOpts := pbtest.NewProxyChain(t, true, proxy)

	localDepDir := filepath.Join(sb.BaseDir, "local_dep")
	pbtest.WriteFilesIn(t, localDepDir, map[string]string{
		"pb.yaml":              "module: example.com/ext/localdep\n",
		"local/v1/local.proto": "syntax = \"proto3\";\npackage local.v1;\nmessage Loc { int32 code = 1; }\n",
	})

	// Build a minimal stdlib-only protoc plugin executable emitting `generated.txt` into `out: gen`.
	pluginSrcDir := filepath.Join(sb.BaseDir, "plugin_src")
	pluginBin := filepath.Join(sb.BaseDir, "protoc-gen-touch")
	if runtime.GOOS == "windows" {
		pluginBin += ".exe"
	}
	pbtest.WriteFilesIn(t, pluginSrcDir, map[string]string{
		"main.go": `package main

import (
	"bytes"
	"io"
	"os"
)

func main() {
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(1)
	}
	for _, want := range []string{"acme/v1/item.proto", "ext/v1/dep.proto", "local/v1/local.proto"} {
		if !bytes.Contains(in, []byte(want)) {
			os.Exit(2)
		}
	}
	const name = "generated.txt"
	const content = "files=acme/v1/item.proto\n"
	fileMsg := make([]byte, 0, 2+len(name)+2+len(content))
	fileMsg = append(fileMsg, 0x0a, byte(len(name)))
	fileMsg = append(fileMsg, name...)
	fileMsg = append(fileMsg, 0x7a, byte(len(content)))
	fileMsg = append(fileMsg, content...)
	resp := make([]byte, 0, 2+2+len(fileMsg))
	resp = append(resp, 0x10, 0x01) // supported_features = FEATURE_PROTO3_OPTIONAL
	resp = append(resp, 0x7a, byte(len(fileMsg)))
	resp = append(resp, fileMsg...)
	_, _ = os.Stdout.Write(resp)
}
`,
	})
	buildCmd := exec.Command("go", "build", "-o", pluginBin, filepath.Join(pluginSrcDir, "main.go"))
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("building test plugin: %v\n%s", err, out)
	}

	projDir := filepath.Join(sb.BaseDir, "custom_proj")
	cfgPath := filepath.Join(projDir, "custom.pb.yaml")
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"proto/acme/v1/item.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"ext/v1/dep.proto\";\nimport \"local/v1/local.proto\";\nmessage Item { string id = 1; ext.v1.Dep dep = 2; local.v1.Loc loc = 3; }\n",
		"rules/r.rules.yaml": `celEnv: 1
rules:
  - id: MSG_HAS_FIELDS
    kind: lint
    target: message
    severity: error
    cel: message.field.size() > 0
    message: message must declare at least one field
  - id: NO_MESSAGE_DELETE
    kind: breaking
    target: message
    severity: error
    cel: new != null
    message: message was deleted
`,
		"rules/r.test.yaml": `cases:
  - name: non_empty_message_passes
    rules: [MSG_HAS_FIELDS]
    files:
      t.proto: |
        syntax = "proto3";
        message Ok { int32 x = 1; }
`,
		"custom.pb.yaml": fmt.Sprintf(`module: example.com/acme/custom
root: proto
deps:
  example.com/ext/dep: v1.0.0
  example.com/ext/localdep: v1.0.0
replace:
  example.com/ext/localdep: ../local_dep
trust:
  posture: allow-unsigned
  allow_local: true
rulesets:
  r: ./rules
breaking:
  against: example.com/acme/custom@v1.0.0
generate:
  plugins:
    - local: [%q]
      out: gen
`, pluginBin),
	})

	unrelatedWD := filepath.Join(sb.BaseDir, "unrelated_cwd")
	if err := os.MkdirAll(unrelatedWD, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. `pb ls-files --config`
	resLS := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "ls-files", "--config", cfgPath)
	if resLS.code != 0 || !strings.Contains(resLS.stdout, "acme/v1/item.proto") {
		t.Fatalf("pb ls-files --config failed: %+v", resLS)
	}

	// 2. `pb build --config`
	binpbOut := filepath.Join(sb.BaseDir, "out.binpb")
	resBuild := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "build", "--config", cfgPath, "-o", binpbOut)
	if resBuild.code != 0 {
		t.Fatalf("pb build --config failed: %+v", resBuild)
	}

	// 3. `pb export --config --all`
	expDir := filepath.Join(sb.BaseDir, "exported")
	resExport := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "export", expDir, "--config", cfgPath, "--all")
	if resExport.code != 0 {
		t.Fatalf("pb export --config failed: %+v", resExport)
	}
	for _, wantRel := range []string{"acme/v1/item.proto", "ext/v1/dep.proto", "local/v1/local.proto"} {
		if _, err := os.Stat(filepath.Join(expDir, filepath.FromSlash(wantRel))); err != nil {
			t.Fatalf("missing exported %s: %v", wantRel, err)
		}
	}

	// 4. `pb convert --config`
	resConv := execCLI(t, unrelatedWD, envMap, `{"id":"abc","dep":{"tag":"v1"},"loc":{"code":7}}`, clientOpts, nil,
		"convert", "--config", cfgPath, "--type", "acme.v1.Item", "--from", "json", "--to", "textproto")
	if resConv.code != 0 || !strings.Contains(resConv.stdout, `id: "abc"`) || !strings.Contains(resConv.stdout, `code: 7`) {
		t.Fatalf("pb convert --config failed: %+v", resConv)
	}

	// 5. `pb lint --config`
	resLint := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "lint", "--config", cfgPath)
	if resLint.code != 0 {
		t.Fatalf("pb lint --config failed: %+v", resLint)
	}

	// 6. `pb breaking --config` (verifying `trust` + `replace` propagate to remote module baseline!)
	resBrk := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "breaking", "--config", cfgPath)
	if resBrk.code == 0 || !strings.Contains(resBrk.stderr, "r:NO_MESSAGE_DELETE") {
		t.Fatalf("pb breaking --config failed to detect NO_MESSAGE_DELETE: %+v", resBrk)
	}

	// 7. `pb check --config` (verifying `ConfigOverride` + `ConfigDir` forward into `runBreakingUnit`!)
	resChk := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "check", "--config", cfgPath)
	if resChk.code == 0 || !strings.Contains(resChk.stderr, "r:NO_MESSAGE_DELETE") {
		t.Fatalf("pb check --config failed to detect NO_MESSAGE_DELETE: %+v", resChk)
	}

	// 8. `pb test --config`
	resTest := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "test", "--config", cfgPath)
	if resTest.code != 0 || !strings.Contains(resTest.stdout, "1 passed") {
		t.Fatalf("pb test --config failed: %+v", resTest)
	}

	// 9. `pb generate --config`
	resGen := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "generate", "--config", cfgPath)
	if resGen.code != 0 {
		t.Fatalf("pb generate --config failed: %+v", resGen)
	}
	genContent, err := os.ReadFile(filepath.Join(projDir, "gen", "generated.txt"))
	if err != nil || string(genContent) != "files=acme/v1/item.proto\n" {
		t.Fatalf("unexpected generated output (%v): %q", err, genContent)
	}

	// 10. `--locked` on `module:`-bearing `--config` succeeds when `<projDir>/pb.lock` matches and fails on stale ruleset drift!
	pbtest.WriteLockFile(t, filepath.Join(projDir, "pb.lock"), pbtest.BuildModule(t, extDepSpec).Pin)
	if resLockedOK := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "lint", "--config", cfgPath, "--locked"); resLockedOK.code != 0 {
		t.Fatalf("pb lint --config --locked failed on clean lockfile: %+v", resLockedOK)
	}
	projLockPath := filepath.Join(projDir, "pb.lock")
	origProjLock, err := os.ReadFile(projLockPath)
	if err != nil {
		t.Fatal(err)
	}
	parsedProjLock, err := config.ParseLock(origProjLock)
	if err != nil {
		t.Fatal(err)
	}
	parsedProjLock.Rulesets = append(parsedProjLock.Rulesets, config.ModulePin{
		Path:    "example.com/rules/stale",
		Version: "v0.1.0",
		Digest:  "sha256:0000000000000000000000000000000000000000000000000000000000000000",
	})
	driftedBytes, _ := config.FormatLock(parsedProjLock)
	if err := os.WriteFile(projLockPath, driftedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if resLockedDrift := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil, "lint", "--config", cfgPath, "--locked"); resLockedDrift.code == 0 {
		t.Fatalf("expected pb lint --config --locked to reject stale ruleset pin in pb.lock")
	}
	if err := os.WriteFile(projLockPath, origProjLock, 0o644); err != nil {
		t.Fatal(err)
	}

	// 11. Module-less policy `--config` (`policy.pb.yaml` omitting `module:` and `deps:`, invoked with `-I`):
	// exercises `Check` -> `runBreakingUnit` `ConfigOverride` forwarding, `materializeRemoteModuleBaseline`
	// `replace` propagation on a `ModeManifestFree` world, `<policyDir>/pb.lock` ruleset pinning + `--locked`
	// verification, AND `REQ-trust-no-downgrade` re-verification!
	extProtoDir := filepath.Join(sb.BaseDir, "ext_inc")
	pbtest.WriteFilesIn(t, extProtoDir, map[string]string{
		"ext/v1/dep.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage Dep { string tag = 1; }\n",
		// Stray `*.rules.yaml` inside an `-I` include directory MUST NOT be conflated with `<policyDir>/pb.lock`!
		"stray.rules.yaml": `celEnv: 1
imports:
  - alias: unpinned
    path: example.com/unrelated/unpinned
    version: v9.9.9
rules: []
`,
	})
	policyDir := filepath.Join(sb.BaseDir, "policy_only")
	policyPath := filepath.Join(policyDir, "policy.pb.yaml")
	pbtest.WriteFilesIn(t, policyDir, map[string]string{
		"policy.pb.yaml": fmt.Sprintf(`replace:
  example.com/ext/localdep: %s
  example.com/rules/redirected: example.com/rules/remote@v1.0.0
trust:
  posture: allow-unsigned
rulesets:
  r: example.com/rules/redirected@v1.0.0
breaking:
  against: example.com/acme/custom@v1.0.0
`, filepath.ToSlash(localDepDir)),
		// Owned `*.rules.yaml` inside `<policyDir>` importing `example.com/rules/suiteonly@v1.0.0`:
		// `verifyProjectLockedRulesets` MUST scan `<policyDir>` even when `LoadWorld` runs in `ModeManifestFree`!
		"extra_suite/suite.rules.yaml": `celEnv: 1
imports:
  - alias: s
    path: example.com/rules/suiteonly
    version: v1.0.0
rules: []
`,
	})

	protoInc := filepath.Join(projDir, "proto")
	resPolicyChk := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil,
		"check", "-I", protoInc, "-I", extProtoDir, "-I", localDepDir, "--config", policyPath, protoInc)
	if resPolicyChk.code == 0 || !strings.Contains(resPolicyChk.stderr, "r:REMOTE_NO_MESSAGE_DELETE") {
		t.Fatalf("manifest-free pb check -I --config policy.pb.yaml failed to detect REMOTE_NO_MESSAGE_DELETE: %+v", resPolicyChk)
	}
	// Ad-hoc `--config` runs MUST NOT overwrite/create `pb.lock` on disk, and `--locked` MUST fail when `pb.lock` is missing!
	policyLockPath := filepath.Join(policyDir, "pb.lock")
	if _, err := os.Stat(policyLockPath); !os.IsNotExist(err) {
		t.Fatalf("expected --config run not to create %s behind caller's back, got err=%v", policyLockPath, err)
	}
	if resMissingLock := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil,
		"lint", "-I", protoInc, "-I", extProtoDir, "-I", localDepDir, "--config", policyPath, "--locked", protoInc); resMissingLock.code == 0 {
		t.Fatalf("expected pb lint --config --locked to fail when policyDir/pb.lock is missing")
	}

	// Seed `<policyDir>/pb.lock` with BOTH `remote` AND `suiteonly` ruleset pins and verify `--locked` passes!
	rulesPins := []config.ModulePin{
		pbtest.BuildModule(t, remoteRulesSpec).Pin,
		pbtest.BuildModule(t, suiteOnlyRulesSpec).Pin,
	}
	config.SortModulePins(rulesPins)
	policyLockBytes, err := config.FormatLock(&config.LockFile{
		Version:  1,
		Rulesets: rulesPins,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyLockPath, policyLockBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if resPolicyLintLocked := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil,
		"lint", "-I", protoInc, "-I", extProtoDir, "-I", localDepDir, "--config", policyPath, "--locked", protoInc); resPolicyLintLocked.code != 0 {
		t.Fatalf("manifest-free pb lint -I --config policy.pb.yaml --locked failed: %+v", resPolicyLintLocked)
	}

	// Tightening `trust.posture: require-provenance` on `policy.pb.yaml` WITHOUT `--locked` MUST re-verify `<policyDir>/pb.lock` and fail (`REQ-trust-no-downgrade`)!
	strictPolicy := strings.Replace(
		fmt.Sprintf(`replace:
  example.com/ext/localdep: %s
  example.com/rules/redirected: example.com/rules/remote@v1.0.0
trust:
  posture: allow-unsigned
rulesets:
  r: example.com/rules/redirected@v1.0.0
`, filepath.ToSlash(localDepDir)),
		"allow-unsigned", "require-provenance", 1,
	)
	if err := os.WriteFile(policyPath, []byte(strictPolicy), 0o644); err != nil {
		t.Fatal(err)
	}
	if resDowngrade := execCLI(t, unrelatedWD, envMap, "", clientOpts, nil,
		"lint", "-I", protoInc, "-I", extProtoDir, "-I", localDepDir, "--config", policyPath, protoInc); resDowngrade.code == 0 {
		t.Fatalf("expected module-less --config trust posture upgrade to reject unsigned pin in policyDir/pb.lock")
	}

	// 12. Module-less consumer `pb generate --config consumer.pb.yaml` with an OCI plugin ref:
	// verifies `--locked` and `REQ-trust-no-downgrade` against `<consumerDir>/pb.lock`!
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		ociRootfs := filepath.Join(sb.BaseDir, "oci_plugin_rootfs")
		if err := os.MkdirAll(filepath.Join(ociRootfs, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		rawBin, err := os.ReadFile(pluginBin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ociRootfs, "bin", "protoc-gen-touch"), rawBin, 0o755); err != nil {
			t.Fatal(err)
		}
		ociLayout := filepath.Join(sb.BaseDir, "oci_plugin_layout")
		if bld := execCLI(t, sb.BaseDir, envMap, "", nil, nil,
			"plugin", "build", "--out", ociLayout,
			"--entrypoint", "/bin/protoc-gen-touch",
			"--executable", "/bin/protoc-gen-touch",
			"--platform", "linux/amd64="+ociRootfs,
		); bld.code != 0 {
			t.Fatalf("pb plugin build: %+v", bld)
		}
		ociReg := pbtest.NewOCIRegistry(t)
		ociRef := ociReg.Host() + "/acme/touch:v1.0.0"
		psh := execCLI(t, sb.BaseDir, envMap, "", nil, ociReg.DirectTransport(),
			"plugin", "push", ociRef, "--from", ociLayout,
		)
		if psh.code != 0 {
			t.Fatalf("pb plugin push: %+v", psh)
		}
		_, pushedDigest, ok := strings.Cut(strings.TrimSpace(psh.stdout), "@")
		if !ok {
			t.Fatalf("unexpected push stdout: %q", psh.stdout)
		}

		consumerDir := filepath.Join(sb.BaseDir, "consumer_only")
		consumerCfg := filepath.Join(consumerDir, "consumer.pb.yaml")
		consumerProto := filepath.Join(consumerDir, "proto")
		pbtest.WriteFilesIn(t, consumerDir, map[string]string{
			"proto/acme/v1/item.proto": "syntax = \"proto3\";\npackage acme.v1;\nimport \"ext/v1/dep.proto\";\nimport \"local/v1/local.proto\";\nmessage Item { string id = 1; ext.v1.Dep dep = 2; local.v1.Loc loc = 3; }\n",
			"consumer.pb.yaml": fmt.Sprintf(`trust:
  posture: allow-unsigned
generate:
  inputs:
    - path: proto
  plugins:
    - ref: %s
      out: gen_oci
`, ociRef),
		})
		// Missing `consumerDir/pb.lock` MUST fail `--locked`!
		if genMissingLock := execCLI(t, unrelatedWD, envMap, "", clientOpts, ociReg.DirectTransport(),
			"generate", "-I", consumerProto, "-I", extProtoDir, "-I", localDepDir, "--config", consumerCfg, "--locked",
		); genMissingLock.code == 0 {
			t.Fatalf("expected module-less pb generate --config --locked to fail when consumerDir/pb.lock is missing")
		}
		pbtest.WriteFullLockFile(t, filepath.Join(consumerDir, "pb.lock"), nil, []config.PluginPin{{
			Ref:        ociRef,
			Scheme:     "oci",
			Digest:     pushedDigest,
			Provenance: config.ProvenanceRecord{Type: config.ProvNone},
		}})
		if genOCILocked := execCLI(t, unrelatedWD, envMap, "", clientOpts, ociReg.DirectTransport(),
			"generate", "-I", consumerProto, "-I", extProtoDir, "-I", localDepDir, "--config", consumerCfg, "--locked",
		); genOCILocked.code != 0 {
			t.Fatalf("module-less pb generate --config --locked failed: %+v", genOCILocked)
		}
		// Upgrade posture to `require-provenance` without `--locked`: `VerifyLockedPluginPin` MUST reject the unsigned pin in `consumerDir/pb.lock`!
		strictConsumer := fmt.Sprintf(`trust:
  posture: require-provenance
generate:
  inputs:
    - path: proto
  plugins:
    - ref: %s
      out: gen_oci
`, ociRef)
		if err := os.WriteFile(consumerCfg, []byte(strictConsumer), 0o644); err != nil {
			t.Fatal(err)
		}
		if genOCIStrict := execCLI(t, unrelatedWD, envMap, "", clientOpts, ociReg.DirectTransport(),
			"generate", "-I", consumerProto, "-I", extProtoDir, "-I", localDepDir, "--config", consumerCfg,
		); genOCIStrict.code == 0 {
			t.Fatalf("expected module-less pb generate --config with require-provenance to reject unsigned plugin pin in consumerDir/pb.lock")
		}
	}
}

func TestCLIStatelessFmtConvertAndResilientLSPMachineConfig(t *testing.T) {
	tmp := t.TempDir()
	xdgCfg := filepath.Join(tmp, "bad_xdg")
	appDataCfg := filepath.Join(tmp, "bad_appdata")
	lspEnv := map[string]string{
		"HOME":            tmp,
		"USERPROFILE":     tmp,
		"PBCACHE":         filepath.Join(tmp, "cache"),
		"XDG_CONFIG_HOME": xdgCfg,
		"AppData":         appDataCfg,
	}
	machineCfgPath, hasMachineCfg, pErr := config.DefaultMachineConfigPath(runtime.GOOS, func(k string) string { return lspEnv[k] })
	if pErr != nil || !hasMachineCfg {
		t.Fatalf("DefaultMachineConfigPath: path=%q has=%v err=%v", machineCfgPath, hasMachineCfg, pErr)
	}
	if err := os.MkdirAll(filepath.Dir(machineCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(machineCfgPath, []byte("runner: invalid_backend\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pbtest.WriteFilesIn(t, tmp, map[string]string{
		"work/pb.yaml": "module: example.com/acme/stateless\n",
		"work/a.proto": "syntax=\"proto3\";\npackage acme.v1;\nmessage   Box{string id=1;}\n",
	})
	workDir := filepath.Join(tmp, "work")

	// First build a valid .binpb descriptor set with a clean environment.
	binpbPath := filepath.Join(tmp, "api.binpb")
	cleanHome := filepath.Join(tmp, "clean_home")
	cleanEnv := map[string]string{
		"HOME":            cleanHome,
		"USERPROFILE":     cleanHome,
		"PBCACHE":         filepath.Join(tmp, "cache"),
		"XDG_CONFIG_HOME": filepath.Join(tmp, "clean_xdg"),
		"AppData":         filepath.Join(tmp, "clean_appdata"),
	}
	if bld := execCLI(t, workDir, cleanEnv, "", nil, nil, "build", "-o", binpbPath); bld.code != 0 {
		t.Fatalf("pb build: %+v", bld)
	}

	// Minimal/broken host environment: HOME="", PBCACHE="", and platform pb/config.yaml is invalid!
	brokenEnv := map[string]string{
		"HOME":            "",
		"USERPROFILE":     "",
		"PBCACHE":         "",
		"XDG_CACHE_HOME":  "",
		"LocalAppData":    "",
		"XDG_CONFIG_HOME": xdgCfg,
		"AppData":         appDataCfg,
	}

	// 1. `pb fmt -` (stdin) succeeds with HOME="" and broken pb/config.yaml.
	fmtStdin := execCLI(t, workDir, brokenEnv, "syntax=\"proto3\";\nmessage A{int32 x=1;}\n", nil, nil, "fmt", "--stdin-name", "a.proto", "-")
	if fmtStdin.code != 0 || !strings.Contains(fmtStdin.stdout, "message A {\n  int32 x = 1;\n}\n") {
		t.Fatalf("pb fmt - under broken host env failed: %+v", fmtStdin)
	}

	// 2. `pb fmt -w` on disk files also succeeds without loading machine TrustedRoot/netrc/broken config.yaml.
	if fmtDisk := execCLI(t, workDir, brokenEnv, "", nil, nil, "fmt", "-w", "a.proto"); fmtDisk.code != 0 {
		t.Fatalf("pb fmt -w under broken host env failed: %+v", fmtDisk)
	}

	// 3. `pb convert --descriptor-set` succeeds with HOME="" and broken pb/config.yaml.
	convBin := execCLI(t, workDir, brokenEnv, `{"id":"hello"}`, nil, nil,
		"convert", "--descriptor-set", binpbPath, "--type", "acme.v1.Box", "--from", "json", "--to", "bin")
	if convBin.code != 0 || len(convBin.stdout) == 0 {
		t.Fatalf("pb convert --descriptor-set json->bin failed: %+v", convBin)
	}
	convJSON := execCLI(t, workDir, brokenEnv, convBin.stdout, nil, nil,
		"convert", "--descriptor-set", binpbPath, "--type", "acme.v1.Box", "--from", "bin", "--to", "json")
	if convJSON.code != 0 || !strings.Contains(convJSON.stdout, `"id": "hello"`) {
		t.Fatalf("pb convert --descriptor-set bin->json failed: %+v", convJSON)
	}

	// 4. `pb lsp` CLI subcommand launches resiliently even when platform pb/config.yaml is malformed.
	clientInR, clientInW := io.Pipe()
	serverOutR, serverOutW := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	doneCh := make(chan int, 1)
	go func() {
		var errBuf bytes.Buffer
		doneCh <- runCLI(ctx, &cliEnv{
			workDir: workDir,
			getenv:  func(k string) string { return lspEnv[k] },
			stdin:   clientInR,
			stdout:  serverOutW,
			stderr:  &errBuf,
		}, []string{"lsp"})
		_ = serverOutW.Close()
	}()

	clientStream := jsonrpc2.NewStream(pipeRWC{Reader: serverOutR, Writer: clientInW})
	_, _, srvPeer := protocol.NewClient(ctx, protocol.UnimplementedClient{}, clientStream)
	if _, err := srvPeer.Initialize(ctx, &protocol.InitializeParams{}); err != nil {
		t.Fatalf("pb lsp Initialize with broken pb/config.yaml failed: %v", err)
	}
	_ = srvPeer.Initialized(ctx, &protocol.InitializedParams{})
	if err := srvPeer.Shutdown(ctx); err != nil {
		t.Fatalf("pb lsp Shutdown failed: %v", err)
	}
	_ = srvPeer.Exit(ctx)
	_ = clientInW.Close()
	if code := <-doneCh; code != 0 {
		t.Fatalf("pb lsp exited with %d, want 0", code)
	}
}

func TestGenerateCLIMultiJobFlags(t *testing.T) {
	sb := pbtest.NewSandbox(t)
	sb.WriteFiles(t, map[string]string{
		"pb.yaml": `module: example.com/acme/clijobs
generate:
  jobs:
    alpha:
      plugins:
        - local: protoc-gen-missing
          out: out_a
    beta:
      plugins:
        - local: protoc-gen-missing
          out: out_b
`,
		"acme/v1/a.proto": "edition = \"2023\";\npackage acme.v1;\nmessage A {}\n",
	})
	envMap := sb.EnvMap()

	for _, tc := range []struct {
		name    string
		args    []string
		wantSub string
	}{
		{name: "mutually-exclusive", args: []string{"generate", "--job", "alpha", "--all-jobs"}, wantSub: "mutually exclusive"},
		{name: "empty-job", args: []string{"generate", "--job", ""}, wantSub: "must not be empty"},
		{name: "duplicate-job", args: []string{"generate", "--job", "alpha", "--job", "alpha"}, wantSub: "duplicate --job"},
		{name: "missing-job", args: []string{"generate", "--job", "alpha", "--job", "nope"}, wantSub: "generate.jobs.nope"},
		{name: "no-comma-split", args: []string{"generate", "--job", "alpha,beta"}, wantSub: "generate.jobs.alpha,beta"},
		// Repeatable --job and --all-jobs both pass flag/unit validation and reach the trust.allow_local gate.
		{name: "repeatable-valid", args: []string{"generate", "--job", "alpha", "--job", "beta"}, wantSub: "trust.allow_local"},
		{name: "all-jobs-valid", args: []string{"generate", "--all-jobs"}, wantSub: "trust.allow_local"},
	} {
		res := execCLI(t, sb.WorkDir, envMap, "", nil, nil, tc.args...)
		if res.code == 0 || !strings.Contains(res.stderr, tc.wantSub) {
			t.Fatalf("%s (%v): want non-zero with %q in stderr, got code=%d stderr=%q", tc.name, tc.args, tc.wantSub, res.code, res.stderr)
		}
	}
}

func TestRootVersionFlagsAndStrictParentCommands(t *testing.T) {
	sb := pbtest.NewSandbox(t)
	envMap := sb.EnvMap()

	wantVer := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "version")
	if wantVer.code != 0 || !strings.HasPrefix(wantVer.stdout, "pb ") {
		t.Fatalf("pb version: code=%d stdout=%q stderr=%q", wantVer.code, wantVer.stdout, wantVer.stderr)
	}
	for _, flag := range []string{"--version", "-v"} {
		res := execCLI(t, sb.WorkDir, envMap, "", nil, nil, flag)
		if res.code != 0 || res.stdout != wantVer.stdout || res.stderr != "" {
			t.Fatalf("pb %s: got code=%d stdout=%q stderr=%q, want stdout=%q", flag, res.code, res.stdout, res.stderr, wantVer.stdout)
		}
	}

	// Bare parent commands still print help and exit 0.
	for _, parent := range []string{"dep", "plugin"} {
		res := execCLI(t, sb.WorkDir, envMap, "", nil, nil, parent)
		if res.code != 0 || !strings.Contains(res.stdout, "Available Commands:") {
			t.Fatalf("pb %s: want exit 0 with help, got code=%d stdout=%q stderr=%q", parent, res.code, res.stdout, res.stderr)
		}
	}

	// Unknown subcommands on root and parent commands must fail closed with non-zero exit.
	for _, tc := range []struct {
		args    []string
		wantSub string
	}{
		{args: []string{"bogus"}, wantSub: `unknown command "bogus" for "pb"`},
		{args: []string{"dep", "add", "github.com/googleapis/googleapis"}, wantSub: `unknown command "add" for "pb dep"`},
		{args: []string{"plugin", "bogus"}, wantSub: `unknown command "bogus" for "pb plugin"`},
	} {
		res := execCLI(t, sb.WorkDir, envMap, "", nil, nil, tc.args...)
		if res.code == 0 || !strings.Contains(res.stderr, tc.wantSub) {
			t.Fatalf("pb %v: want non-zero with %q in stderr, got code=%d stdout=%q stderr=%q", tc.args, tc.wantSub, res.code, res.stdout, res.stderr)
		}
	}

	// Completion on parent commands lists subcommands cleanly and suppresses file completion after unknown args.
	for _, tc := range []struct {
		parent  string
		wantSub string
	}{
		{parent: "dep", wantSub: "tidy"},
		{parent: "plugin", wantSub: "build"},
	} {
		compSub := runComplete(t, sb.WorkDir, envMap, nil, nil, tc.parent, "")
		if compSub.directive != cobra.ShellCompDirectiveNoFileComp || !slices.Contains(compSub.values, tc.wantSub) {
			t.Fatalf("pb __complete %s \"\": directive=%v values=%v, want NoFileComp containing %q", tc.parent, compSub.directive, compSub.values, tc.wantSub)
		}
		compBogus := runComplete(t, sb.WorkDir, envMap, nil, nil, tc.parent, "bogus", "")
		if compBogus.directive != cobra.ShellCompDirectiveNoFileComp || len(compBogus.values) != 0 {
			t.Fatalf("pb __complete %s bogus \"\": directive=%v values=%v, want NoFileComp with 0 values", tc.parent, compBogus.directive, compBogus.values)
		}
	}
}

func TestGenerateCLICheckAndDiffFlags(t *testing.T) {
	sb := pbtest.NewSandbox(t)

	// Compile a tiny deterministic local plugin emitting text, binary, and empty files.
	pluginSrcDir := filepath.Join(sb.BaseDir, "check_plugin_src")
	pluginBin := filepath.Join(sb.BaseDir, "protoc-gen-checkdemo")
	if runtime.GOOS == "windows" {
		pluginBin += ".exe"
	}
	pbtest.WriteFilesIn(t, pluginSrcDir, map[string]string{
		"main.go": `package main

import (
	"io"
	"os"
)

func encodeFile(name string, content []byte) []byte {
	out := make([]byte, 0, 2+len(name)+2+len(content))
	out = append(out, 0x0a, byte(len(name)))
	out = append(out, name...)
	out = append(out, 0x7a, byte(len(content)))
	out = append(out, content...)
	return out
}

func main() {
	_, _ = io.ReadAll(os.Stdin)
	var resp []byte
	resp = append(resp, 0x10, 0x03) // FEATURE_PROTO3_OPTIONAL | FEATURE_SUPPORTS_EDITIONS
	resp = append(resp, 0x18, 0xe8, 0x07) // minimum_edition = 1000 (EDITION_2023)
	resp = append(resp, 0x20, 0xe8, 0x07) // maximum_edition = 1000 (EDITION_2023)
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"a.txt", []byte("hello\nworld\n")},
		{"empty.txt", nil},
		{"bin.dat", []byte{0x00, 0x01, 0x02}},
	} {
		fm := encodeFile(f.name, f.data)
		resp = append(resp, 0x7a, byte(len(fm)))
		resp = append(resp, fm...)
	}
	_, _ = os.Stdout.Write(resp)
}
`,
	})
	buildCmd := exec.Command("go", "build", "-o", pluginBin, filepath.Join(pluginSrcDir, "main.go"))
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("building check test plugin: %v\n%s", err, out)
	}

	sb.WriteFiles(t, map[string]string{
		"pb.yaml": fmt.Sprintf(`module: example.com/acme/clicheck
trust:
  allow_local: true
generate:
  clean: true
  plugins:
    - local: %q
      out: gen
`, pluginBin),
		"acme/v1/a.proto":   "edition = \"2023\";\npackage acme.v1;\nmessage A {}\n",
		"gen/.gitignore":    "*.tmp\n",
		"gen/a.txt":         "hello\nstale\n",
		"gen/extra.txt":     "remove me\n",
		"gen/dead/.gitkeep": "",
	})
	envMap := sb.EnvMap()

	// 1. `pb generate --check` on drifted tree: exit 1, sorted `<kind>\t<path>` on stdout, silent stderr, zero writes.
	resChk := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--check")
	wantSum := strings.Join([]string{
		"modified\tgen/a.txt",
		"missing\tgen/bin.dat",
		"extra\tgen/dead/.gitkeep",
		"missing\tgen/empty.txt",
		"extra\tgen/extra.txt",
	}, "\n") + "\n"
	if resChk.code != 1 || resChk.stdout != wantSum || resChk.stderr != "" {
		t.Fatalf("pb generate --check drifted:\ncode=%d\nstdout=%q\nwant=%q\nstderr=%q", resChk.code, resChk.stdout, wantSum, resChk.stderr)
	}
	// Disk must remain untouched.
	if raw, err := os.ReadFile(filepath.Join(sb.WorkDir, "gen/a.txt")); err != nil || string(raw) != "hello\nstale\n" {
		t.Fatalf("pb generate --check mutated gen/a.txt: %q err=%v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(sb.WorkDir, "gen/bin.dat")); err == nil {
		t.Fatalf("pb generate --check created gen/bin.dat")
	}

	// 2. `pb generate -d` (without --check): exit 0, unified diffs + binary notice on stdout, silent stderr, zero writes.
	resDiff := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "-d")
	if resDiff.code != 0 || resDiff.stderr != "" {
		t.Fatalf("pb generate -d: code=%d stderr=%q stdout=%q", resDiff.code, resDiff.stderr, resDiff.stdout)
	}
	for _, wantPiece := range []string{
		"--- gen/a.txt\n+++ gen/a.txt\n@@ -1,2 +1,2 @@\n hello\n-stale\n+world\n",
		"Binary files /dev/null and gen/bin.dat differ\n",
		"--- gen/dead/.gitkeep\n+++ /dev/null\n",
		"--- /dev/null\n+++ gen/empty.txt\n",
		"--- gen/extra.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-remove me\n",
	} {
		if !strings.Contains(resDiff.stdout, wantPiece) {
			t.Fatalf("pb generate -d missing %q in:\n%s", wantPiece, resDiff.stdout)
		}
	}
	if _, err := os.Stat(filepath.Join(sb.WorkDir, "gen/empty.txt")); err == nil {
		t.Fatalf("pb generate -d created gen/empty.txt")
	}

	// 3. `pb generate --check --diff` (and `-d`): exit 1, identical unified diffs on stdout, silent stderr, zero writes.
	resChkDiff := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--check", "--diff")
	if resChkDiff.code != 1 || resChkDiff.stdout != resDiff.stdout || resChkDiff.stderr != "" {
		t.Fatalf("pb generate --check --diff: code=%d stderr=%q stdout=%q", resChkDiff.code, resChkDiff.stderr, resChkDiff.stdout)
	}

	// 3b. `--format` validation: reject unknown/empty format and `--format json` without `--check` or `-d`.
	if resBadFmt := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--check", "--format", "xml"); resBadFmt.code == 0 || !strings.Contains(resBadFmt.stderr, "invalid --format") {
		t.Fatalf("expected invalid --format error, got %+v", resBadFmt)
	}
	if resEmptyFmtChk := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--check", "--format", ""); resEmptyFmtChk.code == 0 || !strings.Contains(resEmptyFmtChk.stderr, "invalid --format") {
		t.Fatalf("expected invalid --format error for --check --format \"\", got %+v", resEmptyFmtChk)
	}
	if resEmptyFmt := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--format", ""); resEmptyFmt.code == 0 || !strings.Contains(resEmptyFmt.stderr, "invalid --format") {
		t.Fatalf("expected invalid --format error for --format \"\", got %+v", resEmptyFmt)
	}
	if resJsonNoFlag := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--format", "json"); resJsonNoFlag.code == 0 || !strings.Contains(resJsonNoFlag.stderr, "--format json requires --check or --diff") {
		t.Fatalf("expected --format json requires --check or --diff error, got %+v", resJsonNoFlag)
	}
	if _, err := os.Stat(filepath.Join(sb.WorkDir, "gen/bin.dat")); err == nil {
		t.Fatalf("rejected --format json created gen/bin.dat")
	}

	// 3c. `--format json` with `--check`, `-d`, and `--check -d` (also from nested subdir verifying canonical abs_path).
	canonWorkDir, err := filepath.EvalSymlinks(sb.WorkDir)
	if err != nil {
		canonWorkDir = sb.WorkDir
	}
	parseDriftNDJSON := func(t *testing.T, raw string) []gen.DriftJSONRecord {
		t.Helper()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil
		}
		lines := strings.Split(trimmed, "\n")
		out := make([]gen.DriftJSONRecord, 0, len(lines))
		for _, ln := range lines {
			var rec gen.DriftJSONRecord
			if err := json.Unmarshal([]byte(ln), &rec); err != nil {
				t.Fatalf("invalid NDJSON line %q: %v", ln, err)
			}
			out = append(out, rec)
		}
		return out
	}

	resJsonChk := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--check", "--format", "json")
	if resJsonChk.code != 1 || resJsonChk.stderr != "" {
		t.Fatalf("pb generate --check --format json: code=%d stderr=%q stdout=%q", resJsonChk.code, resJsonChk.stderr, resJsonChk.stdout)
	}
	recsNoDiff := parseDriftNDJSON(t, resJsonChk.stdout)
	if len(recsNoDiff) != 5 {
		t.Fatalf("expected 5 NDJSON records, got %d: %+v", len(recsNoDiff), recsNoDiff)
	}
	wantMeta := []gen.DriftJSONRecord{
		{Path: "gen/a.txt", AbsPath: filepath.ToSlash(filepath.Join(canonWorkDir, "gen/a.txt")), Kind: gen.DriftModified, Binary: false, Line: 1},
		{Path: "gen/bin.dat", AbsPath: filepath.ToSlash(filepath.Join(canonWorkDir, "gen/bin.dat")), Kind: gen.DriftMissing, Binary: true, Line: 0},
		{Path: "gen/dead/.gitkeep", AbsPath: filepath.ToSlash(filepath.Join(canonWorkDir, "gen/dead/.gitkeep")), Kind: gen.DriftExtra, Binary: false, Line: 0},
		{Path: "gen/empty.txt", AbsPath: filepath.ToSlash(filepath.Join(canonWorkDir, "gen/empty.txt")), Kind: gen.DriftMissing, Binary: false, Line: 0},
		{Path: "gen/extra.txt", AbsPath: filepath.ToSlash(filepath.Join(canonWorkDir, "gen/extra.txt")), Kind: gen.DriftExtra, Binary: false, Line: 1},
	}
	for i, want := range wantMeta {
		got := recsNoDiff[i]
		if got != want {
			t.Fatalf("record[%d] (--check --format json):\ngot:  %+v\nwant: %+v", i, got, want)
		}
	}

	resJsonDiff := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "-d", "--format", "json")
	if resJsonDiff.code != 0 || resJsonDiff.stderr != "" {
		t.Fatalf("pb generate -d --format json: code=%d stderr=%q stdout=%q", resJsonDiff.code, resJsonDiff.stderr, resJsonDiff.stdout)
	}
	resJsonChkDiff := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate", "--check", "-d", "--format", "json")
	if resJsonChkDiff.code != 1 || resJsonChkDiff.stderr != "" || resJsonChkDiff.stdout != resJsonDiff.stdout {
		t.Fatalf("pb generate --check -d --format json: code=%d stderr=%q stdout=%q", resJsonChkDiff.code, resJsonChkDiff.stderr, resJsonChkDiff.stdout)
	}
	recsWithDiff := parseDriftNDJSON(t, resJsonChkDiff.stdout)
	if len(recsWithDiff) != 5 {
		t.Fatalf("expected 5 NDJSON diff records, got %d", len(recsWithDiff))
	}
	if !strings.Contains(recsWithDiff[0].Diff, "--- gen/a.txt\n+++ gen/a.txt\n@@ -1,2 +1,2 @@\n hello\n-stale\n+world\n") {
		t.Fatalf("unexpected diff on gen/a.txt: %q", recsWithDiff[0].Diff)
	}
	if recsWithDiff[1].Diff != "" || !recsWithDiff[1].Binary {
		t.Fatalf("binary record should omit diff: %+v", recsWithDiff[1])
	}
	if recsWithDiff[2].Diff != "--- gen/dead/.gitkeep\n+++ /dev/null\n" || recsWithDiff[3].Diff != "--- /dev/null\n+++ gen/empty.txt\n" {
		t.Fatalf("empty file JSON diffs mismatch: extra=%q missing=%q", recsWithDiff[2].Diff, recsWithDiff[3].Diff)
	}
	// Running from nested subdirectory `acme/v1` still reports exact canonical `abs_path`.
	resSubJson := execCLI(t, filepath.Join(sb.WorkDir, "acme/v1"), envMap, "", nil, nil, "generate", "--check", "--format", "json")
	if resSubJson.code != 1 || resSubJson.stderr != "" {
		t.Fatalf("subdir pb generate --check --format json failed: %+v", resSubJson)
	}
	subRecs := parseDriftNDJSON(t, resSubJson.stdout)
	if len(subRecs) != 5 || subRecs[0].AbsPath != wantMeta[0].AbsPath {
		t.Fatalf("subdir abs_path mismatch: got=%+v want=%q", subRecs, wantMeta[0].AbsPath)
	}

	// 4. `pb generate` writes files cleanly; subsequent `--check`, `-d`, `--check -d`, and `--format json` all exit 0 with empty stdout/stderr!
	resGen := execCLI(t, sb.WorkDir, envMap, "", nil, nil, "generate")
	if resGen.code != 0 || resGen.stderr != "" {
		t.Fatalf("pb generate write mode failed: %+v", resGen)
	}
	for _, args := range [][]string{
		{"generate", "--check"},
		{"generate", "-d"},
		{"generate", "--check", "-d"},
		{"generate", "--check", "--format", "json"},
		{"generate", "-d", "--format", "json"},
		{"generate", "--check", "-d", "--format", "json"},
	} {
		res := execCLI(t, sb.WorkDir, envMap, "", nil, nil, args...)
		if res.code != 0 || res.stdout != "" || res.stderr != "" {
			t.Fatalf("post-generate pb %v: want code=0 empty streams, got %+v", args, res)
		}
	}
	// Root `.gitignore` preserved and dead subdir removed.
	if raw, err := os.ReadFile(filepath.Join(sb.WorkDir, "gen/.gitignore")); err != nil || string(raw) != "*.tmp\n" {
		t.Fatalf("gen/.gitignore = %q err=%v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(sb.WorkDir, "gen/dead")); err == nil {
		t.Fatalf("gen/dead should have been removed")
	}
}

// Witnesses: REQ-cli-command-surface, REQ-mod-minimal-deps
func TestDepOutdatedCLI(t *testing.T) {
	baseTmp := t.TempDir()
	cacheDir := filepath.Join(baseTmp, "cache")
	baseEnv := map[string]string{"PBCACHE": cacheDir}

	_, proxyOpts := startTestModuleProxy(t, map[string][]pbtest.ModuleSpec{
		"example.com/acme/common": {
			buildProxyModuleVer(t, "example.com/acme/common", "v1.0.0", map[string]string{
				"pb.yaml":              "module: example.com/acme/common\n",
				"common/v1/item.proto": "syntax = \"proto3\";\npackage common.v1;\nmessage Item {}\n",
			}),
			buildProxyModuleVer(t, "example.com/acme/common", "v1.2.0", map[string]string{
				"pb.yaml":              "module: example.com/acme/common\n",
				"common/v1/item.proto": "syntax = \"proto3\";\npackage common.v1;\nmessage Item { string extra = 1; }\n",
			}),
		},
		"example.com/acme/rules": {
			buildProxyModuleVer(t, "example.com/acme/rules", "v0.1.0", map[string]string{
				"pb.yaml":      "module: example.com/acme/rules\n",
				"r.rules.yaml": "celEnv: 1\nrules: []\n",
			}),
			buildProxyModuleVer(t, "example.com/acme/rules", "v0.2.0", map[string]string{
				"pb.yaml":      "module: example.com/acme/rules\n",
				"r.rules.yaml": "celEnv: 1\nrules: []\n",
			}),
		},
	})

	ociReg := pbtest.NewOCIRegistry(t,
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11",
		"ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
		"ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0",
		"ghcr.io/greatliontech/pb-plugins/bufbuild/es:latest",
	)
	ociRT := ociReg.RewriteTransport()

	appDir := filepath.Join(baseTmp, "app")
	manifestSrc := `module: github.com/acme/outdatedcli
deps:
  example.com/acme/common: v1.0.0
rulesets:
  acme: example.com/acme/rules@v0.1.0
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
      out: gen/go
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
    - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.16.0
      out: gen/ts
`
	pbtest.WriteFilesIn(t, appDir, map[string]string{
		"pb.yaml":          manifestSrc,
		"app/v1/app.proto": "syntax = \"proto3\";\npackage app.v1;\nmessage App {}\n",
	})

	// 1. Default text output shows only outdated items across module, ruleset, and plugin.
	resText := execCLI(t, appDir, baseEnv, "", proxyOpts, ociRT, "dep", "outdated")
	if resText.code != 0 || resText.stderr != "" {
		t.Fatalf("pb dep outdated failed: %+v", resText)
	}
	for _, want := range []string{
		"module", "example.com/acme/common", "v1.0.0", "-> v1.2.0",
		"ruleset", "example.com/acme/rules", "v0.1.0", "-> v0.2.0",
		"plugin", "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", "v1.36.11", "-> v1.36.12",
	} {
		if !strings.Contains(resText.stdout, want) {
			t.Fatalf("pb dep outdated stdout missing %q:\n%s", want, resText.stdout)
		}
	}
	if strings.Contains(resText.stdout, "connectrpc/go") || strings.Contains(resText.stdout, "bufbuild/es") {
		t.Fatalf("default pb dep outdated must omit up-to-date items:\n%s", resText.stdout)
	}

	// 2. `--all` includes up-to-date and no-stable-release entries.
	resAll := execCLI(t, appDir, baseEnv, "", proxyOpts, ociRT, "dep", "outdated", "--all")
	if resAll.code != 0 || resAll.stderr != "" {
		t.Fatalf("pb dep outdated --all failed: %+v", resAll)
	}
	if !strings.Contains(resAll.stdout, "connectrpc/go") || !strings.Contains(resAll.stdout, "(up to date)") {
		t.Fatalf("--all missing up-to-date connectrpc/go:\n%s", resAll.stdout)
	}
	if !strings.Contains(resAll.stdout, "bufbuild/es") || !strings.Contains(resAll.stdout, "(no stable release)") {
		t.Fatalf("--all missing no-stable-release bufbuild/es:\n%s", resAll.stdout)
	}

	// 3. `--format json` emits valid NDJSON on stdout (outdated only without `--all`, all with `--all`).
	wantOutdated := []dep.OutdatedItem{
		{Kind: dep.OutdatedKindModule, Name: "example.com/acme/common", Current: "v1.0.0", Latest: "v1.2.0", Outdated: true},
		{Kind: dep.OutdatedKindRuleset, Name: "example.com/acme/rules", Current: "v0.1.0", Latest: "v0.2.0", Outdated: true},
		{Kind: dep.OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", Current: "v1.36.11", Latest: "v1.36.12", Outdated: true},
	}
	wantAll := []dep.OutdatedItem{
		{Kind: dep.OutdatedKindModule, Name: "example.com/acme/common", Current: "v1.0.0", Latest: "v1.2.0", Outdated: true},
		{Kind: dep.OutdatedKindRuleset, Name: "example.com/acme/rules", Current: "v0.1.0", Latest: "v0.2.0", Outdated: true},
		{Kind: dep.OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/bufbuild/es", Current: "v2.16.0", Latest: "", Outdated: false},
		{Kind: dep.OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/connectrpc/go", Current: "v1.21.0", Latest: "v1.21.0", Outdated: false},
		{Kind: dep.OutdatedKindPlugin, Name: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", Current: "v1.36.11", Latest: "v1.36.12", Outdated: true},
	}
	resJSON := execCLI(t, appDir, baseEnv, "", proxyOpts, ociRT, "dep", "outdated", "--format", "json")
	if resJSON.code != 0 || resJSON.stderr != "" {
		t.Fatalf("pb dep outdated --format json failed: %+v", resJSON)
	}
	var gotJSON []dep.OutdatedItem
	for _, line := range strings.Split(strings.TrimSpace(resJSON.stdout), "\n") {
		if line == "" {
			continue
		}
		var it dep.OutdatedItem
		if err := json.Unmarshal([]byte(line), &it); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		gotJSON = append(gotJSON, it)
	}
	if !slices.Equal(gotJSON, wantOutdated) {
		t.Fatalf("outdated NDJSON mismatch:\ngot:  %+v\nwant: %+v", gotJSON, wantOutdated)
	}

	resAllJSON := execCLI(t, appDir, baseEnv, "", proxyOpts, ociRT, "dep", "outdated", "--all", "--format", "json")
	if resAllJSON.code != 0 || resAllJSON.stderr != "" {
		t.Fatalf("pb dep outdated --all --format json failed: %+v", resAllJSON)
	}
	var gotAllJSON []dep.OutdatedItem
	sawBufbuildWithoutLatest := false
	for _, line := range strings.Split(strings.TrimSpace(resAllJSON.stdout), "\n") {
		if line == "" {
			continue
		}
		var it dep.OutdatedItem
		if err := json.Unmarshal([]byte(line), &it); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		if it.Name == "ghcr.io/greatliontech/pb-plugins/bufbuild/es" {
			if strings.Contains(line, `"latest"`) {
				t.Fatalf("expected latest omitted in NDJSON when no stable tag exists, got %s", line)
			}
			sawBufbuildWithoutLatest = true
		}
		gotAllJSON = append(gotAllJSON, it)
	}
	if !slices.Equal(gotAllJSON, wantAll) || !sawBufbuildWithoutLatest {
		t.Fatalf("outdated --all NDJSON mismatch:\ngot:  %+v\nwant: %+v", gotAllJSON, wantAll)
	}

	// 4. Strictly read-only: pb.yaml untouched and pb.lock not created.
	if raw, err := os.ReadFile(filepath.Join(appDir, "pb.yaml")); err != nil || string(raw) != manifestSrc {
		t.Fatalf("pb dep outdated mutated pb.yaml")
	}
	if _, err := os.Lstat(filepath.Join(appDir, "pb.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pb dep outdated created pb.lock: err=%v", err)
	}

	// 5. All up-to-date project produces empty stdout in both text and json modes.
	upToDateDir := filepath.Join(baseTmp, "uptodate")
	pbtest.WriteFilesIn(t, upToDateDir, map[string]string{
		"pb.yaml": "module: github.com/acme/uptodate\ndeps:\n  example.com/acme/common: v1.2.0\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0\n      out: gen/go\n",
	})
	for _, args := range [][]string{
		{"dep", "outdated"},
		{"dep", "outdated", "--format", "json"},
	} {
		res := execCLI(t, upToDateDir, baseEnv, "", proxyOpts, ociRT, args...)
		if res.code != 0 || res.stdout != "" || res.stderr != "" {
			t.Fatalf("up-to-date pb %v: want code=0 empty streams, got %+v", args, res)
		}
	}

	// 6. Invalid `--format` (including empty string) and unexpected positional arguments exit non-zero
	// with empty stdout and diagnostic on stderr.
	for _, badArgs := range [][]string{
		{"dep", "outdated", "--format", "xml"},
		{"dep", "outdated", "--format", ""},
		{"dep", "outdated", "extra"},
	} {
		res := execCLI(t, appDir, baseEnv, "", proxyOpts, ociRT, badArgs...)
		if res.code == 0 || res.stdout != "" || res.stderr == "" {
			t.Fatalf("bad pb %v: want non-zero with empty stdout and stderr diagnostic, got %+v", badArgs, res)
		}
	}
}

func TestLsFilesAndConvertDescriptorSetSkipMachineContextAndRejectBadFlags(t *testing.T) {
	baseTmp := t.TempDir()
	// Deliberately place a broken machine `pb/config.yaml` at the OS-appropriate default config
	// location to prove neither `pb ls-files` nor `pb convert --descriptor-set` loads machine context.
	cfgHome := filepath.Join(baseTmp, "xdg-cfg")
	appData := filepath.Join(baseTmp, "appdata")
	homeDir := filepath.Join(baseTmp, "home")
	badCfgEnv := map[string]string{
		"XDG_CONFIG_HOME": cfgHome,
		"XDG_CACHE_HOME":  filepath.Join(baseTmp, "xdg-cache"),
		"APPDATA":         appData,
		"AppData":         appData,
		"HOME":            homeDir,
	}
	badCfgPath, ok, err := config.DefaultMachineConfigPath(runtime.GOOS, func(k string) string { return badCfgEnv[k] })
	if err != nil || !ok {
		t.Fatalf("DefaultMachineConfigPath(%s) = (%q, %v, %v)", runtime.GOOS, badCfgPath, ok, err)
	}
	if err := os.MkdirAll(filepath.Dir(badCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCfgPath, []byte("runner: invalid_broken_runner\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	projDir := filepath.Join(baseTmp, "proj")
	pbtest.WriteFilesIn(t, projDir, map[string]string{
		"pb.yaml":      "module: github.com/acme/proj\nlint:\n  inputs:\n    - path: acme\n",
		"acme/a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage Msg { string v = 1; }\n",
	})

	// Paired negative control: a command that DOES load machine context (`pb build`) fails under `badCfgEnv`.
	if rNeg := execCLI(t, projDir, badCfgEnv, "", nil, nil, "build", "-o", "-"); rNeg.code == 0 {
		t.Fatalf("negative control `pb build` unexpectedly succeeded with broken machine config: %+v", rNeg)
	}

	// 1. `pb ls-files` and `pb ls-files --locked` succeed even with invalid machine config.
	for _, args := range [][]string{
		{"ls-files"},
		{"ls-files", "--locked"},
	} {
		r := execCLI(t, projDir, badCfgEnv, "", nil, nil, args...)
		if r.code != 0 || strings.TrimSpace(r.stdout) != "acme/a.proto" {
			t.Fatalf("pb %v with broken machine config = %+v, want acme/a.proto", args, r)
		}
	}
	// `pb ls-files --help` describes `--locked` consistently with offline behavior.
	rHelp := execCLI(t, projDir, badCfgEnv, "", nil, nil, "ls-files", "--help")
	if rHelp.code != 0 || !strings.Contains(rHelp.stdout, "local owned .proto files") {
		t.Fatalf("pb ls-files --help mismatch: %+v", rHelp)
	}

	// 2. Build a `.binpb` cleanly, then verify `pb convert --descriptor-set` succeeds even with broken
	//    machine config AND rejects `--config` and `--locked`.
	goodEnv := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(baseTmp, "good-cfg"),
		"XDG_CACHE_HOME":  filepath.Join(baseTmp, "xdg-cache"),
		"APPDATA":         filepath.Join(baseTmp, "good-appdata"),
		"AppData":         filepath.Join(baseTmp, "good-appdata"),
		"HOME":            filepath.Join(baseTmp, "good-home"),
	}
	dsPath := filepath.Join(baseTmp, "api.binpb")
	if r := execCLI(t, projDir, goodEnv, "", nil, nil, "build", "-o", dsPath); r.code != 0 {
		t.Fatalf("pb build: %+v", r)
	}
	rConv := execCLI(t, projDir, badCfgEnv, `{"v":"ok"}`, nil, nil,
		"convert", "--descriptor-set", dsPath, "--type", "acme.v1.Msg", "--from", "json", "--to", "textproto")
	if rConv.code != 0 || !strings.Contains(rConv.stdout, `v: "ok"`) {
		t.Fatalf("pb convert --descriptor-set with broken machine config = %+v", rConv)
	}
	for _, badArgs := range [][]string{
		{"convert", "--descriptor-set", dsPath, "--config", filepath.Join(projDir, "pb.yaml"), "--type", "acme.v1.Msg", "--from", "json", "--to", "bin"},
		{"convert", "--descriptor-set", dsPath, "--locked", "--type", "acme.v1.Msg", "--from", "json", "--to", "bin"},
	} {
		r := execCLI(t, projDir, badCfgEnv, `{"v":"ok"}`, nil, nil, badArgs...)
		if r.code == 0 || !strings.Contains(r.stderr, "--descriptor-set cannot be combined") {
			t.Fatalf("pb %v = %+v, want incompatible --descriptor-set error", badArgs, r)
		}
	}

	// 3. Empty/whitespace target fails closed even when explicit `lint.inputs` is configured.
	for _, emptyT := range []string{"", "   "} {
		r := execCLI(t, projDir, goodEnv, "", nil, nil, "lint", emptyT)
		if r.code == 0 || !strings.Contains(r.stderr, "must not be empty") {
			t.Fatalf("pb lint %q = %+v, want empty target error", emptyT, r)
		}
	}
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

func TestCheckReportJSONUnescapedErrorPropagationAndHelpPolish(t *testing.T) {
	// 1. `--format json` preserves `<`, `>`, `&` without HTML escaping and surfaces write errors.
	var out bytes.Buffer
	rep := &check.Report{
		Findings: []check.Finding{{
			Rule:     "r:HTML",
			Severity: check.SeverityWarning,
			Message:  "expected <foo> & <bar>",
			Path:     "a.proto",
			Line:     1,
			Column:   1,
		}},
	}
	if err := emitCheckReport(rep, "json", &out, io.Discard); err != nil {
		t.Fatalf("emitCheckReport(json): %v", err)
	}
	if strings.Contains(out.String(), `\u003c`) || !strings.Contains(out.String(), `"expected <foo> & <bar>"`) {
		t.Fatalf("emitCheckReport HTML-escaped JSON output: %s", out.String())
	}
	writeBoom := errors.New("broken pipe")
	if err := emitCheckReport(rep, "json", errWriter{err: writeBoom}, io.Discard); !errors.Is(err, writeBoom) {
		t.Fatalf("emitCheckReport(failing writer) = %v, want %v", err, writeBoom)
	}

	// 2. `pb breaking --help` documents `<module>@<version>` on `--against`; `pb check --help` omits emdashes.
	tmp := t.TempDir()
	envMap := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(tmp, "cfg"),
		"XDG_CACHE_HOME":  filepath.Join(tmp, "cache"),
		"HOME":            filepath.Join(tmp, "home"),
	}
	rBrk := execCLI(t, tmp, envMap, "", nil, nil, "breaking", "--help")
	if rBrk.code != 0 || !strings.Contains(rBrk.stdout, "<module>@<version>") {
		t.Fatalf("pb breaking --help missing <module>@<version>: %+v", rBrk)
	}
	rChk := execCLI(t, tmp, envMap, "", nil, nil, "check", "--help")
	if rChk.code != 0 || strings.Contains(rChk.stdout, "—") {
		t.Fatalf("pb check --help still contains emdash: %+v", rChk)
	}
}

func TestGeneratePluginOverrideAndPluginBaseCLI(t *testing.T) {
	baseTmp := t.TempDir()
	envMap := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(baseTmp, "cfg"),
		"XDG_CACHE_HOME":  filepath.Join(baseTmp, "cache"),
		"HOME":            filepath.Join(baseTmp, "home"),
		"PATH":            os.Getenv("PATH"),
	}

	// 1. `--plugin-override <ref>=<bare-binary>` preserves bare binary name for PATH lookup
	//    (does NOT prepend workDir), trims whitespace, and rejects duplicate `<ref>`.
	if runtime.GOOS != "windows" {
		pathBinDir := filepath.Join(baseTmp, "pathbin")
		if err := os.MkdirAll(pathBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Build a tiny real Go protoc plugin binary in `pathBinDir` (outside `projDir`) so sandboxed
		// execution works hermetically without needing `/bin/sh`!
		srcDir := filepath.Join(baseTmp, "plugsrc")
		pbtest.WriteFilesIn(t, srcDir, map[string]string{
			"go.mod": "module example.com/testplug\n\ngo 1.24\n",
			"main.go": `package main

import (
	"io"
	"os"
)

func main() {
	_, _ = io.ReadAll(os.Stdin)
	// Minimal CodeGeneratorResponse: file { name: "ok.txt" content: "from-path\n" }
	name := "ok.txt"
	content := "from-path\n"
	var fileMsg []byte
	fileMsg = append(fileMsg, 0x0a, byte(len(name)))
	fileMsg = append(fileMsg, name...)
	fileMsg = append(fileMsg, 0x7a, byte(len(content)))
	fileMsg = append(fileMsg, content...)
	var resp []byte
	resp = append(resp, 0x7a, byte(len(fileMsg)))
	resp = append(resp, fileMsg...)
	_, _ = os.Stdout.Write(resp)
}
`,
		})
		bareName := "protoc-gen-bare-override-test"
		builtBin := filepath.Join(pathBinDir, bareName)
		buildCmd := exec.Command("go", "build", "-o", builtBin, ".")
		buildCmd.Dir = srcDir
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("go build mock plugin: %v\n%s", err, out)
		}

		projDir := filepath.Join(baseTmp, "proj")
		pbtest.WriteFilesIn(t, projDir, map[string]string{
			"pb.yaml": `module: github.com/acme/ovtest
generate:
  plugins:
    - ref: ghcr.io/acme/demo:v1.0.0
      out: gen
`,
			"a.proto": "syntax = \"proto3\";\npackage acme.v1;\nmessage M {}\n",
		})
		pathEnv := maps.Clone(envMap)
		pathEnv["PATH"] = pathBinDir + string(os.PathListSeparator) + envMap["PATH"]

		// Bare binary with surrounding whitespace around ref and target resolves via PATH!
		rBare := execCLI(t, projDir, pathEnv, "", nil, nil,
			"generate", "--plugin-override", " ghcr.io/acme/demo:v1.0.0 = "+bareName+" ",
		)
		if rBare.code != 0 {
			t.Fatalf("pb generate --plugin-override (bare PATH binary): %+v", rBare)
		}
		if got, err := os.ReadFile(filepath.Join(projDir, "gen/ok.txt")); err != nil || string(got) != "from-path\n" {
			t.Fatalf("generated gen/ok.txt = (%q, %v), want from-path", got, err)
		}

		// Duplicate `--plugin-override` for the same ref fails closed!
		rDup := execCLI(t, projDir, pathEnv, "", nil, nil,
			"generate",
			"--plugin-override", "ghcr.io/acme/demo:v1.0.0="+bareName,
			"--plugin-override", " ghcr.io/acme/demo:v1.0.0 ="+bareName,
		)
		if rDup.code == 0 || !strings.Contains(rDup.stderr, "duplicate --plugin-override") {
			t.Fatalf("duplicate --plugin-override = %+v, want duplicate error", rDup)
		}
	}

	// 2. `pb plugin build`/`push` unprefixed default `--base`, per-platform override, duplicate default rejection,
	//    `--from` + `--base` rejection, and updated `--help` documentation.
	reg := pbtest.NewOCIRegistry(t)
	rt := reg.DirectTransport()
	baseA := filepath.Join(baseTmp, "base_amd64")
	baseB := filepath.Join(baseTmp, "base_arm64")
	plugA := filepath.Join(baseTmp, "plug_amd64")
	plugB := filepath.Join(baseTmp, "plug_arm64")
	pbtest.WriteFilesIn(t, baseA, map[string]string{"bin/base": "base-amd64\n"})
	pbtest.WriteFilesIn(t, baseB, map[string]string{"bin/base": "base-arm64\n"})
	pbtest.WriteFilesIn(t, plugA, map[string]string{"protoc-gen-acme": "plug-amd64\n"})
	pbtest.WriteFilesIn(t, plugB, map[string]string{"protoc-gen-acme": "plug-arm64\n"})

	baseTagRef := reg.Host() + "/base/cc:v1"
	rPushBase := execCLI(t, baseTmp, envMap, "", nil, rt,
		"plugin", "push", baseTagRef,
		"--entrypoint", "/bin/base",
		"--platform", "linux/amd64="+baseA,
		"--platform", "linux/arm64="+baseB,
	)
	if rPushBase.code != 0 {
		t.Fatalf("pb plugin push base: %+v", rPushBase)
	}
	_, baseDigest, ok := strings.Cut(strings.TrimSpace(rPushBase.stdout), "@")
	if !ok || !strings.HasPrefix(baseDigest, "sha256:") {
		t.Fatalf("unexpected push base output: %q", rPushBase.stdout)
	}
	baseDigestRef := reg.Host() + "/base/cc@" + baseDigest

	outDefault := filepath.Join(baseTmp, "layout-default")
	rDef := execCLI(t, baseTmp, envMap, "", nil, rt,
		"plugin", "build", "--out", outDefault,
		"--entrypoint", "/protoc-gen-acme",
		"--platform", "linux/amd64="+plugA,
		"--platform", "linux/arm64="+plugB,
		"--base", baseDigestRef,
	)
	if rDef.code != 0 {
		t.Fatalf("pb plugin build (unprefixed --base): %+v", rDef)
	}
	outExplicit := filepath.Join(baseTmp, "layout-explicit")
	rExp := execCLI(t, baseTmp, envMap, "", nil, rt,
		"plugin", "build", "--out", outExplicit,
		"--entrypoint", "/protoc-gen-acme",
		"--platform", "linux/amd64="+plugA,
		"--platform", "linux/arm64="+plugB,
		"--base", "linux/amd64="+baseDigestRef,
		"--base", "linux/arm64="+baseDigestRef,
	)
	if rExp.code != 0 {
		t.Fatalf("pb plugin build (explicit --base): %+v", rExp)
	}
	if strings.TrimSpace(rDef.stdout) != strings.TrimSpace(rExp.stdout) {
		t.Fatalf("unprefixed --base digest %q != explicit --base digest %q", strings.TrimSpace(rDef.stdout), strings.TrimSpace(rExp.stdout))
	}

	// Duplicate default `--base` fails closed!
	rDupBase := execCLI(t, baseTmp, envMap, "", nil, rt,
		"plugin", "build", "--out", filepath.Join(baseTmp, "layout-dup"),
		"--entrypoint", "/protoc-gen-acme",
		"--platform", "linux/amd64="+plugA,
		"--base", baseDigestRef,
		"--base", baseDigestRef,
	)
	if rDupBase.code == 0 || !strings.Contains(rDupBase.stderr, "duplicate default --base") {
		t.Fatalf("duplicate default --base = %+v, want duplicate error", rDupBase)
	}

	// Malformed `--base` without `=` or `@` fails closed!
	rBadBase := execCLI(t, baseTmp, envMap, "", nil, rt,
		"plugin", "build", "--out", filepath.Join(baseTmp, "layout-bad"),
		"--entrypoint", "/protoc-gen-acme",
		"--platform", "linux/amd64="+plugA,
		"--base", "linux/amd64",
	)
	if rBadBase.code == 0 || !strings.Contains(rBadBase.stderr, "[<os>/<arch>=]<repo>@sha256:<hex>") {
		t.Fatalf("malformed --base = %+v, want format error", rBadBase)
	}

	// `pb plugin push --from` + unprefixed `--base` fails closed!
	rFromBase := execCLI(t, baseTmp, envMap, "", nil, rt,
		"plugin", "push", reg.Host()+"/acme/bad:v1",
		"--from", outDefault,
		"--base", baseDigestRef,
	)
	if rFromBase.code == 0 || !strings.Contains(rFromBase.stderr, "--from cannot be combined") {
		t.Fatalf("push --from + default --base = %+v, want --from conflict", rFromBase)
	}

	// `--help` on `plugin build` and `plugin push` documents automatic 0755 `entrypoint[0]` and unprefixed `--base`.
	for _, sub := range []string{"build", "push"} {
		rh := execCLI(t, baseTmp, envMap, "", nil, nil, "plugin", sub, "--help")
		if rh.code != 0 || !strings.Contains(rh.stdout, "entrypoint[0]") || !strings.Contains(rh.stdout, "[<os>/<arch>=]<repo>@sha256:<hex>") {
			t.Fatalf("pb plugin %s --help missing updated docs: %+v", sub, rh)
		}
	}
}
