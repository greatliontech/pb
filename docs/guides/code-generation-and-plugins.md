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

### Per-Plugin Options (`opt`), File Selection, Imports & Output Cleaning

Each `generate.plugins[]` entry supports fine-grained control over plugin parameters, `file_to_generate`, and output cleaning:

- **`opt` (scalar or list)**: Accepts **either a single scalar** (`opt: paths=source_relative`) **or a non-empty list of scalars** joined with `,` in declaration order (e.g., `paths=source_relative` + `default_api_level=API_OPAQUE`).
- **`files`**: Non-empty list of forward-slash globs restricting which files from `generate.inputs` enter this plugin's `file_to_generate` (e.g., running an OpenAPI generator only on `acme/public/v1/*.proto`).
- **`include_imports: true`**: Adds transitive non-WKT imported `.proto` files to `file_to_generate`.
- **`include_wkt: true`** *(requires `include_imports: true`)*: Also includes embedded `google/protobuf/*.proto` Well-Known Types in `file_to_generate`.
- **`clean: true` (additive & merged per job)**: Multiple plugins in the same job sharing an `out:` directory with `clean: true` merge into one atomic commit (later plugins never wipe earlier plugins' files, and duplicate non-insertion filenames fail closed). When `clean` is omitted (default `false`), files are overwritten in place and stale files from deleted or renamed `.proto` sources remain on disk. `plugins[].clean` is **additive** (`effectiveClean = job.clean || plugin.clean`), so setting `clean: false` on a plugin does **not** disable a job-level `generate.clean: true`. Omit top-level `generate.clean` and put `clean: true` on individual plugin entries when only specific output directories should be wiped. Always point `clean: true` at a dedicated generated-code directory (`gen/go`, `gen/rust/src/proto`, `web/src/gen`), never a directory holding hand-written files like `doc.go`, `lib.rs`, or `index.ts`. Regular `.gitattributes`, `.gitignore`, and `.gitkeep` files are automatically preserved (exact bytes and permissions) at each cleaned `out:` root and in every subdirectory that still holds generated files (explicit plugin outputs at those paths take precedence, and empty dead subdirectories are still removed). (`pb` automatically rejects `clean: true` if `out` overlaps the resolution root, a module root, a `.git` VCS directory or file, source/rule/test files, sibling `path` / `descriptor_set` inputs, symlinks, or an uncleaned sibling plugin's `out` tree.)

```yaml title="per-plugin/pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt:
        - paths=source_relative
        - default_api_level=API_OPAQUE
      include_imports: true
      clean: true
    - ref: ghcr.io/greatliontech/pb-plugins/community/sudorandom-connect-openapi:v0.28.0
      out: docs/openapi
      opt: format=yaml
      files:
        - acme/orders/v1/*.proto
```

---

## 2. Idiomatic Language Recipes (`pb-plugins`)

[`greatliontech/pb-plugins`](https://github.com/greatliontech/pb-plugins) publishes **73 keyless-signed multi-platform OCI plugins** under `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<tag>`. Each plugin bundles its own native binary or self-contained runtime inside the image rootfs, so you never need Go, Node/Bun, Python, Java, Rust, Dart, or Swift installed to run `pb generate`. Although `pb.yaml` writes readable `:tag` references (forbidding `@sha256:`), `pb.lock` pins the immutable manifest-list `sha256:` digest and subsequent runs resolve by digest directly, failing closed on silent tag mutations. Run `pb dep outdated` at any time to check for newer published tags across your OCI plugins, external rulesets, and `.proto` modules without mutating `pb.yaml` or `pb.lock`.

### Go (Protobuf + Editions Opaque API + Connect RPC or gRPC)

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
      cel: "dir(file) != '' ? optional.of('github.com/acme/orders/gen/go/' + dir(file)) : optional.none()"
    - files:
        - "**/*.proto"
      option: features.(pb.go).api_level
      value: API_OPAQUE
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

Point `out` at a dedicated generated subdirectory (`gen/rust/src/proto`) when `clean: true` is enabled so hand-written `gen/rust/src/lib.rs` is preserved:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/anthropics/buffa:v0.9.2
      out: gen/rust/src/proto
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/rust:v0.9.0
      out: gen/rust/src/proto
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
      cel: "file.package != '' ? optional.of('com.' + file.package) : optional.none()"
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

`generate.overrides` rewrites `google.protobuf.FileOptions` strictly **in memory during `pb generate`** before building `CodeGeneratorRequest`s. `.proto` files on disk are never modified, and `pb build` / `pb lint` / `pb breaking` always see the raw `.proto` options. This replaces opaque "managed mode" heuristics with explicit `value`, `cel`, and `preserve: true` rules:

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
      cel: "dir(file) != '' ? optional.of('github.com/acme/orders/gen/go/' + dir(file)) : optional.none()"
    # 2. Opt into Go Opaque API across Editions files (resolves embedded go_features.proto automatically)
    - files:
        - "**/*.proto"
      except:
        - github.com/googleapis/googleapis
      option: features.(pb.go).api_level
      value: API_OPAQUE
    # 3. Force Java multiple files across v1 and v2 APIs
    - files:
        - acme/orders/v1/*.proto
        - acme/orders/v2/*.proto
      option: java_multiple_files
      value: "true"
    # 4. Preserve the .proto-authored go_package on a hand-pinned legacy file
    - files:
        - acme/orders/v1/legacy_wire.proto
      option: go_package
      preserve: true
```

Overrides apply in declaration order (later rules win), skip Well-Known Types automatically, support optional `module:` (single-module scope) or `except:` (exclusion list, mutually exclusive with `module`), and handle standard `FileOptions` fields, dotted singular message subfields (`features.field_presence`), custom `FileOptions` extensions (`(acme.v1.file_tier)`), and nested extension option paths such as `features.(pb.go).api_level` (resolving embedded `google/protobuf/*_features.proto` extensions automatically even when a `.proto` file does not explicitly import them).

---

## 4. Named Generation Jobs (`generate.jobs`)

Split distinct output targets (for example internal stubs vs. a public Go SDK or TypeScript SDK) into named jobs under `generate.jobs.<name>`:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: internal/gen/go
      opt: paths=source_relative
  jobs:
    go-sdk:
      inputs:
        - module: github.com/acme/orders
          files:
            - acme/orders/v1/*.proto
      clean: true
      plugins:
        - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
          out: sdk/go
          opt: paths=source_relative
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

`--job` and `--all-jobs` are mutually exclusive, and `--job` rejects empty, duplicate, or undefined names (never splitting values on commas).

---

## 5. Execution Runners, Sandboxing & Plugin Protocol

### Runner Modes (`--runner` / `PBRUNNER`)

- **`auto` (default)**: Executes native `<os>/<arch>` OCI plugin layers directly inside `pb`'s OS sandbox (`Strong` Linux userns+seccomp, or `OS` tier via Linux Landlock + seccomp, macOS Seatbelt, or Windows AppContainer + Job Object), falling back to a hardened `docker` or `podman` container (`--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges`) only when an image publishes `linux/*` layers alone on macOS/Windows or requires a full `/` rootfs where Linux user namespaces are restricted.
- **`native`**: Require native OS sandboxing (never invoke Docker/Podman).
- **`docker` / `podman`**: Force container execution.

```sh
pb generate --runner native          # fail rather than falling back to Docker/Podman
pb generate --runner docker          # force hardened Docker container execution
PBRUNNER=podman pb generate --locked # force Podman via environment variable
```

Raise `trust.min_tier: Strong` in `pb.yaml` only when policy requires full Linux user-namespace isolation or explicit `--runner docker|podman`: `Strong` fails closed without automatic Docker fallback on macOS Seatbelt, Windows AppContainer, and userns-restricted Linux (keep the default `OS` tier in cross-platform repos). Every plugin runs under built-in resource bounds (`2m` wall-clock timeout, `2 GiB` memory, `120s` CPU time, `256` processes/threads) and requires an exact host architecture match (no silent Rosetta/QEMU emulation).

### Developing a Custom Plugin Locally

Use `--plugin-override` during plugin development to swap in a freshly built binary or local OCI layout directory without editing `pb.yaml` or mutating `pb.lock`:

```sh
go build -o ./bin/protoc-gen-acme ./cmd/protoc-gen-acme
pb generate --plugin-override ghcr.io/acme/protoc-gen-acme:v1.0.0=./bin/protoc-gen-acme
```

For purely local host plugins, declare `local:` (either a single executable string or an argv list) and opt in explicitly via `trust.allow_local: true`. Local plugins still run inside `pb`'s sandbox with network denied, ambient env scrubbed (retaining only `PATH` and Windows system vars, fixing `LANG`/`LC_ALL=C.UTF-8`, and pointing `TMPDIR`/`TMP`/`TEMP` at the empty temp working directory), and an empty temporary working directory, and they never write `pb.lock` pins. Because only `argv[0]` resolves relative to the manifest directory while `argv[1:]` run from the empty temp working directory, invoke local scripts directly via `argv[0]` (with a shebang) or pass absolute paths in `argv[1:]`:

```yaml title="local-plugin/pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    - local: protoc-gen-custom
      out: gen/custom
    - local:
        - ./tools/protoc-gen-docs
        - --format=md
      out: gen/docs
trust:
  posture: allow-unsigned
  allow_local: true
```

### `CodeGeneratorRequest` / `CodeGeneratorResponse` Contract

For plugin authors, `pb` implements the standard `protoc` stdio protobuf plugin protocol deterministically:

| Aspect | Deterministic Behavior |
| :--- | :--- |
| **`file_to_generate`** | Selected target files, plus transitive non-WKT imports if `include_imports: true`, plus embedded WKTs if `include_wkt: true`. |
| **`proto_file` & `source_file_descriptors`** | `proto_file` carries the full reachable `dependency` and `option_dependency` closure in post-order topological order (`// pb:ignore` directive lines stripped from `SourceCodeInfo` comments, and `RETENTION_SOURCE` options and pruned `SourceCodeInfo` stripped **strictly** from `file_to_generate` entries while preserved on non-generated deps), and `source_file_descriptors` carries full source-retention descriptors strictly for `file_to_generate` (also with `// pb:ignore` stripped from `SourceCodeInfo`). |
| **`parameter` & environment** | `opt` verbatim when scalar, or joined with `,` in declaration order when a list. `compiler_version` and ambient host environment variables are omitted/scrubbed for reproducible output across machines. |
| **Feature enforcement** | Response decoded with an isolated empty extension registry. Enforces `FEATURE_PROTO3_OPTIONAL` and `FEATURE_SUPPORTS_EDITIONS` inclusive `[minimum_edition, maximum_edition]` bounds across non-exempted `file_to_generate` entries (`google/protobuf/*` exempt). |
| **Continuation & insertion points** | Assembles unnamed continuation chunks and splices `@@protoc_insertion_point(<name>)` patches (line-start and inline `/* ... */`, shifting `<filename>.pb.meta` `GeneratedCodeInfo` byte offsets) in plugin declaration order against files from earlier plugins (fails closed if the target file or marker is missing). |
| **Path safety & atomic commit** | Rejects `..`, control bytes, Windows-illegal characters, and Unicode simple-case-folding collisions across units/plugins. Stages via `os.Root` in destination-parent directories and commits atomically only after every plugin succeeds. Pass `--check` or `-d` / `--diff` to verify generated outputs against disk read-only (flagging missing, modified, and stale `clean`-directory extra files without writing files or modifying `pb.lock`). |

---

## 6. Building & Publishing Reproducible Multi-Platform OCI Plugins (`pb plugin`)

Package cross-compiled plugin binaries into a bit-for-bit reproducible multi-platform OCI image index and publish directly to your registry with **zero Dockerfile and zero container daemon**:

```sh
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/linux_amd64/protoc-gen-acme   ./cmd/protoc-gen-acme
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/linux_arm64/protoc-gen-acme   ./cmd/protoc-gen-acme
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/darwin_arm64/protoc-gen-acme  ./cmd/protoc-gen-acme
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/windows_amd64/protoc-gen-acme ./cmd/protoc-gen-acme

# Build local OCI Image Layout first (prints deterministic sha256:<hex> index digest)
pb plugin build --out dist/oci \
  --entrypoint /protoc-gen-acme \
  --platform linux/amd64=dist/linux_amd64 \
  --platform linux/arm64=dist/linux_arm64 \
  --platform darwin/arm64=dist/darwin_arm64 \
  --platform windows/amd64=dist/windows_amd64

# Push to registry (refuses to overwrite a tag pointing to a different digest unless --force is passed)
pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from dist/oci
```

For dynamically linked plugins or plugins shipping a bundled runtime (Node, CPython, JVM, or glibc), layer your per-platform directory trees atop digest-pinned base images via `--base <repo>@sha256:<hex>` (applied to every platform lacking a per-platform override) or repeatable `--base <os>/<arch>=<repo>@sha256:<hex>`. Each `--base` digest may reference either a single-platform image or a multi-platform OCI index (in which case `pb` automatically selects the matching `<os>/<arch>` child manifest). `pb` preserves all layers of the base image intact beneath your appended plugin layer and strips upstream base annotations, labels, and history. `--entrypoint`'s first element must still exist as a regular file inside every `--platform` tree (marked `0755` automatically, so pass `--executable` only for extra helper binaries) and is never resolved from `--base`:

```sh
pb plugin build --out dist/oci \
  --entrypoint /protoc-gen-custom \
  --platform linux/amd64=dist/linux_amd64 \
  --platform linux/arm64=dist/linux_arm64 \
  --base gcr.io/distroless/cc-debian13@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

To sign the published index for `require-provenance` consumers, see [Supply-Chain Provenance & Trust Policy](provenance-and-trust.md).
