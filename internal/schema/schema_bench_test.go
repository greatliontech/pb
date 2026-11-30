package schema_test

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/schema"
)

func setupSchemaBenchSandbox(b *testing.B) *pbtest.Sandbox {
	b.Helper()
	sb := pbtest.NewSandbox(b)
	extPin := pbtest.StoreCachedModule(b, sb.Cache, pbtest.ModuleSpec{
		Path:    "example.com/ext/common",
		Version: "v1.2.0",
		Files: map[string]string{
			"ext/common/v1/money.proto": `edition = "2024";
package ext.common.v1;

export message Money {
  string currency_code = 1;
  int64 units = 2;
  int32 nanos = 3;
}
`,
		},
	})
	sb.WriteFiles(b, map[string]string{
		"pb.work": "use:\n  - core\n  - orders\n",
		"core/pb.yaml": `module: example.com/acme/core
deps:
  example.com/ext/common: v1.2.0
`,
		"core/acme/core/v1/types.proto": `edition = "2024";
package acme.core.v1;

import "ext/common/v1/money.proto";
import "google/protobuf/timestamp.proto";

export message Account {
  string id = 1;
  ext.common.v1.Money balance = 2;
  google.protobuf.Timestamp updated_at = 3;
}
`,
		"orders/pb.yaml": `module: example.com/acme/orders
deps:
  example.com/acme/core: v0.1.0
  example.com/ext/common: v1.2.0
`,
		"orders/acme/orders/v1/service.proto": `edition = "2024";
package acme.orders.v1;

import "acme/core/v1/types.proto";
import "ext/common/v1/money.proto";

export message CreateOrderRequest {
  acme.core.v1.Account buyer = 1;
  ext.common.v1.Money total = 2;
  repeated string item_skus = 3;
}

export message CreateOrderResponse {
  string order_id = 1;
}

service OrderService {
  rpc CreateOrder(CreateOrderRequest) returns (CreateOrderResponse);
}
`,
	})
	pbtest.WriteLockFile(b, filepath.Join(sb.WorkDir, "pb.lock"), extPin)
	return sb
}

func BenchmarkLoadWorldAndCompileCold(b *testing.B) {
	ctx := context.Background()
	sb := setupSchemaBenchSandbox(b)
	opts := schema.WorldOptions{
		WorkingDir:  sb.WorkDir,
		Cache:       sb.Cache,
		OfflineOnly: true,
		Getenv:      sb.Getenv,
	}

	b.ReportAllocs()
	for b.Loop() {
		w, err := schema.LoadWorld(ctx, opts)
		if err != nil {
			b.Fatal(err)
		}
		res, err := w.Compile(ctx)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(res)
	}
}

func BenchmarkWorldCompileWarm(b *testing.B) {
	ctx := context.Background()
	sb := setupSchemaBenchSandbox(b)
	w, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:  sb.WorkDir,
		Cache:       sb.Cache,
		OfflineOnly: true,
		Getenv:      sb.Getenv,
	})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		res, err := w.Compile(ctx)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(res)
	}
}

func BenchmarkConvertJSONToTextproto(b *testing.B) {
	ctx := context.Background()
	sb := setupSchemaBenchSandbox(b)
	dsPath := filepath.Join(sb.BaseDir, "compiled.binpb")
	if _, err := schema.Build(ctx, schema.BuildOptions{
		World: schema.WorldOptions{
			WorkingDir:  sb.WorkDir,
			Cache:       sb.Cache,
			OfflineOnly: true,
			Getenv:      sb.Getenv,
		},
		Output: dsPath,
	}); err != nil {
		b.Fatal(err)
	}
	payload := `{"buyer":{"id":"acc_1","balance":{"currencyCode":"EUR","units":"42","nanos":500000000},"updatedAt":"2026-01-01T00:00:00Z"},"total":{"currencyCode":"EUR","units":"19","nanos":990000000},"itemSkus":["sku_1","sku_2","sku_3"]}`
	var in strings.Reader
	var out bytes.Buffer

	b.ReportAllocs()
	for b.Loop() {
		in.Reset(payload)
		out.Reset()
		err := schema.Convert(ctx, schema.ConvertOptions{
			World:         schema.WorldOptions{WorkingDir: sb.WorkDir, Getenv: sb.Getenv},
			DescriptorSet: dsPath,
			Type:          "acme.orders.v1.CreateOrderRequest",
			From:          "json",
			To:            "textproto",
			Stdin:         &in,
			Stdout:        &out,
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}
