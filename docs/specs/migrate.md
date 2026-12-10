# pb — one-shot `buf` to `pb` migration (`pb migrate`)

`pb migrate` performs a deterministic, zero-heuristic, one-shot conversion of Buf v1, v1beta1, and v2 configurations (`buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen.yaml`, and `buf.gen.*.yaml`) into `pb`'s two-file layout (`pb.yaml` + `pb.lock`, plus `pb.work` only for multi-module workspaces), leaving zero runtime Buf compatibility shims behind.

## Invocation, report, and file topology

**REQ-mig-invocation** (behavior): `pb migrate` (accepting `--dir <dir>`, `--module <path>`, repeatable `--dep <bsr>=<path>[@<version>]`, repeatable `--plugin <bsr>=<ref>`, `--no-rewrite-comments`, and `--remove-buf`) MUST fail before writing if no Buf config exists or any target `pb.yaml`/`pb.work`/`pb.lock` already exists, convert single-module repositories (including subdirectory modules via `root: <subdir>` in a root `pb.yaml`) into `pb.yaml` + `pb.lock` without creating `pb.work`, emit `pb.work` only when migrating multiple modules, derive module paths from `--module` or the Git `origin` remote URL, run `pb dep tidy` to pin `pb.lock`, preserve `buf.*` files unless `--remove-buf` is set and the migration completes cleanly with zero unmapped facts and a passing `tidy` (exit `0`), print every `<buf key> -> <pb form>`, `<buf key> !! <reason>`, and `<path> -> written` line deterministically on stdout, and exit `0` when all facts map (`1` if any fact is unmapped).

## Lint, breaking, parameterized rule options, and comment rewrites

**REQ-mig-rules-and-comments** (behavior): `pb migrate` MUST translate Buf `lint` and `breaking` sections into `pb.yaml`'s top-level `rulesets` (`buf: github.com/greatliontech/buf-rules@<version>`) and `lint`/`breaking` blocks (`DEFAULT` mapped to `buf:STANDARD`, breaking default `buf:FILE`, `except` to `exclude`, `ignore` and `ignore_only` to `ignore` path-glob and rule-scoped `{paths, rules}` waivers), map 100% of Buf rule options (`ignore_unstable_packages`, `enum_zero_value_suffix`, `service_suffix`, `rpc_allow_same_request_response`, `rpc_allow_google_protobuf_empty_requests`, `rpc_allow_google_protobuf_empty_responses`) directly onto `buf-rules` typed rule `params` without generating synthetic local wrapper rulesets, map `disallow_comment_ignores` / v1 `allow_comment_ignores`, and rewrite Buf-honored `// buf:lint:ignore <ID>` leading comments in owned `.proto` files to `// pb:ignore buf:<ID>` (checking file-level placement at the first code line, `target: package` placement above `package` statements, and entity placement above declarations) unless `--no-rewrite-comments` is given.

## Dependencies

**REQ-mig-deps** (behavior): Each BSR dependency in `buf.yaml` `deps` or `buf.lock` MUST resolve first against `--dep` overrides, then workspace siblings, and then the built-in BSR-to-Git origin table below (including transitive synthesized-module requirements), discovering the highest release tag or default-branch pseudo-version via configured proxy/origin sources and reporting unknown BSR modules as unmapped facts naming `--dep`:

| BSR name | module path | imports |
|---|---|---|
| `buf.build/bufbuild/protovalidate` | `github.com/bufbuild/protovalidate/proto/protovalidate` | |
| `buf.build/cncf/xds` | `github.com/cncf/xds` | `buf.build/envoyproxy/protoc-gen-validate` `buf.build/google/cel-spec` `buf.build/googleapis/googleapis` |
| `buf.build/envoyproxy/envoy` | `github.com/envoyproxy/envoy/api` | `buf.build/cncf/xds` `buf.build/envoyproxy/protoc-gen-validate` `buf.build/googleapis/googleapis` `buf.build/opencensus/opencensus` `buf.build/opentelemetry/opentelemetry` `buf.build/prometheus/client-model` |
| `buf.build/envoyproxy/protoc-gen-validate` | `github.com/bufbuild/protoc-gen-validate` | |
| `buf.build/google/cel-spec` | `github.com/google/cel-spec/proto` | `buf.build/googleapis/googleapis` |
| `buf.build/googleapis/googleapis` | `github.com/googleapis/googleapis` | |
| `buf.build/grpc-ecosystem/grpc-gateway` | `github.com/grpc-ecosystem/grpc-gateway` | `buf.build/googleapis/googleapis` |
| `buf.build/grpc/grpc` | `github.com/grpc/grpc-proto` | `buf.build/googleapis/googleapis` |
| `buf.build/opencensus/opencensus` | `github.com/census-instrumentation/opencensus-proto/src` | |
| `buf.build/opentelemetry/opentelemetry` | `github.com/open-telemetry/opentelemetry-proto` | |
| `buf.build/prometheus/client-model` | `github.com/prometheus/client_model` | |
| `buf.build/protocolbuffers/csharpfeatures` | none: the toolchain's well-known imports | |
| `buf.build/protocolbuffers/gofeatures` | none: the toolchain's well-known imports | |
| `buf.build/protocolbuffers/wellknowntypes` | none: the toolchain's well-known imports | |

## Imports

**REQ-mig-imports** (behavior): Owned `.proto` imports (including `Edition 2024+` `import option`) that Buf satisfied implicitly across workspace sibling modules MUST be added to the importing module's `deps`, reporting multiply-provided sibling imports as unmapped facts.

## Generation

**REQ-mig-generation** (behavior): `buf.gen.yaml` (into default `generate`) and `buf.gen.<name>.yaml` templates (into `generate.jobs.<name>`) MUST map `remote`/`plugin` BSR entries via `--plugin` or the `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>` catalog below (resolving explicit versions — checking them against the registry tag listing when available and reporting unpublished tags as unmapped facts naming the highest published tag and `--plugin` override — or highest published `v*` tag), map standalone `local`/`path`/bare `protoc-gen-<name>` entries to `local` while setting `trust.allow_local: true` only when at least one local plugin survives validation (reporting workspace/package-manager wrappers like `go tool`, `npx`, `bunx`, `poetry run`, `uv run` and repo-relative script arguments as unmapped facts because `pb` runs local plugins inside a networkless sandbox with an isolated empty working directory), map Buf v1/v2 `managed` mode (`enabled`, prefixes, suffixes, `override`, `disable`, `except`) to explicit typed `value`, `cel`, and `preserve: true` `generate.overrides` entries (`REQ-codegen-overrides`), and map `inputs` directory paths to `inputs`/`files` globs:

- `buf.build/anthropics/buffa`
- `buf.build/anthropics/connect-rust`
- `buf.build/apple/swift`
- `buf.build/bufbuild/connect-es`
- `buf.build/bufbuild/connect-go`
- `buf.build/bufbuild/connect-kotlin`
- `buf.build/bufbuild/connect-query`
- `buf.build/bufbuild/connect-swift`
- `buf.build/bufbuild/connect-swift-mocks`
- `buf.build/bufbuild/connect-web`
- `buf.build/bufbuild/es`
- `buf.build/bufbuild/grpc-py`
- `buf.build/bufbuild/knit-ts`
- `buf.build/bufbuild/protoschema-bigquery`
- `buf.build/bufbuild/protoschema-jsonschema`
- `buf.build/bufbuild/protoschema-pubsub`
- `buf.build/bufbuild/py`
- `buf.build/bufbuild/validate-cpp`
- `buf.build/bufbuild/validate-go`
- `buf.build/bufbuild/validate-java`
- `buf.build/community/chrusty-jsonschema`
- `buf.build/community/google-gnostic-openapi`
- `buf.build/community/mercari-grpc-federation`
- `buf.build/community/mfridman-go-json`
- `buf.build/community/mitchellh-go-json`
- `buf.build/community/planetscale-vtprotobuf`
- `buf.build/community/pseudomuto-doc`
- `buf.build/community/roadrunner-server-php-grpc`
- `buf.build/community/scalapb-scala`
- `buf.build/community/scalapb-zio-grpc`
- `buf.build/community/stephenh-ts-proto`
- `buf.build/community/sudorandom-connect-openapi`
- `buf.build/community/timostamm-protobuf-ts`
- `buf.build/connectrpc/dart`
- `buf.build/connectrpc/es`
- `buf.build/connectrpc/go`
- `buf.build/connectrpc/gosimple`
- `buf.build/connectrpc/kotlin`
- `buf.build/connectrpc/py`
- `buf.build/connectrpc/python`
- `buf.build/connectrpc/query-es`
- `buf.build/connectrpc/rust`
- `buf.build/connectrpc/swift`
- `buf.build/connectrpc/swift-mocks`
- `buf.build/grpc-ecosystem/gateway`
- `buf.build/grpc-ecosystem/openapiv2`
- `buf.build/grpc-ecosystem/openapiv3`
- `buf.build/grpc/cpp`
- `buf.build/grpc/csharp`
- `buf.build/grpc/go`
- `buf.build/grpc/java`
- `buf.build/grpc/kotlin`
- `buf.build/grpc/node`
- `buf.build/grpc/objc`
- `buf.build/grpc/php`
- `buf.build/grpc/python`
- `buf.build/grpc/ruby`
- `buf.build/grpc/swift`
- `buf.build/grpc/swift-protobuf`
- `buf.build/grpc/web`
- `buf.build/pluginrpc/go`
- `buf.build/protocolbuffers/cpp`
- `buf.build/protocolbuffers/csharp`
- `buf.build/protocolbuffers/dart`
- `buf.build/protocolbuffers/go`
- `buf.build/protocolbuffers/java`
- `buf.build/protocolbuffers/js`
- `buf.build/protocolbuffers/kotlin`
- `buf.build/protocolbuffers/objc`
- `buf.build/protocolbuffers/php`
- `buf.build/protocolbuffers/pyi`
- `buf.build/protocolbuffers/python`
- `buf.build/protocolbuffers/ruby`
