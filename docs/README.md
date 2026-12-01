# `pb` Documentation

`pb` is a single static pure-Go (`CGO_ENABLED=0`) Protocol Buffers toolchain for decentralized Git module management, parameterized CEL linting and breaking-change detection, sandboxed OCI code generation, zero-configuration canonical formatting, one-shot Buf migration, and LSP 3.18 editor integration.

## Reference

Exhaustive command-line, configuration, and CEL environment manuals verified continuously against the live `pb` binary, JSON Schemas, and CEL type-checker:

- **[CLI Reference](reference/cli.md)** — Every `pb` command, subcommand, flag, default target rule, stream contract, exit code, machine-setting layer, and environment variable (`PB*`, Git/SSH, and OCI registry credentials).
- **[Configuration & File Formats](reference/configuration.md)** — Strict YAML grammar and field-by-field schemas for `pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, `*.test.yaml` / `*_test.proto`, and host `pb/config.yaml`.
- **[`celEnv: 1` Rule & Override Reference](reference/cel-env-1.md)** — All 11 rule targets, `lint` / `breaking` / `generate.overrides` variable bindings, all 21 `pb` built-in helper functions and `matches`, closed parameter types, quick-fix spans, and runtime cost bounds.

## Editor JSON Schemas

Strict JSON Schema Draft 2020-12 definitions for editor validation and autocompletion live under [`schemas/`](../schemas):

| File | Schema |
| :--- | :--- |
| `pb.yaml` | [`schemas/pb.schema.json`](../schemas/pb.schema.json) |
| `pb.work` | [`schemas/pb.work.schema.json`](../schemas/pb.work.schema.json) |
| `*.rules.yaml` | [`schemas/pb.rules.schema.json`](../schemas/pb.rules.schema.json) |
| `*.test.yaml` | [`schemas/pb.test.schema.json`](../schemas/pb.test.schema.json) |
| `pb/config.yaml` | [`schemas/pb.config.schema.json`](../schemas/pb.config.schema.json) |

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
