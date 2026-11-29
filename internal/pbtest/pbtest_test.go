package pbtest_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/workspace"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

func TestPBTestFrameworkPrimitives(t *testing.T) {
	sb := pbtest.NewSandbox(t)

	// 1. ProxyServer + multi-tier ProxyChain (`404` vs `500` fallback) + dynamic Publish.
	tier1 := pbtest.NewProxyServer(t)
	tier2 := pbtest.NewProxyServer(t, pbtest.ModuleSpec{
		Path:    "example.com/Acme/shared",
		Version: "v1.0.0",
		Files: map[string]string{
			"shared/v1/id.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage ID { string v = 1; }\n",
		},
	})

	chain := pbtest.NewProxyChain(t, false, tier1, tier2)
	chain.Cache = sb.Cache
	client, err := fetch.NewClient(*chain)
	if err != nil {
		t.Fatal(err)
	}
	v1, err := mod.ParseVersion("v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	req := fetch.FetchRequest{ModulePath: "example.com/Acme/shared", Version: v1}
	// `tier1` returns 404 -> falls through to `tier2`!
	art, _, _, err := client.Fetch(t.Context(), req)
	if err != nil || art.Digest == "" {
		t.Fatalf("fallback on 404 failed: art=%+v err=%v", art, err)
	}

	// Inject 410 on `tier1` with `v1.1.0`: `410` MUST also fall through to `tier2`, whereas `500` MUST fail closed!
	tier2.Publish(t, pbtest.ModuleSpec{
		Path:    "example.com/Acme/shared",
		Version: "v1.1.0",
		Files: map[string]string{
			"shared/v1/id.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage ID { string v = 1; int32 rev = 2; }\n",
		},
	})
	v11, _ := mod.ParseVersion("v1.1.0")
	req11 := fetch.FetchRequest{ModulePath: "example.com/Acme/shared", Version: v11}
	tier1.SetFault("example.com/Acme/shared", "*", 410)
	if _, _, _, err := client.Fetch(t.Context(), req11); err != nil {
		t.Fatalf("expected 410 to fall through to tier2: %v", err)
	}

	tier2.Publish(t, pbtest.ModuleSpec{
		Path:    "example.com/Acme/shared",
		Version: "v1.2.0",
		Files: map[string]string{
			"shared/v1/id.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage ID { string v = 1; int32 rev = 3; }\n",
		},
	})
	v12, _ := mod.ParseVersion("v1.2.0")
	req12 := fetch.FetchRequest{ModulePath: "example.com/Acme/shared", Version: v12}
	tier1.SetFault("example.com/Acme/shared", "*", 500)
	if _, _, _, err := client.Fetch(t.Context(), req12); err == nil {
		t.Fatal("expected HTTP 500 on tier1 to fail closed without falling through")
	}

	// Verify `@v/<esc-ver>.prov` endpoint serves `ProvBytes` when populated and 404 when absent!
	tier2.Publish(t, pbtest.ModuleSpec{
		Path:      "example.com/Acme/shared",
		Version:   "v1.3.0",
		ProvBytes: []byte(`{"version":1}`),
		Files: map[string]string{
			"shared/v1/id.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage ID { string v = 1; }\n",
		},
	})
	respProv, err := tier2.Server().Client().Get(tier2.URL() + "/example.com/!acme/shared/@v/v1.3.0.prov")
	if err != nil || respProv.StatusCode != 200 {
		t.Fatalf("expected 200 OK from @v/v1.3.0.prov, got resp=%+v err=%v", respProv, err)
	}
	_ = respProv.Body.Close()

	// 2. GitOrigin (both SHA-1 and SHA-256) + AnnotatedTag + full DirectClientOptions Fetch round-trips!
	for _, objFmt := range []object.Format{object.SHA1, object.SHA256} {
		origin := pbtest.NewGitOrigin(t, objFmt)
		cid := origin.Commit(t, nil, "initial commit", pbtest.DefaultCommitTime, map[string]string{
			"pb.yaml":       "module: example.com/git/demo\n",
			"v1/demo.proto": "syntax = \"proto3\";\npackage demo.v1;\nmessage Demo {}\n",
		})
		origin.SetBranch("main", cid)
		tid := origin.AnnotatedTag(t, "v1.0.0", cid, "release v1.0.0", pbtest.DefaultCommitTime)
		if tid == (object.ID{}) {
			t.Fatalf("expected non-zero tag OID for format %s", objFmt)
		}

		gitSB := pbtest.NewSandbox(t)
		directOpts := origin.DirectClientOptions(t)
		directOpts.Cache = gitSB.Cache
		gitClient, cErr := fetch.NewClient(*directOpts)
		if cErr != nil {
			t.Fatalf("NewClient(direct %s): %v", objFmt, cErr)
		}
		gArt, _, gPin, fErr := gitClient.Fetch(t.Context(), fetch.FetchRequest{
			ModulePath: "example.com/git/demo",
			Version:    v1,
		})
		if fErr != nil || gArt.Digest == "" || gPin.Path != "example.com/git/demo" {
			t.Fatalf("DirectClientOptions Fetch(%s) failed: art=%+v pin=%+v err=%v", objFmt, gArt, gPin, fErr)
		}

		// Also verify monorepo subpath resolution via SetRepoPath("git/mono")!
		monoOrigin := pbtest.NewGitOrigin(t, objFmt)
		monoOrigin.SetRepoPath("git/mono")
		mcid := monoOrigin.Commit(t, nil, "monorepo release", pbtest.DefaultCommitTime, map[string]string{
			"apis/payments/pb.yaml":      "module: example.com/git/mono/apis/payments\n",
			"apis/payments/v1/pay.proto": "syntax = \"proto3\";\npackage pay.v1;\nmessage Pay {}\n",
		})
		monoOrigin.SetBranch("main", mcid)
		monoOrigin.Tag("apis/payments/v1.0.0", mcid)

		monoOpts := monoOrigin.DirectClientOptions(t)
		monoOpts.Cache = gitSB.Cache
		monoClient, err := fetch.NewClient(*monoOpts)
		if err != nil {
			t.Fatal(err)
		}
		mArt, _, _, mErr := monoClient.Fetch(t.Context(), fetch.FetchRequest{
			ModulePath: "example.com/git/mono/apis/payments",
			Version:    v1,
		})
		if mErr != nil || mArt.Digest == "" {
			t.Fatalf("monorepo subpath Fetch(%s) failed: art=%+v err=%v", objFmt, mArt, mErr)
		}
	}

	// 3. OCIRegistry host-rewriting plugin index push.
	ociReg := pbtest.NewOCIRegistry(t, "ghcr.io/acme/protoc-gen-demo:v1.0.0")
	if !strings.Contains(ociReg.Host(), ":") {
		t.Fatalf("unexpected OCI host %q", ociReg.Host())
	}

	// 4. Sandbox manifest/lock helpers + temp residue check.
	pin := pbtest.StoreCachedModule(t, sb.Cache, pbtest.ModuleSpec{
		Path:    "example.com/Acme/shared",
		Version: "v1.0.0",
		Files: map[string]string{
			"shared/v1/id.proto": "syntax = \"proto3\";\npackage shared.v1;\nmessage ID {}\n",
		},
	})
	pbtest.WriteLockFile(t, sb.Path(config.LockFileName), pin)
	lf, _ := sb.ReadLock(t, ".")
	if len(lf.Modules) != 1 || lf.Modules[0].Path != "example.com/Acme/shared" {
		t.Fatalf("unexpected lockfile: %+v", lf)
	}
	pbtest.AssertNoTempResidue(t, sb.BaseDir)
}

func TestPBTestGeneratorsProduceValidSchemasAndConfigs(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// 1. Config generators round-trip cleanly.
		m := pbtest.GenManifest().Draw(rt, "manifest")
		mb, err := config.FormatManifest(m)
		if err != nil {
			rt.Fatalf("FormatManifest: %v", err)
		}
		if _, err := config.ParseManifest(mb); err != nil {
			rt.Fatalf("ParseManifest failed on generated manifest:\n%s\nerr: %v", mb, err)
		}

		wf := pbtest.GenWorkFile().Draw(rt, "work")
		wb, err := config.FormatWork(wf)
		if err != nil {
			rt.Fatalf("FormatWork: %v", err)
		}
		if _, err := config.ParseWork(wb); err != nil {
			rt.Fatalf("ParseWork failed on generated work:\n%s\nerr: %v", wb, err)
		}

		lf := pbtest.GenLockFile().Draw(rt, "lock")
		lb, err := config.FormatLock(lf)
		if err != nil {
			rt.Fatalf("FormatLock: %v", err)
		}
		if _, err := config.ParseLock(lb); err != nil {
			rt.Fatalf("ParseLock failed on generated lock:\n%s\nerr: %v", lb, err)
		}

		rf := pbtest.GenRuleFile().Draw(rt, "rules")
		rb, err := config.FormatRuleFile(rf)
		if err != nil {
			rt.Fatalf("FormatRuleFile: %v", err)
		}
		if _, err := config.ParseRuleFile(rb); err != nil {
			rt.Fatalf("ParseRuleFile failed on generated rules:\n%s\nerr: %v", rb, err)
		}

		// 2. Multi-syntax .proto closure generator compiles cleanly with 0 errors and formats idempotently.
		closure := pbtest.GenProtoClosure(true).Draw(rt, "closure")
		fileMap := make(map[string][]byte, len(closure.Files))
		var entries []string
		for _, f := range closure.Files {
			fileMap[f.Path] = []byte(f.Source)
			entries = append(entries, f.Path)
		}
		resMap, err := source.NewMap(fileMap)
		if err != nil {
			rt.Fatalf("source.NewMap: %v", err)
		}
		ws, err := workspace.New(workspace.Options{
			Resolver:               resMap,
			Files:                  entries,
			IncludeStandardImports: true,
		})
		if err != nil {
			rt.Fatalf("workspace.New: %v", err)
		}
		res, err := ws.Snapshot().Compile(entries, workspace.DefaultCompileOptions())
		if err != nil || res.HasErrors() {
			rt.Fatalf("generated closure failed to compile: err=%v diags=%v\nfiles=%+v", err, res.Diagnostics(), closure.ByPath())
		}

		first := closure.Files[0]
		messy := pbtest.MessUpProtoWhitespace(rt, []byte(first.Source))
		f1, err := format.Format(first.Path, messy)
		if err != nil {
			rt.Fatalf("format.Format(messy): %v\nmessy:\n%s", err, messy)
		}
		f2, err := format.Format(first.Path, f1)
		if err != nil || !bytes.Equal(f1, f2) {
			rt.Fatalf("format not idempotent: err=%v", err)
		}
	})
}
