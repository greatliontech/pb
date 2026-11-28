# Replace `github.com/bufbuild/protocompile` with `github.com/greatliontech/protoc-go`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunks 3, 4, and 5.

## Defect

`pb` currently compiles, formats, checks, migrates, and serves LSP intelligence over `.proto` files via `github.com/bufbuild/protocompile` across 18 files in `internal/schema`, `internal/format`, `internal/gen`, `internal/check`, `internal/lsp`, `internal/migrate`, and `cmd/pb`. Relying on `protocompile` couples `pb` to Buf's compiler internals and imposes concrete limitations:

1. **Edition ceiling and descriptor workarounds:** `protocompile` lacks full `Edition 2024` (`import option`, `export`/`local` symbol visibility, default feature resolution) and `Edition 2026` support (causing `pb dep tidy` / `pb migrate`'s `parseProtoImports` as well as compilation to reject `Edition 2024+` syntax), and requires `sanitizeForProtodesc` workarounds in `internal/check/set.go` when constructing `protodesc` registries.
2. **Batch-only compiler architecture in `pb lsp`:** `internal/lsp` re-runs batch `protocompile` closure passes and ad-hoc CST/token scans across `eval.go`, `index.go`, `intelligence.go`, and `refactor.go` instead of sharing an incremental, Salsa-style error-recovering workspace database (`protoc-go/workspace`).
3. **14-file WKT bundle and unstripped retention projection:** `protocompile/wellknownimports` ships only 14 of `protoc`'s 20 well-known `.proto` files (`docs/issues/wkt-14-file-carveout.md`) and requires external `RETENTION_SOURCE` projection (`docs/issues/retention-source-stripping.md`).

## Resolution

1. **Chunk 3 (`internal/schema`, `cmd/pb`, `internal/migrate`):** Migrate schema closure compilation, `pb build`, `pb export`, `pb convert`, and `internal/migrate` (`parseProtoImports` in `deps_and_imports.go`, including `import option`) onto `protoc-go/{source,syntax,compile,descriptor,wkt}` (`Proto2` through `Edition 2026`, 20-file WKT bundle, `RETENTION_SOURCE` stripping).
2. **Chunk 4 (`internal/format`, `internal/gen`):** Migrate `.proto` formatting onto `protoc-go/format` and `CodeGeneratorRequest` projection onto `protoc-go/{compile,descriptor}`.
3. **Chunk 5 (`internal/check`, `internal/lsp`, `go.mod`):** Migrate `internal/check` onto `protoc-go/{compile,descriptor,edition,token,cst}`, migrate `internal/lsp` onto `protoc-go/workspace`, remove `github.com/bufbuild/protocompile` from `go.mod` and `go.sum`, and forbid `github.com/bufbuild/protocompile/*` in `REQ-cli-platform-pure-go`.
