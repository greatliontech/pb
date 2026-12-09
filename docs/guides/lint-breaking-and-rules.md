# Lint, Breaking-Change Detection & Custom Rules

`pb` evaluates all lint and breaking-change rules through a pure, cost-bounded CEL engine (**`celEnv: 1`**) with typed rule parameters, deterministic `--fix` quick-fixes, and built-in declarative rule test suites (`pb test`).

---

## 1. Native Editions-First Ruleset (`pb-rules`)

For greenfield and Editions-first (`2023`–`2026`) repositories, import [`github.com/greatliontech/pb-rules`](https://github.com/greatliontech/pb-rules) in `pb.yaml` under `lint.rulesets` and `breaking.rulesets`:

> [!NOTE]
> **Zero-config defaults & `proto2`/`proto3` compatibility:**
> - `pb` ships zero built-in rules — running `pb lint` with no `lint.rulesets` compiles your schemas and exits `0` with zero rules checked.
> - Importing a ruleset while omitting `enable:` enables **all** rules of that kind in that ruleset.
> - Omitting both `--against` and `breaking.against` fails on `pb breaking` (exit `1`), while `pb check` runs `lint` only.
> - Existing `proto2` and `proto3` schemas work unchanged alongside Editions `2023`–`2026`: on `proto3`, add `pb:EDITION_REQUIRED` to `lint.exclude` when using `pb:EDITIONS`; on `proto2`, omit `pb:EDITIONS` (as `proto2` defaults also violate `ENUM_OPEN`, `STRING_UTF8_VERIFY`, `MESSAGE_JSON_FORMAT_ALLOW`, and `ENUM_JSON_FORMAT_ALLOW`).

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
lint:
  rulesets:
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - pb:COMMENT_SERVICE
    - pb:EDITIONS
    - pb:STRUCTURE
    - pb:STYLE
  exclude:
    - pb:PACKAGE_DIRECTORY_MATCH
  severity:
    pb:COMMENT_SERVICE: warning
  params:
    pb:EDITION_REQUIRED:
      min_edition: "2023"
    pb:ENUM_ZERO_VALUE_SUFFIX:
      suffix: _UNSPECIFIED
    pb:SERVICE_SUFFIX:
      suffix: API
  ignore:
    - paths:
        - acme/legacy/**
      rules:
        - pb:FIELD_LOWER_SNAKE_CASE
breaking:
  against: main
  rulesets:
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - pb:SOURCE
  params:
    pb:SOURCE:
      ignore_unstable_packages: true
```

Run checks locally and in CI:

```sh
pb lint                  # lint only
pb lint --fix            # apply deterministic rule quick-fixes atomically
pb breaking              # breaking check against breaking.against ('main')
pb check --against main  # unified lint + breaking gate
pb check --format json   # machine-readable NDJSON findings on stdout
```

> [!NOTE]
> If two rules produce overlapping quick-fix byte edits on the same file (for example two naming fixes rewriting the same identifier), `pb lint --fix` fails atomically with an overlapping quick-fix conflict error without modifying any file on disk. Identifier quick-fixes update declaration sites only; re-run `pb lint --fix` after resolving conflicts or updating references.

### `pb-rules` Categories & Parameters Reference

[`github.com/greatliontech/pb-rules`](https://github.com/greatliontech/pb-rules) provides **83 rules** (44 lint, 39 breaking), **12 deterministic `--fix` rules**, and **91 exported `celEnv: 1` helper functions**:

| Kind | Category Tag | Rules | `--fix` | Scope |
| :--- | :--- | ---: | ---: | :--- |
| **`lint`** | `pb:STYLE` | 13 | 12 | Canonical casing (`PascalCase`, `lower_snake_case`, `UPPER_SNAKE_CASE`), enum value prefix, zero-value suffix, `Service` suffix, filename casing (`FILE_LOWER_SNAKE_CASE` has no `--fix`) |
| **`lint`** | `pb:STRUCTURE` | 15 | 0 | Package presence & directory match, acyclic package imports, version suffix, stable-no-import-unstable, used imports, no `public`/`weak` imports, enum zero-first & no `allow_alias`, RPC naming & unique req/resp |
| **`lint`** | `pb:DOCS` | 8 | 0 | Non-empty leading doc comments on messages, fields, oneofs, extensions, enums, enum values, services, and RPCs |
| **`lint`** | `pb:EDITIONS` | 8 | 0 | Explicit `edition`/`syntax`, `EDITION_REQUIRED` (`min_edition`), no `LEGACY_REQUIRED`, no `DELIMITED` encoding, `OPEN` enums, `utf8_validation = VERIFY`, and `json_format = ALLOW` |
| **`breaking`** | `pb:WIRE` | 16 | — | Binary wire-format compatibility |
| **`breaking`** | `pb:WIRE_JSON` | 23 | — | Binary wire + canonical ProtoJSON compatibility |
| **`breaking`** | `pb:SOURCE` | 31 | — | Package-scoped source/API compatibility (allows moving declarations between files in the same package) |

Typed `params` supported on `pb-rules`:

| Target Rule / Tag | Parameter | Type & Default |
| :--- | :--- | :--- |
| `pb:EDITION_REQUIRED` | `min_edition` | `string` (default `"2023"`; accepts `"2023"`, `"2024"`, `"2026"`) |
| `pb:ENUM_ZERO_VALUE_SUFFIX` | `suffix` | `string` (default `"_UNSPECIFIED"`) |
| `pb:SERVICE_SUFFIX` | `suffix` | `string` (default `"Service"`) |
| `pb:RPC_REQUEST_STANDARD_NAME` | `allow_empty` | `bool` (default `false`) |
| `pb:RPC_RESPONSE_STANDARD_NAME` | `allow_empty` | `bool` (default `false`) |
| `pb:RPC_REQUEST_RESPONSE_UNIQUE` | `allow_same`, `allow_empty_requests`, `allow_empty_responses` | `bool` (all default `false`) |
| `pb:SOURCE`, `pb:WIRE_JSON`, `pb:WIRE` *(or any individual `pb:*` breaking rule)* | `ignore_unstable_packages` | `bool` (default `false` — skips `v1alpha1`, `v1beta1`, `v1test*`, etc. when `true`) |

### Buf-Migration Compatibility (`buf-rules`)

Teams migrating existing Buf configurations (or running `pb migrate`) can import [`github.com/greatliontech/buf-rules@v0.3.0`](https://github.com/greatliontech/buf-rules), a thin compatibility adapter over `pb-rules@v0.1.1` preserving all **113 Buf rule IDs**, category tags (`buf:MINIMAL`, `buf:BASIC`, `buf:STANDARD`, `buf:COMMENTS`, `buf:UNARY_RPC`; `buf:FILE`, `buf:PACKAGE`, `buf:WIRE_JSON`, `buf:WIRE`), opt-in rules, and typed `params`.

Because `buf-rules@v0.3.0` imports `github.com/greatliontech/pb-rules@v0.1.1` for shared CEL helpers, `pb dep tidy` automatically pins **both** `buf-rules@v0.3.0` and transitive `pb-rules@v0.1.1` in `pb.lock` under `rulesets:`. See [Migrating from Buf](migrating-from-buf.md#6-graduating-from-buf-rules-to-pb-rules) for the category/rule mapping and graduation path from `buf-rules` to `pb-rules`.

### Choosing Breaking Baselines (`--against`)

`pb breaking` and `pb check` accept six baseline forms without shelling out to host `git`:

- **Local Git revision**: `pb breaking --against main`, `HEAD~1`, `v1.2.0`
- **Pinned lockfile release**: `pb breaking --against pinned`
- **Remote module version**: `pb breaking --against github.com/acme/orders@v1.2.0`
- **Remote Git ref (ideal for `fetch-depth: 1` shallow CI clones)**: `pb breaking --against https://github.com/acme/orders.git#main` (append `,subdir=<rel>` when the module lives inside a repository subdirectory, e.g. `https://github.com/acme/monorepo.git#main,subdir=apis/orders`)
- **Local directory**: `pb breaking --against ../orders-v1`
- **Compiled descriptor set**: `pb breaking --against ./baseline.binpb`

---

## 2. Suppressing Findings (`ignore` & `// pb:ignore`)

`lint.ignore` and `breaking.ignore` accept **either bare scalar glob shorthand** (`- acme/legacy/**`, which `pb fmt` canonicalizes to `- paths: [acme/legacy/**]`) **or a `{paths, rules?}` object** (scoping the waiver to specific rules). Set `lint.disallow_comment_ignores: true` when policy requires all waivers to be reviewed centrally in `pb.yaml`:

```yaml title="ignore/pb.yaml"
module: github.com/acme/orders
root: proto
lint:
  rulesets:
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - pb:STYLE
  ignore:
    - paths:
        - acme/legacy/**
    - paths:
        - acme/orders/v1/compat.proto
      rules:
        - pb:FIELD_LOWER_SNAKE_CASE
  disallow_comment_ignores: true
```

When `disallow_comment_ignores` is omitted (the default), you can also attach one or more leading `// pb:ignore <RULE> [reason]` line comments directly above a declaration:

```protobuf title="proto/acme/orders/v1/legacy.proto"
syntax = "proto3";

package acme.orders.v1;

message LegacyOrder {
  // pb:ignore pb:FIELD_LOWER_SNAKE_CASE preserved for wire JSON compatibility
  string orderID = 1;
}
```

---

## 3. Authoring Custom `*.rules.yaml` Rules

Custom `*.rules.yaml` files are authored in `celEnv: 1`:
- **`pb lint` and `pb breaking`** evaluate only rulesets explicitly imported in `pb.yaml` under `lint.rulesets` / `breaking.rulesets` (note that `path: .` on a `root: proto` module resolves inside `proto/`, so rules in `./rules` outside `proto/` use `path: ./rules`).
- **Sharing helpers via `imports`**: Any `*.rules.yaml` file (or multiple sibling files repeating the same import) can import local helper directories or external rulesets like `github.com/greatliontech/pb-rules@v0.1.1` to reuse exported functions via `<alias>.<fn>(...)`.
- **`pb test`** discovers `*.rules.yaml` files directly from the target directory tree without requiring `pb.yaml` `rulesets` imports.

Wire a project-local `./rules` directory alongside `pb-rules` in `pb.yaml`:

```yaml title="local-rules/pb.yaml"
module: github.com/acme/orders
root: proto
lint:
  rulesets:
    - path: ./rules
      alias: acme
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - acme:DOCS
    - acme:NAMING
    - pb:EDITIONS
    - pb:STYLE
breaking:
  against: main
  rulesets:
    - path: ./rules
      alias: acme
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - acme:ORG
    - acme:WIRE
    - pb:SOURCE
```

Each rule's `cel` expression returns `true` when the declaration conforms and `false` to emit a diagnostic (`message` accepts either a static string or `{cel: <expr>}`):

```yaml title="rules/org_helpers.rules.yaml"
celEnv: 1
imports:
  - path: github.com/greatliontech/pb-rules
    version: v0.1.1
    alias: core
rules:
  - id: STABLE_GO_PACKAGE_IMMUTABLE
    kind: breaking
    target: file
    severity: error
    tags:
      - ORG
    cel: old == null || !core.stablePackage(old.package) || core.fileSameOption(old, new, "go_package")
    message: stable package files cannot change option go_package
```

```yaml title="rules/acme.rules.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.rules.schema.json
celEnv: 1
functions:
  - name: hasDocComment
    params:
      - name: c
        type: map(string, dyn)
    returns: bool
    cel: c["leading"].trim() != ""
rules:
  - id: SERVICE_DOC_REQUIRED
    kind: lint
    target: service
    severity: error
    tags:
      - DOCS
    cel: hasDocComment(comments(service))
    message:
      cel: "\"service \" + service.name + \" must have a leading doc comment\""
  - id: RPC_REQUEST_SUFFIX
    kind: lint
    target: method
    severity: error
    tags:
      - NAMING
    params:
      - name: suffix
        type: string
        default: Request
    cel: method.input_type.endsWith(params.suffix)
    message:
      cel: "\"RPC \" + method.name + \" input \" + method.input_type + \" must end with \" + params.suffix"
  - id: MESSAGE_PASCAL
    kind: lint
    target: message
    severity: error
    tags:
      - NAMING
    cel: message.name == case(message.name, "pascal")
    message:
      cel: "\"message \" + message.name + \" must be PascalCase\""
    fix:
      replacement_cel: case(message.name, "pascal")
  - id: ENUM_VALUE_NO_DELETE
    kind: breaking
    target: enum-value
    severity: error
    tags:
      - WIRE
    cel: new != null
    message:
      cel: "\"enum value \" + old.name + \" (=\" + string(old.number) + \") was deleted\""
```

See the [`celEnv: 1` Reference](../reference/cel-env-1.md) for all 11 targets, bound variables, and 21 `pb` built-in helper functions and `matches`.

---

## 4. Testing Rules with `pb test` (`*.test.yaml` & `*_test.proto`)

Pair your `*.rules.yaml` files with declarative `*.test.yaml` suites (testing `lint`, `breaking`, `params`, `severity`, and `want_fixed` quick-fix golden outputs) and/or `*_test.proto` inline fixtures:

```yaml title="rules/acme.test.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.test.schema.json
cases:
  - name: fixes_non_pascal_message_name
    rules:
      - MESSAGE_PASCAL
    files:
      acme/v1/item.proto: |
        syntax = "proto3";
        package acme.v1;
        message line_item {}
    want:
      - rule: MESSAGE_PASCAL
        path: acme/v1/item.proto
        line: 3
        column: 1
        message: message line_item must be PascalCase
    want_fixed:
      acme/v1/item.proto: |
        syntax = "proto3";
        package acme.v1;
        message LineItem {}
  - name: detects_deleted_enum_value
    rules:
      - ENUM_VALUE_NO_DELETE
    old_files:
      acme/v1/state.proto: |
        syntax = "proto3";
        package acme.v1;
        enum State {
          STATE_UNSPECIFIED = 0;
          STATE_ACTIVE = 1;
        }
    new_files:
      acme/v1/state.proto: |
        syntax = "proto3";
        package acme.v1;
        enum State {
          STATE_UNSPECIFIED = 0;
        }
    want:
      - rule: ENUM_VALUE_NO_DELETE
        path: acme/v1/state.proto
        line: 5
        column: 3
        message: enum value STATE_ACTIVE (=1) was deleted
        base: true
```

For quick single-file `lint` rule assertions, add an inline `*_test.proto` fixture with `// pb:test rules:` and `// want` comments:

```protobuf title="rules/acme_test.proto"
// pb:test rules: MESSAGE_PASCAL
edition = "2023";

package acme.v1;

message line_item {} // want error MESSAGE_PASCAL: message line_item must be PascalCase
```

Execute all suites (or filter to a single rule):

```sh
pb test ./rules
pb test --rule MESSAGE_PASCAL ./rules
```

---

## 5. Publishing a Shared Organization Ruleset

To share custom governance rules across every repository in your organization, publish a standard Git repository containing `pb.yaml` and your `*.rules.yaml` / `*.test.yaml` files:

```text
github.com/acme/proto-rules/
├── pb.yaml
├── lint/
│   ├── org.rules.yaml
│   └── org.test.yaml
└── breaking/
    ├── org.rules.yaml
    └── org.test.yaml
```

```yaml title="org-rules/pb.yaml"
module: github.com/acme/proto-rules
```

Validate and tag a signed release:

```sh
pb fmt --check -d
pb test
git tag -s v0.1.0 -m "Release v0.1.0"
git push origin v0.1.0
```

Downstream repositories import `github.com/acme/proto-rules` alongside `pb-rules` (pinned by archive digest and Git provenance in `pb.lock`):

```yaml title="downstream/pb.yaml"
module: github.com/acme/orders
root: proto
lint:
  rulesets:
    - path: github.com/acme/proto-rules
      version: v0.1.0
      alias: acme
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - acme:ORG
    - pb:EDITIONS
    - pb:STYLE
```
