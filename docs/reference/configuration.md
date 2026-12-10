# `pb` Configuration & File Formats Reference

`pb` governs projects through a minimal, strict set of YAML files:

- **`pb.yaml`**: Standalone module or consumer project manifest ([Project Manifest](#project-manifest-pbyaml)).
- **`pb.lock`**: Cryptographic digest and provenance lockfile beside the resolution root ([Cryptographic Lockfile](#cryptographic-lockfile-pblock)).
- **`pb.work`**: Optional multi-project workspace file ([Multi-Module Workspace](#multi-module-workspace-pbwork)).
- **`*.rules.yaml`**: Declarative `celEnv: 1` lint and breaking ruleset files ([CEL Ruleset Files](#cel-ruleset-files-rulesyaml)).
- **`*.test.yaml`** (and `*_test.proto`): Declarative rule test suites executed by `pb test` ([Declarative Rule Test Suites](#declarative-rule-test-suites-testyaml--_testproto)).
- **`pb/config.yaml`**: Host-scoped machine configuration under the OS user config directory ([Machine Configuration](#machine-configuration-pbconfigyaml)).

Jump to: [Strict YAML Grammar](#strict-yaml-grammar--canonical-emission) · [Project Discovery](#project-discovery) · [Editor JSON Schema Setup](#editor-json-schema-setup)

---

## Strict YAML Grammar & Canonical Emission

Every `pb` YAML file (`pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml`) enforces identical wire-format rules:

1. **Single mapping document**: Valid UTF-8 YAML containing one mapping document (a single leading UTF-8 BOM is tolerated on input and stripped by `pb fmt`).
2. **Forbidden constructs**: YAML anchors (`&`), aliases (`*`), merge keys (`<<`), explicit type tags (`!!str`), non-string mapping keys, duplicate mapping keys, unknown keys for the file's schema, NUL bytes, and unquoted YAML null tokens (`null`, `Null`, `NULL`, `~`) are rejected at parse time.
3. **Canonical formatting (`pb fmt`)**: UTF-8 (without BOM) with `\n` line endings, two-space block indentation, pinned document preamble comments (`# yaml-language-server: ...` directives and detached top-of-file comment blocks separated from the first key by a blank line), schema-canonical key order, raw-byte lexical sorting of map keys (where order is not declaration-significant) and set-like lists (`use`, `enable`, `exclude`, `ignore[].paths`, `ignore[].rules`), unquoted plain scalars wherever YAML 1.1/1.2 parsers read identical text without boolean/numeric/null coercion, `|` / `|-` block literals for multiline strings, single-quoted (`'...'`) scalars for non-plain single-line strings containing `"` or `\` without `'` or control characters, double-quoted scalars otherwise, preserved native boolean and numeric scalars on `generate.overrides[].value` and `generate.plugins[].opt`, and idempotent re-emission while preserving `#` comments. (`pb fmt` rejects `pb.lock` because `pb dep` emits canonical lockfiles automatically.)

---

## Project Discovery

Starting from the working directory (unless `-I` / `--include` or `--config` overrides discovery), `pb` walks upward through **all** ancestor directories up to the filesystem root `/` (it does not stop at `.git`, and there is no `PBWORK=off` override) to locate the active resolution root:

1. **Workspace (`pb.work`)**: If an ancestor contains `pb.work`, that directory is the resolution root (owning `pb.lock`), provided the starting directory is either the workspace root itself or inside a declared `use` member. Unreferenced sibling `pb.yaml` directories beneath `pb.work` fail closed. If `pb.work` and `pb.yaml` share a directory, `.` must appear in `pb.work`'s `use` list.
2. **Standalone project (`pb.yaml`)**: Absent an enclosing `pb.work`, the nearest ancestor containing `pb.yaml` is the resolution root (owning `pb.lock`).
3. **Manifest-free mode**: When `-I` / `--include` is supplied or neither `pb.work` nor `pb.yaml` exists, `pb` compiles `.proto` files directly from the include roots (or target directory) plus embedded Google Well-Known Types without creating `pb.lock`.

---

## Project Manifest (`pb.yaml`)

JSON Schema: [`schemas/pb.schema.json`](../../schemas/pb.schema.json)

```yaml title="pb.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
module: github.com/acme/orders
root: proto
deps:
  github.com/bufbuild/protovalidate/proto/protovalidate: v0.10.0
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
replace:
  github.com/acme/common: ../common
rulesets:
  buf: github.com/greatliontech/buf-rules@v0.3.0
lint:
  enable:
    - buf:COMMENT_MESSAGE
    - buf:STANDARD
  exclude:
    - buf:PACKAGE_DIRECTORY_MATCH
  severity:
    buf:COMMENT_MESSAGE: warning
  params:
    buf:ENUM_ZERO_VALUE_SUFFIX:
      suffix: _UNSPECIFIED
  ignore:
    - paths:
        - legacy/v1/**
    - paths:
        - internal/**
      rules:
        - buf:PACKAGE_VERSION_SUFFIX
breaking:
  against: pinned
  enable:
    - buf:FILE
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - acme/orders/v1/*.proto
      except:
        - github.com/googleapis/googleapis
      option: go_package
      cel: "'github.com/acme/orders/gen/go/' + file.package.replace('.', '/')"
  jobs:
    sdk:
      inputs:
        - module: github.com/acme/orders
          files:
            - acme/orders/v1/*.proto
      clean: true
      plugins:
        - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
          out: sdk/go
          opt: paths=source_relative
trust:
  posture: require-provenance
  # Linux userns or explicit --runner docker|podman only; omit (default OS) in cross-platform repos
  min_tier: Strong
  modules:
    - prefix: github.com/acme/
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/**
  plugins:
    - prefix: ghcr.io/acme/
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/plugins/.github/workflows/release.yml@refs/tags/**
```

### Top-Level `pb.yaml` Fields

| Key | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `module` | `string` | *(omitted for consumer manifests)* | Canonical module path `<host>/<segments...>` (lowercase DNS host with `>= 2` labels, never using `/vN` major-version suffixes). Omit for non-published SDK/service consumer manifests that generate or check external `inputs`. |
| `root` | `string` | `"."` | Clean forward-slash relative subdirectory holding the module's `.proto` root (`proto`, `api/proto`, etc.). Permitted only when `module` is set, and omitted on canonical emission when `"."`. |
| `deps` | `map<modulePath, semver>` | `{}` | Direct `.proto` module requirements (`vMAJOR.MINOR.PATCH[-PRERELEASE]` or canonical pseudo-version). Reconciled via Pure Minimal Version Selection (MVS). |
| `replace` | `map<modulePath, string>` | `{}` | Root-only dependency substitutions mapping `<module-path>` to either a local directory (`./...`, `../...`, `/...`) or `<module-path>@<version>`. Ignored when `pb.yaml` is loaded as an external dependency. |
| `rulesets` | `map<alias, string>` | `{}` | Imported CEL rulesets shared across `lint` and `breaking`, mapping an alias (`^[A-Za-z][A-Za-z0-9_]*$`) to a local/absolute directory (`./rules`, `../shared`), an unversioned workspace/replaced module path, or a version-pinned external module (`<module-path>@<version>`). External rulesets are pinned independently under `pb.lock` `rulesets` (including transitive `*.rules.yaml` `imports`). |
| `lint` | `object` | — | Lint inputs, rule selection, severities, typed rule parameters, and suppressions. |
| `breaking` | `object` | — | Breaking-change baseline (`against`), inputs, rule selection, severities, parameters, and suppressions. |
| `generate` | `object` | — | Unified code generation inputs, file-option overrides, OCI/`local` plugin invocations, and named `jobs`. |
| `trust` | `object` | — | Cryptographic provenance posture, `allow_local` gate, `min_tier` sandbox floor, and longest-prefix `modules` / `plugins` rules. |

> [!NOTE]
> When `pb` loads `pb.yaml` from an external dependency or `module@version` replacement, it projects **only** `{module, root, deps}` and ignores `{replace, rulesets, lint, breaking, generate, trust}`, preventing transitive dependencies from injecting replacements, rulesets, check configuration, generation jobs, or trust-policy overrides into consumers.

---

### Input Selectors (`inputs` in `lint`, `breaking`, and `generate`)

Each entry in `inputs` selects **exactly one** source (`module`, `path`, or `descriptor_set`) plus an optional `files` glob filter:

| Key | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `module` | `string` | 1 of 3 | Workspace member or `deps` module path (`github.com/acme/orders`). |
| `path` | `string` | 1 of 3 | Clean relative `.proto` directory or file path (`proto`, `acme/v1/order.proto`). |
| `descriptor_set` | `string` | 1 of 3 | Clean relative path to a pre-compiled `.binpb` `FileDescriptorSet`. |
| `files` | `string[]` | No | Non-empty list of forward-slash path globs (`*` matches within one segment, and `**` matches across `/` boundaries). Every pattern must match at least one file (fails closed on zero matches). |

When `module` is set at the top of `pb.yaml` and `inputs` is omitted, `lint`, `breaking`, and `generate` default to the enclosing module's owned `.proto` files. When `module` is omitted (a `.proto`-less consumer manifest), `generate.inputs` (or `generate.jobs.<name>.inputs`) is required.

```yaml title="inputs/pb.yaml"
deps:
  github.com/acme/orders: v1.4.0
generate:
  inputs:
    - module: github.com/acme/orders
      files:
        - acme/orders/v1/*.proto
    - path: extra/proto
      files:
        - acme/extra/v1/*.proto
    - descriptor_set: vendor/partner-api.binpb
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
```

---

### `lint` and `breaking` Sections

| Key | Section(s) | Type | Description |
| :--- | :--- | :--- | :--- |
| `against` | `breaking` | `string` | Default baseline reference (`pinned`, `<module>@<version>`, `<repo>.git#<ref>`, local Git rev like `main`, local dir, or `.binpb` path), overridden by `--against`. |
| `inputs` | `lint`, `breaking` | `InputSpec[]` | Explicit target schema population (defaults to owned module `.proto` files). |
| `enable` | `lint`, `breaking` | `string[]` | Enabled rule/tag selectors (`<alias>:<ID>`, `<alias>:<TAG>`, or unambiguous bare `<ID>` / `<TAG>`). Defaults to all imported rules of that kind when omitted. |
| `exclude` | `lint`, `breaking` | `string[]` | Non-empty list of rule/tag selectors subtracted from `enable`. |
| `severity` | `lint`, `breaking` | `map<selector, "error"\|"warning">` | Override effective diagnostic severity per rule or tag selector (`error` causes exit `1`, while `warning` prints without failing). |
| `params` | `lint`, `breaking` | `map<selector, map<param, value>>` | Typed rule parameter overrides keyed by `<alias>:<ID>`, `<alias>:<TAG>`, or bare `<ID>` / `<TAG>`. Exact rule-ID keys take precedence over tag keys. |
| `ignore` | `lint`, `breaking` | `(string \| {paths, rules?})[]` | Suppress findings on matching import-path globs globally, accepting either scalar glob shorthand (`- legacy/**`, normalized to `- paths: [legacy/**]` by `pb fmt`) or `{` `paths`: `["internal/**"]`, `rules`: `["buf:PACKAGE_VERSION_SUFFIX"]` `}` mappings (`rules` optional). |
| `disallow_comment_ignores` | `lint`, `breaking` | `bool` | When `true`, ignore inline `// pb:ignore <RULE>` source comments so only `ignore` in `pb.yaml` can suppress findings in that section. |

#### Inline Source Suppressions (`// pb:ignore`)

Unless `disallow_comment_ignores: true` is set in the active `lint` or `breaking` section, a line comment `// pb:ignore <RULE> [reason]` on the flagged declaration's line or span (including multi-line leaf declarations like fields, enum values, extensions, and methods, as well as `package` statements for `target: package` rules) or in its contiguous leading `//` comment block suppresses matching `lint` and non-`[base]` `breaking` findings (`<alias>:<ID>`, `<alias>:<TAG>`, or unambiguous bare `<ID>` / `<TAG>`). Suppress multiple rules on one declaration by stacking multiple `// pb:ignore <RULE>` comment lines. Directives inside `/* ... */` block comments or string literals are ignored, and malformed `// pb:ignore` directives or ambiguous bare `<RULE>` selectors fail closed.

```protobuf title="legacy.proto"
syntax = "proto3";

package acme.legacy.v1;

enum OrderStatus {
  // pb:ignore pb:ENUM_VALUE_PREFIX legacy wire name
  // pb:ignore pb:ENUM_ZERO_VALUE_SUFFIX preserved for existing JSON clients
  UNKNOWN = 0;
}
```

---

### `generate` Section

`generate` requires at least one of `plugins` (default recipe) or `jobs` (named recipes invoked via repeatable `pb generate --job <name>` or `pb generate --all-jobs`):

| Key | Type | Description |
| :--- | :--- | :--- |
| `inputs` | `InputSpec[]` | Input population for the generation run (defaults to enclosing module when `module` is set, and is required when `module` is omitted). |
| `clean` | `bool` | Delete existing contents of every plugin `out` directory before writing new outputs, automatically preserving regular `.gitattributes`, `.gitignore`, and `.gitkeep` files at cleaned `out` roots and surviving subdirectories (refuses overlapping module roots, `.git` VCS entries, source/rule/test files, symlinks, or uncleaned sibling `out` trees). |
| `plugins` | `PluginSpec[]` | Non-empty ordered list of OCI or `local` plugin invocations. |
| `overrides` | `OverrideSpec[]` | Declaration-ordered declarative and `celEnv: 1` `FileOptions` overrides applied to non-WKT descriptors before building `CodeGeneratorRequest`s. |
| `jobs` | `map<name, GenerateJob>` | Named generation recipes (`^[A-Za-z0-9_-]+$`), each accepting `{inputs, clean, plugins, overrides}`. |

#### `generate.plugins[]` (`PluginSpec`)

Each plugin entry specifies **exactly one** of `ref` or `local`, plus required `out`:

| Key | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `ref` | `string` | 1 of 2 | Lowercase OCI plugin image reference `<registry>/<repo>:<tag>` (`localhost`, `<host>:<port>`, or dotted DNS `<host>`, requiring an explicit `:<tag>`). `@digest` and Docker Hub single-segment `docker.io/ubuntu:tag` short names are forbidden because `pb.lock` pins digests. |
| `local` | `string \| string[]` | 1 of 2 | Host plugin executable or `[cmd, arg1, ...]` argv vector. Requires `trust.allow_local: true`. Runs inside `sandbox` with network denied, scrubbed env, an empty temp working directory (only `argv[0]` resolves relative to the manifest directory, so pass flags or absolute paths in `argv[1:]`), and resource bounds enforced (without a container rootfs), and never writes `pb.lock` pins. |
| `out` | `string` | Yes | Clean relative output directory (`gen/go`, `.`, etc.). Confined via `os.Root` and committed atomically after all plugins succeed. |
| `opt` | `string \| bool \| number \| (string \| bool \| number)[]` | No | Plugin `parameter` option: accepts **either a single non-empty scalar** (`opt: paths=source_relative`) **or a non-empty list of non-empty scalars** joined with `,` in declaration order (e.g. `opt: [paths=source_relative, default_api_level=API_OPAQUE]`). Native YAML booleans and numbers are preserved as native YAML scalars by `pb fmt`. |
| `files` | `string[]` | No | Non-empty list of path globs restricting `file_to_generate` for this plugin. |
| `include_imports` | `bool` | No | Include transitive non-WKT imports in `file_to_generate`. |
| `include_wkt` | `bool` | No | Include Google Well-Known Types in `file_to_generate` (requires `include_imports: true`). |
| `clean` | `bool` | No | Additive per-plugin `out` directory clean toggle (`effectiveClean = job.clean || plugin.clean`, so setting `false` does not disable a job-level `clean: true`). Preserves regular `.gitattributes`, `.gitignore`, and `.gitkeep` files at cleaned `out` roots and surviving subdirectories, and rejects `.git` VCS entries. |

```yaml title="plugins/pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    # Scalar `opt`, per-plugin `files` filter, and additive per-plugin `clean`
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
      files:
        - acme/orders/v1/*.proto
      clean: true
    # List `opt` (joined with `,`), plus transitive imports and embedded WKTs
    - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.16.0
      out: gen/ts
      opt:
        - target=ts
        - import_extension=none
      include_imports: true
      include_wkt: true
    # Local host plugins (scalar command or argv list; require trust.allow_local: true)
    - local: protoc-gen-custom
      out: gen/custom
    - local:
        - ./tools/protoc-gen-docs
        - --format=md
      out: gen/docs
trust:
  posture: allow-unsigned
  allow_local: true
```

#### `generate.overrides[]` (`OverrideSpec`)

Overrides mutate `google.protobuf.FileOptions` strictly **in memory during `pb generate`** (`.proto` files on disk are never edited, and `pb build` / `pb lint` / `pb breaking` always see the raw `.proto` options). They execute in declaration order over non-WKT descriptors, covering scalar/enum fields (`go_package`, `java_package`, `java_multiple_files`, `csharp_namespace`, `ruby_package`, `objc_class_prefix`, `php_namespace`, `swift_prefix`, etc.), dotted singular message subfield chains (`features.field_presence`, `features.enum_type`), custom `FileOptions` extensions (`(<ext.fqn>)` or `(<ext.fqn>).<subfield>`), and nested extension paths (`features.(pb.go).api_level`, resolving embedded `google/protobuf/*_features.proto` extensions automatically). Each entry requires `files`, `option`, and **exactly one** of `preserve`, `value`, or `cel`:

| Key | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `files` | `string[]` | Yes | Non-empty list of `.proto` import-path globs (`["*"]`, `["acme/v1/*.proto", "acme/v2/*.proto"]`). |
| `module` | `string` | No | Restrict override to files owned by `<module-path>` (mutually exclusive with `except`, failing closed if absent from the build). |
| `except` | `string[]` | No | Non-empty unique list of module paths excluded from this override (mutually exclusive with `module`, failing closed if any named module is absent from the build). |
| `option` | `string` | Yes | Standard `FileOptions` scalar/enum field, dotted message subfield chain (`features.field_presence`), custom `FileOptions` extension (`(<full.extension.name>)` / `(<full.extension.name>).<subfield>`), or nested extension path (`features.(pb.go).api_level`). |
| `preserve` | `true` | 1 of 3 | Restore the `.proto`-authored option value over narrower paths after a broader override earlier in the list. |
| `value` | `string \| bool \| number` | 1 of 3 | Exact literal scalar or enum assignment. |
| `cel` | `string` | 1 of 3 | Bounded-cost `celEnv: 1` expression evaluated over `file` (`FileDescriptorProto`) and `files` (`list(FileDescriptorProto)`), returning a compatible scalar or `optional_type(<T>)` where `optional.none()` leaves the file's option untouched. |

```yaml title="overrides/pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**/*.proto"
      module: github.com/acme/orders
      option: go_package
      cel: "dir(file) != '' ? optional.of('github.com/acme/orders/gen/go/' + dir(file)) : optional.none()"
    - files:
        - "**/*.proto"
      option: features.(pb.go).api_level
      value: API_OPAQUE
    - files:
        - acme/orders/v1/legacy.proto
      option: go_package
      preserve: true
```

---

### `trust` Section (in `pb.yaml` and `pb.work`)

| Key | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `posture` | `"allow-unsigned" \| "require-provenance"` | `"allow-unsigned"` | Default provenance posture when no prefix rule matches. |
| `allow_local` | `bool` | `false` | Permit `local` host plugin commands in `generate.plugins`. |
| `min_tier` | `"OS" \| "Strong"` | `"OS"` | Minimum native `sandbox` isolation tier (`Strong` requires Linux user namespaces + seccomp or explicit `--runner docker\|podman`, failing closed without auto-fallback on macOS/Windows/userns-restricted Linux). Keep default `OS` in cross-platform repos. |
| `modules` | `ModuleTrustRule[]` | `[]` | Longest-prefix trust rules governing both `.proto` `modules` and external `rulesets`. |
| `plugins` | `PluginTrustRule[]` | `[]` | Longest-prefix trust rules governing `oci` `plugins`. |

#### `trust.modules[]` and `trust.plugins[]` Rules

| Key | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `prefix` | `string` | Yes | Unique module path prefix (`github.com/acme/`) or OCI registry/repo prefix (`ghcr.io/acme/`). |
| `posture` | `"allow-unsigned" \| "require-provenance"` | No | Rule posture (defaults to `"require-provenance"`). When `"allow-unsigned"`, `issuer`, `san`, and `keys` are forbidden. |
| `issuer` | `string` | With `san` | Expected OIDC issuer glob (`https://token.actions.githubusercontent.com`). Must be paired with `san`. Mutually exclusive with `keys`. |
| `san` | `string` | With `issuer` | Expected Fulcio Subject Alternative Name glob (`https://github.com/acme/**`, where `*` stays within one `/` segment and `**` crosses `/`). Must be paired with `issuer`. Mutually exclusive with `keys`. |
| `keys` | `string[]` | No | Non-empty list of full public keys (OpenSSH `ssh-ed25519 ...` lines or armored `PGP PUBLIC KEY BLOCK`s in `trust.modules`, and PEM `PUBLIC KEY` SPKI blocks in `trust.plugins`). Mutually exclusive with `{issuer, san}`. |

> [!IMPORTANT]
> When no explicit `{issuer, san}` or `keys` is configured (including under default `allow-unsigned` with no `trust` block), `pb` derives default OIDC workflow identities automatically for canonical GitHub (`https://github.com/<owner>/<repo>/.github/workflows/*@refs/**`) and GitLab (`https://gitlab.com/<ns>/<proj>//.gitlab-ci.yml@refs/**`) modules/rulesets and for official `ghcr.io/greatliontech/pb-plugins/*` OCI plugins (`https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main`). Third-party OCI plugins have no implicit default OIDC identity: every third-party `trust.plugins` rule with `require-provenance` **must** declare `{issuer, san}` or `keys`.

Multiline PEM PKIX and armored OpenPGP keys are emitted cleanly as YAML `|-` block literals by `pb fmt`. Pinned public-key verification (OpenSSH key in `trust.modules[].keys`, PEM PKIX `PUBLIC KEY` SPKI block in `trust.plugins[].keys`):

```yaml title="trust-keys/pb.yaml"
module: github.com/acme/orders
trust:
  posture: require-provenance
  # Linux userns or explicit --runner docker|podman only; omit (default OS) in cross-platform repos
  min_tier: Strong
  modules:
    - prefix: git.corp.internal/platform/
      posture: require-provenance
      keys:
        - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILM+H8J1q5h3vX4u9J7kL2mN8pQ1rS4tU6vW8xY0zA1B
    - prefix: github.com/googleapis/googleapis
      posture: allow-unsigned
  plugins:
    - prefix: ghcr.io/acme/protoc-gen-acme
      posture: require-provenance
      keys:
        - |-
          -----BEGIN PUBLIC KEY-----
          MCowBQYDK2VwAyEAAAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=
          -----END PUBLIC KEY-----
```

---

## Multi-Module Workspace (`pb.work`)

JSON Schema: [`schemas/pb.work.schema.json`](../../schemas/pb.work.schema.json)

`pb.work` composes multiple local modules or consumer projects under a single MVS build list and a single root `pb.lock`. It never declares `.proto` files, `deps`, `rulesets`, `lint`, `breaking`, or `generate` directly.

```yaml title="pb.work"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.work.schema.json
use:
  - apis/common
  - apis/orders
  - services/checkout
replace:
  github.com/acme/legacy: ./vendor/legacy
trust:
  posture: require-provenance
  modules:
    - prefix: github.com/acme/
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/**
```

| Key | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `use` | `string[]` | Yes | Non-empty unique list of clean relative member directories (`.` or subdirectories containing `pb.yaml`). |
| `replace` | `map<modulePath, string>` | No | Workspace-wide replacements overriding member `pb.yaml` `replace` blocks. |
| `trust` | `TrustConfig` | No | Workspace-wide trust policy overriding member `pb.yaml` `trust` blocks (if omitted, conflicting member `trust` blocks fail closed). |

---

## Cryptographic Lockfile (`pb.lock`)

`pb.lock` is maintained by `pb dep {tidy, get, update, download}` (and verified by `--locked` and `pb dep verify`) beside the active resolution root:

```yaml title="pb.lock"
version: 1
modules:
  - path: github.com/acme/common
    version: v1.2.0
    digest: h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=
    modfile: sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
    provenance:
      type: git-signed-tag
      objectFormat: sha1
      object: "0123456789abcdef0123456789abcdef01234567"
      repo: https://github.com/acme/common
      identity:
        issuer: https://token.actions.githubusercontent.com
        san: https://github.com/acme/common/.github/workflows/release.yml@refs/tags/v1.2.0
  - path: github.com/googleapis/googleapis
    version: v0.0.0-20260115120000-0123456789ab
    digest: h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=
    provenance: none
rulesets:
  - path: github.com/greatliontech/buf-rules
    version: v0.3.0
    digest: h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=
    modfile: sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
    provenance:
      type: git-signed-tag
      objectFormat: sha1
      object: "0123456789abcdef0123456789abcdef01234567"
      repo: https://github.com/greatliontech/buf-rules
      identity:
        issuer: https://token.actions.githubusercontent.com
        san: https://github.com/greatliontech/buf-rules/.github/workflows/create-release.yaml@refs/heads/main
  - path: github.com/greatliontech/pb-rules
    version: v0.1.1
    digest: h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=
    modfile: sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
    provenance:
      type: git-signed-tag
      objectFormat: sha1
      object: "0123456789abcdef0123456789abcdef01234567"
      repo: https://github.com/greatliontech/pb-rules
      identity:
        issuer: https://token.actions.githubusercontent.com
        san: https://github.com/greatliontech/pb-rules/.github/workflows/create-release.yaml@refs/heads/main
plugins:
  - ref: ghcr.io/acme/protoc-gen-acme:v1.0.0
    scheme: oci
    digest: sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
    provenance:
      type: image-pinned-key
      key:
        kind: pkix
        fingerprint: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

| Key | Parent | Type | Description |
| :--- | :--- | :--- | :--- |
| `version` | root | `1` | Unquoted integer `1` (required). |
| `modules` | root | `ModulePin[]` | Reachable `.proto` module pins sorted by `(path, version)`. |
| `rulesets` | root | `ModulePin[]` | External ruleset pins sorted by `(path, version)`, resolved independently of the `.proto` MVS graph. |
| `plugins` | root | `PluginPin[]` | OCI codegen plugin pins sorted by `(ref, scheme)`. |
| `path`, `version`, `digest`, `modfile`, `provenance` | `modules[]`, `rulesets[]` | fields | Canonical `h1:<base64-sha256>` archive digest, optional `sha256:<hex>` `pb.yaml` digest (omitted when synthesized for raw `.proto` repos), and provenance record. |
| `ref`, `scheme`, `digest`, `provenance` | `plugins[]` | fields | Tag reference `<registry>/<repo>:<tag>` (without `@digest`), `scheme: oci`, manifest-list `sha256:<hex>` digest, and provenance record. |
| `provenance` | pin | `"none"` or `object` | Scalar `none` when unsigned, or mapping with `type` (`git-signed-tag`, `git-signed-commit`, `git-pinned-key`, `image-signature`, or `image-pinned-key`), optional Git fields (`objectFormat`, `object`, `repo`, `subtree`, `root`), and either `identity` (`issuer`, `san`) or `key` (`kind` as `ssh`, `openpgp`, or `pkix`, plus `fingerprint`). |

---

## CEL Ruleset Files (`*.rules.yaml`)

JSON Schema: [`schemas/pb.rules.schema.json`](../../schemas/pb.rules.schema.json)

Every `*.rules.yaml` file under a module or ruleset root is loaded in lexical path order:

```yaml title="acme.rules.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.rules.schema.json
celEnv: 1
imports:
  - path: ./shared
    alias: shared
functions:
  - name: hasSuffix
    params:
      - name: val
        type: string
      - name: suffix
        type: string
    returns: bool
    cel: val.endsWith(suffix)
rules:
  - id: ENUM_ZERO_SUFFIX
    kind: lint
    target: enum-value
    severity: error
    tags:
      - STYLE
      - STANDARD
    params:
      - name: suffix
        type: string
        default: _UNSPECIFIED
    cel: enumValue.number != 0 || hasSuffix(enumValue.name, params.suffix)
    message:
      cel: "'zero enum value ' + enumValue.name + ' must end with ' + params.suffix"
    fix:
      replacement_cel: case(parent(enumValue).name, "upper-snake") + params.suffix
```

| Key | Parent | Type | Required | Description |
| :--- | :--- | :--- | :--- | :--- |
| `celEnv` | root | `1` | Yes | Unquoted integer `1`. |
| `imports` | root | `RulesetImport[]` | No | Imported helper rulesets (`[{` `path`, `version`?, `alias` `}]`) exposing `<alias>.<fn>(...)` functions. |
| `functions` | root | `FunctionSpec[]` | No | Reusable non-recursive typed CEL functions declaring `name`, optional `params` (`name`, `type`), `returns`, and `cel`. |
| `rules` | root | `RuleSpec[]` | Yes | List of `lint` and `breaking` rule definitions. |
| `id` | `rules[]` | `string` | Yes | Unique rule identifier (no whitespace or `:`). |
| `kind` | `rules[]` | `"lint" \| "breaking"` | Yes | Evaluation mode. |
| `target` | `rules[]` | `string` | Yes | One of `file`, `package`, `message`, `field`, `oneof`, `enum`, `enum-value`, `service`, `method`, `extension`, or `set`. |
| `severity` | `rules[]` | `"error" \| "warning"` | Yes | Default diagnostic severity. |
| `tags` | `rules[]` | `string[]` | No | Category tags selectable in `enable` / `exclude` / `severity` / `params` (must be disjoint from rule `id`s within the ruleset). |
| `params` | `rules[]` | `RuleParamSpec[]` | No | Typed rule parameters declaring `name`, `type`, and `default`, bound in CEL as `params.<name>`. |
| `cel` | `rules[]` | `string` | Yes | Boolean `celEnv: 1` invariant (`true` passes, while `false` reports a finding). |
| `message` | `rules[]` | `string \| {cel: string}` | Yes | Static single-line message or `{cel: <string-expr>}` evaluated on failure. |
| `fix` | `rules[]` | `object` | No | Deterministic text replacement mapping with optional `span` (`name`, `declaration`, `package`, or `file`, defaulting by target) and `replacement_cel` (`kind: lint` only, forbidden on `target: set`). |

---

## Declarative Rule Test Suites (`*.test.yaml` & `*_test.proto`)

JSON Schema: [`schemas/pb.test.schema.json`](../../schemas/pb.test.schema.json)

### YAML Test Suites (`*.test.yaml`)

`*.test.yaml` files test `lint`, `breaking`, `params`, `severity`, and `--fix` (`want_fixed`) in isolated in-memory worlds:

```yaml title="acme.test.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.test.schema.json
rules:
  - ENUM_ZERO_SUFFIX
cases:
  - name: flags_unsuffixed_zero_and_fixes_name
    severity:
      ENUM_ZERO_SUFFIX: error
    params:
      suffix: _UNKNOWN
    files:
      acme/v1/status.proto: |
        syntax = "proto3";
        package acme.v1;
        enum Status {
          ZERO = 0;
        }
    deps_files:
      acme/v1/common.proto: |
        syntax = "proto3";
        package acme.v1;
    want:
      - rule: ENUM_ZERO_SUFFIX
        severity: error
        path: acme/v1/status.proto
        line: 4
        column: 3
        end_line: 4
        end_column: 12
        message: zero enum value ZERO must end with _UNKNOWN
    want_fixed:
      acme/v1/status.proto: |
        syntax = "proto3";
        package acme.v1;
        enum Status {
          STATUS_UNKNOWN = 0;
        }
  - name: breaking_deleted_file_case
    rules:
      - FILE_NO_DELETE
    old_files:
      acme/v1/status.proto: |
        syntax = "proto3";
        package acme.v1;
    old_deps_files:
      acme/v1/common.proto: |
        syntax = "proto3";
        package acme.v1;
    new_files: {}
    new_deps_files:
      acme/v1/common.proto: |
        syntax = "proto3";
        package acme.v1;
    want:
      - rule: FILE_NO_DELETE
        path: acme/v1/status.proto
        line: 1
        column: 1
        message: file acme/v1/status.proto was deleted
        base: true
```

| Key | Parent | Type | Description |
| :--- | :--- | :--- | :--- |
| `rules` | root, `cases[]` | `string[]` | Default or per-case enabled rule/tag selectors (defaults to rules declared in the stem-paired `<stem>.rules.yaml` file when omitted). |
| `cases` | root | `TestCase[]` | Non-empty list of isolated lint or breaking test cases (`name` required). |
| `name` | `cases[]` | `string` | Case name reported in `pb test` output. |
| `params` | `cases[]` | `object` | Flat `{<param>: <val>}` map when 1 rule selector is enabled (e.g. `{suffix: _UNKNOWN}`), or nested `{<selector>: {<param>: <val>}}` map across multiple rules (e.g. `{ENUM_ZERO_SUFFIX: {suffix: _UNKNOWN}}`). |
| `severity` | `cases[]` | `map<selector, "error"\|"warning">` | Per-case severity overrides. |
| `files`, `deps_files` | `cases[]` (lint) | `map<protoPath, string>` | Checked (`files`, non-empty) and imported dependency (`deps_files`) `.proto` sources for a `lint` case (mutually exclusive with `old_*` / `new_*`). Keys must be clean `<stem>.proto` paths. |
| `old_files`, `old_deps_files`, `new_files`, `new_deps_files` | `cases[]` (breaking) | `map<protoPath, string>` | Baseline and candidate `.proto` sources for a `breaking` case (`{}` allowed for added/deleted file sets, mutually exclusive with `files` / `deps_files`). |
| `want` | `cases[]` | `ExpectedDiag[]` | Expected diagnostics (`[]` or omitted asserts zero findings). Each item accepts required `rule` and `message`, plus optional `severity`, `path`, `line`, `column`, `end_line`, `end_column`, and `base`. |
| `want_fixed` | `cases[]` (lint) | `map<protoPath, string>` | Exact golden `.proto` contents expected after applying `pb lint --fix` (fails if any unlisted file is modified). |

### Inline `.proto` Test Fixtures (`*_test.proto`)

`*_test.proto` files test `lint` rules directly in `.proto` syntax using header `// pb:test rules: <ID>[, <ID>...]` comments and inline `// want [error|warning] <RULE>[@<col>[-<endCol>]][: <message>]` comments on the target line (or `// want [error|warning] <RULE>@0` for file-level line-`0` diagnostics):

```protobuf title="status_test.proto"
// pb:test rules: ENUM_ZERO_SUFFIX
syntax = "proto3";

package acme.v1;

enum Status {
  ZERO = 0; // want error ENUM_ZERO_SUFFIX@3-12: zero enum value ZERO must end with _UNSPECIFIED
}
```

---

## Machine Configuration (`pb/config.yaml`)

JSON Schema: [`schemas/pb.config.schema.json`](../../schemas/pb.config.schema.json)

Default host locations (relative paths inside `config.yaml` resolve against `config.yaml`'s own directory):

- **Linux**: `$XDG_CONFIG_HOME/pb/config.yaml` (fallback `~/.config/pb/config.yaml`)
- **macOS**: `~/Library/Application Support/pb/config.yaml`
- **Windows**: `%AppData%\pb\config.yaml`

```yaml title="pb/config.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.config.schema.json
proxy: https://pb-proxy.corp.internal,direct
noproxy: github.com/acme/*,*.corp.internal
cache: /var/cache/pb
trusted_root: ./corp-trusted-root.json
netrc: /etc/pb/netrc
ssh: github.com/acme/*=ssh.github.com:443,git.corp.internal/*=deploy@git.corp.internal:2222
runner: auto
plugin_pull: if-not-present
```

| Key | Env Override | Default | Grammar & Semantics |
| :--- | :--- | :--- | :--- |
| `proxy` | `PBPROXY` | `direct` | Comma-separated list of `https://` proxy URLs, `direct`, or `off` (falling through only on HTTP `404` / `410`). |
| `noproxy` | `PBNOPROXY` | `""` | Comma-separated `<glob>` rules matching module path prefixes (`/`-component-aware) or host globs (`*.corp.internal`). |
| `cache` | `PBCACHE` | `<UserCacheDir>/pb` | Module, WKT, OCI plugin, and provenance evidence cache directory. |
| `trusted_root` | `PBTRUSTEDROOT` | *(embedded)* | Custom Sigstore TUF `trusted_root.json` path. |
| `netrc` | `PBNETRC` | `~/.netrc` | Custom `.netrc` file for host-exact `https://` authentication. |
| `ssh` | `PBSSH` | `""` | Comma-separated `<glob>[=[<user>@]<host>[:<port>]]` rules. Most-specific matching rule wins (more `/` segments, then longer literal prefix, then last-rule-wins). Bare `<glob>` dials `ssh://git@<origin-host>/<repo>`, while `=[<user>@]<host>[:<port>]` overrides user (default `git`), SSH hostname (e.g. `ssh.github.com:443`), and/or TCP port while keeping canonical `https://<origin-host>/<repo>` provenance identity in `pb.lock`. |
| `runner` | `PBRUNNER` | `auto` | `auto`, `native`, `docker`, or `podman`. |
| `plugin_pull` | `PBPLUGINPULL` | `if-not-present` | `if-not-present`, `always`, or `never`. |

---

## Editor JSON Schema Setup

`pb lsp` validates, completes, and formats `pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml` natively with zero configuration. If you also run `yaml-language-server` or JetBrains YAML validation, associate the schemas in [`schemas/`](../../schemas) either via inline `# yaml-language-server: $schema=...` headers (shown above) or in workspace settings:

```json
{
  "yaml.schemas": {
    "./schemas/pb.schema.json": "pb.yaml",
    "./schemas/pb.work.schema.json": "pb.work",
    "./schemas/pb.rules.schema.json": "*.rules.yaml",
    "./schemas/pb.test.schema.json": "*.test.yaml",
    "./schemas/pb.config.schema.json": "**/pb/config.yaml"
  }
}
```
