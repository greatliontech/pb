# Hardcoded Buf `managed:` heuristics in `generate.overrides`

Lands: `docs/plans/first-principles-and-protoc-go.md` Chunk 2.

## Defect

`generate.overrides` (`docs/specs/generation.md` `REQ-codegen-overrides`, `internal/gen/request.go` `DeriveFileOption`) embeds Buf's opinionated `buf.gen.yaml` `managed:` heuristics inside `pb`'s runtime code-generation engine under `prefix` and `suffix` keys:

- `go_package` with `prefix` unconditionally appends Buf's `;orderv1` package-alias suffix whenever the `.proto` package ends in a Buf-defined version segment (`v1`, `v1alpha1`, `v2beta1`, etc.), making standard Go import paths without `;pkgver` aliases unrepresentable via `prefix`.
- `java_outer_classname` PascalCases the `.proto` filename *including* the `.proto` extension (`order.proto` -> `OrderProto`), matching Buf's managed rule rather than `protoc`'s native outer-class rule.
- `objc_class_prefix` hardcodes Buf's version-segment stripping, 3-character `X` padding, and `GPB -> GPX` substitution.
- `php_namespace` and `php_metadata_namespace` embed Buf's PHP keyword/reserved-class tables inside `internal/gen`.

Meanwhile, `pb` already embeds the pure, cost-bounded `celEnv: 1` engine (`internal/check`) with `file` descriptor access and pure helpers (`dir`, `words`, `case`, `options`, `syntax`, `features`).

## Resolution

1. Remove `prefix`, `suffix`, and `DeriveFileOption` (along with its Buf version-segment and PHP keyword helpers) from `generate.overrides`.
2. Give each `generate.overrides` entry exactly three mutually exclusive modes over `target: file`:
   - `value`: exact literal scalar or custom-extension assignment,
   - `cel`: bounded-cost `celEnv: 1` expression evaluated per matched non-WKT file (`target: file`), returning either a scalar compatible with the target file option or `optional_type(<scalar>)` where `optional.none()` leaves the file's option untouched,
   - `preserve: true`: restores the `.proto` file's authored option value over narrower paths.
3. Update `pb migrate` (`REQ-mig-generation`, `internal/migrate/gen.go`) to translate legacy `buf.gen.yaml` `managed:` rules into explicit `value`, `cel`, and `preserve: true` `generate.overrides` entries so migrated projects preserve exact output while keeping `pb` free of hardcoded Buf heuristics.
