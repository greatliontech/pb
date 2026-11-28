# Redundant `ignore_only` waiver map in `pb.yaml`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunk 1.

## Defect

`pb.yaml` (`docs/specs/config.md` `REQ-cfg-manifest-schema`, `docs/specs/checking.md` `REQ-rule-suppressions`) currently accepts two distinct configuration surfaces expressing the exact same `(rule selector, path glob)` suppression relation inside `lint` and `breaking`:

1. `ignore`: list of path globs (`"foo/**"`) or rule-scoped path-glob mappings (`{paths: ["foo/**"], rules: ["buf:FIELD_LOWER_SNAKE_CASE"]}`).
2. `ignore_only`: map from rule selector to list of path globs (`buf:FIELD_LOWER_SNAKE_CASE: ["foo/**"]`), inherited directly from Buf's `buf.yaml` `ignore_only` before `ignore` entries carried `rules`.

Maintaining both spellings duplicates parser validation (`internal/config/manifest.go`), canonical YAML formatting (`internal/format/yaml.go`), suppression evaluation (`internal/check/eval.go`, `internal/check/baseline.go`), and LSP schema completion (`internal/lsp/intelligence.go`) without adding expressive power.

## Resolution

1. Remove `ignore_only` from `pb.yaml`'s `lint` and `breaking` schemas (`REQ-cfg-manifest-schema`, `REQ-rule-suppressions`), leaving `ignore` (`"<glob>"` or `{paths: [...], rules: [...]}`) as the sole configuration waiver surface alongside inline `// pb:ignore <RULE>` comments.
2. Update `pb migrate` (`REQ-mig-rules-and-comments`, `internal/migrate`) to translate legacy `buf.yaml` `ignore_only` maps into canonical rule-sorted `ignore: [{paths: [...], rules: ["buf:<ID>"]}]` entries.
