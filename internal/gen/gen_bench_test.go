package gen

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/schema"
)

func BenchmarkResolveInputsApplyOverridesAndBuildRequest(b *testing.B) {
	ctx := context.Background()
	sb := pbtest.NewSandbox(b)
	extPin := pbtest.StoreCachedModule(b, sb.Cache, pbtest.ModuleSpec{
		Path:    "example.com/ext/common",
		Version: "v1.0.0",
		Files: map[string]string{
			"ext/common/v1/common.proto": `edition = "2024";
package ext.common.v1;
export message Meta { string trace_id = 1; }
`,
		},
	})
	sb.WriteFiles(b, map[string]string{
		"pb.yaml": `module: example.com/acme/orders
deps:
  example.com/ext/common: v1.0.0
`,
		"acme/orders/v1/order.proto": `edition = "2024";
package acme.orders.v1;

import "ext/common/v1/common.proto";
import "google/protobuf/timestamp.proto";

export message Order {
  string id = 1;
  ext.common.v1.Meta meta = 2;
  google.protobuf.Timestamp created_at = 3;
}
`,
		"acme/orders/v1/service.proto": `edition = "2024";
package acme.orders.v1;

import "acme/orders/v1/order.proto";

service OrderService {
  rpc GetOrder(Order) returns (Order);
}
`,
	})
	pbtest.WriteLockFile(b, filepath.Join(sb.WorkDir, "pb.lock"), extPin)

	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:  sb.WorkDir,
		Cache:       sb.Cache,
		OfflineOnly: true,
		Getenv:      sb.Getenv,
	})
	if err != nil {
		b.Fatal(err)
	}
	manifest, _ := sb.ReadManifest(b, ".")
	overrides := []config.OverrideSpec{
		{
			Files:    []string{"**"},
			Option:   "go_package",
			CEL:      `"github.com/acme/orders/gen/" + file.package.replace(".", "/")`,
			HasValue: false,
		},
	}
	pluginSpec := config.PluginSpec{
		Ref:            "ghcr.io/acme/protoc-gen-go:v1.36.0",
		Out:            "gen/go",
		Opt:            []string{"paths=source_relative"},
		IncludeImports: false,
	}

	b.ReportAllocs()
	for b.Loop() {
		inputs, err := ResolveInputs(ctx, InputOptions{
			World:          world,
			BaseDir:        sb.WorkDir,
			Manifest:       manifest,
			OwnedRelDir:    ".",
			HasOwnedRelDir: true,
		})
		if err != nil {
			b.Fatal(err)
		}
		if err := ApplyOverrides(inputs, overrides); err != nil {
			b.Fatal(err)
		}
		req, files, err := buildCodeGeneratorRequestAndFiles(inputs, pluginSpec)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(req)
		runtime.KeepAlive(files)
	}
}
