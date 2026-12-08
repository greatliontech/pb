# Compiling Descriptors, Formatting, Exporting Trees & Transcoding Payloads

Beyond linting and code generation, `pb` includes built-in tools for building deterministic `FileDescriptorSet` images (`pb build`), canonical `.proto` and YAML formatting (`pb fmt`), inspecting and transcoding live binary/JSON/textproto payloads (`pb convert`), exporting self-contained `.proto` trees for legacy consumers (`pb export`), and operating with explicit `--config` overrides or manifest-free `-I` mode.

---

## 1. Deterministic `FileDescriptorSet` Images (`pb build`)

Compile any module, workspace, or `.proto` target into a deterministic, topologically ordered `google.protobuf.FileDescriptorSet` (`.binpb`) — suitable for Envoy/gRPC reflection servers, API gateways, dynamic schema registries, or `--against` breaking baselines:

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

`pb fmt` enforces a single zero-configuration, idempotent canonical layout across `.proto` (`proto2`, `proto3`, and Editions `2023`–`2026`) and `pb` YAML files (`pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and explicit `pb/config.yaml` paths; `pb.lock` is rejected because `pb dep` manages it):

- **File headers**: Strips leading UTF-8 BOMs and bare `;` empty statements; pins top-of-file detached preamble comment paragraphs above four single-blank-line-separated sections: `syntax`/`edition`, `package`, stably sorted contiguous `import` declarations (non-option imports before `import option`, ordered by path then `public` < plain < `weak`, deduplicating exact uncommented imports), and file-level `option` statements in source order.
- **Declarations & expressions**: `export`/`local` modifiers with one space before `message`/`enum`; `map<K, V> name = N;`; groups without trailing `;`; Edition `2023+` bare `reserved a, b;`; `rpc Name(In) returns (Out);` (preserving `;` vs `{}` on uncommented RPCs); inline `{}` and `[]` when empty and comment-free; raw numeric and single-token string spellings preserved (adjacent compound string literals broken one token per `+2`-indented line); single compact option inline and multi-option or commented `[...]` lists across indented lines without trailing commas; `<...>` aggregate option literals normalized to `{...}` with explicit `:` and no `,`/`;` separators.
- **Whitespace & comments**: UTF-8 with `\n` endings (single trailing `\n`, `""` for comment-free empty files), 2-space indentation, zero trailing spaces, at most one consecutive blank line, and complete `//` and `/* ... */` comment preservation.

```sh
pb fmt -w                                   # rewrite unformatted files atomically in place
pb fmt --check -d                           # exit 1 with unified diff if any file differs
pb fmt --stdin-name order.proto - < in.proto  # format stdin as .proto to stdout
pb fmt --stdin-name pb.yaml - < pb.yaml       # format stdin as pb.yaml to stdout
```

---

## 3. Transcoding & Debugging Payloads (`pb convert`)

`pb convert` decodes and re-encodes arbitrary Protobuf messages across **`bin`** (binary wire format), **`json`** (canonical ProtoJSON), and **`textproto`** (Protobuf text format) — resolving `google.protobuf.Any` type URLs and custom extensions automatically from your compiled workspace or a `--descriptor-set`:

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
pb check --config ci/strict-pb.yaml --against main
pb generate --config ci/sdk-pb.yaml --locked
```

### Ad-Hoc Manifest-Free Mode (`-I` / `--include`)

Every world-loading schema command (`build`, `lint`, `breaking`, `check`, `generate`, `export`, `convert`, and `ls-files`) works directly on raw `.proto` directories via `-I` / `--include` (and `pb fmt` formats raw `.proto` paths directly) with zero `pb.yaml` or `pb.lock` required. When multiple `-I` roots are passed, **duplicate import paths fail closed** (non-ambiguous roots only; standard `google/protobuf/*.proto` WKTs always resolve from `pb`'s embedded bundle):

```sh
# List and compile .proto files across explicit -I include roots
pb ls-files -I ./proto -I ./third_party/googleapis
pb build -I ./proto -I ./third_party/googleapis -o api.binpb ./proto/acme/v1/service.proto

# Transcode a payload directly against raw -I directories
pb convert -I ./proto --type acme.v1.Ping --from json --to bin <<< '{}' | xxd
```
