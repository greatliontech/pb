# Lint, Breaking-Change Detection & Custom Rules

`pb` evaluates both lint and breaking-change checks through a pure, cost-bounded CEL engine (`celEnv: 1`) with typed rule parameters, deterministic `--fix` quick-fixes, and built-in declarative rule test suites (`pb test`).

---

## 1. Using External Rulesets (`buf-rules`)

Import version-pinned rulesets in `pb.yaml` under `lint.rulesets` and `breaking.rulesets`:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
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
      version: v0.3.0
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

### Choosing Breaking Baselines (`--against`)

`pb breaking` and `pb check` support six baseline forms without shelling out to `git`:

- **Local Git revision**: `pb breaking --against main`, `HEAD~1`, `v1.2.0`
- **Pinned lockfile release**: `pb breaking --against pinned`
- **Remote module version**: `pb breaking --against github.com/acme/orders@v1.2.0`
- **Remote Git ref (ideal for shallow CI clones)**: `pb breaking --against https://github.com/acme/orders.git#main`
- **Local directory**: `pb breaking --against ../orders-v1`
- **Compiled descriptor set**: `pb breaking --against ./baseline.binpb`

---

## 2. Suppressing Findings (`ignore` & `// pb:ignore`)

Prefer path-scoped `ignore` rules in `pb.yaml` for legacy directories, or attach a leading `// pb:ignore <RULE> [reason]` comment directly to a declaration:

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

Any `*.rules.yaml` file inside your module (or in a local ruleset directory imported via `path: ./rules`) is compiled and evaluated in `celEnv: 1`. Each rule expression returns `true` when the declaration conforms and `false` to emit a diagnostic:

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

Pair your `*.rules.yaml` files with declarative `*.test.yaml` suites (covering `lint`, `breaking`, `params`, `severity`, and `want_fixed` golden outputs) and/or `*_test.proto` inline fixtures:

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

Execute all suites (or filter to one rule):

```sh
pb test
pb test --rule MESSAGE_PASCAL ./rules
```
