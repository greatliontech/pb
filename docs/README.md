# `pb` Documentation

`pb` is a self-contained Protocol Buffers compiler, decentralized Git dependency manager, CEL rule engine, sandboxed OCI code generator, formatter, and LSP 3.18 language server shipped as a single static binary.

---

## Start & Migrate

New to `pb` or moving an existing repository off `buf` / `protoc`? Start here:

- **[Getting Started](guides/getting-started.md)** — Install `pb`, initialize `pb.yaml`, compile `.proto` schemas, add Git dependencies, enforce lint/breaking checks with `pb-rules` (`--fix`), and generate Go + Connect code.
- **[How `pb` Works (Core Concepts)](guides/concepts.md)** — Understand the 4 files (`pb.yaml`, `pb.work`, `pb.lock`, host `pb/config.yaml`), the 4 world modes, external manifest projection, Protobuf Editions (`2023`–`2026`), all 20 embedded Well-Known Types, Git module paths & tags (no `/v2` suffixes), pure MVS, `PBCACHE`, `--locked`, and explicit non-goals.
- **[Migrating from Buf](guides/migrating-from-buf.md)** — Convert `buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen*.yaml`, and `// buf:lint:ignore` comments in one shot with `pb migrate`, and graduate cleanly from `buf-rules` to `pb-rules`.

---

## Daily Workflows & Language Recipes

Task-oriented guides and copy-pasteable recipes for schema authors and service consumers:

- **[Modules, Workspaces & Publishing](guides/modules-and-workspaces.md)** — Single-repo `root:` layouts, monorepo subdirectory modules, `pb.work` workspaces, local & remote fork `replace`, vanity `?pb-get=1` discovery and `.git` splits, raw upstream Git repos, MVS graph inspection, `pb clean`, and tagging/publishing module releases.
- **[Code Generation, Language Stacks & OCI Plugins](guides/code-generation-and-plugins.md)** — Idiomatic `pb.yaml` stacks for Go, TypeScript/ES, Python, Rust, and Java/Kotlin; `generate.overrides` (`value`, `cel`, `preserve: true`, nested `features.(pb.go).*`); per-plugin `files:`, `include_imports` / `include_wkt`, and `@@protoc_insertion_point`; repeatable `--job` / `--all-jobs`; the [`pb-plugins`](https://github.com/greatliontech/pb-plugins) catalog; OS sandboxing; `CodeGeneratorRequest`/`Response` contract; and daemonless `pb plugin {build, push}`.
- **[Lint, Breaking & Custom Rules](guides/lint-breaking-and-rules.md)** — Native [`pb-rules`](https://github.com/greatliontech/pb-rules) (`--fix`, 83 Editions-first rules, 91 exported helpers), custom `*.rules.yaml` authoring and testing (`*.test.yaml` and inline `*_test.proto`), `--against` baselines (including `,subdir=`), waivers (`ignore` vs. `// pb:ignore`), and [`buf-rules`](https://github.com/greatliontech/buf-rules) for Buf-migration compatibility.
- **[Compiling Descriptors, Formatting, Exporting Trees & Transcoding Payloads](guides/compiling-and-payloads.md)** — Deterministic `.binpb` `FileDescriptorSet` builds (`pb build`), `.binpb` inputs, explicit `--config <path>`, `pb fmt` canonical rules & `--stdin-name`, wire/JSON/textproto payload transcoding (`pb convert`), `.proto` closure export (`pb export`), and manifest-free `-I` usage.

---

## Security, Private Infrastructure & Tooling

Offline supply-chain provenance (Git Merkle-bound Sigstore/OpenSSH/OpenPGP signatures, digest-pinned OCI plugin Sigstore/PKIX verification, no-downgrade `pb.lock` holds, and networkless OS/namespace plugin sandboxing), enterprise Git/OCI auth, editor setup, CI automation, and troubleshooting:

- **[Supply-Chain Provenance & Trust Policy](guides/provenance-and-trust.md)** — Offline verification architecture, signing Git tags/commits (`gitsign` offline Rekor mode / `semrel-action@v0` / SSH / OpenPGP) and OCI plugins (`cosign` keyless or PKIX `--key`), `trust:` policy & `min_tier`, `PBTRUSTEDROOT`, `pb.lock` no-downgrade transitions, and the threat model.
- **[Private Origins, Proxies & OCI Registries](guides/private-origins-and-registries.md)** — Private Git over HTTPS (`.netrc`, Git `credential.helper`, `~/.git-credentials`) and SSH (`PBSSH` host/user/port routing + merged Unix/Windows SSH agent & key auth), corporate proxies (`PBPROXY`, `PBNOPROXY`, stateless proxy wire protocol), `PBPLUGINPULL` / `--plugin-pull`, air-gapped CI, and private OCI registries.
- **[Editor Integration (`pb lsp`) & CI Pipelines](guides/editors-and-ci.md)** — Full `pb lsp` feature inventory, VS Code (`vscode-pb`), Neovim (`pb.nvim`), JetBrains (`intellij-pb`), Helix, Emacs (`eglot`), and Zed setup, JSON Schemas, shell completions, local `pre-commit` hooks, GitHub Actions (`pb-action@v0`), scheduled `pb dep update` PRs, and GitLab CI pipelines.
- **[Troubleshooting](guides/troubleshooting.md)** — Practical diagnoses and fixes for AppArmor `unprivileged_userns`, `pb.lock` downgrade refusals, duplicate import providers, unreferenced `pb.work` siblings, `clean: true` overlaps, `pb migrate` re-runs, overlapping quick-fix edits, `gitsign` offline Rekor proofs, shallow clones, SSH custom ports, and LSP quick-fixes.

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
