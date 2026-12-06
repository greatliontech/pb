# `pb`

`pb` is a self-contained Protocol Buffers toolchain in a single static binary — replacing `protoc`, `buf`, central schema registries, Docker plugin containers, and separate editor daemons.

Point `pb` at `.proto` modules in any public or private Git repository: it resolves versions with **Minimal Version Selection (MVS)**, verifies **Sigstore / SSH / PGP provenance 100% offline**, runs **parameterized CEL lint & breaking checks** (with `--fix` and `pb test`), executes **OCI codegen plugins inside native OS sandboxes**, formats `.proto` and YAML files with zero configuration, and powers your IDE via an embedded **LSP 3.18** server.

---

## Why `pb`?

| Capability | `protoc` + scripts | `buf` + BSR | `pb` |
| :--- | :--- | :--- | :--- |
| **Runtime footprint** | C++ `protoc` + host plugins + shell glue | CLI + BSR account / remote calls (or Docker) | **One static binary** (`linux`, `darwin`, `windows` × `amd64`, `arm64`); no `protoc`, `git`, or container daemon |
| **Dependencies** | Manual `-I` paths or vendored `.proto` copies | Central Buf Schema Registry (`buf.build`) | **Decentralized Git repos** (plus optional stateless HTTPS proxies) with Go-style **Pure MVS** |
| **Supply-chain security** | None | Registry-trusted | **100% offline provenance** (Sigstore keyless OIDC, SSH, OpenPGP, PKIX) + Git Merkle tree binding in `pb.lock` |
| **Lint & breaking rules** | External plugins | Hardcoded Go rule set + limited global toggles | **Parameterized CEL (`celEnv: 1`)** — import [`buf-rules`](https://github.com/greatliontech/buf-rules) or write custom `*.rules.yaml` with `--fix` & `pb test` |
| **File-option overrides** | Manual edits in `.proto` files | Implicit "managed mode" heuristics | **Explicit `generate.overrides`** (`value`, `cel`, `preserve: true`) — zero hidden magic |
| **Codegen plugins** | Unsandboxed host binaries | Remote BSR execution or Docker containers | **Digest-pinned multi-platform OCI images** ([`pb-plugins`](https://github.com/greatliontech/pb-plugins)) run locally in **native OS sandboxes** with network denied |
| **Migration** | Manual | Proprietary `buf.*` config family | **One-shot `pb migrate`** converts `buf.yaml`, `buf.work.yaml`, `buf.lock`, and `buf.gen*.yaml` into `pb.yaml` + `pb.lock` |

---

## Install

### Pre-built Binary or Go Toolchain

Download a static binary (`pb-<os>-<arch>`) and verify `checksums.txt` from [GitHub Releases](https://github.com/greatliontech/pb/releases), or install with Go:

```sh
go install github.com/greatliontech/pb/cmd/pb@latest
```

From a local checkout, `task install` builds `~/.local/bin/pb` and installs `zsh` completions.

### GitHub Actions

Run formatting, lockfile verification, offline provenance checks, rule tests, and PR-aware lint/breaking checks in CI with [`greatliontech/pb-action`](https://github.com/greatliontech/pb-action):

```yaml title=".github/workflows/proto.yml"
name: Protobuf CI
on: [push, pull_request]
jobs:
  proto:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v5
      - uses: greatliontech/pb-action@main
```

---

## Quickstart

Most repositories need only **`pb.yaml`** and **`pb.lock`** at the repository root (with `pb.work` reserved for multi-module monorepos):

```yaml title="pb.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
module: github.com/acme/weather
root: proto
deps:
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.2.2
      alias: buf
  enable:
    - buf:STANDARD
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
        - "**/*.proto"
      except:
        - github.com/googleapis/googleapis
      option: go_package
      cel: "\"github.com/acme/weather/gen/go/\" + dir(file)"
```

```sh
pb dep tidy               # resolve minimal MVS deps and pin digests + provenance in pb.lock
pb fmt -w                 # format .proto and pb YAML files canonically
pb check --against main   # run CEL lint + breaking-change checks
pb generate               # run verified OCI plugins inside the native OS sandbox
```

### Switching from Buf?

Convert an existing Buf `v1`, `v1beta1`, or `v2` repository (`buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen*.yaml`, and `// buf:lint:ignore` comments) in one command:

```sh
pb migrate --remove-buf
```

---

## Ecosystem

- **[`pb-plugins`](https://github.com/greatliontech/pb-plugins)** — 73 reproducible, keyless-signed multi-platform OCI codegen plugins (`ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<tag>`) across Go, Connect, gRPC, TypeScript/ES, Python, Rust, Swift, Dart, JVM, C++, C#, OpenAPI, and JSON Schema.
- **[`buf-rules`](https://github.com/greatliontech/buf-rules)** — Buf's 113 `lint` and `breaking` rules implemented as a parameterized `celEnv: 1` ruleset (`MINIMAL`, `BASIC`, `STANDARD`, `COMMENTS`, `UNARY_RPC`, `FILE`, `PACKAGE`, `WIRE_JSON`, `WIRE`).
- **[`pb-action`](https://github.com/greatliontech/pb-action)** — Official GitHub Action for cross-platform installation, `PBCACHE` persistence, shallow-clone PR breaking checks, and inline PR annotations.
- **Editor Extensions (`pb lsp`)** — [`vscode-pb`](https://github.com/greatliontech/vscode-pb) (VS Code / Cursor), [`pb.nvim`](https://github.com/greatliontech/pb.nvim) (Neovim `0.11+`), and [`intellij-pb`](https://github.com/greatliontech/intellij-pb) (JetBrains IDEs).

---

## Commands Overview

| Command | Purpose |
| :--- | :--- |
| `pb init [<module-path>]` | Initialize a canonical `pb.yaml` (deriving `<module-path>` from Git `origin` when omitted) |
| `pb migrate [--dir <dir>]` | One-shot conversion of `buf.yaml`, `buf.work.yaml`, `buf.lock`, and `buf.gen*.yaml` into `pb.yaml` + `pb.lock` |
| `pb build`, `pb export`, `pb ls-files`, `pb convert` | Compile `FileDescriptorSet`s, export `.proto` closures, list files, and transcode `bin` / `json` / `textproto` payloads |
| `pb lint`, `pb breaking`, `pb check`, `pb test` | Run parameterized `celEnv: 1` lint/breaking checks (`--fix`, `--against`) and declarative rule test suites |
| `pb generate [--job <name>...] [--all-jobs]` | Execute sandboxed OCI or `local` plugins with declarative and CEL `FileOptions` overrides |
| `pb dep {get,update,tidy,download,verify,graph,why}` | Manage `.proto` module requirements, external rulesets, OCI plugin pins, and offline `pb.lock` verification |
| `pb plugin {build,push}` | Build and publish reproducible multi-platform OCI plugin image indexes without a container daemon |
| `pb fmt [-w] [-d] [--check]` | Zero-configuration comment-preserving `.proto` and `pb` YAML formatter |
| `pb lsp` | Start the offline LSP 3.18 language server over `stdio` |
| `pb clean`, `pb version`, `pb completion` | Evict module/plugin caches safely, print version, or generate shell completions |

---

## Documentation

Full documentation lives in **[`docs/`](docs/README.md)**:

- **Start & Migrate**: [Getting Started](docs/guides/getting-started.md) · [How `pb` Works (Concepts)](docs/guides/concepts.md) · [Migrating from Buf](docs/guides/migrating-from-buf.md)
- **Workflows & Recipes**: [Modules & Workspaces](docs/guides/modules-and-workspaces.md) · [Code Generation & Plugins](docs/guides/code-generation-and-plugins.md) · [Lint, Breaking & Custom Rules](docs/guides/lint-breaking-and-rules.md) · [Compiling, Exporting & Payloads](docs/guides/compiling-and-payloads.md)
- **Security, Infra & Tooling**: [Provenance & Trust](docs/guides/provenance-and-trust.md) · [Private Origins & Registries](docs/guides/private-origins-and-registries.md) · [Editors & CI](docs/guides/editors-and-ci.md)
- **Reference**: [CLI Reference](docs/reference/cli.md) · [Configuration & File Formats](docs/reference/configuration.md) · [`celEnv: 1` Reference](docs/reference/cel-env-1.md)
- **Schemas & Specs**: [`schemas/*.schema.json`](schemas) · [`docs/specs/`](docs/specs)

---

## License

Apache License 2.0 — see [LICENSE](LICENSE).
