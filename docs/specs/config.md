# pb — configuration and project file topology

`pb` governs projects through two files at the project root (`pb.yaml` and `pb.lock`), plus `pb.work` only when composing a multi-project workspace, `*.rules.yaml` for CEL rulesets, and machine-scoped `pb/config.yaml` for host settings. Every YAML contract file parses strictly and re-emits deterministically.

## Strict YAML contract rules

**REQ-cfg-strict-yaml** (wire): Every `pb` YAML file (`pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, and machine `config.yaml`) MUST be valid UTF-8 YAML containing a single mapping document and rejecting anchors, aliases, merge keys (`<<`), explicit YAML tags, non-string mapping keys, duplicate mapping keys, unknown keys for its schema, NUL bytes, and unquoted YAML null spellings (`null`, `Null`, `NULL`, `~`).

**REQ-cfg-canonical-emission** (behavior): Tooling that writes `pb.yaml`, `pb.work`, `pb.lock`, or `*.rules.yaml` MUST emit UTF-8 with `\n` line endings, two-space block indentation, keys in the schema's canonical order, map entries sorted in raw-byte key order unless ordered by declaration semantics, plain scalars wherever every YAML 1.1/1.2 schema reads the plain token back as identical text without numeric/boolean/null coercion and double-quoted scalars otherwise, and byte-identical output on re-emission.

## Project manifest (`pb.yaml`)

**REQ-cfg-manifest-schema** (wire): `pb.yaml` MUST accept only the optional top-level keys `module` (a valid module path string; omitted for non-published consumer manifests), `root` (a single clean relative subdirectory path without leading `/`, `.`, `..`, backslashes, or control bytes, defaulting to `.` and permitted only when `module` is set), `deps` (map of module path to SemVer release or pseudo-version), `replace` (map of module path to either a local directory path or `<module-path>@<version>`), `lint` (`{inputs, rulesets, enable, exclude, severity, params, ignore, ignore_only, disallow_comment_ignores}`), `breaking` (`{against, inputs, rulesets, enable, exclude, severity, params, ignore, ignore_only}`), `generate` (`{inputs, clean, plugins, overrides, jobs}` where each entry in `jobs.<name>` accepts `{inputs, clean, plugins, overrides}`), and `trust` (`{posture, allow_local, min_tier, modules, plugins}`).

**REQ-cfg-external-projection** (invariant): Loading `pb.yaml` from any fetched external dependency or `module@version` replacement MUST project and validate only `{module, root, deps}`, ignoring authoring-only top-level sections (`replace`, `lint`, `breaking`, `generate`, `trust`) and preserving forward compatibility without allowing external dependencies to inject replacements, check policy, generation recipes, or trust overrides into consumers.

## Workspace file (`pb.work`)

**REQ-cfg-work-schema** (wire): `pb.work` MUST accept only `use` (a non-empty list of unique clean relative directory paths within the workspace root, admitting `.` and subdirectories containing `pb.yaml` with or without `module`), optional `replace` (same grammar as `pb.yaml` `replace`), and optional `trust` (same grammar as `pb.yaml` `trust`), owning zero `.proto` files, zero `deps`, zero check configuration, and zero generation jobs directly.

**REQ-cfg-discovery** (behavior): Project discovery from a starting directory MUST walk upward to the nearest ancestor containing `pb.work` (establishing a workspace resolution root when the starting directory is the workspace root or inside a declared `use` member, and refusing an unreferenced sibling module beneath `pb.work`), or, absent an enclosing `pb.work`, the nearest ancestor containing `pb.yaml` (establishing a standalone resolution root); a directory holding both `pb.work` and `pb.yaml` is valid only when `.` appears in `pb.work`'s `use` list.

## Lockfile (`pb.lock`)

**REQ-cfg-lock-schema** (wire): `pb.lock` lives solely beside the active resolution root (`pb.work` in a workspace, else `pb.yaml`) and MUST contain `version` as the unquoted decimal integer token `1` (rejecting quoted `"1"`, `'1'`, `1.0`, `01`, or signed forms), optional `modules` (sorted by `path` then `version`, each carrying `path`, `version`, `digest` as `h1:<base64-sha256>`, optional `modfile` as `sha256:<hex>`, and `provenance`), optional `rulesets` (same entry schema as `modules`, pinned independently of the `.proto` build list while sharing digest identity if the same `path@version` appears in `modules`), and optional `plugins` (sorted by `ref` then `scheme`, each carrying `ref` without `@digest`, `scheme: oci`, `digest` as `sha256:<hex>`, and `provenance`).

## Rule files (`*.rules.yaml`)

**REQ-cfg-rules-schema** (wire): Each `*.rules.yaml` file MUST contain `celEnv` as the unquoted positive integer `1`, optional `imports` (`[{path, version, alias}]` where `version` is omitted only when `path` resolves to a local directory or workspace/replaced module), optional `functions` (`[{name, params: [{name, type}], returns, cel}]`), and `rules` (`[{id, kind, target, severity, tags, params, cel, message, fix}]` where `kind` is `lint` or `breaking`, `target` is one of `set`, `package`, `file`, `message`, `field`, `extension`, `oneof`, `enum`, `enum-value`, `service`, or `method`, `severity` is `error` or `warning`, `params` declares typed rule parameters `[{name, type, default}]`, `message` is a static single-line string or `{cel: <expr>}`, and `fix` declares optional deterministic text replacements).

## Machine configuration (`pb/config.yaml` and environment)

**REQ-cfg-machine-settings** (behavior): Machine-scoped settings (`proxy` / `PBPROXY`, `noproxy` / `PBNOPROXY`, `cache` / `PBCACHE`, `trusted_root` / `PBTRUSTEDROOT`, `netrc` / `PBNETRC`, `ssh` / `PBSSH`, `runner` / `PBRUNNER` / `--runner` accepting `auto` default, `native`, `docker`, or `podman`, and `plugin_pull` / `PBPLUGINPULL` accepting `if-not-present` default, `always`, or `never`) MUST resolve strictly by layer — explicit CLI flag over non-empty environment variable over `pb/config.yaml` under the platform user config directory (`$XDG_CONFIG_HOME/pb/config.yaml` or `~/.config/pb/config.yaml` on Linux, `Application Support/pb/config.yaml` on macOS, `%AppData%\pb\config.yaml` on Windows) over built-in default — resolving relative path values in `config.yaml` against `config.yaml`'s own directory and rejecting unknown keys, invalid setting values, or empty string values in `config.yaml` naming the layer and key.
