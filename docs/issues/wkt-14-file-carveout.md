# 14-file embedded WKT carve-out inherited from `protocompile`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunk 3.

## Defect

`REQ-schema-wkt-authority` (`docs/specs/schema.md`) restricts `pb`'s embedded `google/protobuf/*.proto` toolchain bundle to the 14 files bundled by `github.com/bufbuild/protocompile/wellknownimports`, forcing standard Protobuf Editions feature files shipped inside upstream `google/protobuf/src/google/protobuf/` — notably `google/protobuf/go_features.proto` and `google/protobuf/c_sharp_features.proto` — to be fetched as external module dependencies (`REQ-mig-imports` mapping `google/protobuf/go_features.proto` to `github.com/protocolbuffers/protobuf-go/src`).

Upstream `protoc` (`protobuf` `src/google/protobuf/BUILD.bazel` / embedded well-known sources) ships 20 canonical `google/protobuf/*.proto` files (`any.proto`, `api.proto`, `c_sharp_features.proto`, `compiler/plugin.proto`, `cpp_features.proto`, `cpp_file_options.proto`, `cpp_options.proto`, `descriptor.proto`, `duration.proto`, `empty.proto`, `field_mask.proto`, `go_features.proto`, `java_features.proto`, `json_enumvalue_options.proto`, `json_options.proto`, `source_context.proto`, `struct.proto`, `timestamp.proto`, `type.proto`, and `wrappers.proto`), which `github.com/greatliontech/protoc-go/wkt` embeds directly.

## Resolution

1. Promote `REQ-schema-wkt-authority` (`docs/specs/schema.md`, `internal/schema`) to `protoc-go/wkt`'s canonical 20-file embedded `google/protobuf/*.proto` bundle, unshadowable by `-I`, workspace modules, or external `deps`.
2. Map `buf.build/protocolbuffers/gofeatures` and `buf.build/protocolbuffers/csharpfeatures` to `none: the toolchain's well-known imports` in `REQ-mig-deps` (`docs/specs/migrate.md`, `internal/migrate`) and remove the obsolete `google/protobuf/go_features.proto -> github.com/protocolbuffers/protobuf-go/src` bundled-import rule from `REQ-mig-imports`.
