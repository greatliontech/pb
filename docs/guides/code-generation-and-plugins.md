# Code Generation, Language Stacks & OCI Plugins

`pb` executes a single deterministic generation pipeline for both schema-owning modules and `.proto`-less consumer services:

```text
inputs -> linked FileDescriptorSet -> generate.overrides -> CodeGeneratorRequest -> sandboxed plugin -> insertion points & atomic output commit
```

---

## 1. Schema-Owning vs. `.proto`-less Consumer Manifests (`inputs`)

### Schema-Owning Module

When `module` is set at the top of `pb.yaml`, `generate.inputs` defaults automatically to the module's owned `.proto` files:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
```

### `.proto`-less Consumer Project (Backend Service or Frontend App)

A service or SDK repository that owns zero `.proto` files omits `module:` and selects upstream modules (or specific subsets via `files` globs) in `generate.inputs`:

```yaml title="pb.yaml"
deps:
  github.com/acme/orders: v1.4.0
  github.com/acme/users: v2.1.0
generate:
  inputs:
    - module: github.com/acme/orders
      files:
        - acme/orders/v1/*.proto
    - module: github.com/acme/users
      files:
        - acme/users/v2/profile.proto
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.16.0
      out: src/gen
      opt:
        - target=ts
        - import_extension=none
```

---

## 2. Idiomatic Language Recipes (`pb-plugins`)

[`greatliontech/pb-plugins`](https://github.com/greatliontech/pb-plugins) publishes **73 keyless-signed multi-platform OCI plugins** under `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<tag>`, mirroring upstream BSR plugin names 1-to-1.

### Go (Protobuf + Connect RPC or gRPC)

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/grpc/go:v1.6.2
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**/*.proto"
      option: go_package
      cel: "dir(file) != \"\" ? optional.of(\"github.com/acme/orders/gen/go/\" + dir(file)) : optional.none()"
```

### TypeScript / Web (Protobuf-ES v2 + Connect-Query)

Note that in Protobuf-ES v2 (`@bufbuild/protoc-gen-es:v2+`), `bufbuild/es` generates both message types and `@connectrpc/connect` v2 service descriptors directly:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.16.0
      out: web/src/gen
      opt:
        - target=ts
        - import_extension=none
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/query-es:v2.3.1
      out: web/src/gen
      opt:
        - target=ts
        - import_extension=none
```

### Python (Protobuf + `.pyi` Type Stubs + Connect Python)

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/python:v36.2
      out: gen/python
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/pyi:v36.2
      out: gen/python
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/py:v0.12.1
      out: gen/python
```

### Rust (`buffa` + `connectrpc/rust`)

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/anthropics/buffa:v0.9.2
      out: gen/rust/src
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/rust:v0.9.0
      out: gen/rust/src
      opt: extern_path=.=crate::proto
```

### Java & Kotlin (Protobuf + gRPC + Connect Kotlin)

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/java:v36.2
      out: gen/jvm
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/kotlin:v36.2
      out: gen/jvm
    - ref: ghcr.io/greatliontech/pb-plugins/grpc/java:v1.84.0
      out: gen/jvm
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/kotlin:v0.9.0
      out: gen/jvm
  overrides:
    - files:
        - "**/*.proto"
      option: java_multiple_files
      value: "true"
    - files:
        - "**/*.proto"
      option: java_package
      cel: "file.package != \"\" ? optional.of(\"com.\" + file.package) : optional.none()"
```

### Popular `pb-plugins` Quick Reference

All images live under `ghcr.io/greatliontech/pb-plugins/<plugin>:<version>` (see [`pb-plugins`](https://github.com/greatliontech/pb-plugins) for the full 73-plugin catalog):

| Ecosystem | Representative Plugins (`<owner>/<plugin>:<latest>`) |
| :--- | :--- |
| **Go** | `protocolbuffers/go:v1.36.12`, `connectrpc/go:v1.21.0`, `grpc/go:v1.6.2`, `grpc-ecosystem/gateway:v2.31.0`, `community/planetscale-vtprotobuf:v0.6.0`, `pluginrpc/go:v0.5.0` |
| **TypeScript / JS** | `bufbuild/es:v2.16.0`, `connectrpc/es:v1.7.0`, `connectrpc/query-es:v2.3.1`, `community/stephenh-ts-proto:v2.12.4`, `community/timostamm-protobuf-ts:v2.11.1`, `grpc/web:v2.1.1`, `grpc/node:v1.13.1`, `protocolbuffers/js:v4.0.3` |
| **Python** | `protocolbuffers/python:v36.2`, `protocolbuffers/pyi:v36.2`, `connectrpc/py:v0.12.1`, `grpc/python:v1.84.0` |
| **Rust** | `anthropics/buffa:v0.9.2`, `connectrpc/rust:v0.9.0` |
| **JVM (Java / Kotlin / Scala)** | `protocolbuffers/java:v36.2`, `protocolbuffers/kotlin:v36.2`, `grpc/java:v1.84.0`, `grpc/kotlin:v1.5.0`, `connectrpc/kotlin:v0.9.0`, `community/scalapb-scala:v0.11.20`, `community/scalapb-zio-grpc:v0.6.3` |
| **Swift / Dart / C++ / C# / Ruby / PHP** | `apple/swift:v1.38.1`, `connectrpc/swift:v1.2.3`, `grpc/swift-protobuf:v2.4.1`, `protocolbuffers/dart:v25.1.0`, `connectrpc/dart:v2.0.0`, `protocolbuffers/cpp:v36.2`, `grpc/cpp:v1.84.0`, `protocolbuffers/csharp:v36.2`, `grpc/csharp:v1.84.0`, `protocolbuffers/ruby:v36.2`, `protocolbuffers/php:v36.2` |
| **OpenAPI / JSON Schema / Docs** | `grpc-ecosystem/openapiv2:v2.31.0`, `grpc-ecosystem/openapiv3:v2.31.0`, `community/sudorandom-connect-openapi:v0.28.0`, `community/google-gnostic-openapi:v0.7.1`, `bufbuild/protoschema-jsonschema:v0.6.0`, `community/chrusty-jsonschema:v1.4.1`, `community/pseudomuto-doc:v1.5.1` |

---

## 3. Declarative & CEL File-Option Overrides (`overrides`)

`generate.overrides` rewrites `google.protobuf.FileOptions` in memory before building `CodeGeneratorRequest`s — replacing opaque "managed mode" heuristics with explicit `value`, `cel`, and `preserve: true` rules:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
deps:
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
  overrides:
    # 1. Derive go_package for all non-googleapis files from directory path
    - files:
        - "**/*.proto"
      except:
        - github.com/googleapis/googleapis
      option: go_package
      cel: "dir(file) != \"\" ? optional.of(\"github.com/acme/orders/gen/go/\" + dir(file)) : optional.none()"
    # 2. Force Java multiple files across v1 and v2 APIs
    - files:
        - acme/orders/v1/*.proto
        - acme/orders/v2/*.proto
      option: java_multiple_files
      value: "true"
    # 3. Preserve the .proto-authored go_package on a hand-pinned legacy file
    - files:
        - acme/orders/v1/legacy_wire.proto
      option: go_package
      preserve: true
```

Overrides apply in declaration order (later rules win), skip Well-Known Types automatically, and support standard `FileOptions` fields, dotted singular message subfields (`features.field_presence`), and custom `FileOptions` extensions (`(acme.v1.file_tier)`).

---

## 4. Named Generation Jobs (`generate.jobs`)

Split distinct output targets (for example internal Go stubs vs. a public TypeScript SDK or OpenAPI spec) into named jobs under `generate.jobs.<name>`:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: internal/gen/go
      opt: paths=source_relative
  jobs:
    web-sdk:
      inputs:
        - module: github.com/acme/orders
          files:
            - acme/orders/v1/*.proto
      clean: true
      plugins:
        - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.16.0
          out: web/src/gen
          opt: target=ts
```

```sh
pb generate                              # runs top-level generate.plugins
pb generate --job web-sdk                # runs generate.jobs.web-sdk
pb generate --job go-sdk --job web-sdk   # runs named jobs in flag order
pb generate --all-jobs                   # runs default generate (if any) + all generate.jobs.*
```

---

## 5. Execution Runners, Sandboxing & Local Development

### Runner Modes (`--runner` / `PBRUNNER`)

- **`auto` (default)**: Executes native `<os>/<arch>` OCI plugin layers directly inside `pb`'s OS sandbox (`Strong` Linux userns+seccomp, or `OS` tier via Linux Landlock + seccomp, macOS Seatbelt, or Windows AppContainer + Job Object), falling back to a hardened `docker` or `podman` container (`--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges`) only when an image publishes `linux/*` layers alone on macOS/Windows or requires a full `/` rootfs where Linux user namespaces are restricted.
- **`native`**: Require native OS sandboxing (never invoke Docker/Podman).
- **`docker` / `podman`**: Force container execution.

Raise `trust.min_tier: Strong` in `pb.yaml` when policy requires full Linux user-namespace + seccomp isolation.

### Developing a Custom Plugin Locally

Use `--plugin-override` during plugin development to swap in a freshly built binary or local OCI layout directory without editing `pb.yaml` or mutating `pb.lock`:

```sh
go build -o ./bin/protoc-gen-acme ./cmd/protoc-gen-acme
pb generate --plugin-override ghcr.io/acme/protoc-gen-acme:v1.0.0=./bin/protoc-gen-acme
```

For purely local host plugins (`local: protoc-gen-custom`), opt in explicitly via `trust.allow_local: true` in `pb.yaml` (local plugins still run inside `pb`'s sandbox with network denied).

---

## 6. Building & Publishing Reproducible Multi-Platform OCI Plugins (`pb plugin`)

Package cross-compiled plugin binaries into a bit-for-bit reproducible multi-platform OCI image index and publish directly to your registry — with **zero Dockerfile and zero container daemon**:

```sh
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/linux_amd64/protoc-gen-acme   ./cmd/protoc-gen-acme
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/linux_arm64/protoc-gen-acme   ./cmd/protoc-gen-acme
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/darwin_arm64/protoc-gen-acme  ./cmd/protoc-gen-acme
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/windows_amd64/protoc-gen-acme ./cmd/protoc-gen-acme

# Build local OCI Image Layout first (prints deterministic sha256:<hex> index digest)
pb plugin build --out dist/oci \
  --entrypoint /protoc-gen-acme \
  --executable protoc-gen-acme \
  --platform linux/amd64=dist/linux_amd64 \
  --platform linux/arm64=dist/linux_arm64 \
  --platform darwin/arm64=dist/darwin_arm64 \
  --platform windows/amd64=dist/windows_amd64

# Push to registry (refuses to overwrite a tag pointing to a different digest unless --force is passed)
pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from dist/oci
```

For plugins that link shared libraries or ship an embedded runtime (Node, CPython, JVM, or glibc), layer your files atop digest-pinned per-platform base images via repeatable `--base <os>/<arch>=<repo>@sha256:<hex>`. To sign the published index for `require-provenance` consumers, see [Supply-Chain Provenance & Trust Policy](provenance-and-trust.md).
