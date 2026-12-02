# Migrating from Buf (`pb migrate`)

`pb migrate` performs a deterministic, zero-heuristic, one-shot conversion of Buf `v1`, `v1beta1`, and `v2` repositories (`buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen.yaml`, and `buf.gen.*.yaml`) into `pb.yaml` and `pb.lock` (creating `pb.work` only when migrating multi-module workspaces).

`pb` carries zero runtime compatibility shims for `buf.*` files: once `pb migrate` finishes cleanly, `pb.yaml` and `pb.lock` are the sole configuration files.

---

## Quick Migration

From your repository root:

```sh
pb migrate
```

When `buf.yaml` lives inside a subdirectory (for example `proto/buf.yaml`):

```sh
pb migrate --dir proto
```

Once every line reports `->` with zero unmapped `!!` facts, re-run with `--remove-buf` (or delete `buf.*` in Git) and verify the migrated build:

```sh
pb migrate --remove-buf
pb fmt --check
pb check --locked
pb generate --locked
```

---

## What `pb migrate` Translates

| Buf Concept | `pb` Output |
| :--- | :--- |
| Single-module `buf.yaml` (including v2 `modules: [{path: proto}]`) | Single root `pb.yaml` with `module: <git-origin-path>` and `root: proto` (no `pb.work` created) |
| Multi-module v2 `buf.yaml` or v1 `buf.work.yaml` | Root `pb.work` (`use: [...]`), per-module `pb.yaml`, and one shared root `pb.lock` |
| Implicit cross-sibling `.proto` imports (including `import option`) | Explicit `deps` entries added to each importing sibling's `pb.yaml` |
| `lint` / `breaking` categories & IDs (`DEFAULT`, `STANDARD`, `FILE`, `WIRE_JSON`, etc.) | `github.com/greatliontech/buf-rules` imported as `buf` (`DEFAULT` -> `buf:STANDARD`, `except` -> `exclude`, `ignore` / `ignore_only` -> `ignore`) |
| Buf rule options (`enum_zero_value_suffix`, `service_suffix`, `ignore_unstable_packages`, `rpc_allow_*`) | Typed `lint.params` / `breaking.params` on `buf-rules` (no wrapper `.rules.yaml` boilerplate) |
| `// buf:lint:ignore <ID>` leading comments | Rewritten in place to `// pb:ignore buf:<ID>` (disable with `--no-rewrite-comments`) |
| Known BSR `deps` (`buf.build/googleapis/googleapis`, `buf.build/bufbuild/protovalidate`, Envoy, xDS, gRPC, OpenTelemetry, etc.) | Mapped to canonical Git module paths and resolved to SemVer releases or pseudo-versions (`wellknowntypes`, `gofeatures`, and `csharpfeatures` drop cleanly because `pb` embeds WKTs) |
| `buf.gen.yaml` & `buf.gen.<name>.yaml` | Default `generate` section in `pb.yaml` plus `generate.jobs.<name>` for named templates |
| Remote BSR plugins (`buf.build/protocolbuffers/go`, `buf.build/bufbuild/es`, `buf.build/connectrpc/go`, etc.) | Mapped to `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<tag>` OCI plugin refs and pinned in `pb.lock` |
| Local plugins (`local:` / `path:`) | Mapped to `generate.plugins[].local` with `trust.allow_local: true` |
| Managed mode (`enabled: true`, prefixes, suffixes, `override`, `disable`, `except`) | Translated to explicit `value`, `cel`, and `preserve: true` entries in `generate.overrides` |

---

## Before & After Example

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
  - remote: buf.build/protocolbuffers/go:v1.36.11
    out: gen/go
    opt: paths=source_relative
```

### Migrated `pb.yaml`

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
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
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

> [!TIP]
> Because Buf's `managed.enabled: true` implicitly synthesizes file options across C++, C#, Java, Objective-C, PHP, and Ruby, `pb migrate` materializes every active managed-mode rule explicitly in `generate.overrides` so `pb generate` produces identical descriptors with zero hidden magic. In a single-language repository (such as Go-only), you can prune the unused language entries from `generate.overrides` and set a default `breaking.against` ref (for example `against: main`).

---

## Resolving Unmapped (`!!`) Dependencies and Plugins

`pb migrate` never guesses origins for private or uncatalogued `buf.build/<owner>/<name>` modules or plugins. When an unmapped `!!` line is printed, supply explicit `--dep` and `--plugin` mappings (and `--module` if the checkout has no Git `origin` remote):

```sh
pb migrate \
  --module github.com/acme/orders \
  --dep buf.build/acme/shared=github.com/acme/shared@v1.4.0 \
  --plugin buf.build/acme/custom-go=ghcr.io/acme/protoc-gen-custom-go:v1.2.0 \
  --remove-buf
```

If your private Git origins or OCI plugin registries require authentication during `pb migrate`'s automatic `pb dep tidy` step, configure `PBSSH` / `.netrc` / Git credential helpers and Docker/OCI registry credentials first — see [Private Origins & Registries](private-origins-and-registries.md).
