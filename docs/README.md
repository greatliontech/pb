# `pb` Documentation

`pb` is a self-contained Protocol Buffers compiler, dependency manager, CEL rule engine, sandboxed code generator, formatter, Buf migrator, and LSP 3.18 language server shipped as a single static binary.

---

## Start & Migrate

New to `pb` or moving an existing repository off `buf` / `protoc`? Start here:

- **[Getting Started](guides/getting-started.md)** — Install `pb`, initialize `pb.yaml`, compile `.proto` schemas, add Git dependencies, enforce lint/breaking checks, and generate Go + Connect code.
- **[How `pb` Works (Core Concepts)](guides/concepts.md)** — Understand the 4 files (`pb.yaml`, `pb.work`, `pb.lock`, host `pb/config.yaml`), the 4 world modes, Git module paths & tags (no `/v2` suffixes), pure MVS, `PBCACHE`, and `--locked` reproducibility.
- **[Migrating from Buf](guides/migrating-from-buf.md)** — Convert `buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen*.yaml`, and `// buf:lint:ignore` comments in one shot with `pb migrate`.

---

## Daily Workflows & Language Recipes

Task-oriented guides and copy-pasteable recipes for schema authors and service consumers:

- **[Modules, Workspaces & Publishing](guides/modules-and-workspaces.md)** — Single-repo `root:` layouts, monorepo subdirectory modules, `pb.work` workspaces, `.proto`-less consumer projects, raw upstream Git repos, MVS graph inspection, and tagging/publishing module releases.
- **[Code Generation, Language Stacks & OCI Plugins](guides/code-generation-and-plugins.md)** — Idiomatic `pb.yaml` stacks for Go, TypeScript/ES, Python, Rust, and Java/Kotlin; `generate.overrides` (`value`, `cel`, `preserve: true`); named `jobs`; the [`pb-plugins`](https://github.com/greatliontech/pb-plugins) catalog; OS sandboxing; and daemonless `pb plugin {build, push}`.
- **[Lint, Breaking & Custom Rules](guides/lint-breaking-and-rules.md)** — Using and parameterizing [`buf-rules`](https://github.com/greatliontech/buf-rules), choosing `--against` baselines, waivers (`ignore` vs. `// pb:ignore`), authoring custom `*.rules.yaml` rules with `--fix` quick-fixes, testing with `pb test`, and sharing org rulesets.
- **[Compiling Descriptors, Exporting Trees & Transcoding Payloads](guides/compiling-and-payloads.md)** — Deterministic `.binpb` `FileDescriptorSet` builds (`pb build`), `.binpb` inputs, wire/JSON/textproto payload transcoding & debugging (`pb convert`), `.proto` closure export (`pb export`), and manifest-free `-I` usage.

---

## Security, Private Infrastructure & Tooling

Supply-chain verification, enterprise Git/OCI auth, editor setup, and CI automation:

- **[Supply-Chain Provenance & Trust Policy](guides/provenance-and-trust.md)** — Signing Git module tags/commits (`gitsign` / SSH / PGP) and OCI plugins (`cosign`), enforcing offline `trust:` policies, `PBTRUSTEDROOT`, Git Merkle tree binding, and `pb.lock` no-downgrade protection.
- **[Private Origins, Proxies & OCI Registries](guides/private-origins-and-registries.md)** — Private Git over HTTPS (`.netrc`, Git `credential.helper`, `~/.git-credentials`) and SSH (`PBSSH` host/user/port routing + merged Unix/Windows SSH agent & key auth), corporate proxies (`PBPROXY`, `PBNOPROXY`), air-gapped CI, and private OCI registries.
- **[Editor Integration (`pb lsp`) & CI Pipelines](guides/editors-and-ci.md)** — VS Code (`vscode-pb`), Neovim (`pb.nvim`), and JetBrains (`intellij-pb`) setup, JSON Schemas, shell completions, and GitHub Actions ([`pb-action`](https://github.com/greatliontech/pb-action)) / GitLab CI pipelines.

---

## Reference Manuals

Exhaustive command-line, configuration, and CEL manuals continuously verified against the live `pb` binary, JSON Schemas, and CEL type-checker:

- **[CLI Reference](reference/cli.md)** — Every `pb` command, subcommand, flag, default target rule, stream contract, exit code, machine-setting layer, and environment variable.
- **[Configuration & File Formats](reference/configuration.md)** — Strict YAML grammar and field-by-field schemas for `pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, `*.test.yaml` / `*_test.proto`, and host `pb/config.yaml`.
- **[`celEnv: 1` Rule & Override Reference](reference/cel-env-1.md)** — All 11 rule targets, `lint` / `breaking` / `generate.overrides` variable bindings, all 21 `pb` built-in helper functions and `matches`, closed parameter types, quick-fix spans, and runtime cost bounds.

---

## Editor JSON Schemas

Strict JSON Schema Draft 2020-12 definitions published in [`schemas/`](../schemas) (and hosted at `https://greatliontech.github.io/pb/schemas/`):

| File | Local Schema | Hosted `$schema` URL |
| :--- | :--- | :--- |
| `pb.yaml` | [`schemas/pb.schema.json`](../schemas/pb.schema.json) | `https://greatliontech.github.io/pb/schemas/pb.schema.json` |
| `pb.work` | [`schemas/pb.work.schema.json`](../schemas/pb.work.schema.json) | `https://greatliontech.github.io/pb/schemas/pb.work.schema.json` |
| `*.rules.yaml` | [`schemas/pb.rules.schema.json`](../schemas/pb.rules.schema.json) | `https://greatliontech.github.io/pb/schemas/pb.rules.schema.json` |
| `*.test.yaml` | [`schemas/pb.test.schema.json`](../schemas/pb.test.schema.json) | `https://greatliontech.github.io/pb/schemas/pb.test.schema.json` |
| `pb/config.yaml` | [`schemas/pb.config.schema.json`](../schemas/pb.config.schema.json) | `https://greatliontech.github.io/pb/schemas/pb.config.schema.json` |

---

## Normative Specifications

Formal behavioral, wire-format, and cryptographic invariants enforced via `stipulator` live under [`docs/specs/`](specs):

- [CLI & Platform Guarantees](specs/cli.md)
- [Configuration & Project File Topology](specs/config.md)
- [Decentralized Modules, MVS & Stateless Proxy](specs/modules.md)
- [Supply-Chain Provenance & Trust Policy](specs/provenance.md)
- [Pure-Go Compilation, Worlds & Payload Conversion](specs/schema.md)
- [CEL Checking Engine, Baselines & Rule Testing](specs/checking.md)
- [Code Generation, Plugin Sandboxing & Publishing](specs/generation.md)
- [Deterministic `.proto` & YAML Formatting](specs/formatting.md)
- [Language Server (`pb lsp`)](specs/lsp.md)
- [One-Shot Buf Migration (`pb migrate`)](specs/migrate.md)
