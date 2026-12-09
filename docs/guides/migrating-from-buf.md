# Migrating from Buf (`pb migrate`)

`pb migrate` performs a deterministic, zero-heuristic, one-shot conversion of Buf `v1`, `v1beta1`, and `v2` repositories (`buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen.yaml`, and `buf.gen.*.yaml`) into `pb.yaml` and `pb.lock` (creating `pb.work` only when migrating multi-module workspaces).

`pb` carries zero runtime compatibility shims for `buf.*` files: once `pb migrate` finishes cleanly, `pb.yaml` and `pb.lock` are your sole configuration files.

---

## 1. Quick Migration

From your repository root on a clean Git working tree (add `--remove-buf` if you want `buf.*` removed automatically when migration succeeds with zero `!!` facts; `pb migrate` is not a dry run — it writes `pb.yaml`/`pb.work` and rewrites `// buf:lint:ignore` comments in `.proto` files even when unmapped `!!` items cause exit `1`, unless `--no-rewrite-comments` is passed):

```sh
pb migrate --remove-buf
```

When `buf.yaml` lives inside a subdirectory (for example `proto/buf.yaml`):

```sh
pb migrate --dir proto --remove-buf
```

`pb migrate` prints every translated fact (`<buf key> -> <pb form>`) and flags anything requiring an explicit mapping (`<buf key> !! <reason>`). Because `pb migrate` writes `pb.yaml` on the first run and refuses to overwrite existing `pb.*` files on re-runs, see [Troubleshooting — Buf Migration](troubleshooting.md#buf-migration-pb-migrate) if you need to re-run with `--dep` / `--plugin` flags or handle `MANIFEST_UNKNOWN`, `modules[].excludes`, or `PROTOVALIDATE` items.

Verify the migrated build:

```sh
pb fmt --check
pb check --locked
pb generate --locked
```

---

## 2. What `pb migrate` Translates

| Buf Concept | `pb` Output |
| :--- | :--- |
| Single-module `buf.yaml` (including v2 `modules: [{path: proto}]`) | Single root `pb.yaml` with `module: <git-origin-path>` and `root: proto` (no `pb.work` created) |
| Multi-module v2 `buf.yaml` or v1 `buf.work.yaml` | Root `pb.work` (`use: [...]`), per-module `pb.yaml`, and one shared root `pb.lock` |
| Implicit cross-sibling `.proto` imports (including `import option`) | Explicit `deps` entries added to each importing sibling's `pb.yaml` |
| `lint` / `breaking` categories & IDs (`DEFAULT`, `STANDARD`, `FILE`, `WIRE_JSON`, etc.) | [`github.com/greatliontech/buf-rules@v0.3.0`](https://github.com/greatliontech/buf-rules) imported as `buf` (`DEFAULT` -> `buf:STANDARD`, `except` -> `exclude`, `ignore` / `ignore_only` -> `ignore`); `pb.lock` pins both `buf-rules` and transitive `pb-rules@v0.1.1` |
| Buf rule options (`enum_zero_value_suffix`, `service_suffix`, `ignore_unstable_packages`, `rpc_allow_*`) | Typed `lint.params` / `breaking.params` on `buf-rules` (zero wrapper `.rules.yaml` boilerplate) |
| `// buf:lint:ignore <ID>` leading comments | Rewritten in place to `// pb:ignore buf:<ID>` (disable with `--no-rewrite-comments`) |
| Known BSR `deps` (`buf.build/googleapis/googleapis`, `buf.build/bufbuild/protovalidate`, Envoy, xDS, gRPC, OpenTelemetry, etc.) | Mapped to canonical Git module paths and pinned in `pb.lock` (`wellknowntypes`, `gofeatures`, and `csharpfeatures` drop cleanly because `pb` embeds WKTs) |
| `buf.gen.yaml` & `buf.gen.<name>.yaml` | Default `generate` section in `pb.yaml` plus `generate.jobs.<name>` for named templates |
| Remote BSR plugins (73 catalogued plugins: `protocolbuffers/*`, `connectrpc/*`, `grpc/*`, `bufbuild/*`, `grpc-ecosystem/*`, `anthropics/*`, `apple/*`, `pluginrpc/*`, `community/*`) | Mapped to `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<tag>` OCI plugin refs and digest-pinned in `pb.lock` |
| Local plugins (`local:` / `path:`) | Mapped to `generate.plugins[].local` with `trust.allow_local: true` |
| Managed mode (`enabled: true`, prefixes, suffixes, `override`, `disable`, `except`) | Translated to explicit `value`, `cel`, and `preserve: true` entries in `generate.overrides` |

### Notable Differences & Unmapped (`!!`) Features

- **Pinned old BSR plugin tags stay verbatim**: `pb migrate` preserves explicit `:vX.Y.Z` tags from `buf.gen.yaml` without silently upgrading them (bump any unavailable historical tag if `pb dep tidy` reports `MANIFEST_UNKNOWN`).
- **Non-goals (`PROTOVALIDATE`, `modules[].excludes`)**: Reported explicitly as `!!` lines rather than silently dropped — see [Troubleshooting — Buf Migration](troubleshooting.md#buf-migration-pb-migrate) for exact remediation steps.

---

## 3. Before & After Example

### Buf v2 Input (`buf.yaml` + `buf.gen.yaml`)

```yaml title="buf.yaml"
version: v2
modules:
  - path: proto
    name: buf.build/acme/orders
deps:
  - buf.build/googleapis/googleapis
  - buf.build/bufbuild/protovalidate
lint:
  use:
    - STANDARD
  enum_zero_value_suffix: _UNKNOWN
breaking:
  use:
    - FILE
  ignore_unstable_packages: true
```

```yaml title="buf.gen.yaml"
version: v2
clean: true
managed:
  enabled: true
  disable:
    - module: buf.build/googleapis/googleapis
  override:
    - file_option: go_package_prefix
      value: github.com/acme/orders/gen/go
plugins:
  - remote: buf.build/protocolbuffers/go:v1.36.12
    out: gen/go
    opt: paths=source_relative
  - remote: buf.build/connectrpc/go:v1.21.0
    out: gen/go
    opt: paths=source_relative
```

### Clean Go + Connect `pb.yaml`

After running `pb migrate --remove-buf`, pruning unused non-Go managed-mode overrides, and setting `breaking.against: main`, the entire repository is governed by a single concise `pb.yaml` (plus `pb.lock`, which pins both `buf-rules@v0.3.0` and its transitive helper import `pb-rules@v0.1.1`):

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
deps:
  github.com/bufbuild/protovalidate/proto/protovalidate: v0.10.0
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
    - buf:STANDARD
  params:
    buf:ENUM_ZERO_VALUE_SUFFIX:
      suffix: _UNKNOWN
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
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: go_package
      cel: "\"github.com/acme/orders/gen/go/\" + dir(file)"
```

> [!TIP]
> Because Buf's `managed.enabled: true` implicitly activates default `FileOptions` rules across C++, C#, Java, Objective-C, PHP, and Ruby simultaneously, `pb migrate` materializes all 10 language rules explicitly in `generate.overrides` so descriptor output matches Buf bit-for-bit out of the box. In a single-language repository, delete the unused language entries from `generate.overrides` as shown above.

<details>
<summary>View exact unpruned <code>pb migrate</code> output for <code>managed.enabled: true</code></summary>

```yaml title="migrated/pb.yaml"
module: github.com/acme/orders
root: proto
deps:
  github.com/bufbuild/protovalidate/proto/protovalidate: v0.10.0
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
    - buf:STANDARD
  params:
    buf:ENUM_ZERO_VALUE_SUFFIX:
      suffix: _UNKNOWN
breaking:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
    - buf:FILE
  params:
    buf:FILE:
      ignore_unstable_packages: true
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: cc_enable_arenas
      value: "true"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: csharp_namespace
      cel: "file.package == \"\" ? optional.none() : optional.of(file.package.split(\".\").map(p, case(p, \"pascal\")).join(\".\"))"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: java_multiple_files
      value: "true"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: java_outer_classname
      cel: "cel.bind(idx, file.name.lastIndexOf(\"/\"), case(idx < 0 ? file.name : file.name.substring(idx + 1), \"pascal\"))"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: java_package
      cel: "file.package == \"\" ? optional.none() : optional.of(\"com.\" + file.package)"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: objc_class_prefix
      cel: "file.package == \"\" ? optional.none() : cel.bind(parts, file.package.split(\".\"), cel.bind(kept, size(parts) >= 2 && parts[size(parts) - 1].matches(\"^v(0*[1-9][0-9]{0,8})(test.*|(p(0*[1-9][0-9]{0,8}))?(alpha|beta)(0*[1-9][0-9]{0,8})?)?$\") ? parts.slice(0, size(parts) - 1) : parts, cel.bind(init, kept.filter(p, p != \"\").map(p, p.substring(0, 1).upperAscii()).join(\"\"), size(init) == 0 ? optional.none() : cel.bind(padded, size(init) == 1 ? init + \"XX\" : (size(init) == 2 ? init + \"X\" : init), optional.of(padded == \"GPB\" ? \"GPX\" : padded)))))"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: php_metadata_namespace
      cel: "file.package == \"\" ? optional.none() : optional.of(file.package.split(\".\").map(p, cel.bind(w, case(p, \"pascal\"), w.lowerAscii() in [\"abstract\", \"and\", \"array\", \"arithmeticerror\", \"as\", \"assertionerror\", \"bool\", \"break\", \"callable\", \"case\", \"catch\", \"class\", \"clone\", \"closure\", \"const\", \"continue\", \"declare\", \"default\", \"die\", \"directory\", \"divisionbyzeroerror\", \"do\", \"echo\", \"else\", \"elseif\", \"empty\", \"enddeclare\", \"endfor\", \"endforeach\", \"endif\", \"endswitch\", \"endwhile\", \"error\", \"errorexception\", \"eval\", \"exception\", \"exit\", \"extends\", \"false\", \"final\", \"finally\", \"float\", \"fn\", \"for\", \"foreach\", \"function\", \"generator\", \"global\", \"goto\", \"if\", \"implements\", \"include\", \"include_once\", \"instanceof\", \"insteadof\", \"int\", \"interface\", \"isset\", \"iterable\", \"list\", \"match\", \"namespace\", \"new\", \"null\", \"or\", \"parseerror\", \"print\", \"private\", \"protected\", \"public\", \"require\", \"require_once\", \"return\", \"static\", \"string\", \"switch\", \"throw\", \"throwable\", \"trait\", \"true\", \"try\", \"typeerror\", \"unset\", \"use\", \"var\", \"void\", \"while\", \"xor\", \"yield\"] ? w + \"_\" : w)).join(\"\\\\\") + \"\\\\GPBMetadata\")"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: php_namespace
      cel: "file.package == \"\" ? optional.none() : optional.of(file.package.split(\".\").map(p, cel.bind(w, case(p, \"pascal\"), w.lowerAscii() in [\"abstract\", \"and\", \"array\", \"arithmeticerror\", \"as\", \"assertionerror\", \"bool\", \"break\", \"callable\", \"case\", \"catch\", \"class\", \"clone\", \"closure\", \"const\", \"continue\", \"declare\", \"default\", \"die\", \"directory\", \"divisionbyzeroerror\", \"do\", \"echo\", \"else\", \"elseif\", \"empty\", \"enddeclare\", \"endfor\", \"endforeach\", \"endif\", \"endswitch\", \"endwhile\", \"error\", \"errorexception\", \"eval\", \"exception\", \"exit\", \"extends\", \"false\", \"final\", \"finally\", \"float\", \"fn\", \"for\", \"foreach\", \"function\", \"generator\", \"global\", \"goto\", \"if\", \"implements\", \"include\", \"include_once\", \"instanceof\", \"insteadof\", \"int\", \"interface\", \"isset\", \"iterable\", \"list\", \"match\", \"namespace\", \"new\", \"null\", \"or\", \"parseerror\", \"print\", \"private\", \"protected\", \"public\", \"require\", \"require_once\", \"return\", \"static\", \"string\", \"switch\", \"throw\", \"throwable\", \"trait\", \"true\", \"try\", \"typeerror\", \"unset\", \"use\", \"var\", \"void\", \"while\", \"xor\", \"yield\"] ? w + \"_\" : w)).join(\"\\\\\"))"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: ruby_package
      cel: "file.package == \"\" ? optional.none() : optional.of(file.package.split(\".\").map(p, case(p, \"pascal\")).join(\"::\"))"
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: go_package
      cel: "cel.bind(base, dir(file) == \"\" ? \"github.com/acme/orders/gen/go\" : \"github.com/acme/orders/gen/go/\" + dir(file), cel.bind(parts, file.package == \"\" ? [] : file.package.split(\".\"), size(parts) >= 2 && parts[size(parts) - 1].matches(\"^v(0*[1-9][0-9]{0,8})(test.*|(p(0*[1-9][0-9]{0,8}))?(alpha|beta)(0*[1-9][0-9]{0,8})?)?$\") ? base + \";\" + parts[size(parts) - 2] + parts[size(parts) - 1] : base))"
```

</details>

---

## 4. Resolving Unmapped (`!!`) Dependencies and Plugins

`pb migrate` never guesses Git origins or OCI registries for private or uncatalogued `buf.build/<owner>/<name>` modules or plugins. When an unmapped `!!` line is printed, remove any partially written `pb.yaml` / `pb.work` / `pb.lock` files from the inspection run and re-run with repeatable `--dep` and `--plugin` flags (plus `--module` if the checkout has no Git `origin` remote):

```sh
rm -f pb.yaml pb.work pb.lock
pb migrate \
  --module github.com/acme/orders \
  --dep buf.build/acme/shared=github.com/acme/shared@v1.4.0 \
  --plugin buf.build/acme/custom-go=ghcr.io/acme/protoc-gen-custom-go:v1.2.0 \
  --remove-buf
```

If private Git origins or OCI plugin registries require authentication during `pb migrate`'s automatic `pb dep tidy` step, configure `PBSSH`, `.netrc`, Git credential helpers, or OCI registry credentials first — see [Private Origins & Registries](private-origins-and-registries.md).

---

## 5. Replacing Buf GitHub Actions in CI

Replace `bufbuild/buf-setup-action`, `bufbuild/buf-lint-action`, and `bufbuild/buf-breaking-action` with a single [`greatliontech/pb-action@v0`](https://github.com/greatliontech/pb-action) step (see [Editors & CI](editors-and-ci.md) for private auth and `generate: check` options):

```yaml title=".github/workflows/proto.yml"
name: Protobuf CI
on: [push, pull_request]
jobs:
  proto:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: greatliontech/pb-action@v0
```

---

## 6. Graduating from `buf-rules` to `pb-rules`

`buf-rules` guarantees day-one rule parity during migration. Once your repository is settled on `pb` (especially when adopting Protobuf Editions `2023`–`2026`), graduate to native [`github.com/greatliontech/pb-rules@v0.1.1`](https://github.com/greatliontech/pb-rules) to gain 12 deterministic `--fix` rules in `pb:STYLE`, resolved Editions checks (`pb:EDITIONS`), and a single-pin lockfile:

| `buf-rules` Selector / Rule ID | `pb-rules` Equivalent | Notes |
| :--- | :--- | :--- |
| `buf:STANDARD` *(or `BASIC`, `MINIMAL`)* | `pb:STYLE`, `pb:STRUCTURE`, `pb:EDITIONS` | Exclude `pb:EDITION_REQUIRED` during incremental `proto3` → Editions migration. |
| `buf:COMMENTS` | `pb:DOCS` | Leading doc-comment rules on all declaration kinds. |
| `buf:FILE` / `buf:PACKAGE` | `pb:SOURCE` | Package-scoped source compatibility (allows moving declarations between files in the same package). |
| `buf:WIRE_JSON` / `buf:WIRE` | `pb:WIRE_JSON` / `pb:WIRE` | Identical wire and ProtoJSON compatibility guarantees. |
| `buf:FIELD_NOT_REQUIRED` | `pb:FIELD_NO_LEGACY_REQUIRED` | Renamed rule ID (update `exclude`, `severity`, and `// pb:ignore` comments). |
| `buf:PACKAGE_{MESSAGE,ENUM,SERVICE,EXTENSION}_NO_DELETE` | `pb:{MESSAGE,ENUM,SERVICE,EXTENSION}_NO_DELETE` | Package-scoped deletion rules without the `PACKAGE_` prefix. |
| `buf:FILE_SAME_*` / `buf:PACKAGE_SAME_*` *(language options)* | *(removed)* | If you still need per-file `go_package` stability, add a 1-rule local `*.rules.yaml` calling `core.fileSameOption` (see [Lint, Breaking & Custom Rules](lint-breaking-and-rules.md#3-authoring-custom-rulesyaml-rules)). |

Graduated `pb.yaml` (replaces `buf-rules` in the Before & After example above; update any inline `// pb:ignore buf:<ID>` comments to `pb:<ID>` before running `pb lint --fix`):

```yaml title="graduated/pb.yaml"
module: github.com/acme/orders
root: proto
deps:
  github.com/bufbuild/protovalidate/proto/protovalidate: v0.10.0
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
lint:
  rulesets:
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - pb:EDITIONS
    - pb:STRUCTURE
    - pb:STYLE
  exclude:
    - pb:EDITION_REQUIRED
  params:
    pb:ENUM_ZERO_VALUE_SUFFIX:
      suffix: _UNKNOWN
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
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**"
      except:
        - github.com/googleapis/googleapis
      option: go_package
      cel: "\"github.com/acme/orders/gen/go/\" + dir(file)"
```

Reconcile `pb.lock` and verify:

```sh
pb dep tidy
pb lint --fix
pb check --locked
```
