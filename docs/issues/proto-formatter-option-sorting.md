# Buf-derived `.proto` option sorting and preamble displacement in `pb fmt`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunk 4.

## Defect

`pb fmt`'s `.proto` printer (`docs/specs/formatting.md`, `internal/format`) was specified and tested against `buf format`'s golden corpus (`internal/format/testdata/buf/`), inheriting Buf-specific formatting rules that either mutate descriptor wire semantics or lose edition/header fidelity:

1. **Byte-sorting file-level `option` declarations:** Reordering repeated custom `FileOptions` (for example `option (acme.tag) = "b"; option (acme.tag) = "a";`) mutates the serialized `FileOptions` repeated-field element order in compiled `FileDescriptorProto`s and erases author-intended blank-line option grouping, violating the invariant that formatting preserves compiled descriptor semantics.
2. **Displacing file-preamble comments and omitting `Edition 2024` / `2026` syntax:** Buf's header-reordering rules fail to pin detached top-of-file license/copyright preamble comment paragraphs above a reordered file header, and `internal/format` lacks `Edition 2024` `import option` ordering (all non-option `import`s strictly before `import option`) and `export`/`local` declaration modifiers across `Proto2` through `Edition 2026`.

## Resolution

1. Replace the Buf-derived `.proto` clauses in `docs/specs/formatting.md` (`REQ-fmt-normalization`, `REQ-fmt-layout-and-comments`) with `protoc-go/docs/specs/formatting.md`'s first-principles canonical formatting contract across `Proto2`, `Proto3`, `Edition 2023`, `Edition 2024`, and `Edition 2026` (pinning detached top-of-file preamble comments, ordering non-option `import`s strictly before `import option`, keeping file-level `option` declarations in source order with single blank-line grouping preserved, preserving `;` vs ` {}` on uncommented RPCs, and formatting `export`/`local` declaration modifiers).
2. Delegate `.proto` formatting in `internal/format` to `github.com/greatliontech/protoc-go/format` and delete `internal/format/testdata/buf/`.
