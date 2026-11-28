# Unstripped `RETENTION_SOURCE` options in `pb build` and `CodeGeneratorRequest`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunk 3 (`pb build`) and Chunk 4 (`CodeGeneratorRequest`).

## Defect

Protobuf Editions and `descriptor.proto` distinguish `RETENTION_RUNTIME` options from `RETENTION_SOURCE` options (authoring-only options intended for compilers, linters, and direct code-generator targets, stripped from runtime descriptors). Currently:

1. `pb build` (`docs/specs/schema.md` `REQ-schema-build`, `internal/schema`) emits unstripped source-retention options unconditionally in serialized `FileDescriptorSet` outputs, diverging from reference `protoc --descriptor_set_out` (which strips `RETENTION_SOURCE` options unless `--retain_options` is passed) and leaking authoring-only metadata into runtime reflection images.
2. `BuildCodeGeneratorRequest` (`docs/specs/generation.md` `REQ-codegen-request`, `internal/gen/request.go`) leaves `RETENTION_SOURCE` options unstripped on `file_to_generate` entries in `CodeGeneratorRequest.proto_file` and populates `source_file_descriptors` across the entire transitive closure instead of matching reference `protoc` (`google/protobuf/compiler/command_line_interface.cc`), where `source_file_descriptors` contains unstripped `FileDescriptorProto`s strictly for `file_to_generate` entries while `proto_file` strips `RETENTION_SOURCE` options (with stripped `SourceCodeInfo` paths pruned) strictly on `file_to_generate` entries and retains full options on non-`file_to_generate` transitive `dependency` and `option_dependency` entries.

## Resolution

1. In Chunk 3 (`REQ-schema-build`), strip `RETENTION_SOURCE` options (and pruned `SourceCodeInfo` paths) by default in `pb build` via `protoc-go/descriptor`, and add `--retain-options` to preserve source-retention options when explicitly requested.
2. In Chunk 4 (`REQ-codegen-request`), populate `CodeGeneratorRequest.source_file_descriptors` with unstripped descriptors strictly for `file_to_generate` entries and strip `RETENTION_SOURCE` options (plus pruned `SourceCodeInfo` paths) strictly from `file_to_generate` entries in `proto_file` via `protoc-go/descriptor`, retaining full options on non-`file_to_generate` `dependency` and `option_dependency` entries in `proto_file`.
