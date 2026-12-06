# Lint, Breaking-Change Detection & Custom Rules

`pb` evaluates all lint and breaking-change rules through a pure, cost-bounded CEL engine (**`celEnv: 1`**) with typed rule parameters, deterministic `--fix` quick-fixes, and built-in declarative rule test suites (`pb test`).

---

## 1. Using & Tuning External Rulesets (`buf-rules`)

Import version-pinned rulesets in `pb.yaml` under `lint.rulesets` and `breaking.rulesets`:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.2.2
      alias: buf
  enable:
    - buf:COMMENT_SERVICE
    - buf:STANDARD
  exclude:
    - buf:PACKAGE_DIRECTORY_MATCH
  severity:
    buf:COMMENT_SERVICE: warning
  params:
    buf:ENUM_ZERO_VALUE_SUFFIX:
      suffix: _UNSPECIFIED
    buf:SERVICE_SUFFIX:
      suffix: API
  ignore:
    - paths:
        - acme/legacy/**
      rules:
        - buf:FIELD_LOWER_SNAKE_CASE
breaking:
  against: main
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.2.2
      alias: buf
  enable:
    - buf:FILE
  params:
    buf:FILE:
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

### `buf-rules` Categories & Parameters Reference

[`github.com/greatliontech/buf-rules`](https://github.com/greatliontech/buf-rules) implements 113 Buf lint and breaking rules with typed `params`:

| Kind | Category Tag | Scope |
| :--- | :--- | :--- |
| **`lint`** | `buf:MINIMAL` | Package presence, directory/package layout, unique package per directory, and acyclic package imports |
| **`lint`** | `buf:BASIC` | `MINIMAL` + PascalCase/snake_case/UPPER_SNAKE_CASE naming, first enum value zero, no enum alias, no `required` fields, explicit `syntax`/`edition`, and used non-`public` imports |
| **`lint`** | `buf:STANDARD` | `BASIC` + `lower_snake_case.proto` filenames, enum value prefix & zero-value suffix, package version suffix, `Service` suffix, unique `Request`/`Response` types, and standard RPC naming |
| **`lint`** | `buf:COMMENTS` | Non-empty leading doc comments on enums, enum values, fields, messages, oneofs, services, and RPCs |
| **`lint`** | `buf:UNARY_RPC` | Disallows client- and server-streaming RPCs |
| **`breaking`** | `buf:FILE` | Per-file source, wire, and generated-stub compatibility (strictest; catches moving types between files) |
| **`breaking`** | `buf:PACKAGE` | Per-package source, wire, and generated-stub compatibility (allows moving types between files in the same package) |
| **`breaking`** | `buf:WIRE_JSON` | Binary wire + ProtoJSON field/enum name compatibility |
| **`breaking`** | `buf:WIRE` | Binary wire-only compatibility |

In addition to the categorized rules above, `buf-rules` includes individual opt-in rules (`buf:IMPORT_NO_WEAK`, `buf:STABLE_PACKAGE_NO_IMPORT_UNSTABLE`, `buf:FIELD_SAME_CTYPE`, `buf:FIELD_SAME_LABEL`, `buf:FILE_SAME_JAVA_STRING_CHECK_UTF8`, `buf:MESSAGE_SAME_MESSAGE_SET_WIRE_FORMAT`) that can be enabled explicitly by rule ID in `enable:`.

Typed `params` supported on `buf-rules`:

| Target Rule / Tag | Parameter | Type & Default |
| :--- | :--- | :--- |
| `buf:ENUM_ZERO_VALUE_SUFFIX` | `suffix` | `string` (default `"_UNSPECIFIED"`) |
| `buf:SERVICE_SUFFIX` | `suffix` | `string` (default `"Service"`) |
| `buf:RPC_REQUEST_STANDARD_NAME` | `allow_empty` | `bool` (default `false`) |
| `buf:RPC_RESPONSE_STANDARD_NAME` | `allow_empty` | `bool` (default `false`) |
| `buf:RPC_REQUEST_RESPONSE_UNIQUE` | `allow_same`, `allow_empty_requests`, `allow_empty_responses` | `bool` (all default `false`) |
| `buf:FILE`, `buf:PACKAGE`, `buf:WIRE_JSON`, `buf:WIRE` *(or any individual `buf:*` breaking rule)* | `ignore_unstable_packages` | `bool` (default `false` — skips `v1alpha1`, `v1beta1`, `v1test`, etc. when `true`) |

### Choosing Breaking Baselines (`--against`)

`pb breaking` and `pb check` accept six baseline forms without shelling out to host `git`:

- **Local Git revision**: `pb breaking --against main`, `HEAD~1`, `v1.2.0`
- **Pinned lockfile release**: `pb breaking --against pinned`
- **Remote module version**: `pb breaking --against github.com/acme/orders@v1.2.0`
- **Remote Git ref (ideal for `fetch-depth: 1` shallow CI clones)**: `pb breaking --against https://github.com/acme/orders.git#main`
- **Local directory**: `pb breaking --against ../orders-v1`
- **Compiled descriptor set**: `pb breaking --against ./baseline.binpb`

---

## 2. Suppressing Findings (`ignore` & `// pb:ignore`)

Prefer path-scoped `ignore` entries in `pb.yaml` for legacy directories, or attach a leading `// pb:ignore <RULE> [reason]` comment directly above a declaration:

```protobuf title="proto/acme/orders/v1/legacy.proto"
syntax = "proto3";

package acme.orders.v1;

message LegacyOrder {
  // pb:ignore buf:FIELD_LOWER_SNAKE_CASE preserved for wire JSON compatibility
  string orderID = 1;
}
```

Set `lint.disallow_comment_ignores: true` in `pb.yaml` when organization policy requires all waivers to be reviewed centrally in `pb.yaml`.

---

## 3. Authoring Custom `*.rules.yaml` Rules

Custom `*.rules.yaml` files are authored in `celEnv: 1`:
- **`pb lint` and `pb breaking`** evaluate only rulesets explicitly imported in `pb.yaml` under `lint.rulesets` / `breaking.rulesets` (for example `path: ./rules` with `alias: acme` — note that `path: .` on a `root: proto` module resolves inside `proto/`, so rules in `./rules` outside `proto/` use `path: ./rules`).
- **`pb test`** discovers `*.rules.yaml` files directly from the target directory tree without requiring `pb.yaml` `rulesets` imports.

Each rule's `cel` expression returns `true` when the declaration conforms and `false` to emit a diagnostic:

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

See the [`celEnv: 1` Reference](../reference/cel-env-1.md) for all 11 targets, bound variables, and 22 helper functions.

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

Execute all suites (or filter to a single rule):

```sh
pb test ./rules
pb test --rule MESSAGE_PASCAL ./rules
```

---

## 5. Publishing a Shared Organization Ruleset

To share custom governance rules across every repository in your organization, place `pb.yaml` (`module: github.com/acme/proto-rules`), your `*.rules.yaml` files, and your `*.test.yaml` suites in a Git repository, verify with `pb fmt --check && pb test`, and tag `v0.1.0`. Downstream repositories import `github.com/acme/proto-rules` alongside `buf-rules` in `lint.rulesets` and `breaking.rulesets`, pinned by digest and provenance in `pb.lock`.
