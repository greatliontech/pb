# Replace `github.com/bufbuild/protocompile` with `github.com/greatliontech/protoc-go`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunks 4 and 5.

## Defect

`pb` still formats, generates, checks, and serves LSP intelligence over `.proto` files via `github.com/bufbuild/protocompile` in `internal/format`, `internal/gen`, `internal/check`, and `internal/lsp`. Relying on `protocompile` couples `pb` to Buf's compiler internals and imposes concrete limitations:

1. **Edition ceiling and descriptor workarounds:** `protocompile` lacks full `Edition 2024` (`import option`, `export`/`local` symbol visibility, default feature resolution) and `Edition 2026` support, and requires `sanitizeForProtodesc` workarounds in `internal/check/set.go` when constructing `protodesc` registries.
2. **Batch-only compiler architecture in `pb lsp`:** `internal/lsp` re-runs batch `protocompile` closure passes and ad-hoc CST/token scans across `eval.go`, `index.go`, `intelligence.go`, and `refactor.go` instead of sharing an incremental, Salsa-style error-recovering workspace database (`protoc-go/workspace`).
3. **Unstripped `CodeGeneratorRequest` retention projection:** `internal/gen` requires `protoc`-faithful `RETENTION_SOURCE` projection and `OutputSet` insertion splicing (`docs/issues/retention-source-stripping.md`).

## Resolution

1. **Chunk 4 (`internal/format`, `internal/gen`):** Migrate `.proto` formatting onto `protoc-go/format`, and migrate `CodeGeneratorRequest` projection, `CodeGeneratorResponse` decoding/capability validation, single-invocation `OutputSet` insertion splicing, and `.pb.meta` `GeneratedCodeInfo` offset shifting onto `protoc-go/{compile,descriptor,plugin,source,wkt}`.
2. **Chunk 5 (`internal/check`, `internal/lsp`, `go.mod`):** Migrate `internal/check` onto `protoc-go/{compile,descriptor,edition,syntax,token,cst,wkt}`, migrate `internal/lsp` onto `protoc-go/workspace`, remove `github.com/bufbuild/protocompile` from `go.mod` and `go.sum`, and forbid `github.com/bufbuild/protocompile/*` in `REQ-cli-platform-pure-go`.
