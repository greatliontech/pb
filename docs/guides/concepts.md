# How `pb` Works (Core Concepts)

`pb` is designed around four architectural principles:

1. **Decentralized Git identity + pure MVS**: `.proto` modules live in ordinary Git repositories (public or private), versioned with SemVer Git tags and resolved deterministically without a central registry or SAT solver.
2. **Strict separation of portable intent vs. machine transport**: Repository files (`pb.yaml`, `pb.work`, `pb.lock`) never contain credentials, proxy URLs, or SSH host rewrites. Host configuration lives exclusively in `PB*` environment variables and `pb/config.yaml`.
3. **One pure-Go schema & CEL engine**: Compilation (`proto2`, `proto3`, Editions `2023`–`2026`), lint/breaking evaluation (`celEnv: 1`), file-option overrides, payload transcoding, formatting, and LSP intelligence share one isolated in-process compiler (never touching `protoregistry.GlobalFiles` or `protoregistry.GlobalTypes`).
4. **Offline-verifiable, sandboxed execution**: Every dependency, ruleset, and OCI plugin is content-addressed and provenance-verified offline against `pb.lock`, and plugins execute with network access denied.

---

## 1. The Four Configuration Files & What Each Owns

Most repositories commit only **two** files at the repository root (`pb.yaml` and `pb.lock`):

| File | Committed to Git? | Scope | Responsibility |
| :--- | :--- | :--- | :--- |
| **`pb.yaml`** | Yes | Module or consumer project | Declares optional `module:` identity & `root:`, minimal `deps` version floors, top-level `rulesets`, `lint` / `breaking` selection & parameters, `generate` plugins/overrides/jobs, and `trust` policy. |
| **`pb.work`** | Yes *(monorepos only)* | Multi-project workspace root | Joins sibling `pb.yaml` directories (`use:`) into one shared MVS build list, owning workspace-wide `replace` and `trust` policy. Never needed in single-module repos. |
| **`pb.lock`** | Yes | Resolution root (`pb.work` if present, else `pb.yaml`) | Pins exact `h1:` archive digests, OCI manifest-list `sha256:` digests, Git Merkle tree bindings, and verified provenance identities across all transitive modules, rulesets, and plugins. |
| **`pb/config.yaml`** *(or `PB*` env vars)* | **Never** (host-only) | Developer laptop or CI runner | Configures module proxies (`proxy`, `noproxy`), SSH routing (`ssh`), `.netrc` location, private Sigstore roots (`trusted_root`), cache path (`cache`), and plugin runner (`runner`, `plugin_pull`). |

Because transport and auth live solely in `pb/config.yaml` / `PB*`, one teammate can fetch private modules over SSH (`ssh.github.com:443`) while CI fetches the exact same modules over HTTPS (`.netrc` or a corporate proxy), and both produce a **byte-for-byte identical `pb.lock`**.

### External Dependency Manifest Projection

When `pb` fetches an external dependency or external ruleset, it projects **only `{module, root, deps}`** from the remote `pb.yaml`. Any `replace`, `rulesets`, `lint`, `breaking`, `generate`, or `trust` blocks inside a dependency's `pb.yaml` are discarded automatically, so a third-party dependency can never hijack your `replace` table, disable your `trust` policy, or inject local plugins.

---

## 2. The Four World Modes

Every schema-loading command (`build`, `lint`, `breaking`, `check`, `generate`, `export`, `convert`, `ls-files`, and `lsp`) resolves `.proto` files through one unified source graph across four project topologies:

```mermaid
flowchart TD
  Start["pb command invoked"] --> HasInclude{"-I / --include flag passed?"}
  HasInclude -- "Yes" --> ManifestFree["4. Manifest-Free Mode: explicit -I roots + embedded WKTs (no pb.lock)"]
  HasInclude -- "No" --> WalkUp["Walk upward from working directory"]
  WalkUp --> HasWork{"Ancestor pb.work?"}
  HasWork -- "Yes" --> Workspace["3. Workspace Mode (pb.work): shared MVS graph + single root pb.lock"]
  HasWork -- "No" --> HasYAML{"Ancestor pb.yaml?"}
  HasYAML -- "Yes (module: set)" --> Module["1. Schema-Owning Module: compiles root/**/*.proto + deps"]
  HasYAML -- "Yes (module: omitted)" --> Consumer["2. .proto-less Consumer: compiles/generates from upstream inputs"]
  HasYAML -- "No" --> AdHoc["4. Manifest-Free Mode: target directory + embedded WKTs"]
```

1. **Schema-Owning Module (`pb.yaml` with `module:`)**: Publishes `.proto` schemas (optionally under `root: proto` or `root: api/proto`) and optionally generates code or runs checks on them.
2. **`.proto`-less Consumer (`pb.yaml` without `module:`)**: A backend microservice, mobile app, or web frontend that owns zero `.proto` files of its own, pins upstream schema modules in `deps:`, and selects what to generate or check via `generate.inputs` / `lint.inputs`.
3. **Multi-Project Workspace (`pb.work`)**: Links multiple schema modules and/or `.proto`-less consumer services in one monorepo. Edits in `apis/common` are immediately visible to `apis/orders` and `services/checkout` without publishing intermediate Git tags.
4. **Manifest-Free Mode (`-I` / `--include` or bare directory)**: Compiles, formats, lints, exports, or transcodes ad-hoc `.proto` trees and `.binpb` descriptor sets with zero config files on disk.

Across all four modes, duplicate non-WKT providers fail closed with an ambiguous-import error (even across multiple `-I` directories).

### Embedded Well-Known Types (20 Files)

The 20 standard `google/protobuf/*.proto` files resolve exclusively from `pb`'s embedded toolchain bundle first and can never be shadowed, overridden by dependencies, or flagged as ambiguous (and never require `deps` or `trust` rules):

- Core types: `any.proto`, `api.proto`, `descriptor.proto`, `duration.proto`, `empty.proto`, `field_mask.proto`, `source_context.proto`, `struct.proto`, `timestamp.proto`, `type.proto`, `wrappers.proto`, `compiler/plugin.proto`
- Editions feature & language option schemas: `c_sharp_features.proto`, `cpp_features.proto`, `cpp_file_options.proto`, `cpp_options.proto`, `go_features.proto` (defines `(pb.go)` Go features), `java_features.proto`, `json_enumvalue_options.proto`, `json_options.proto`

Third-party Google APIs (`google/api/*`, `google/rpc/*`, `google/type/*`) are **not** standard Well-Known Types. Add them via `pb dep get github.com/googleapis/googleapis@main`.

---

## 3. Protobuf Editions (`2023`–`2026`)

`pb` natively compiles, formats, lints, checks breaking changes, generates code, and serves LSP intelligence for `proto2`, `proto3`, and **Protobuf Editions `2023`, `2024`, and `2026`** in the same repository. Existing `proto2`/`proto3` schemas work unchanged (under `pb-rules`, `proto3` repos using `pb:EDITIONS` should add `pb:EDITION_REQUIRED` to `lint.exclude`, while `proto2` repos should omit `pb:EDITIONS`):

- **Resolved `features(desc)` in CEL rules**: Instead of brittle `syntax == "proto3"` heuristics, `celEnv: 1` exposes resolved effective `FeatureSet` values (`field_presence`, `enum_type`, `repeated_field_encoding`, `utf8_validation`, `message_encoding`, `json_format`, plus custom language features like `(pb.go).api_level`). Upgrading a file from `proto2` or `proto3` to `edition = "2023"` with equivalent features produces zero false-positive breaking errors in `pb-rules`.
- **Edition 2024+ `import option`**: `import option "google/protobuf/go_features.proto";` dependencies are tracked in topological descriptor closures, formatted cleanly after regular imports in `pb fmt`, included in `pb dep tidy` import reconciliation, and preserved across `pb migrate` sibling import rewriting.
- **Symbol visibility (`export` / `local`)**: Supported natively in the compiler, formatter (`export message`, `local enum`), and `pb lsp` completions/diagnostics.
- **Bare `reserved` names**: Edition `2023+` bare identifiers (`reserved foo, bar;`) compile and format canonically.
- **Language feature overrides**: `generate.overrides` supports nested parenthesized extension paths such as `features.(pb.go).api_level` (for example enabling the Go Opaque API across a module without importing `go_features.proto` in every `.proto` file).

```protobuf title="acme/orders/v1/order.proto"
edition = "2024";

package acme.orders.v1;

import option "google/protobuf/go_features.proto";

option features.(pb.go).api_level = API_OPAQUE;

export message Order {
  reserved legacy_code;
  string order_id = 1;
}

local enum InternalAuditFlag {
  INTERNAL_AUDIT_FLAG_UNSPECIFIED = 0;
}
```

---

## 4. Git Module Paths, Tags & Why There Is No `/v2` Suffix

Every `pb` module path maps deterministically to a Git repository (and optional subdirectory):

```text
github.com/acme/payments              -> repo: github.com/acme/payments, root tag: v1.4.0
github.com/acme/platform/apis/common  -> repo: github.com/acme/platform, subpath tag: apis/common/v1.3.0
```

- **Root modules** release with standard SemVer tags (`v1.0.0`, `v2.1.0`).
- **Subdirectory modules with `<subpath>/pb.yaml`** release with `<subpath>/vMAJOR.MINOR.PATCH` tags (`apis/common/v1.3.0`).
- **No Go-style `/v2` path suffixes**: In Go, major versions `v2+` mutate the import path (`.../v2`) because a single Go binary may link both `v1` and `v2` packages simultaneously. In Protocol Buffers, `.proto` package versioning (`package acme.payments.v1;` vs. `acme.payments.v2;`) already namespaces wire and generated types at the directory/package level (`acme/payments/v1/charge.proto`), while a single schema graph resolves one MVS version per module path (`github.com/acme/payments: v2.0.0`). Consequently, any `/v2` segment in a `pb` module path always means a literal `v2/` directory in Git.
- **Raw upstream Git repos work unmodified (root or subpath)**: Repositories without a `pb.yaml` at the module path are synthesized automatically with zero transitive `deps` using repository-level `vX.Y.Z` tags, either with `.` as the include root (`github.com/googleapis/googleapis`) or with `<subpath>` as the synthesized include root (`github.com/bufbuild/protovalidate/proto/protovalidate`, `github.com/envoyproxy/envoy/api`).

---

## 5. Pure Minimal Version Selection (MVS), `PBCACHE` & `--locked`

- **Deterministic MVS**: Given the `deps` floors declared in your root `pb.yaml` (or `pb.work` members) and transitive `pb.yaml` manifests, `pb` selects the **minimum** version of each module that satisfies every reachable `>=` floor under SemVer total order (including 3-form pseudo-versions for untagged commits). There is no SAT solver, no lockfile-dependent version drift, and no "latest available today" surprise during builds. External rulesets are resolved and pinned separately under `pb.lock` `rulesets` (outside the `.proto` MVS graph):

```text
github.com/acme/orders
├── github.com/acme/billing@v1.0.0 ──▶ github.com/acme/common@v1.2.0
└── github.com/acme/shipping@v1.0.0 ─▶ github.com/acme/common@v1.4.0
────────────────────────────────────────────────────────────────────
MVS build list: billing@v1.0.0, shipping@v1.0.0, common@v1.4.0
```
- **Content-addressed `PBCACHE` & committed `pb.lock`**: Downloaded module archives, rulesets, verified provenance envelopes/bundles, and extracted OCI plugin layers live in a process-safe content-addressed local cache (`$XDG_CACHE_HOME/pb`, `~/Library/Caches/pb`, or `%LocalAppData%\pb`, overridable via `PBCACHE`). Commit `pb.lock` to Git alongside `pb.yaml` (and `pb.work`).
- **Network behavior & `--locked` ≠ offline**: `pb` collects zero telemetry and performs zero update checks. Passing `--locked` forbids `pb.lock` drift or mutation, but on a cold `PBCACHE` commands still download pinned digests over the network. Combine `--locked` with `PBPROXY=off PBPLUGINPULL=never` to block all module, ruleset, and OCI plugin fetches (for strictly air-gapped `breaking`/`check` runs, also use a local Git ref, `pinned`, local directory, or `.binpb` baseline instead of a remote `.git#<ref>` URL). Without `--locked`, `pb build`/`export`/`convert`/`test`/`dep graph`/`dep why` auto-fetch uncached dependencies into `PBCACHE` without writing `pb.lock`. Meanwhile `pb lint`/`breaking`/`check` write/update `pb.lock` when loading external rulesets, and `pb generate` writes/updates `pb.lock` for any external modules or OCI plugins (unless `--config`, `--plugin-override`, `--check`, or `-d` / `--diff` is passed). `pb dep outdated` queries upstream origins/proxies and OCI tag listings read-only without modifying `pb.yaml`, `pb.work`, `pb.lock`, or `PBCACHE`. Strictly offline commands (`0` network I/O always): `pb init`, `pb fmt`, `pb ls-files`, `pb dep verify` (requires warm cache), `pb lsp` *(passive evaluation, while explicit `pb.dep.tidy` / `pb.dep.download` Code Actions fetch on demand)*, `pb clean`, `pb version`, `pb completion`, `pb convert --descriptor-set`, and `pb plugin build` without `--base`.
- **Offline LSP (`pb lsp`)**: Your editor never triggers unexpected background network fetches or mutates `pb.lock`. `pb lsp` compiles open unsaved editor overlays purely against `PBCACHE` and surfaces explicit Quick Fix actions (`pb.dep.tidy` / `pb.dep.download`) when a new dependency needs fetching.

---

## 6. Explicit Non-Goals

To stay small, deterministic, auditable, and self-contained, `pb` deliberately **does not** provide:

1. **No central hosted schema registry**: Git repositories (plus optional stateless HTTPS proxy mirrors implementing the `@v/` wire contract) are the sole source of truth.
2. **No live RPC client (`buf curl` / `grpcurl`)**: Use dedicated RPC clients alongside `pb build` / `pb convert` for payload transcoding.
3. **No runtime `PROTOVALIDATE` expression lint engine**: `buf.validate` schema files compile normally as `.proto` dependencies, while evaluating `protovalidate` CEL constraint programs on message instances belongs to runtime libraries. (`pb migrate` flags `PROTOVALIDATE` lint entries as unmapped `!!`.)
4. **No runtime `buf.*` configuration shims**: `pb migrate` converts `buf.yaml`, `buf.work.yaml`, `buf.lock`, and `buf.gen*.yaml` once into `pb.yaml` and `pb.lock`. At runtime `pb` reads only `pb.*` files.
5. **No hardcoded lint or breaking rules inside `pb`**: All rules live in inspectable, version-pinned `celEnv: 1` YAML rulesets (`pb-rules`, `buf-rules`, or your own `*.rules.yaml`).

---

## Where to Go Next

- **Manage dependencies & workspaces**: [Modules, Workspaces & Publishing](modules-and-workspaces.md)
- **Configure codegen for your language**: [Code Generation & Plugins](code-generation-and-plugins.md)
- **Enforce lint, breaking & custom CEL rules**: [Lint, Breaking & Custom Rules](lint-breaking-and-rules.md)
- **Diagnose common errors**: [Troubleshooting](troubleshooting.md)
- **Inspect exact file schemas & flags**: [Configuration Reference](../reference/configuration.md) and [CLI Reference](../reference/cli.md)
