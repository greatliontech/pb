# Compiling Descriptors, Formatting, Exporting Trees & Transcoding Payloads

Beyond linting and code generation, `pb` includes built-in tools for building deterministic `FileDescriptorSet` images (`pb build`), canonical `.proto` and YAML formatting (`pb fmt`), inspecting and transcoding live binary/JSON/textproto payloads (`pb convert`), exporting self-contained `.proto` trees for legacy consumers (`pb export`), and operating with explicit `--config` overrides or manifest-free `-I` mode.

---

## 1. Deterministic `FileDescriptorSet` Images (`pb build`)

Compile any module, workspace, or `.proto` target into a deterministic, topologically ordered `google.protobuf.FileDescriptorSet` (`.binpb`), suitable for Envoy/gRPC reflection servers, API gateways, dynamic schema registries, or `--against` breaking baselines:

```sh
mkdir -p build

# Full closure with SourceCodeInfo comments (strip RETENTION_SOURCE options by default)
pb build -o build/orders.binpb

# Compact runtime image (omit SourceCodeInfo spans/comments)
pb build --exclude-source-info -o build/orders-runtime.binpb

# Owned files only (omit transitive dependency FileDescriptorProtos)
pb build --exclude-imports -o build/orders-owned.binpb

# Preserve RETENTION_SOURCE custom options for offline analysis tools
pb build --retain-options -o build/orders-full.binpb

# Stream raw FileDescriptorSet bytes to stdout (or compile-check without writing a file)
pb build -o - | sha256sum
pb build -o - > /dev/null
```

> [!NOTE]
> `pb build -o <path>` stages and atomically renames a regular file, so passing a non-regular device path like `-o /dev/null` is rejected. Use `pb build -o - > /dev/null` when you only want to verify compilation.

`pb build` produces byte-for-byte identical `.binpb` files across Linux, macOS, and Windows.

### Using `.binpb` Images as Inputs in `pb.yaml`

A consumer project can lint, check breaking changes, or generate code directly from a precompiled `.binpb` `FileDescriptorSet` via `descriptor_set`:

```yaml title="pb.yaml"
generate:
  inputs:
    - descriptor_set: vendor/upstream-api.binpb
      files:
        - acme/orders/v1/*.proto
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
```

---

## 2. Canonical Formatting (`pb fmt`)

`pb fmt` enforces one zero-configuration, idempotent canonical layout across `.proto` (`proto2`, `proto3`, and Editions `2023`–`2026`) and `pb` YAML files (`pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and explicit `pb/config.yaml` paths). `pb.lock` is rejected because `pb dep` manages it, and all other `*.yaml`/`*.yml` files in your repo (such as CI workflows or Kubernetes manifests) are ignored during directory walks. `pb fmt` preserves all `//` and `/* ... */` comments (and `#` YAML comments), normalizes to UTF-8 / `\n` / 2-space indentation, sorts and deduplicates `import` blocks (regular imports before `import option`), converts `<...>` option aggregates to `{...}`, and removes stray empty `;` statements. Running bare `pb fmt` with no flags prints differing file paths and exits `0` (pass `--check` / `--exit-code` to exit `1`).

**Before `pb fmt`:**

```text
edition="2024";;
package  acme.orders.v1 ;
import option "google/protobuf/go_features.proto";
import "google/protobuf/timestamp.proto";
import "google/protobuf/any.proto";
message Order {
  // Primary identifier
  string order_id=1 [deprecated = true, (acme.v1.meta) = <tier: "gold", active: true>];
  map<string,int64>  tags = 2;
}
```

**After `pb fmt -w`:**

```protobuf title="proto/acme/orders/v1/order.proto"
edition = "2024";

package acme.orders.v1;

import "google/protobuf/any.proto";
import "google/protobuf/timestamp.proto";
import option "google/protobuf/go_features.proto";

message Order {
  // Primary identifier
  string order_id = 1 [
    deprecated = true,
    (acme.v1.meta) = {
      tier: "gold"
      active: true
    }
  ];
  map<string, int64> tags = 2;
}
```

```sh
pb fmt -w                                     # rewrite unformatted files atomically in place
pb fmt --check -d                             # exit 1 with unified diff if any file differs
pb fmt --stdin-name order.proto - < in.proto  # format stdin as .proto to stdout
pb fmt --stdin-name pb.yaml - < pb.yaml       # format stdin as pb.yaml to stdout
```

---

## 3. Transcoding & Debugging Payloads (`pb convert`)

`pb convert` decodes and re-encodes arbitrary Protobuf messages across **`bin`** (binary wire format), **`json`** (canonical ProtoJSON), and **`textproto`** (Protobuf text format), resolving `google.protobuf.Any` type URLs and custom extensions automatically from your compiled workspace or a `--descriptor-set`:

### Inspecting Binary Wire Payloads as Pretty JSON or Textproto

```sh
# Decode a captured binary payload from stdin into JSON
pb convert --type acme.orders.v1.Order --from bin --to json < captured.bin

# Decode binary wire bytes into human-readable textproto, tolerating unknown fields from newer producers
pb convert --type acme.orders.v1.Order --from bin --to textproto --allow-unknown --input captured.bin
```

### Crafting Binary Test Fixtures from JSON or Textproto

```sh
# Encode JSON into binary Protobuf wire bytes for HTTP/gRPC/Kafka testing
printf '{"orderId":"ord_42","totalCents":"9900"}' \
  | pb convert --type acme.orders.v1.Order --from json --to bin -o request.bin

# Round-trip against a precompiled .binpb image without needing .proto sources on disk
pb convert --descriptor-set build/orders.binpb \
  --type acme.orders.v1.Order \
  --from bin --to json \
  --input request.bin
```

---

## 4. Exporting Self-Contained `.proto` Trees (`pb export`)

When integrating with an external system that still expects a flat directory of `.proto` files (for example a legacy CMake build or third-party vendor drop), `pb export` compiles and validates the closure first, then materializes regular `0644` `.proto` files atomically at `<dir>/<import-path>` (outside the owned module/workspace directory):

```sh
# Export the transitive .proto import closure of the current module/workspace
pb export ../proto-bundle

# Export every non-WKT .proto file across all modules in the MVS build list,
# excluding googleapis when the downstream consumer supplies its own copy:
pb export --all --exclude github.com/googleapis/googleapis ../proto-bundle-all
```

`pb export` refuses to write inside an owned module/workspace directory or into a non-empty destination directory, and never emits symlinks, executables, `pb.yaml`, or `*.rules.yaml` files. Standard `google/protobuf/*.proto` Well-Known Types are omitted so downstream compilers always use their own bundled WKTs cleanly.

---

## 5. Explicit `--config` Overrides & Manifest-Free Mode (`-I`)

### Alternate Manifest (`--config <path>`)

All world-loading schema commands accept `--config <path>` to evaluate an explicit manifest outside normal upward directory discovery (for example a temporary CI lint config or alternate codegen manifest). Passing `--config` reads `pb.lock` beside the `--config` file (in its directory) and **disables automatic `pb.lock` writes**, leaving lockfiles untouched:

```sh
pb lint --config ci/strict-pb.yaml
pb breaking --config ci/strict-pb.yaml --against main
pb generate --config ci/sdk-pb.yaml --locked
```

### Ad-Hoc Manifest-Free Mode (`-I` / `--include`)

Schema inspection and build commands (`build`, `export`, `convert`, `ls-files`, `test` over local `*.rules.yaml`, `lsp`, and `fmt`) work directly on raw `.proto` directories with zero `pb.yaml` or `pb.lock` required (via `-I` / `--include` or target paths). `pb lint` and `pb breaking` also accept `-I` but require `--config <path>` to load rulesets, and `pb generate` always requires `pb.yaml` or `--config <path>` (combinable with `-I`). When multiple `-I` roots are passed, **duplicate import paths fail closed** (non-ambiguous roots only, while standard `google/protobuf/*.proto` WKTs always resolve from `pb`'s embedded bundle):

```sh
# List and compile .proto files across explicit -I include roots
pb ls-files -I ./proto -I ./third_party/googleapis
pb build -I ./proto -I ./third_party/googleapis -o api.binpb ./proto/acme/v1/service.proto

# Transcode a payload directly against raw -I directories
pb convert -I ./proto --type acme.v1.Ping --from json --to bin <<< '{}' | xxd
```
