# Unstripped `RETENTION_SOURCE` options in `CodeGeneratorRequest`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunk 4 (`CodeGeneratorRequest`).

## Defect

Protobuf Editions and `descriptor.proto` distinguish `RETENTION_RUNTIME` options from `RETENTION_SOURCE` options (authoring-only options intended for compilers, linters, and direct code-generator targets, stripped from runtime descriptors). `BuildCodeGeneratorRequest` (`docs/specs/generation.md` `REQ-codegen-request`, `internal/gen/request.go`) currently leaves `RETENTION_SOURCE` options unstripped on `file_to_generate` entries in `CodeGeneratorRequest.proto_file` and populates `source_file_descriptors` across the entire transitive closure instead of matching reference `protoc`, where `source_file_descriptors` contains unstripped `FileDescriptorProto`s strictly for `file_to_generate` entries while `proto_file` strips `RETENTION_SOURCE` options (with stripped `SourceCodeInfo` paths pruned) strictly on `file_to_generate` entries and retains full options on non-`file_to_generate` transitive `dependency` and `option_dependency` entries.

## Resolution

In Chunk 4 (`REQ-codegen-request`), delegate `CodeGeneratorRequest` projection to `protoc-go/plugin.BuildRequestFromSet`, populating `source_file_descriptors` with unstripped descriptors strictly for `file_to_generate` entries and stripping `RETENTION_SOURCE` options (plus pruned `SourceCodeInfo` paths) strictly from `file_to_generate` entries in `proto_file` while retaining full options on non-`file_to_generate` `dependency` and `option_dependency` entries in `proto_file`.
