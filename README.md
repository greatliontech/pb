# `pb`

`pb` is a single static pure-Go (`CGO_ENABLED=0`) Protocol Buffers toolchain across `{linux, darwin, windows} × {amd64, arm64}` — combining decentralized Git module management, offline supply-chain provenance verification, parameterized CEL linting and breaking-change detection, sandboxed OCI code generation, zero-configuration formatting, one-shot Buf migration, and an LSP 3.18 language server in one binary with zero C++ `protoc`, host `git`, or container daemon requirements.

---

## Highlights

- **Pure-Go Compiler (`protoc-go`)**: Compiles `proto2`, `proto3`, and Protobuf Editions `2023`..`2026` (including `import option`) with embedded Google Well-Known Types and isolated descriptor registries.
- **Decentralized Git Modules & Pure MVS**: Resolves `.proto` modules directly from public or private Git repositories (or stateless HTTPS proxies) via Minimal Version Selection, pinning `h1:` archive digests in `pb.lock`.
- **100% Offline Supply-Chain Provenance**: Verifies Sigstore keyless OIDC bundles (embedded Rekor proof + Fulcio leaf) and pinned SSH/OpenPGP/PKIX keys offline, with end-to-end Git Merkle tree-skeleton binding and lockfile no-downgrade enforcement.
- **Parameterized CEL Rules (`celEnv: 1`)**: Zero hardcoded rules — import version-pinned rulesets (`github.com/greatliontech/buf-rules`) or author custom `*.rules.yaml` lint/breaking rules with typed `params`, deterministic `--fix` quick-fixes, and `pb test` suites.
- **Sandboxed OCI Code Generation**: Pulls and verifies multi-platform OCI plugin images via `ocifs`, executes plugins inside native OS sandboxes (`Strong` Linux userns+seccomp, macOS Seatbelt, Windows AppContainer + Job Object) with network denied, applies declarative/CEL `FileOptions` overrides, and builds/pushes plugin images daemonlessly (`pb plugin`).
- **First-Class Private Repo & Registry Auth**: Native `.netrc`, Git `credential.helper`, `~/.git-credentials`, `PBSSH` (`<glob>[=[<user>@]<host>[:<port>]]` + merged Unix/Windows SSH agent and `~/.ssh/id_*` auth), and Docker/Podman/OCI credential-helper support.
- **Built-In LSP 3.18 (`pb lsp`) & JSON Schemas**: Live diagnostics, navigation, cross-file rename, quick-fixes, CodeLens rule tests, completions, and formatting across `.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml`.

---

## Install

Download a static binary (`pb-<os>-<arch>`) from [GitHub Releases](https://github.com/greatliontech/pb/releases), install with Go:

```sh
go install github.com/greatliontech/pb/cmd/pb@latest
```

or build locally into `~/.local/bin/pb` with zsh completions via `task install`.

---

## Quickstart

Most repositories need only two files at the repository root — `pb.yaml` and `pb.lock` (plus `pb.work` only for multi-module workspaces):

```yaml title="pb.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
module: github.com/acme/weather
root: proto
deps:
  github.com/googleapis/googleapis: v0.0.0-20260101000000-abcdef123456
lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
    - buf:STANDARD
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
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.11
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
pb dep tidy               # reconcile minimal MVS deps and pin digests + provenance in pb.lock
pb fmt -w                 # format .proto and pb YAML files canonically
pb check --against main   # run CEL lint + breaking-change checks
pb generate               # run verified OCI plugins inside the native OS sandbox
```

Migrating an existing Buf repository (`v1`, `v1beta1`, or `v2`):

```sh
pb migrate --remove-buf
```

---

## Commands Overview

| Command | Purpose |
| :--- | :--- |
| `pb init [<module-path>]` | Initialize a canonical `pb.yaml` (deriving `<module-path>` from Git `origin` when omitted) |
| `pb migrate [--dir <dir>]` | One-shot conversion of `buf.yaml`, `buf.work.yaml`, `buf.lock`, and `buf.gen*.yaml` into `pb.yaml` + `pb.lock` |
| `pb build`, `pb export`, `pb ls-files`, `pb convert` | Compile `FileDescriptorSet`s, export `.proto` closures, list files, and transcode `bin` / `json` / `textproto` payloads |
| `pb lint`, `pb breaking`, `pb check`, `pb test` | Run parameterized `celEnv: 1` lint/breaking checks (`--fix`, `--against`) and declarative rule test suites |
| `pb generate [--job <name>]` | Execute sandboxed OCI or `local` plugins with declarative and CEL `FileOptions` overrides |
| `pb dep {get,update,tidy,download,verify,graph,why}` | Manage `.proto` module requirements, external rulesets, OCI plugin pins, and offline `pb.lock` verification |
| `pb plugin {build,push}` | Build and publish reproducible multi-platform OCI plugin image indexes without a container daemon |
| `pb fmt [-w] [-d] [--check]` | Zero-configuration comment-preserving `.proto` and `pb` YAML formatter |
| `pb lsp` | Start the offline LSP 3.18 language server over `stdio` |
| `pb clean`, `pb version`, `pb completion` | Evict module/plugin caches safely, print version, or generate shell completions |

---

## Documentation

Full documentation lives in **[`docs/`](docs/README.md)**:

- **Guides**: [Getting Started](docs/guides/getting-started.md) · [Migrating from Buf](docs/guides/migrating-from-buf.md) · [Modules & Workspaces](docs/guides/modules-and-workspaces.md) · [Private Origins & Registries](docs/guides/private-origins-and-registries.md) · [Provenance & Trust](docs/guides/provenance-and-trust.md) · [Lint, Breaking & Rules](docs/guides/lint-breaking-and-rules.md) · [Code Generation & Plugins](docs/guides/code-generation-and-plugins.md) · [Editors & CI](docs/guides/editors-and-ci.md)
- **Reference**: [CLI Reference](docs/reference/cli.md) · [Configuration & File Formats](docs/reference/configuration.md) · [`celEnv: 1` Reference](docs/reference/cel-env-1.md)
- **JSON Schemas**: [`schemas/*.schema.json`](schemas)
- **Specifications**: [`docs/specs/`](docs/specs)
