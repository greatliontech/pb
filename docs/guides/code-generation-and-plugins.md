# Code Generation, Overrides & OCI Plugins

`pb` runs a single deterministic generation pipeline for both schema-owning modules and `.proto`-less consumer projects:

```text
inputs -> linked FileDescriptorSet -> generate.overrides -> CodeGeneratorRequest -> sandboxed plugin -> insertion points & atomic output commit
```

---

## 1. Schema-Owning vs. Consumer Manifests (`inputs`)

### Schema-Owning Module

When `module` is set at the top of `pb.yaml`, `generate.inputs` defaults automatically to the module's owned `.proto` files:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.18.1
      out: gen/go
      opt: paths=source_relative
```

### `.proto`-less Consumer Project (Backend Service or Frontend App)

A service or SDK repository that owns zero `.proto` files omits `module:` and selects upstream modules (or subsets via `files` globs) in `generate.inputs`:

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
    - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.2.5
      out: src/gen
      opt:
        - target=ts
        - import_extension=none
```

---

## 2. Declarative & CEL File-Option Overrides (`overrides`)

`generate.overrides` rewrites `google.protobuf.FileOptions` in memory before building `CodeGeneratorRequest`s — replacing Buf "managed mode" with explicit, inspectable `value`, `cel`, and `preserve: true` rules:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
deps:
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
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
    # 3. Preserve the .proto-authored go_package on a hand-Pinned legacy file
    - files:
        - acme/orders/v1/legacy_wire.proto
      option: go_package
      preserve: true
```

Overrides apply in declaration order (later rules win), skip Well-Known Types automatically, and support standard `FileOptions` fields, dotted singular message subfields (`features.field_presence`), and custom `FileOptions` extensions (`(acme.v1.file_tier)`).

---

## 3. Named Generation Jobs (`generate.jobs`)

Split distinct output targets (for example server stubs vs. public TypeScript SDKs or OpenAPI specs) into named jobs under `generate.jobs.<name>`:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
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
        - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.2.5
          out: web/src/gen
          opt: target=ts
```

```sh
pb generate                 # runs top-level generate.plugins
pb generate --job web-sdk   # runs generate.jobs.web-sdk
```

---

## 4. Execution Runners, Sandboxing & Local Development

### Runner Modes (`--runner` / `PBRUNNER`)

- **`auto` (default)**: Executes native `<os>/<arch>` OCI plugin layers directly inside `github.com/greatliontech/sandbox` (`Strong` Linux userns+seccomp, or `OS` tier via Linux Landlock, macOS Seatbelt, or Windows AppContainer + Job Object), falling back to a hardened rootless container (`--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges`) only when an image publishes `linux/*` layers alone on macOS/Windows or requires a full `/` rootfs where user namespaces are disabled.
- **`native`**: Require native OS sandboxing (never invoke Docker/Podman).
- **`docker` / `podman`**: Force container execution.

Raise `trust.min_tier: Strong` in `pb.yaml` when policy requires full Linux user-namespace + seccomp isolation.

### Developing a Custom Plugin Locally

Use `--plugin-override` during plugin development to swap in a freshly built binary or local OCI layout directory without editing `pb.yaml` or touching `pb.lock`:

```sh
go build -o ./bin/protoc-gen-acme ./cmd/protoc-gen-acme
pb generate --plugin-override ghcr.io/acme/protoc-gen-acme:v1.0.0=./bin/protoc-gen-acme
```

Alternatively, for purely local host plugins (`local: protoc-gen-custom`), opt in explicitly via `trust.allow_local: true` in `pb.yaml` (local plugins still run inside `sandbox` with network denied).

---

## 5. Building & Publishing Reproducible Multi-Platform OCI Plugins (`pb plugin`)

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

For plugins that require shared libraries (such as Python, Node, or glibc runtimes), layer your files atop digest-pinned per-platform base images via repeatable `--base <os>/<arch>=<repo>@sha256:<hex>`.
