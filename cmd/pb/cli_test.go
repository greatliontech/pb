package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/greatliontech/git-go"
	"github.com/greatliontech/lsp/jsonrpc2"
	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/ocifs"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
)

type cliResult struct {
	code   int
	stdout string
	stderr string
}

func execCLI(t *testing.T, workDir string, envMap map[string]string, stdin string, clientOpts *fetch.ClientOptions, ociRT http.RoundTripper, args ...string) cliResult {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	getenv := func(k string) string {
		if v, ok := envMap[k]; ok {
			return v
		}
		if k == "HOME" || k == "XDG_CACHE_HOME" || k == "XDG_CONFIG_HOME" {
			return os.Getenv(k)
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

type proxyModuleVer struct {
	ver      string
	modBytes []byte
	zipBytes []byte
	infoJSON []byte
}

func buildProxyModuleVer(t *testing.T, modPath, verStr string, files map[string]string) proxyModuleVer {
	t.Helper()
	ver, err := mod.ParseVersion(verStr)
	if err != nil {
		t.Fatalf("ParseVersion(%s): %v", verStr, err)
	}
	var arc []mod.ArchiveFile
	for p, body := range files {
		arc = append(arc, mod.ArchiveFile{
			Path: p,
			Kind: mod.KindFile,
			Data: []byte(body),
		})
	}
	var zb bytes.Buffer
	if _, err := mod.WriteZip(&zb, arc, "."); err != nil {
		t.Fatalf("WriteZip: %v", err)
	}
	mb := []byte("module: " + modPath + "\n")
	if rawM, ok := files["pb.yaml"]; ok {
		mb = []byte(rawM)
	}
	ib, err := fetch.FormatVersionInfoJSON(ver, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("FormatVersionInfoJSON: %v", err)
	}
	return proxyModuleVer{
		ver:      verStr,
		modBytes: mb,
		zipBytes: zb.Bytes(),
		infoJSON: ib,
	}
}

func startTestModuleProxy(t *testing.T, catalog map[string][]proxyModuleVer) (*httptest.Server, *fetch.ClientOptions) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if modEsc, rest, ok := strings.Cut(p, "/@v/"); ok {
			modPath, uErr := mod.UnescapePath(modEsc)
			if uErr != nil {
				http.NotFound(w, r)
				return
			}
			vers := catalog[modPath]
			if len(vers) == 0 {
				http.NotFound(w, r)
				return
			}
			if rest == "list" {
				for _, v := range vers {
					_, _ = fmt.Fprintln(w, v.ver)
				}
				return
			}
			for _, v := range vers {
				escV, _ := mod.EscapePath(v.ver)
				switch rest {
				case escV + ".info":
					_, _ = w.Write(v.infoJSON)
					return
				case escV + ".mod":
					_, _ = w.Write(v.modBytes)
					return
				case escV + ".zip":
					_, _ = w.Write(v.zipBytes)
					return
				case escV + ".prov":
					http.NotFound(w, r)
					return
				}
			}
			http.NotFound(w, r)
			return
		}
		if modEsc, ok := strings.CutSuffix(p, "/@latest"); ok {
			modPath, uErr := mod.UnescapePath(modEsc)
			if uErr != nil {
				http.NotFound(w, r)
				return
			}
			vers := catalog[modPath]
			if len(vers) == 0 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(vers[len(vers)-1].infoJSON)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	srcs, err := fetch.ParseProxyList(srv.URL)
	if err != nil {
		t.Fatalf("ParseProxyList: %v", err)
	}
	return srv, &fetch.ClientOptions{
		ProxySources: srcs,
		HTTPClient:   srv.Client(),
	}
}

// TestCommandSurfaceAndLifecycle verifies `REQ-cli-command-surface`:
//   - Complete subcommand surface
//   - `pb init [<module-path>]` (explicit, Git `origin` derivation, and existing-`pb.yaml` refusal)
//   - `pb version` and `pb completion {bash, zsh, fish, powershell}`
//   - `pb dep {get, update, tidy, download, verify, graph, why}` and `--locked`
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
	root := rootCmd()
	for _, wantCmd := range [][]string{
		{"init"}, {"migrate"}, {"build"}, {"generate"}, {"lint"},
		{"breaking"}, {"check"}, {"fmt"}, {"test"}, {"export"},
		{"convert"}, {"ls-files"},
		{"dep", "get"}, {"dep", "update"}, {"dep", "tidy"},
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
	if string(rawM) != "module: github.com/acme/explicit\n" {
		t.Fatalf("pb.yaml = %q, want canonical module header", string(rawM))
	}
	// Second `pb init` must fail closed!
	rDup := execCLI(t, explicitDir, baseEnv, "", nil, nil, "init", "github.com/acme/explicit")
	if rDup.code == 0 || !strings.Contains(rDup.stderr, "already exists") {
		t.Fatalf("expected duplicate pb init to fail, got %+v", rDup)
	}

	gitRepoDir := filepath.Join(baseTmp, "git_origin_repo")
	if _, err := git.Init(context.Background(), gitRepoDir, git.InitOptions{}); err != nil {
		t.Fatalf("git.Init: %v", err)
	}
	subModDir := filepath.Join(gitRepoDir, "apis", "payments")
	_ = os.MkdirAll(subModDir, 0o755)
	gitCfgPath := filepath.Join(gitRepoDir, ".git", "config")
	existingGitCfg, _ := os.ReadFile(gitCfgPath)
	_ = os.WriteFile(gitCfgPath, append(existingGitCfg, []byte("\n[remote \"origin\"]\n\turl = https://github.com/acme/mono.git\n")...), 0o644)
	rOrigin := execCLI(t, subModDir, baseEnv, "", nil, nil, "init")
	if rOrigin.code != 0 {
		t.Fatalf("pb init from Git origin failed: %+v", rOrigin)
	}
	derivedBytes, _ := os.ReadFile(filepath.Join(subModDir, "pb.yaml"))
	if string(derivedBytes) != "module: github.com/acme/mono/apis/payments\n" {
		t.Fatalf("derived pb.yaml = %q, want github.com/acme/mono/apis/payments", string(derivedBytes))
	}

	// 4. `pb dep {get, graph, why, update, download, verify, tidy}` + `--locked`.
	_, proxyOpts := startTestModuleProxy(t, map[string][]proxyModuleVer{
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
		"--executable", "/bin/protoc-gen-demo",
		"--platform", "linux/amd64="+rootfs,
	)
	if pBuild.code != 0 || !strings.HasPrefix(strings.TrimSpace(pBuild.stdout), "sha256:") {
		t.Fatalf("pb plugin build: %+v", pBuild)
	}

	regSrv := httptest.NewServer(registry.New())
	defer regSrv.Close()
	regHost := strings.TrimPrefix(regSrv.URL, "http://")
	pluginRef := regHost + "/acme/demo:v1.0.0"

	pPush := execCLI(t, baseTmp, baseEnv, "", nil, regSrv.Client().Transport,
		"plugin", "push", pluginRef, "--from", layoutOut,
	)
	if pPush.code != 0 || !strings.HasPrefix(strings.TrimSpace(pPush.stdout), pluginRef+"@sha256:") {
		t.Fatalf("pb plugin push: %+v", pPush)
	}

	// Pull and hold the image in `<cacheDir>/plugins/oci` via `ocifs.Hold`, then verify `pb clean --plugincache`
	// respects the active hold lease while `pb clean --modcache` cleans only modules!
	ociDir := filepath.Join(cacheDir, "plugins", "oci")
	ofs, err := ocifs.New(ocifs.WithWorkDir(ociDir), ocifs.WithTransport(regSrv.Client().Transport))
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
		t.Fatalf("expected plugins/oci preserved by --modcache: %v", stErr)
	}

	// `--plugincache` while `hold` is active MUST keep `plugins/oci` intact!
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
lint:
  rulesets:
    - alias: r
      path: ./rules
breaking:
  rulesets:
    - alias: r
      path: ./rules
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
	_ = os.WriteFile(cfgFile, fmt.Appendf(nil, "lint:\n  rulesets:\n    - alias: r\n      path: %s\n", filepath.ToSlash(rulesDir)), 0o644)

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

	catalog := map[string][]proxyModuleVer{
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
	_ = os.WriteFile(cfgFile, fmt.Appendf(nil, "proxy: %s\n", proxySrv.URL), 0o644)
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
lint:
  rulesets:
    - alias: u
      path: example.com/rules/unsigned
      version: v0.1.0
`), 0o644)
	resStrict := execCLI(t, filepath.Join(wsDir, "common"), envMap, "", clientOpts, nil, "lint", "--config", strictCfg)
	if resStrict.code == 0 {
		t.Fatal("expected pb lint --config with require-provenance to reject unsigned external ruleset")
	}
}
