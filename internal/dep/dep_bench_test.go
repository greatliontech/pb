package dep_test

import (
	"context"
	"runtime"
	"testing"

	"github.com/greatliontech/pb/internal/dep"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/schema"
)

func setupDepBenchSandbox(b *testing.B) (*pbtest.Sandbox, dep.Options, schema.WorldOptions) {
	b.Helper()
	ctx := context.Background()
	sb := pbtest.NewSandbox(b)
	proxy := pbtest.NewProxyServer(b,
		pbtest.ModuleSpec{
			Path:    "example.com/ext/base",
			Version: "v1.0.0",
			Files: map[string]string{
				"ext/base/v1/id.proto": "edition = \"2024\";\npackage ext.base.v1;\nexport message ID { string val = 1; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/ext/money",
			Version: "v1.2.0",
			Deps: map[string]string{
				"example.com/ext/base": "v1.0.0",
			},
			Files: map[string]string{
				"ext/money/v1/money.proto": "edition = \"2024\";\npackage ext.money.v1;\nimport \"ext/base/v1/id.proto\";\nexport message Money { ext.base.v1.ID id = 1; int64 units = 2; }\n",
			},
		},
		pbtest.ModuleSpec{
			Path:    "example.com/rules/std",
			Version: "v1.0.0",
			Files: map[string]string{
				"std.rules.yaml": "celEnv: 1\nrules: []\n",
			},
		},
	)
	clientOpts := pbtest.NewProxyChain(b, true, proxy)

	sb.WriteFiles(b, map[string]string{
		"pb.work": "use:\n  - common\n  - app\n",
		"common/pb.yaml": `module: example.com/acme/common
deps:
  example.com/ext/base: v1.0.0
`,
		"common/acme/common/v1/common.proto": "edition = \"2024\";\npackage acme.common.v1;\nimport \"ext/base/v1/id.proto\";\nexport message Header { ext.base.v1.ID id = 1; }\n",
		"app/pb.yaml": `module: example.com/acme/app
trust:
  posture: allow-unsigned
deps:
  example.com/acme/common: v0.1.0
  example.com/ext/money: v1.2.0
lint:
  rulesets:
    - alias: std
      path: example.com/rules/std
      version: v1.0.0
`,
		"app/acme/app/v1/app.proto": "edition = \"2024\";\npackage acme.app.v1;\nimport \"acme/common/v1/common.proto\";\nimport \"ext/money/v1/money.proto\";\nexport message Order { acme.common.v1.Header hdr = 1; ext.money.v1.Money price = 2; }\n",
	})

	if _, err := dep.TidyProject(ctx, dep.TidyOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Getenv:        sb.Getenv,
	}); err != nil {
		b.Fatal(err)
	}

	dOpts := dep.Options{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		Getenv:        sb.Getenv,
	}
	wOpts := schema.WorldOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		ClientOptions: clientOpts,
		OfflineOnly:   true,
		Getenv:        sb.Getenv,
	}
	return sb, dOpts, wOpts
}

func BenchmarkTidyProjectCached(b *testing.B) {
	ctx := context.Background()
	sb, dOpts, _ := setupDepBenchSandbox(b)
	tOpts := dep.TidyOptions{
		WorkingDir:    sb.WorkDir,
		Cache:         sb.Cache,
		ClientOptions: dOpts.ClientOptions,
		Getenv:        sb.Getenv,
	}

	b.ReportAllocs()
	for b.Loop() {
		res, err := dep.TidyProject(ctx, tOpts)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(res)
	}
}

func BenchmarkDepGraphAndWhy(b *testing.B) {
	ctx := context.Background()
	_, _, wOpts := setupDepBenchSandbox(b)

	b.ReportAllocs()
	for b.Loop() {
		edges, err := dep.Graph(ctx, wOpts)
		if err != nil {
			b.Fatal(err)
		}
		chain, err := dep.Why(ctx, wOpts, "example.com/ext/base")
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(edges)
		runtime.KeepAlive(chain)
	}
}
