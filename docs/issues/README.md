# Issue docs — deferred follow-ups

Tracked deferrals carrying a concrete `Lands:` trigger. On resolution, load-bearing rationale is promoted inline to the governing spec or test and the issue doc is deleted.

| slug | summary | Lands |
|------|---------|-------|
| [cli-flag-bufisms](cli-flag-bufisms.md) | `--error-format` and `--proto_path` carry legacy Buf/`protoc` flag spellings instead of `--format` and `--include` | `docs/plans/first-principles-and-protoc-go.md` Chunk 1 |
| [redundant-ignore-only-waiver](redundant-ignore-only-waiver.md) | `pb.yaml` duplicates `ignore: [{paths, rules}]` with Buf's `ignore_only` map across config, formatter, check, and LSP | `docs/plans/first-principles-and-protoc-go.md` Chunk 1 |
| [codegen-override-buf-managed-heuristics](codegen-override-buf-managed-heuristics.md) | `generate.overrides` hardcodes Buf `managed:` `prefix`/`suffix` heuristics (`;orderv1`, `OrderProto`, `GPB -> GPX`, PHP keyword tables) instead of bounded `celEnv: 1` `cel:` | `docs/plans/first-principles-and-protoc-go.md` Chunk 2 |
| [wkt-14-file-carveout](wkt-14-file-carveout.md) | `REQ-schema-wkt-authority` embeds `protocompile`'s 14-file WKT subset rather than `protoc`'s 20-file `google/protobuf/*.proto` bundle | `docs/plans/first-principles-and-protoc-go.md` Chunk 3 |
| [retention-source-stripping](retention-source-stripping.md) | `pb build` and `CodeGeneratorRequest` emit unstripped `RETENTION_SOURCE` options instead of matching `protoc` retention projection | `docs/plans/first-principles-and-protoc-go.md` Chunks 3 and 4 |
| [proto-formatter-option-sorting](proto-formatter-option-sorting.md) | `pb fmt` byte-sorts file-level `option` lines (mutating repeated custom `FileOptions` wire order) and targets Buf's golden corpus instead of `protoc-go/format` | `docs/plans/first-principles-and-protoc-go.md` Chunk 4 |
| [protocompile-replacement](protocompile-replacement.md) | `pb` depends on `github.com/bufbuild/protocompile` across `schema`, `format`, `gen`, `check`, `lsp`, `migrate`, and `cmd/pb` instead of `github.com/greatliontech/protoc-go` | `docs/plans/first-principles-and-protoc-go.md` Chunks 3, 4, and 5 |
| [docker-desktop-live](docker-desktop-live.md) | GitHub Actions macOS and Windows runners lack a Linux-container Docker Desktop daemon, so live container-fallback tests skip there while native `sandbox` (`Seatbelt` / `AppContainer`) runs demanded | Banked live Docker Desktop verification log on macOS and Windows hosts |
| [connectrpc-rust-buffa](connectrpc-rust-buffa.md) | `connectrpc/rust` generates code referencing `anthropics/buffa`, which `pb-plugins` does not currently mirror | User decision (authorized indefinite deferral) |
| [connectrpc-rust-v0.9.0-glibc](connectrpc-rust-v0.9.0-glibc.md) | `connectrpc/rust:v0.9.0` in `pb-plugins` was published glibc-linked before static musl builds landed; tag immutability leaves `v0.9.0` as published until upstream's next version unless waived | User decision (authorized indefinite deferral) |
| [lockless-resolution-unpinned](lockless-resolution-unpinned.md) | Upstream Swift/Dart plugins without committed lockfiles resolve dependencies at catalog build time unless `pb-plugins` maintains per-version lockfiles | User decision (authorized indefinite deferral) |
