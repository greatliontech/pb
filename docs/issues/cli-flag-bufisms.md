# Buf-inherited `--error-format` and `--proto_path` CLI flag spellings

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunk 1.

## Defect

Two command-line flags on `pb` carry non-idiomatic legacy spellings inherited from `buf` and `protoc` rather than `pb`'s uniform hyphenated verb-and-noun CLI conventions (`docs/specs/cli.md`):

1. `pb lint`, `pb breaking`, and `pb check` expose `--error-format text|json` (a `buf lint --error-format` carryover), even though `lint` and `breaking` emit both `warning`- and `error`-severity diagnostics and the flag selects the diagnostic output serialization format (`text` vs `json`).
2. `pb` exposes `-I`'s long flag as `--proto_path` (with an underscore, inherited from `protoc --proto_path` where every other `pb` multi-word flag uses hyphens such as `--exclude-imports`, `--exclude-source-info`, `--allow-unknown`, and `--plugin-override`).

## Resolution

1. Rename `--error-format` to `--format` (`text` default, `json`) across `pb lint`, `pb breaking`, and `pb check`.
2. Rename `-I`'s long flag from `--proto_path` to `--include` (`-I, --include`) across every subcommand that accepts manifest-free include roots, and record both flags in `docs/specs/cli.md` (`REQ-cli-command-surface`).
