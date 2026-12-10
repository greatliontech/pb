# `pb` CLI Reference

`pb` ships as a single static `CGO_ENABLED=0` binary across `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, and `windows/arm64` with zero runtime daemon, C++ `protoc`, host `git`/`ssh`/`cosign`, or telemetry/update-check requirements (outside sandboxed plugin execution, such as opt-in `local:` / `--plugin-override` plugins, macOS `sandbox-exec`, or `docker`/`podman` on container fallback, only user-configured Git/Docker credential helpers are ever spawned as host subprocesses).

## Contents

- [Synopsis](#synopsis) · [Target Resolution, Streams, and Exit Codes](#target-resolution-streams-and-exit-codes) · [Machine Settings & Environment Variables](#machine-settings--environment-variables)
- **Project & Migration**: [`pb init`](#pb-init) · [`pb migrate`](#pb-migrate) · [`pb fmt`](#pb-fmt)
- **Schema & Payloads**: [`pb build`](#pb-build) · [`pb export`](#pb-export) · [`pb convert`](#pb-convert) · [`pb ls-files`](#pb-ls-files)
- **Checks & Rule Testing**: [`pb lint`](#pb-lint) · [`pb breaking`](#pb-breaking) · [`pb check`](#pb-check) · [`pb test`](#pb-test)
- **Generation & Plugins**: [`pb generate`](#pb-generate) · [`pb plugin build`](#pb-plugin-build) · [`pb plugin push`](#pb-plugin-push)
- **Dependencies**: [`pb dep get`](#pb-dep-get) · [`pb dep update`](#pb-dep-update) · [`pb dep outdated`](#pb-dep-outdated) · [`pb dep tidy`](#pb-dep-tidy) · [`pb dep download`](#pb-dep-download) · [`pb dep verify`](#pb-dep-verify) · [`pb dep graph`](#pb-dep-graph) · [`pb dep why`](#pb-dep-why)
- **Editor & Maintenance**: [`pb lsp`](#pb-lsp) · [`pb clean`](#pb-clean) · [`pb version`](#pb-version) · [`pb completion`](#pb-completion)

## Synopsis

```text
pb <command> [subcommand] [flags] [arguments...]
```

Every command accepts `-h` / `--help` to print usage, flag descriptions, and copy-pastable examples. Pass `pb --version` / `pb -v` (or `pb version`) to print the installed binary version.

---

## Target Resolution, Streams, and Exit Codes

### Default Targets

When positional `[targets...]` (or `[paths...]` on `pb fmt`) are omitted:

| Command(s) | Default Target |
| :--- | :--- |
| `pb fmt` | `.` (the current working directory subtree, walking `.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`, and `*.test.yaml`, and formatting machine `pb/config.yaml` only when named explicitly) |
| `pb build`, `pb generate`, `pb lint`, `pb breaking`, `pb check`, `pb test`, `pb export <dir>`, `pb ls-files` | Enclosing module when inside a `pb.yaml` module, all declared `use` members when invoked at a `pb.work` workspace root, or `.` resolved under `-I` / `--include` roots in manifest-free mode |

When explicit `[targets...]` are supplied, each target may be a `.proto` file path, a directory subtree, or (in a `pb.work` workspace) a member directory.

### Standard Streams and Exit Codes

- **`stdout`**: Primary command artifacts only (`FileDescriptorSet` bytes from `pb build -o -`, transcoded payloads from `pb convert -o -`, formatted source from `pb fmt`, drift summaries, unified diffs, and NDJSON drift records from `pb generate --check` / `-d`, NDJSON findings from `--format json`, file listings from `pb ls-files`, graph/chain/outdated output from `pb dep graph` / `pb dep why` / `pb dep outdated`, digests from `pb plugin build` / `pb plugin push`, migration summaries from `pb migrate`, and JSON-RPC frames from `pb lsp`).
- **`stderr`**: Human-readable lint/breaking findings (`--format text`), rule test failures, and `pb: <error>` failure messages.
- **Exit `0`**: Command succeeded. `pb lint`, `pb breaking`, and `pb check` exit `0` when zero `error`-severity findings remain after suppressions, even if `warning` findings are emitted. `pb migrate` exits `0` only when zero unmapped `!!` facts remain.
- **Exit `1`**: Compilation error, configuration/schema error, lockfile drift under `--locked`, provenance or digest verification failure, unsuppressed `error`-severity finding, failed `pb test` assertion, unformatted file under `pb fmt --check` / `--exit-code`, generated output drift under `pb generate --check`, or unmapped `!!` fact during `pb migrate`.

### Common Flags Across Schema, Check, and Generation Commands

Commands that load a Protobuf world (`build`, `export`, `convert`, `ls-files`, `lint`, `breaking`, `check`, `test`, `generate`, and `lsp`) share a consistent flag vocabulary:

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file overriding directory-discovered `pb.yaml` (disables automatic `pb.lock` writes). |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). Fails closed when two roots provide the same non-WKT import path, while standard `google/protobuf/*.proto` Well-Known Types always resolve from `pb`'s embedded bundle first. |
| `--locked` | — | `bool` | `false` | Fail closed if `pb.lock` is missing, incomplete, or out of date with `pb.yaml` / `pb.work`. Forbids lockfile drift/mutation, **not** network I/O on a cold cache: combine with `PBPROXY=off PBPLUGINPULL=never` to block module, ruleset, and OCI plugin fetches (and avoid remote `.git#<ref>` breaking baselines for strictly air-gapped runs). Accepted on `pb ls-files` for CLI consistency, though `ls-files` always runs offline over local owned files without checking external deps or `pb.lock`. Omitted on `pb lsp`, whose passive evaluation always runs strictly offline. |

#### Network & Lockfile Behavior Summary

- **Strictly offline (`0` network I/O always)**: `pb init`, `pb fmt`, `pb ls-files`, `pb dep verify` *(requires a populated `PBCACHE`)*, `pb lsp` *(passive evaluation, while explicit `pb.dep.tidy` / `pb.dep.download` Code Actions fetch on demand)*, `pb clean`, `pb version`, `pb completion`, `pb convert --descriptor-set`, and `pb plugin build` without `--base`.
- **Read-only upstream query (no manifest, lockfile, or cache writes)**: `pb dep outdated` queries Git origins/proxies for direct modules and external rulesets (failing closed under `PBPROXY=off`) and OCI registry tag listings for version-tagged OCI plugins (failing closed under `PBPLUGINPULL=never`) without modifying `pb.yaml`, `pb.work`, `pb.lock`, or `PBCACHE`.
- **Without `--locked` on a cold cache**: `pb build`, `pb export`, `pb convert`, `pb test`, `pb dep graph`, and `pb dep why` auto-fetch uncached dependencies into `PBCACHE` without modifying `pb.lock`. `pb lint`, `pb breaking`, and `pb check` auto-fetch and write/update `pb.lock` when loading external rulesets, and `pb generate` auto-fetches and writes/updates `pb.lock` for any external modules or OCI plugins (unless `--config`, `--plugin-override`, `--check`, or `-d` / `--diff` is passed).
- **With `--locked` on a cold cache**: Commands verify against `pb.lock` and still download pinned digests absent from `PBCACHE`. Add `PBPROXY=off PBPLUGINPULL=never` to block module, ruleset, and OCI plugin network fetches (and use a local Git ref, `pinned`, local directory, or `.binpb` instead of a remote `.git#<ref>` breaking baseline for strictly air-gapped runs).

---

## Command Reference

### `pb init`

```text
pb init [<module-path>]
```

Write a canonical `pb.yaml` in the current directory. When `<module-path>` is omitted, `pb` inspects the enclosing Git repository's `origin` remote URL (`https://`, `ssh://`, or SCP `user@host:repo.git`) and relative worktree subdirectory to derive `<host>/<owner>/<repo>[/<subpath>]`. Fails if `pb.yaml` already exists in the current directory.

```sh
pb init
pb init github.com/acme/orders
```

---

### `pb migrate`

```text
pb migrate [flags]
```

Perform a deterministic one-shot conversion of Buf `v1`, `v1beta1`, and `v2` configuration files (`buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen.yaml`, and `buf.gen.*.yaml`) into `pb.yaml` and `pb.lock` (creating `pb.work` only when migrating multiple modules).

Single-module repositories (including v2 configurations with a single `modules: [{path: proto}]` entry) emit a single root `pb.yaml` using `root: <subdir>` without `pb.work`. Buf lint and breaking rules translate onto `github.com/greatliontech/buf-rules`, managed mode translates onto `generate.overrides`, BSR dependencies and remote plugins map onto Git origins and OCI plugin references (or explicit `--dep` / `--plugin` overrides), `// buf:lint:ignore` comments rewrite to `// pb:ignore`, and `pb dep tidy` runs automatically. Prints deterministic `<buf key> -> <pb form>`, `<buf key> !! <reason>`, and `<path> -> written` lines to `stdout`, and exits `1` if any `!!` fact remains. Note that `pb migrate` is not a dry run: `buf.*` files are preserved unless `--remove-buf` succeeds cleanly with zero `!!` facts, but `pb.yaml`/`pb.work` and rewritten `.proto` comments (unless `--no-rewrite-comments` is set) are written to disk even on exit `1`.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--dir <dir>` | `string` | `""` | Directory containing Buf configuration, relative to the working directory. |
| `--module <path>` | `string` | `""` | Explicit `pb` module path of the migrated project (defaults to deriving from Git `origin`). |
| `--dep <bsr>=<path>[@<version>]` | `string[]` | `[]` | Override BSR dependency module mapping (repeatable). |
| `--plugin <bsr>=<ref>` | `string[]` | `[]` | Override BSR plugin mapping to `<registry>/<repo>:<tag>` (repeatable). |
| `--no-rewrite-comments` | `bool` | `false` | Leave `// buf:lint:ignore` source comments untouched instead of rewriting to `// pb:ignore`. |
| `--remove-buf` | `bool` | `false` | Delete migrated `buf.*` files when migration and `pb dep tidy` succeed with zero `!!` facts. |

```sh
pb migrate --remove-buf
pb migrate --dir proto \
  --dep buf.build/acme/common=github.com/acme/common@v1.4.0 \
  --plugin buf.build/acme/custom=ghcr.io/acme/protoc-gen-custom:v1.0.0
```

---

### `pb build`

```text
pb build [flags] [targets...]
```

Compile target `.proto` schemas (`proto2`, `proto3`, and Editions `2023`..`2026`) and their transitive import closure in pure Go into a topologically ordered, deterministic binary `google.protobuf.FileDescriptorSet`. Strips `RETENTION_SOURCE` options by default unless `--retain-options` is passed. Running bare `pb build` writes raw binary bytes to `stdout`. Pass `-o <file>` or `-o - > /dev/null` for compile-only checks.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--output <path>` | `-o` | `string` | `"-"` | Output `FileDescriptorSet` path (`-` writes raw binary bytes to `stdout`). For file paths, the parent directory must exist. |
| `--exclude-imports` | — | `bool` | `false` | Omit transitive import descriptors outside the target entries. |
| `--exclude-source-info` | — | `bool` | `false` | Omit `SourceCodeInfo` spans and comments from output descriptors. |
| `--retain-options` | — | `bool` | `false` | Retain `RETENTION_SOURCE` options in output descriptors. |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb build -o descriptors.binpb
pb build -I proto --retain-options -o api.binpb
```

---

### `pb generate`

```text
pb generate [flags] [targets...]
```

Compile `generate.inputs` (or repeatable `--job <name>` under `generate.jobs.<name>`, or `--all-jobs` to run default `generate` when `plugins` is non-empty followed by `generate.jobs.*` in lexical order), apply declarative and `celEnv: 1` file-option `overrides` in declaration order, verify OCI plugin manifest-list digests and cryptographic provenance against `pb.lock` and `trust` policy, run each plugin inside a networkless OS sandbox (or container fallback), splice `@@protoc_insertion_point` patches, validate output paths and case-folding collisions, and commit generated files atomically inside `os.Root`.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--job <name>` | — | `string[]` | `[]` | Execute named generation job `generate.jobs.<name>` in flag order instead of top-level `generate` (repeatable, mutually exclusive with `--all-jobs`, rejecting empty, duplicate, or undefined names). |
| `--all-jobs` | — | `bool` | `false` | Run top-level `generate` (when `plugins` is non-empty) followed by all `generate.jobs.*` in lexical order (mutually exclusive with `--job`). |
| `--check` | — | `bool` | `false` | Verify generated files match disk without writing output files or modifying `pb.lock` (prints `<kind>\t<path>` drift lines to `stdout` under `--format text` unless `-d` is also passed, or NDJSON under `--format json`, and exits `1` on drift). |
| `--diff` | `-d` | `bool` | `false` | Print unified diffs of generated output changes to `stdout` (or include `diff` in `--format json` records) without writing output files or modifying `pb.lock` (exits `0` unless `--check` is also set). |
| `--format <fmt>` | — | `string` | `"text"` | Drift output format when `--check` or `-d`/`--diff` is set: `text` (default) or `json` (NDJSON records `{path, abs_path, kind, binary, line, diff}` on `stdout`, rejected without `--check` or `-d`). |
| `--plugin-override <ref>=<target>` | — | `string[]` | `[]` | Substitute local executable or OCI Image Layout directory for `<ref>` in this invocation without modifying `pb.lock` (repeatable). |
| `--runner <mode>` | — | `string` | `""` | Execution backend override: `auto`, `native`, `docker`, or `podman` (overrides `PBRUNNER` and `pb/config.yaml` `runner`). |
| `--plugin-pull <policy>` | — | `string` | `""` | OCI image pull policy override: `if-not-present`, `always`, or `never` (overrides `PBPLUGINPULL` and `pb/config.yaml` `plugin_pull`). |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb generate
pb generate --check -d --locked
pb generate --check -d --format json --locked
pb generate --job go --job ts --locked --plugin-pull never
pb generate --all-jobs --locked
pb generate --plugin-override ghcr.io/acme/protoc-gen-go:v1.0.0=./bin/protoc-gen-go
```

---

### `pb lint`

```text
pb lint [flags] [targets...]
```

Evaluate configured top-level `rulesets` (local directories or external modules) over target `.proto` schemas (zero rules run when no rulesets are imported). Emits sorted single-line diagnostics (`path:line:col: severity RULE: message`) to `stderr` under `--format text`, or newline-delimited JSON objects (`{rule, severity, message, path, line, column, end_line, end_column}`) to `stdout` under `--format json`.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--fix` | — | `bool` | `false` | Converge deterministic rule `fix` edits iteratively in memory (up to 8 passes), re-verify `.proto` syntax and compilation, and write modified files atomically in place. |
| `--format <fmt>` | — | `string` | `"text"` | Diagnostic output format: `text` (`stderr`) or `json` (NDJSON on `stdout`). |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb lint
pb lint --fix
pb lint --locked --format json
```

---

### `pb breaking`

```text
pb breaking [flags] [targets...]
```

Compare current `.proto` schemas against a baseline schema (`--against` or `breaking.against` in `pb.yaml`, failing closed if neither is set). Findings on declarations deleted from the candidate schema carry `[base]` (`"base": true` in JSON) at their baseline source coordinates.

#### Baseline Disambiguation (`--against` / `breaking.against`)

`pb` disambiguates `<ref>` deterministically in this exact order:

1. **`.binpb` file** (ends in `.binpb`): pre-compiled binary `FileDescriptorSet`.
2. **`pinned`**: exact version of the enclosing module recorded in `pb.lock` (never queries remote origins).
3. **Remote module release** (`<module-path>@<version>`): fetched and provenance-verified via `pb`'s module client.
4. **Local directory** (starts with `./`, `../`, `/`, `\`, or `<drive>:\`): sibling or checkout directory on disk.
5. **Remote Git ref** (`<https-or-ssh-url>.git#<ref>[,subdir=<rel>]`): shallow in-process `git-go` fetch over `https://`, `ssh://`, SCP `user@host:repo.git`, or `file://` (honoring `PBSSH`, `.netrc`, Git credential helpers, and SSH agents/keys, with optional `,subdir=<rel>` targeting a repository subdirectory).
6. **Local Git revision** (`main`, `HEAD~1`, `v1.2.0`, commit OID): read directly in-process from the enclosing Git repository via `git-go`, reconstructing historical `pb.yaml` / `pb.lock` context when present.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--against <ref>` | — | `string` | `""` | Baseline schema reference overriding `breaking.against` in `pb.yaml`. |
| `--format <fmt>` | — | `string` | `"text"` | Diagnostic output format: `text` (`stderr`) or `json` (NDJSON on `stdout`). |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
# 1. Pre-compiled .binpb descriptor set
pb breaking --against ./baseline.binpb

# 2. Exact module version pinned in pb.lock
pb breaking --against pinned

# 3. Remote module release (fetched & provenance-verified)
pb breaking --against github.com/acme/orders@v1.2.0

# 4. Local sibling checkout directory
pb breaking --against ../orders-v1

# 5. Remote Git ref (shallow-clone friendly; optional ,subdir=<rel>)
pb breaking --locked --against https://github.com/acme/orders.git#main
pb breaking --locked --against https://github.com/acme/monorepo.git#main,subdir=apis/orders

# 6. Local Git revision
pb breaking --against main
```

---

### `pb check`

```text
pb check [flags] [targets...]
```

Unified schema gate: runs `lint` rules and, whenever `--against` is passed or `breaking.against` is configured in `pb.yaml`, `breaking` rules in a single command. Runs `lint` alone when no baseline is configured.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--against <ref>` | — | `string` | `""` | Baseline schema reference for breaking-change checks. |
| `--format <fmt>` | — | `string` | `"text"` | Diagnostic output format: `text` (`stderr`) or `json` (NDJSON on `stdout`). |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb check
pb check --locked --against origin/main
```

---

### `pb fmt`

```text
pb fmt [flags] [paths...]
```

Format `.proto` files (`proto2`, `proto3`, and Editions `2023`..`2026`) and `pb` YAML contract files (`pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and explicit `pb/config.yaml` paths) into zero-configuration canonical form while preserving comments. Other `*.yaml`/`*.yml` files in your repository (such as CI workflows or Kubernetes manifests) are ignored during directory walks.

With no `-w`, `-d`, `--check`, or `--exit-code` flags:
- `-` (`stdin` with `--stdin-name <name>`): writes formatted canonical output to `stdout`.
- File or directory arguments (including single files and default `.`): prints paths of files that differ from canonical format to `stdout` and exits `0` (pass `--check` / `--exit-code` to exit `1`). `pb.lock` is rejected because `pb dep` writes canonical lockfiles automatically.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--write` | `-w` | `bool` | `false` | Rewrite unformatted files atomically in place. |
| `--diff` | `-d` | `bool` | `false` | Print unified diffs of formatting changes to `stdout`. |
| `--exit-code` | — | `bool` | `false` | Exit `1` if any target file is not canonically formatted. |
| `--check` | — | `bool` | `false` | Alias for `--exit-code`. |
| `--stdin-name <name>` | — | `string` | `""` | Logical filename (`.proto`, `pb.yaml`, `pb.work`, `foo.rules.yaml`, `foo.test.yaml`, or `pb/config.yaml`) when formatting `-` from `stdin`. |

```sh
pb fmt -w
pb fmt --check -d
pb fmt --stdin-name pb.yaml - < pb.yaml
```

---

### `pb test`

```text
pb test [flags] [targets...]
```

Discover and execute declarative `*_test.proto` inline-expectation fixtures (`// pb:test rules:` + `// want ...`) and `*.test.yaml` rule test suites paired with local `*.rules.yaml` files under the target. Prints `ok	<N> passed` to `stdout` on success, or detailed mismatch diagnostics to `stderr` with exit status `1`.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--rule <id>` | — | `string[]` | `[]` | Filter execution to specific rule ID(s) (repeatable). |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb test
pb test --rule ENUM_ZERO_UNSPECIFIED ./rules
```

---

### `pb export`

```text
pb export <dir> [flags] [targets...]
```

Verify compilation of the active `.proto` closure and materialize `.proto` files at their canonical import paths inside `<dir>` (`<dir>` must be non-existent with an existing parent directory, or an empty directory, and must lie outside owned module/workspace directories). Writes the target's non-WKT `.proto` import closure (owned files plus imported dependency files, minus `--exclude`) by default, or all non-WKT `.proto` files across owned and build-list dependency modules (including unimported files) when `--all` is set.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--all` | — | `bool` | `false` | Materialize all non-WKT `.proto` files across owned and dependency modules. |
| `--exclude <module-path>` | — | `string[]` | `[]` | Exclude non-replaced external dependency module path from export (repeatable). |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb export ../exported-proto
pb export ../exported-proto --all --exclude github.com/googleapis/googleapis
```

---

### `pb convert`

```text
pb convert --type <fqn> --from <enc> --to <enc> [flags] [targets...]
```

Transcode a Protobuf message payload between binary wire format (`bin`), canonical ProtoJSON (`json`), and `textproto` using an isolated dynamic descriptor registry built from the active project or `--descriptor-set` (including custom extensions and `google.protobuf.Any` resolution). Rejects unknown fields by default unless `--allow-unknown` is set.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--type <fqn>` | — | `string` | *(required)* | Fully qualified Protobuf message name (e.g., `acme.orders.v1.Order`). |
| `--from <enc>` | — | `string` | *(required)* | Input payload encoding: `bin`, `json`, or `textproto`. |
| `--to <enc>` | — | `string` | *(required)* | Output payload encoding: `bin`, `json`, or `textproto`. |
| `--input <path>` | — | `string` | `"-"` | Input payload file path (`-` reads `stdin`). |
| `--output <path>` | `-o` | `string` | `"-"` | Output payload file path (`-` writes `stdout`). |
| `--descriptor-set <path>` | — | `string` | `""` | Use a pre-compiled `FileDescriptorSet` (`.binpb`) instead of compiling `.proto` sources. |
| `--allow-unknown` | — | `bool` | `false` | Discard unknown fields during decoding instead of failing closed. |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb convert --type acme.orders.v1.Order --from json --to bin < order.json > order.bin
pb convert --descriptor-set api.binpb --type acme.orders.v1.Order --from bin --to json --input order.bin
```

---

### `pb ls-files`

```text
pb ls-files [flags] [targets...]
```

Print all owned `.proto` files in the target module, workspace, or manifest-free include roots to `stdout`, one path per line in deterministic lexical order.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |
| `--locked` | — | `bool` | `false` | Accepted for CLI consistency (`pb ls-files` only reads local owned `.proto` files and never resolves external dependencies or `pb.lock`). |

```sh
pb ls-files
pb ls-files proto/acme/v1
```

---

### `pb dep`

Manage `.proto` module dependencies, external CEL ruleset pins, OCI codegen plugin pins, and `pb.lock` using pure Minimal Version Selection (MVS) and offline cryptographic provenance verification.

#### `pb dep get`

```text
pb dep get <module>[@<version|latest|branch|commit|none>]...
```

Add, upgrade, explicitly downgrade (lowering owned `deps` requirements whose floor exceeds the requested version), or remove (`<module>@none`) `.proto` module dependencies in `pb.yaml` and update `pb.lock`. Unversioned `<module>` defaults to `@latest` (highest non-prerelease SemVer tag, else highest prerelease tag, else default-branch `HEAD` pseudo-version). Branch names and commit hashes resolve to one of the three canonical pseudo-version forms (`v0.0.0-YYYYMMDDHHMMSS-<12hex>`, `vX.Y.(Z+1)-0.YYYYMMDDHHMMSS-<12hex>`, or `vX.Y.Z-<pre>.0.YYYYMMDDHHMMSS-<12hex>`).

```sh
pb dep get github.com/bufbuild/protovalidate/proto/protovalidate@latest
pb dep get github.com/acme/common@main
pb dep get github.com/acme/legacy@none
```

#### `pb dep update`

```text
pb dep update [<module|ruleset|plugin-ref>[@<version>]...]
```

With no arguments, advance all direct `deps` modules and external `rulesets` strictly forward to their highest available release versions (never downgrading an already-higher requirement) and re-resolve all declared OCI plugin tag references from their remote registries using `plugin_pull: always`, reconciling `pb.lock` while enforcing no-downgrade provenance holds (refusing silent digest re-tags or drops from verified provenance to `none`). With explicit arguments, update only the named module(s), ruleset(s), or OCI plugin tag reference(s) (`<registry>/<repo>:<tag>`), explicitly authorizing digest/provenance rotation for those targets in `pb.lock`.

```sh
pb dep update
pb dep update ghcr.io/acme/protoc-gen-go:v1.36.0
```

#### `pb dep outdated`

```text
pb dep outdated [--all] [--format <text|json>]
```

Query upstream Git origins/proxies and OCI plugin registries read-only to report newer available versions for direct `.proto` modules, external rulesets, and version-tagged OCI codegen plugins without modifying `pb.yaml`, `pb.work`, `pb.lock`, or `PBCACHE`. At a `pb.work` root, all `use` members are checked. Inside a workspace member directory, only that active member is checked. Owned workspace siblings, replaced modules and rulesets, local rulesets, local plugins, and non-version OCI plugin tags (such as `:latest`) are skipped, and entries already at or ahead of the latest release (such as newer prereleases or pseudo-versions) are never flagged as outdated.

By default only outdated entries are written to `stdout` (empty `stdout` when everything is up to date), exiting `0` on success regardless of whether outdated entries exist and non-zero only on invalid configuration or upstream/offline query errors (`PBPROXY=off` blocks module and ruleset lookups, and `PBPLUGINPULL=never` blocks version-tagged OCI plugin lookups). With `--format json`, each line on `stdout` is an NDJSON object with fields `{"kind":"module"|"ruleset"|"plugin","name":"...","current":"...","latest":"...","outdated":true|false}` (`latest` is omitted when an OCI plugin repository has no published stable `v*` tag).

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--all` | `bool` | `false` | Include up-to-date dependencies alongside outdated entries. |
| `--format <fmt>` | `string` | `"text"` | Output format: `text` (aligned table on `stdout`) or `json` (NDJSON records on `stdout`). |

```sh
pb dep outdated
pb dep outdated --all
pb dep outdated --format json
```

#### `pb dep tidy`

```text
pb dep tidy [--locked]
```

Scan owned `.proto` imports across the project or workspace, promote directly imported transitive modules into `pb.yaml` `deps`, prune unused requirements and redundant transitive floors, verify provenance for all reachable modules, external rulesets, and OCI plugins, and write canonical `pb.yaml` and `pb.lock`. (Because `.proto` import paths do not embed Git repository domains, add brand-new external modules via `pb dep get` before running `pb dep tidy`.)

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--locked` | `bool` | `false` | Fail without mutating disk if `pb.yaml` or `pb.lock` would change. |

```sh
pb dep tidy
pb dep tidy --locked
```

#### `pb dep download`

```text
pb dep download [--locked]
```

Download and verify all declared modules, external rulesets, and OCI plugins into `PBCACHE` without pruning unused `deps` entries from `pb.yaml`.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--locked` | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb dep download --locked
```

#### `pb dep verify`

```text
pb dep verify
```

Verify offline (`0` network I/O) every cached module archive `h1:` digest, `pb.yaml` `modfile` digest, Git Merkle tree binding, OCI plugin image digest, and cryptographic provenance carrier against `pb.lock`, the active `trust` policy, and the compiled-in Sigstore `trusted_root.json` (or `PBTRUSTEDROOT`). Requires a populated `PBCACHE` (run `pb dep download --locked` first on a cold runner). Prints `all dependencies verified` on success.

```sh
pb dep verify
```

#### `pb dep graph`

```text
pb dep graph [--locked]
```

Print all resolved MVS module requirement edges (`<from> <to>@<version>`) to `stdout` in deterministic lexical order.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--locked` | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb dep graph
pb dep graph --locked
```

#### `pb dep why`

```text
pb dep why [--locked] <module-path>
```

Print the shortest dependency chain from an owned root module to `<module-path>` in the resolved MVS build list.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--locked` | `bool` | `false` | Fail if `pb.lock` is missing or out of date. |

```sh
pb dep why github.com/acme/common
pb dep why --locked github.com/googleapis/googleapis
```

---

### `pb plugin`

Build and publish bit-for-bit reproducible multi-platform OCI plugin image indexes without a container daemon (`0755` executables, `0644` regular files, `0:0` UID/GID, zero timestamps, no symlinks, lexical `os/arch` index entries).

#### `pb plugin build`

```text
pb plugin build --out <dir> [flags]
```

Assemble per-platform rootfs directories (and optional digest-pinned `--base` images) into an OCI Image Layout directory at `--out <dir>`, printing the `sha256:<hex>` index digest to `stdout`.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--out <dir>` | `string` | *(required)* | Destination directory for the OCI Image Layout. |
| `--entrypoint <arg>` | `string[]` | `[]` | Plugin container entrypoint argument (repeatable, with `entrypoint[0]` marked `0755` automatically). |
| `--executable <path>` | `string[]` | `[]` | Additional rootfs file path marked `0755` executable, accepting `/bin/helper` or `bin/helper` (repeatable, since `entrypoint[0]` is marked automatically). |
| `--platform <os>/<arch>=<dir>` | `string[]` | `[]` | Per-platform rootfs directory mapping (repeatable). |
| `--base [<os>/<arch>=]<repo>@sha256:<hex>` | `string[]` | `[]` | Optional digest-pinned base image or multi-platform OCI index (repeatable, preserving all base layers beneath the appended plugin layer). Pass without `<os>/<arch>=` to apply one multi-platform index to every platform lacking a per-platform override. |

```sh
pb plugin build --out dist/oci \
  --entrypoint /protoc-gen-acme \
  --platform linux/amd64=dist/linux_amd64 \
  --platform darwin/arm64=dist/darwin_arm64
```

#### `pb plugin push`

```text
pb plugin push <ref> [flags]
```

Build and push a multi-platform OCI plugin image index (or push an existing OCI Image Layout directory via `--from <dir>`) to `<registry>/<repo>:<tag>`, authenticating via `ocifs`'s keychain and printing `<ref>@sha256:<hex>` to `stdout`. Refuses to overwrite an existing remote tag that resolves to a different digest unless `--force` is passed.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--from <dir>` | `string` | `""` | Push an existing OCI Image Layout directory built by `pb plugin build` (mutually exclusive with build flags). |
| `--entrypoint <arg>` | `string[]` | `[]` | Plugin container entrypoint argument (repeatable, with `entrypoint[0]` marked `0755` automatically). |
| `--executable <path>` | `string[]` | `[]` | Additional rootfs file path marked `0755` executable, accepting `/bin/helper` or `bin/helper` (repeatable, since `entrypoint[0]` is marked automatically). |
| `--platform <os>/<arch>=<dir>` | `string[]` | `[]` | Per-platform rootfs directory mapping (repeatable). |
| `--base [<os>/<arch>=]<repo>@sha256:<hex>` | `string[]` | `[]` | Optional digest-pinned base image or multi-platform OCI index (repeatable, preserving all base layers beneath the appended plugin layer). Pass without `<os>/<arch>=` to apply one multi-platform index to every platform lacking a per-platform override. |
| `--force` | `bool` | `false` | Overwrite an existing remote tag even when pointing to a different digest. |

```sh
pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from dist/oci
pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from dist/oci --force
```

---

### `pb lsp`

```text
pb lsp [flags]
```

Start `pb`'s offline Language Server Protocol server over `stdio` (`Content-Length`-framed JSON-RPC 2.0) serving `.proto`, `pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml`. Passive evaluation reads only cached dependencies and live editor buffers without mutating `pb.lock`. See [Editor Integration (`pb lsp`)](../guides/editors-and-ci.md#1-language-server-pb-lsp) for the full feature table and editor configs.

| Flag | Short | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `--include <dir>` | `-I` | `string[]` | `[]` | Manifest-free include root directory (repeatable). |
| `--config <path>` | — | `string` | `""` | Explicit `pb.yaml` configuration file. |

```sh
pb lsp
pb lsp -I ./proto
```

---

### `pb clean`

```text
pb clean [--modcache] [--plugincache]
```

Evict cached module archives/WKTs and/or OCI plugin images and provenance carriers under `PBCACHE` while respecting active `ocifs` holds and cache lockfiles. Cleans **both** caches when neither flag is given. Concurrent `pb` builds, downloads, and `pb lsp` safely share `PBCACHE` via atomic content-addressed writes and `ocifs` holds. Avoid running `pb clean --modcache` while another `pb` process is actively reading the same cache.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--modcache` | `bool` | `false` | Clean only the module and Well-Known Types cache. |
| `--plugincache` | `bool` | `false` | Clean only the OCI plugin and provenance carrier cache. |

```sh
pb clean
pb clean --modcache
pb clean --plugincache
```

---

### `pb version`

```text
pb version
pb --version
pb -v
```

Print `pb <version>` to `stdout` (also available via the root version flags).

```sh
pb version
pb --version
pb -v
```

---

### `pb completion`

```text
pb completion <bash|zsh|fish|powershell>
```

Generate a shell tab-completion script for `bash`, `zsh`, `fish`, or `powershell` on `stdout`.

Completions run strictly offline (`0` network I/O) and provide context-aware suggestions for enum flag values (diagnostic formats, payload encodings, runners, pull policies, target platforms), typed file and directory arguments, `pb.work` workspace targets, `pb.yaml` jobs and OCI plugin references, `pb dep` and `pb export` module targets, local Git branches and tags, local `*.rules.yaml` rule IDs, and Protobuf message types.

```sh
source <(pb completion bash)
pb completion zsh > ~/.local/share/zsh/site-functions/_pb
```

---

## Machine Settings & Environment Variables

### Layer Precedence

Machine-scoped settings never appear in `pb.yaml` or `pb.work` (keeping repository manifests portable across developers and CI). Every setting resolves strictly in this order:

1. **CLI flag** (`--runner`, `--plugin-pull`)
2. **`PB*` environment variable** (when set and non-empty)
3. **Host `pb/config.yaml`** (`$XDG_CONFIG_HOME/pb/config.yaml` or `~/.config/pb/config.yaml` on Linux, `~/Library/Application Support/pb/config.yaml` on macOS, `%AppData%\pb\config.yaml` on Windows)
4. **Built-in default**

### `PB*` Environment Variables

| Environment Variable | `pb/config.yaml` Key | CLI Flag | Built-in Default | Values & Semantics |
| :--- | :--- | :--- | :--- | :--- |
| `PBPROXY` | `proxy` | — | `direct` | Comma-separated `https://` stateless module proxy URLs, `direct`, or `off`. Tried left-to-right, falling through to the next entry only on HTTP `404` or `410` (failing closed on transport, TLS, `5xx`, or digest/provenance errors). `off` forbids all network fetches. |
| `PBNOPROXY` | `noproxy` | — | `""` | Comma-separated module path-prefix globs (`github.com/acme/*`, `*.corp.internal`) that bypass `PBPROXY` and fetch directly from Git origins. |
| `PBCACHE` | `cache` | — | `<UserCacheDir>/pb` | Absolute directory for cached module `.zip` archives, WKTs, OCI plugin blobs/layouts, and verified provenance carriers (`$XDG_CACHE_HOME/pb` or `~/.cache/pb` on Linux, `~/Library/Caches/pb` on macOS, `%LocalAppData%\pb` on Windows). |
| `PBTRUSTEDROOT` | `trusted_root` | — | *(compiled-in Sigstore PGI)* | Path to a local Sigstore TUF `trusted_root.json` for private Fulcio/Rekor/TSA instances or out-of-band public root rotations (`pb` never fetches TUF roots over the network). Fails closed if missing or malformed. |
| `PBNETRC` | `netrc` | — | `~/.netrc` (`~/_netrc` on Windows) | Path to an explicit `.netrc` file for host-exact `https://` module proxy and Git origin authentication (`default` stanzas are ignored). Fails closed if explicitly set and unreadable. |
| `PBSSH` | `ssh` | — | `""` | Comma-separated `<glob>[=[<user>@]<host>[:<port>]]` rules routing matching module paths over SSH Git transport (`git-upload-pack`), skipping `?pb-get=1` HTTPS discovery, and optionally overriding the SSH user, hostname, or port (e.g. `github.com/acme/*=ssh.github.com:443`). |
| `PBRUNNER` | `runner` | `--runner` | `auto` | Plugin execution backend: `auto` (native OS sandbox first, container fallback when needed), `native`, `docker`, or `podman`. |
| `PBPLUGINPULL` | `plugin_pull` | `--plugin-pull` | `if-not-present` | OCI plugin image pull policy: `if-not-present`, `always`, or `never` (strictly offline cache lookup). |

```sh
# Example: corporate proxy + private SSH override + strictly offline generation
export PBPROXY="https://pb-proxy.corp.internal,direct"
export PBNOPROXY="github.com/acme/*,git.corp.internal/*"
export PBSSH="github.com/acme/*=ssh.github.com:443"
PBPROXY=off PBPLUGINPULL=never PBRUNNER=native pb generate --locked
```

### Ambient Git, SSH, and OCI Registry Credential Environment Variables

`pb` integrates natively with standard host credential stores for private repositories and registries (while scrubbing all host environment variables inside plugin sandboxes):

| Variable | Consumer | Purpose |
| :--- | :--- | :--- |
| `SSH_AUTH_SOCK` | Git SSH (`PBSSH` / `ssh://` / SCP) | Path to the host SSH agent Unix domain socket or Windows named pipe (`\\.\pipe\...`). On Windows when `SSH_AUTH_SOCK` is unset, `pb` opportunistically tries `\\.\pipe\openssh-ssh-agent`, merging agent keys ahead of readable unencrypted `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` keys in one SSH `publickey` offer list. |
| `SSH_KNOWN_HOSTS` | Git SSH | Explicit OpenSSH `known_hosts` file overriding `~/.ssh/known_hosts` + `/etc/ssh/ssh_known_hosts` (`%ProgramData%\ssh\ssh_known_hosts` on Windows). Host-key verification always fails closed. |
| `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_SYSTEM`, `GIT_CONFIG_NOSYSTEM`, `XDG_CONFIG_HOME` | Git HTTPS | Govern protected user/system Git configuration loaded when resolving read-only `credential.helper` and `~/.git-credentials` fallbacks over `https://` (repository-local `.git/config` helpers are never executed). |
| `DOCKER_AUTH_CONFIG` | OCI Registries (`generate`, `dep`, `plugin`, `migrate`) | Inline Docker `config.json` payload checked first by `ocifs`'s keychain. |
| `DOCKER_CONFIG` | OCI Registries | Directory containing Docker `config.json` and `credHelpers` / `credsStore` configuration (defaults to `~/.docker`). |
| `REGISTRY_AUTH_FILE` | OCI Registries | Explicit Podman/containers `auth.json` file path (checked ahead of `$XDG_RUNTIME_DIR/containers/auth.json` and `$XDG_CONFIG_HOME/containers/auth.json`). |
