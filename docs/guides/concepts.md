# How `pb` Works (Core Concepts)

`pb` is designed around four architectural principles:

1. **Decentralized Git identity + Pure MVS** — `.proto` modules live in ordinary Git repositories (public or private), versioned with SemVer Git tags and resolved deterministically without a central registry or SAT solver.
2. **Strict separation of portable intent vs. machine transport** — Repository files (`pb.yaml`, `pb.work`, `pb.lock`) never contain credentials, proxy URLs, or SSH host rewrites; host configuration lives exclusively in `PB*` environment variables and `pb/config.yaml`.
3. **One pure-Go schema & CEL engine** — Compilation (`proto2`, `proto3`, Editions `2023`–`2026`), lint/breaking evaluation (`celEnv: 1`), file-option overrides, payload transcoding, formatting, and LSP intelligence share one isolated in-process compiler.
4. **Offline-verifiable, sandboxed execution** — Every dependency, ruleset, and OCI plugin is content-addressed and provenance-verified offline against `pb.lock`, and plugins execute with network access denied.

---

## 1. The Four Configuration Files & What Each Owns

Most repositories commit only **two** files at the repository root (`pb.yaml` and `pb.lock`):

| File | Committed to Git? | Scope | Responsibility |
| :--- | :--- | :--- | :--- |
| **`pb.yaml`** | Yes | Module or consumer project | Declares optional `module:` identity & `root:`, minimal `deps` version floors, `lint` / `breaking` rulesets & parameters, `generate` plugins/overrides/jobs, and `trust` policy. |
| **`pb.work`** | Yes *(monorepos only)* | Multi-project workspace root | Joins sibling `pb.yaml` directories (`use:`) into one shared MVS build list, owning workspace-wide `replace` and `trust` policy. Never needed in single-module repos. |
| **`pb.lock`** | Yes | Resolution root (`pb.work` if present, else `pb.yaml`) | Pins exact `h1:` archive digests, OCI manifest-list `sha256:` digests, Git Merkle tree bindings, and verified provenance identities across all transitive modules, rulesets, and plugins. |
| **`pb/config.yaml`** *(or `PB*` env vars)* | **Never** (host-only) | Developer laptop or CI runner | Configures module proxies (`proxy`, `noproxy`), SSH routing (`ssh`), `.netrc` location, private Sigstore roots (`trusted_root`), cache path (`cache`), and plugin runner (`runner`, `plugin_pull`). |

Because transport and auth live solely in `pb/config.yaml` / `PB*`, one teammate can fetch private modules over SSH (`ssh.github.com:443`) while CI fetches the exact same modules over HTTPS (`.netrc` or a corporate proxy), and both produce a **byte-for-byte identical `pb.lock`**.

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

Across all four modes, Google's 20 standard `google/protobuf/*.proto` Well-Known Types resolve exclusively from `pb`'s embedded toolchain bundle first and can never be shadowed or rendered ambiguous.

---

## 3. Git Module Paths, Tags & Why There Is No `/v2` Suffix

Every `pb` module path maps deterministically to a Git repository (and optional subdirectory):

```text
github.com/acme/payments              -> repo: github.com/acme/payments, root tag: v1.4.0
github.com/acme/platform/apis/common  -> repo: github.com/acme/platform, subpath tag: apis/common/v1.3.0
```

- **Root modules** release with standard SemVer tags (`v1.0.0`, `v2.1.0`).
- **Subdirectory modules** release with `<subpath>/vMAJOR.MINOR.PATCH` tags (`apis/common/v1.3.0`).
- **No Go-style `/v2` path suffixes**: In Go, major versions `v2+` mutate the import path (`.../v2`) because a single Go binary may link both `v1` and `v2` packages simultaneously. In Protocol Buffers, `.proto` package versioning (`package acme.payments.v1;` vs. `acme.payments.v2;`) already namespaces wire and generated types at the directory/package level (`acme/payments/v1/charge.proto`), while a single schema graph resolves one MVS version per module path (`github.com/acme/payments: v2.0.0`). Consequently, any `/v2` segment in a `pb` module path always means a literal `v2/` directory in Git.
- **Raw upstream Git repos work unmodified**: Repositories without a `pb.yaml` (such as `github.com/googleapis/googleapis`) are synthesized automatically as zero-dependency root modules (`root: "."`) and pinned by `h1:` archive digest and Git commit/tag provenance in `pb.lock`.

---

## 4. Pure Minimal Version Selection (MVS), `PBCACHE` & `--locked`

- **Deterministic MVS**: Given the `deps` floors declared in your root `pb.yaml` (or `pb.work` members) and transitive `pb.yaml` manifests, `pb` selects the **minimum** version of each module that satisfies every reachable `>=` floor under SemVer total order (including deterministic `vX.Y.Z-...-<timestamp>-<12hex>` pseudo-versions for untagged commits). There is no SAT solver, no lockfile-dependent version drift, and no "latest available today" surprise during builds.
- **Content-addressed `PBCACHE`**: Downloaded module archives, rulesets, verified provenance envelopes/bundles, and extracted OCI plugin layers live in a process-safe content-addressed local cache (`$XDG_CACHE_HOME/pb`, `~/Library/Caches/pb`, or `%LocalAppData%\pb`, overridable via `PBCACHE`).
- **Fail-closed CI with `--locked`**: Passing `--locked` to `pb dep tidy`, `pb check`, `pb generate`, `pb build`, or `pb test` guarantees zero silent lockfile mutations — failing immediately if `pb.lock` is missing, stale relative to `pb.yaml` / `pb.work`, or missing any digest/provenance pin.
- **Offline LSP (`pb lsp`)**: Your editor never triggers unexpected background network fetches or mutates `pb.lock`; `pb lsp` compiles open unsaved editor overlays purely against `PBCACHE` and surfaces explicit Quick Fix actions (`pb.dep.tidy` / `pb.dep.download`) when a new dependency needs fetching.

---

## Where to Go Next

- **Manage dependencies & workspaces**: [Modules, Workspaces & Publishing](modules-and-workspaces.md)
- **Configure codegen for your language**: [Code Generation & Plugins](code-generation-and-plugins.md)
- **Enforce lint, breaking & custom CEL rules**: [Lint, Breaking & Custom Rules](lint-breaking-and-rules.md)
- **Inspect exact file schemas & flags**: [Configuration Reference](../reference/configuration.md) and [CLI Reference](../reference/cli.md)
