# `celEnv: 1` Rule & Override Reference

`pb` evaluates all lint rules, breaking-change rules, dynamic diagnostic messages, deterministic quick-fixes (`*.rules.yaml`), and dynamic file-option overrides (`pb.yaml` `generate.overrides[].cel`) inside a pure, hermetic, cost-bounded Common Expression Language environment versioned as **`celEnv: 1`**.

`pb` embeds **zero hardcoded rules**: every lint or breaking rule is authored in `celEnv: 1` (either in external version-pinned rulesets such as [`github.com/greatliontech/pb-rules`](https://github.com/greatliontech/pb-rules) or [`github.com/greatliontech/buf-rules`](https://github.com/greatliontech/buf-rules), or in project-local `*.rules.yaml` files).

## Contents

- [Environment Properties & Cost Bounds](#environment-properties--cost-bounds)
- [Types & Standard CEL Extensions](#types--standard-cel-extensions)
- [Rule Targets & Bound Variables](#rule-targets--bound-variables) ([`kind: lint`](#kind-lint-bound-variables) · [`kind: breaking`](#kind-breaking-bound-variables--semantic-alignment) · [`generate.overrides`](#generateoverridescel-bound-variables) · [Reserved Names](#reserved-binding-names))
- [Built-In `pb` Helper Functions](#built-in-pb-helper-functions)
- [Reusable Functions, Dynamic Messages, and Deterministic Quick-Fixes](#reusable-functions-dynamic-messages-and-deterministic-quick-fixes)

---

## Environment Properties & Cost Bounds

- **Pure & Hermetic**: Zero filesystem, environment variable, clock, or network access. Evaluation is a deterministic pure function of compiled Protobuf descriptors and typed rule parameters.
- **Registry Isolation**: Every `celEnv: 1` instance builds an isolated descriptor and extension registry (never touching `protoregistry.GlobalFiles` or `protoregistry.GlobalTypes`), decoding all custom options and Editions `FeatureSet` extensions from the project's compiled closure.
- **Bounded Runtime Cost**: Every rule predicate (`cel`), dynamic message (`message.cel`), quick-fix (`fix.replacement_cel`), and file-option override (`overrides[].cel`) executes under a strict CEL runtime cost ceiling:
  $$\text{costLimit} = 1{,}000{,}000 + 10{,}000 \times N_{\text{declarations}}$$
  where $N_{\text{declarations}}$ is the total declaration count across the indexed `new` (and, for `breaking`, `old`) schema sets. Non-recursive user `functions` charge their actual dynamic call cost against the caller's budget.
- **Synthetic Filtering**: Compiler-synthesized `map<K, V>` entry messages (`map_entry: true`) and synthetic `proto3` `optional` oneofs are automatically excluded from target populations, `messages(...)`, and `resolve(...)`.

---

## Types & Standard CEL Extensions

### Primitive, Collection, and Descriptor Types

Closed `celEnv: 1` type expressions accepted in `functions[].params[].type` and `functions[].returns`:

| Category | Type Expressions |
| :--- | :--- |
| Primitives | `bool`, `int`, `uint`, `double`, `string`, `bytes`, `null`, `dyn` |
| Parameterized Collections | `list(T)`, `map(K, V)` (where `K` is `bool`, `int`, `uint`, `string`, or `dyn`) |
| Protobuf Descriptors | `google.protobuf.FileDescriptorProto`, `google.protobuf.DescriptorProto`, `google.protobuf.FieldDescriptorProto`, `google.protobuf.OneofDescriptorProto`, `google.protobuf.EnumDescriptorProto`, `google.protobuf.EnumValueDescriptorProto`, `google.protobuf.ServiceDescriptorProto`, `google.protobuf.MethodDescriptorProto` |

Rule parameter declarations (`rules[].params[].type`), which require a YAML-instantiable `default` value, accept `bool`, `int`, `uint`, `double`, `string`, `dyn`, `list(T)`, and `map(K, V)` where `K` is `string` or `dyn` (element and value types are recursively YAML-instantiable, while `bytes`, `null`, and `*DescriptorProto` are function-only types).

`features(desc)` additionally returns `google.protobuf.FeatureSet`, and `cel.OptionalTypes()` (`optional.of(...)`, `optional.none()`, `opt.?field`, `hasValue()`, `value()`, `orValue(...)`) is enabled across all `celEnv: 1` expressions.

### Enabled CEL Extension Libraries

| Library | Version | Representative Functions / Macros |
| :--- | :--- | :--- |
| `cel.OptionalTypes` | standard | `optional.of`, `optional.none`, `optional.ofNonZeroValue`, `.?`, `or`, `orValue` |
| `ext.Strings` | `v5` | `.charAt`, `.indexOf`, `.lastIndexOf`, `.lowerAscii`, `.upperAscii`, `.replace`, `.split`, `.substring`, `.trim`, `.join`, `.quote`, `.format`, `.reverse` |
| `ext.Lists` | `v3` | `.slice`, `.flatten`, `.reverse`, `.distinct`, `.sort`, `.sortBy`, `lists.range` |
| `ext.Math` | `v3` | `math.greatest`, `math.least`, `math.abs`, `math.ceil`, `math.floor`, `math.round`, `math.trunc`, `math.sign`, bitwise helpers |
| `ext.Encoders` | `v1` | `base64.encode`, `base64.decode` |
| `ext.Bindings` | `v1` | `cel.bind(var, initExpr, bodyExpr)` |
| `ext.Sets` | `v0` | `sets.contains`, `sets.equivalent`, `sets.intersects` |
| `ext.TwoVarComprehensions` | `v0` | Two-variable list/map macros (`.all(i, v, ...)`, `.exists(i, v, ...)`, `.transformList`, `.transformMap`) |
| `ext.Protos` | `v0` | `proto.hasExt`, `proto.getExt` |
| `ext.Regex` | `v0` | `regex.extract`, `regex.extractAll`, `regex.replace` (plus standard CEL `.matches(regex)`) |

---

## Rule Targets & Bound Variables

Every rule in `*.rules.yaml` declares `kind` (`lint` or `breaking`) and `target` (one of the **11** schema targets below). When a rule declares `params`, each parameter `<name>` is bound at its static type as **`params.<name>`**.

### `kind: lint` Bound Variables

| `target` | Bound Variables | Finding Location |
| :--- | :--- | :--- |
| `file` | `file` (`FileDescriptorProto`) | File (`line: 1, col: 1` or syntax/package span) |
| `package` | `pkg` (`string`), `files` (`list(FileDescriptorProto)` in that package) | First file in `files` (`line: 0` unless located on `package` statement) |
| `message` | `message` (`DescriptorProto`), `file` (`FileDescriptorProto`) | Message declaration span |
| `field` | `field` (`FieldDescriptorProto`), `file` (`FileDescriptorProto`) | Regular/map field declaration span (excludes extensions) |
| `extension` | `extension` (`FieldDescriptorProto`), `file` (`FileDescriptorProto`) | `extend` field declaration span |
| `oneof` | `oneof` (`OneofDescriptorProto`), `file` (`FileDescriptorProto`) | Non-synthetic `oneof` declaration span |
| `enum` | `enum` (`EnumDescriptorProto`), `file` (`FileDescriptorProto`) | Enum declaration span |
| `enum-value` | `enumValue` (`EnumValueDescriptorProto`), `file` (`FileDescriptorProto`) | Enum value declaration span |
| `service` | `service` (`ServiceDescriptorProto`), `file` (`FileDescriptorProto`) | Service declaration span |
| `method` | `method` (`MethodDescriptorProto`), `file` (`FileDescriptorProto`) | RPC method declaration span |
| `set` | `files` (`list(FileDescriptorProto)` across all checked files) | Unlocated (`path: ""`, `line: 0`) |

### `kind: breaking` Bound Variables & Semantic Alignment

`pb breaking` aligns baseline (`old`) and candidate (`new`) declarations semantically before evaluating rules. On added entities, `old` (and `oldFile` / `oldPackage` / `oldFiles`) is `null`. On deleted entities, `new` (and `newFile` / `newPackage` / `newFiles`) is `null`, and any resulting finding is anchored to the baseline declaration and tagged `[base]` (`"base": true` in JSON).

| `target` | Semantic Alignment Key | Bound Variables (nullable when absent on that side) |
| :--- | :--- | :--- |
| `file` | Canonical `.proto` import path | `old` (`FileDescriptorProto?`), `new` (`FileDescriptorProto?`) |
| `package` | Protobuf package name | `oldPackage` (`string?`), `newPackage` (`string?`), `oldFiles` (`list(FileDescriptorProto)?`), `newFiles` (`list(FileDescriptorProto)?`) |
| `message` | Fully qualified name (`acme.v1.Order`) | `old`, `new` (`DescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `field` | `(parent message FQN, field number)` | `old`, `new` (`FieldDescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `extension` | Fully qualified extension name | `old`, `new` (`FieldDescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `oneof` | `(parent message FQN, oneof name)` | `old`, `new` (`OneofDescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `enum` | Fully qualified name | `old`, `new` (`EnumDescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `enum-value` | `(parent enum FQN, number)` (ties broken by name for `allow_alias = true`) | `old`, `new` (`EnumValueDescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `service` | Fully qualified name | `old`, `new` (`ServiceDescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `method` | `(parent service FQN, method name)` | `old`, `new` (`MethodDescriptorProto?`), `oldFile`, `newFile` (`FileDescriptorProto?`) |
| `set` | Evaluated once across both whole sets | `oldFiles` (`list(FileDescriptorProto)`), `newFiles` (`list(FileDescriptorProto)`) |

### `generate.overrides[].cel` Bound Variables

In `pb.yaml` `generate.overrides[].cel`:
- Bound variable: **`file`** (`google.protobuf.FileDescriptorProto`, reflecting the file's **pre-override** authored descriptor).
- Allowed return types: scalar compatible with the target `FileOptions` field (`string`, `bool`, `int`, `uint`, `double`, `bytes`, or enum name/number) **or** `optional_type(<scalar>)`.
- Returning `optional.none()` leaves the file's option untouched, whereas returning bare `null` is a runtime evaluation error.

```yaml title="pb.yaml"
module: github.com/acme/orders
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**/*.proto"
      option: go_package
      cel: "file.package != \"\" ? optional.of(\"github.com/acme/orders/gen/go/\" + file.package.replace(\".\", \"/\")) : optional.none()"
```

### Reserved Binding Names

Ruleset `alias` names (in `pb.yaml` `rulesets` and `*.rules.yaml` `imports`) cannot shadow any reserved `celEnv: 1` variable or target name:
`file`, `files`, `pkg`, `package`, `message`, `field`, `oneof`, `enum`, `enumValue`, `service`, `method`, `extension`, `set`, `old`, `new`, `oldFile`, `newFile`, `oldFiles`, `newFiles`, `oldPackage`, `newPackage`, `params`.

---

## Built-In `pb` Helper Functions

All descriptor-taking helpers propagate `null` cleanly (`fn(null) == null`), making `breaking` expressions like `old != null && fullName(old) == fullName(new)` ergonomic and safe. For `breaking` rules, helpers automatically inspect the schema side (`old` vs `new`) that owns the passed descriptor argument.

| Function | Signature | Description |
| :--- | :--- | :--- |
| `comments` | `comments(desc) -> map(string, dyn)` | Returns source comments attached to `desc`: `{"leading": string, "trailing": string, "detached": list(string)}`. |
| `parent` | `parent(desc) -> dyn` | Returns the enclosing `DescriptorProto`, `EnumDescriptorProto`, `ServiceDescriptorProto`, or `FileDescriptorProto` of `desc`, or `null` when `desc` is a `FileDescriptorProto`. |
| `file` | `file(desc) -> FileDescriptorProto` | Returns the declaring `FileDescriptorProto` of any descriptor `desc`. |
| `fullName` | `fullName(desc) -> string` | Returns the fully qualified Protobuf name of `desc` (without leading `.`), or the canonical import path when `desc` is a `FileDescriptorProto`. |
| `messages` | `messages(fileOrFilesOrMsg) -> list(dyn)` | Recursively returns all non-map-entry `DescriptorProto` messages declared under a `FileDescriptorProto`, `list(FileDescriptorProto)`, or `DescriptorProto`. |
| `enums` | `enums(fileOrFilesOrMsg) -> list(dyn)` | Recursively returns all top-level and nested `EnumDescriptorProto` enums declared under a file, file list, or message. |
| `extensions` | `extensions(fileOrFilesOrMsg) -> list(dyn)` | Recursively returns all `FieldDescriptorProto` `extend` declarations under a file, file list, or message. |
| `services` | `services(fileOrFilesOrMsg) -> list(dyn)` | Returns all `ServiceDescriptorProto` services declared in a `FileDescriptorProto` or `list(FileDescriptorProto)`. |
| `resolve` | `resolve(fqn: string) -> dyn` | Looks up a non-synthetic declaration in the candidate (`new`) schema by fully qualified name (accepting optional leading `.`), returning its `*DescriptorProto` or `null` if absent. |
| `fileByName` | `fileByName(path: string) -> dyn` | Looks up a `FileDescriptorProto` in the candidate (`new`) schema by canonical forward-slash import path, or `null` if absent. |
| `imports` | `imports(file: FileDescriptorProto) -> list(FileDescriptorProto)` | Returns the direct `import` `FileDescriptorProto`s of `file` in declaration order. |
| `visible` | `visible(file: FileDescriptorProto) -> list(FileDescriptorProto)` | Returns `[file]` followed by `file`'s direct imports and all transitively reachable `import public` `FileDescriptorProto`s. |
| `references` | `references(file: FileDescriptorProto) -> list(string)` | Returns deduplicated fully qualified names referenced by `file` across field/map types, RPC request/response types, `extend` targets, and custom options. |
| `features` | `features(desc) -> google.protobuf.FeatureSet` | Returns the fully inherited and resolved Editions `FeatureSet` for `desc` across `proto2`, `proto3`, and Editions `2023`..`2026` (including custom feature extensions). |
| `syntax` | `syntax(file: FileDescriptorProto) -> string` | Returns the file's declared syntax mode: `"editions"` for all Editions files (specific edition numbers live on `file.edition`), `"proto3"`, `"proto2"` (when `syntax = "proto2";` is explicitly written), or `""` when `syntax` is omitted in implicit proto2. |
| `dir` | `dir(file: FileDescriptorProto) -> string` | Returns the slash-separated directory of `file.name` (`""` for root-level files without `/`). |
| `unique` | `unique(list(dyn)) -> list(dyn)` | Returns elements in original order with structural duplicates removed. |
| `options` | `options(desc) -> map(string, dyn)` | Decodes all explicitly set standard options and custom extensions on `desc` into a CEL map keyed by standard field name (`"deprecated"`) and parenthesized extension FQN (`"(acme.v1.my_opt)"`). |
| `words` | `words(s: string) -> list(string)` | Splits an identifier across `_`, `-`, `.`, `/`, spaces, and camelCase / acronym boundaries (`"HTTPServerID"` -> `["HTTP", "Server", "ID"]`). |
| `case` | `case(name: string, style: string) -> string` | Converts `name` (via `words(name)`) to `"pascal"`, `"camel"`, `"snake"`, or `"upper-snake"` (errors on unknown `style`). |
| `packageCycles` | `packageCycles(files: list(FileDescriptorProto)) -> list(list(string))` | Computes strongly connected Protobuf package import cycles (Tarjan's algorithm), returning each cycle as a lexically sorted strongly connected component of `>= 2` unique package names (`["a.v1", "b.v1"]`, `[]` when acyclic). |
| `matches` | `s.matches(pattern: string) -> bool` / `matches(s: string, pattern: string) -> bool` | Standard CEL RE2 regular expression match predicate. |

---

## Reusable Functions, Dynamic Messages, and Deterministic Quick-Fixes

### Non-Recursive `functions` (`*.rules.yaml`)

Rulesets can factor shared predicates and transformations into `functions`:

- **Local calls**: `<fn>(arg1, ...)` anywhere in the same ruleset (across all `*.rules.yaml` files in that ruleset).
- **Imported calls**: `<alias>.<fn>(arg1, ...)` when imported via `imports: [{path, version?, alias}]`.
- **Non-recursive**: Direct or mutual recursion across ruleset `functions` is rejected at compile time.

### Dynamic Diagnostic Messages (`message.cel`)

`message` accepts either a static single-line string or `{cel: <expr>}` where `<expr>` has static return type `string`, is evaluated in the exact same variable/parameter scope only when `cel` returns `false`, and must yield a non-empty single-line string.

### Deterministic Quick-Fixes (`fix.replacement_cel`)

`kind: lint` rules (on any target other than `set`) may declare `fix: {replacement_cel: <expr>}` where `<expr>` has static return type `string`. When `pb lint --fix` runs (or when an editor invokes `pb lsp` Quick Fix code actions), `pb` replaces a deterministic target span:

| Rule `target` | Replaced Source Span |
| :--- | :--- |
| `file` | Entire `.proto` file byte range `[0, len(file))` |
| `package` | Full `package ...;` statement span when the replacement begins with `package `, otherwise the package identifier span (`acme.v1`) |
| `message`, `field`, `extension`, `oneof`, `enum`, `enum-value`, `service`, `method` | The declaration's identifier name span (`SourceCodeInfo` tag `1`, falling back to the full declaration span if unnamed) |

If two findings produce overlapping byte edits in the same file, or if a patched file fails `.proto` syntax re-verification, `pb lint --fix` aborts without mutating any file on disk.

```yaml title="naming.rules.yaml"
celEnv: 1
imports:
  - path: github.com/greatliontech/pb-rules
    version: v0.1.1
    alias: core
functions:
  - name: hasLeadingDoc
    params:
      - name: d
        type: google.protobuf.DescriptorProto
    returns: bool
    cel: comments(d)["leading"].trim() != ""
rules:
  - id: MESSAGE_PASCAL_CASE
    kind: lint
    target: message
    severity: error
    tags:
      - STYLE
    cel: message.name == case(message.name, "pascal")
    message:
      cel: "\"message \" + message.name + \" must use PascalCase (\" + case(message.name, \"pascal\") + \")\""
    fix:
      replacement_cel: case(message.name, "pascal")
  - id: STABLE_MESSAGE_DOC_REQUIRED
    kind: lint
    target: message
    severity: warning
    tags:
      - DOCS
    cel: "!core.stablePackage(file.package) || hasLeadingDoc(message)"
    message: messages in stable packages must have a leading doc comment
  - id: NO_LEGACY_REQUIRED_FIELD
    kind: lint
    target: field
    severity: error
    tags:
      - EDITIONS
    cel: features(field).field_presence != 3
    message:
      cel: "\"field \" + field.name + \" must not use LEGACY_REQUIRED presence\""
  - id: NO_DEPRECATED_FIELDS_WITHOUT_DOC
    kind: lint
    target: field
    severity: warning
    tags:
      - DOCS
    cel: "!(\"deprecated\" in options(field) && bool(options(field)[\"deprecated\"])) || comments(field)[\"leading\"].trim() != \"\""
    message:
      cel: "\"deprecated field \" + field.name + \" must explain its replacement in a leading comment\""
  - id: NO_PACKAGE_CYCLES
    kind: lint
    target: set
    severity: error
    tags:
      - STRUCTURE
    cel: packageCycles(files).size() == 0
    message:
      cel: "\"cyclic package imports detected: \" + packageCycles(files).map(c, c.join(\" -> \")).join(\"; \")"
  - id: FIELD_NO_DELETE
    kind: breaking
    target: field
    severity: error
    tags:
      - WIRE
      - FILE
    cel: new != null
    message:
      cel: "\"field \" + string(old.number) + \" (\" + old.name + \") on \" + fullName(parent(old)) + \" was deleted\""
```
