# Clean-Slate Rederivation (`pb` Ecosystem)

Living working document for deriving `pb` and its upstream/adjacent repositories from first principles. Everything currently in `pb` (`main` and `wip/transfer`), `vscode-pb` (`main` and `wip/transfer`), and sibling repos is **provisional R&D material** — mineable later for algorithms, test corpora, plugin recipes, and security/bug probes, never treated as an authority or constraint.

---

## 1. Ground Rules & Mandate

1. **Scope perimeter:**
   - **Owned & reshaped together:** `pb`, `vscode-pb`, `pb-plugins`, `buf-rules`, `provenance` (renamed from `gitprov`), `sandbox`, `ocifs`.
   - **Shared-consumer upstream libraries** (coordinate any changes carefully with other org consumers such as `vig` and `provenance`): `lsp`, `glob`.
   - **External foundation (not reshaped here):** `git-go` (replaces all `go-git` and `go-billy` usage).
   - **Out of scope:** `pbr` (irrelevant; `pb` needs zero-friction one-shot migration from `buf` to `pb` and zero BSR/registry entanglement).
2. **Full day-1 surface, zero crippleware:**
   - Define the complete, coherent product upfront and execute it cleanly — no half-baked v1 deferrals, no artificial feature cuts, and no pre-v1 compatibility shims.
3. **First-principles simplicity over accidental machinery:**
   - Every file format, concept, policy knob, and package boundary must earn its existence from a real user workflow or physical trust/isolation boundary.
   - Collapse overlapping configuration files and duplicated policy authorities into single sources of truth.
4. **Engineering & verification posture:**
   - Cohesive Go packages organized around real domain/state boundaries (~8–12 packages in `pb`, not 51 micro-packages).
   - Crisp, short, falsifiable `stipulator` `REQ-*` clauses and `stipulate/structural` proofs — delete single-sentence 50-line legalese specs and bespoke repo meta-tests (`internal/layering_test.go`).
   - Full verification stack where applicable: property/differential tests (`rapid`), fuzzing, deterministic simulation (`godst`), mutation testing (`gomutant`), and benchmark governance (`pew`).

---

## 2. Constellation Snapshot & Initial Smells (Pre-Rederivation)

| Repo | Current Reality | Key Structural Smells to Eliminate |
| :--- | :--- | :--- |
| **`pb`** | 41.4k LOC / 53.3k test LOC, 51 packages, 21 specs | Up to 6 sibling project files (`pb.yaml`, `pb.work`, `pb.lint.yaml`, `pb.gen.yaml`, `pb.trust.yaml`, `pb.lock`) causing combinatorial policy/ownership tangles; `go-git`/`go-billy` leaked into local FS abstractions; micro-package fragmentation; legalese specs. |
| **`vscode-pb`** | Docs/notes only (zero extension code) | Used as an 8k+ line scratchpad trying to patch policy/workspace/generation edge cases incrementally onto `pb`'s fragmented file model. Needs a clean thin-client design over `pb lsp`. |
| **`provenance`** | Offline Git & OCI signature/provenance verifier (formerly `gitprov`) | Previously pulled in `cosign/v3`, `gitsign` (transitively `go-git/v5`!), `rekor` OpenAPI client, and AWS/GCP/Azure/Vault KMS SDKs (~120 indirect modules) just to verify offline cryptographic bundles. |
| **`ocifs`** | OCI image cache, layer semantics, `Export`, FUSE/ProjFS/FSKit mounts | Couples `pb`'s simple OCI image pull + content-addressed rootfs extraction + image build needs to `gmdb`, `go-fuse/v2`, `fskit-go`, `projfs-go`, and `docker/cli` credential helpers. |
| **`sandbox`** | Pure-Go create-only OS process sandbox (`Strong` / `OS` / `Minimal`) | Cleanest upstream piece (`go-seccomp-bpf` + `x/sys`, Linux/macOS/Windows backends). Needs minor contract alignment (e.g. exported kill/accounting surface) once `pb`'s runner model is finalized. |
| **`pb-plugins`** | Recipes & CI publisher for multi-platform OCI plugin images | Already builds 6-platform OCI indexes (`{linux,darwin,windows} × {amd64,arm64}`) for Go/Rust/Node/JVM/Python/Dart/Swift/Bazel plugins; needs clean alignment with `pb`'s image/version/provenance contract. |
| **`buf-rules`** | Buf lint & breaking rules in CEL | Forced to clone combinatorial rule variants (`_STABLE`, `_ALLOW_*`) because `pb`'s rule engine lacked clean rule parameterization/configuration. |
| **`lsp` / `glob`** | JSON-RPC2 + LSP 3.18 types; zero-dep globbing | Lean, shared with `vig` (and `glob` with `gitprov`, structurally matching `git-go/pattern.Matcher`). Verify capability fit for LSP 3.18 editor features and optional `CanMatchInSubtree` pruning. |

---

## 3. Ordered Derivation Topics (One Decision at a Time)

1. **Topic 1 — Host Platform Matrix, Pure-Go Guarantee & Dependency Diet** *(Settled — D1)*
2. **Topic 2 — Source Worlds: Manifest-Free Trees, Modules, Workspaces & Replacements** *(Settled — D2)*
3. **Topic 3 — Module Identity, Git-Origin Mapping (`git-go`), Upstream Synthesis & Stateless Proxy** *(Settled — D3)*
4. **Topic 4 — Version Selection (MVS), Minimal `deps` Graph & Cryptographic Lockfile** *(Settled — D4)*
5. **Topic 5 — Supply-Chain Integrity & Provenance (`provenance` & Trust Model)** *(Settled — D5)*
6. **Topic 6 — Compilation, Unified Generation Inputs & Declarative Option Overrides** *(Settled — D6)*
7. **Topic 7 — Plugin Execution (`sandbox` vs. Container Fallback), `pb plugin` Build/Publish & `pb-plugins`** *(Settled — D7)*
8. **Topic 8 — Checking Engine: Parameterized CEL Rules, Suppressions, Breaking Baselines & `buf-rules`** *(Settled — D8)*
9. **Topic 9 — Project File Topology** *(Settled — D9)*
10. **Topic 10 — Formatting, Payload Utilities, CLI Surface & Zero-Friction `buf -> pb` Migration** *(Settled — D10)*
11. **Topic 11 — Editor Architecture (`pb lsp` Overlays, Language Features, Rule Authoring & `vscode-pb`)** *(Settled — D11)*
12. **Topic 12 — Upstream Repo Boundaries (`provenance`, `ocifs`, `sandbox`, `lsp`, `glob`) & Package Architecture** *(Settled — D12)*

---

## 4. Settled Decisions

### D1 — Host Platform Matrix, Pure-Go Binary Posture & Dependency Diet
- **Six first-class platforms day-1:** `{linux, darwin, windows} × {amd64, arm64}` across `pb`, `vscode-pb`, `sandbox`, and `pb-plugins` (platform-restricted upstream plugins publish only their genuinely supported platforms in the OCI index and fail closed on unsupported hosts — never silent emulation).
- **`CGO_ENABLED=0` pure Go everywhere** across `pb` and all owned Go libraries (`git-go`, `provenance`, `sandbox`, OCI store/export, `lsp`, `glob`).
- **Strict dependency diet:**
  - Zero `go-git` / `go-billy` (direct or transitive): `git-go` owns all Git operations; stdlib `os` / `os.Root` / `io/fs` + explicit in-memory editor overlay replaces `billy.Filesystem`.
  - Strip `cosign/v3`, `gitsign`, `rekor` OpenAPI, and all cloud KMS SDKs out of `provenance` (pure offline verification over `git-go` raw object bytes and OCI digests).
  - Overhaul `ocifs` so projection mounting (`go-fuse/v2`, `fskit-go`, `projfs-go`, `purego`) lives in an isolated `ocifs/mount` sub-module while `ocifs` core (`gmdb` + `google/go-containerregistry`) stays 100% pure-Go and mount-free.
  - Retain high-leverage core dependencies: `bufbuild/protocompile`, `google.golang.org/protobuf`, `cel.dev/cel-go`, `goccy/go-yaml`, `google/go-containerregistry`, `greatliontech/gmdb`, `golang.org/x/*`, and `elastic/go-seccomp-bpf` (Linux `sandbox`).

### D2 — Source Worlds, Module `root`, Resolution-Only Workspaces & `replace` Ownership
- **Unified source/import substrate with three first-class entry modes:**
  1. **Manifest-free / Ad-hoc:** Zero `pb` files required across CLI and `pb lsp`/`vscode-pb`. Uses explicit `-I <dir>` include roots (or editor config, defaulting to target root directory with no heuristic recursion) + embedded unshadowable `google/protobuf/*.proto` WKTs.
  2. **Module (`pb.yaml`):** Sole unit of versioned distribution, `deps`, and schema ownership, discovered by walking upward. Supports an optional **single** clean relative subdirectory `root: <subdir>` (default `.`, never `..`, never multi-root lists), establishing `<module_dir>/<root>` as the sole include root (`1:1` path-to-import bijection) and rejecting nested `pb.yaml` files strictly below `<module_dir>/<root>`.
  3. **Workspace (`pb.work`):** Strictly local multi-project composition (`{use, replace, trust}`), Go `go.work`-style. `use` admits both module directories (`module:` set) and module-less consumer directories (`module:` omitted, e.g. `sdk/go/pb.yaml` participating in workspace resolution, root `pb dep tidy` / `pb generate` / `pb check`, and the single root `pb.lock` without adding an unnamed MVS node). Owns zero `.proto` files, zero check policy, and zero published metadata.
- **`replace` (local dir or `module@version` fork):** Active in standalone `pb.yaml`, workspace `use`-member `pb.yaml` files, and `pb.work` (`pb.work` wins on conflict; replacements in fetched or replaced dependencies are ignored). `use` members are owned authoring targets; `replace` targets provide dependency resolution and read-only LSP navigation only.

### D3 — Module Identity, Git-Origin Mapping (`git-go`), Upstream Synthesis & Stateless Proxy
- **Module path (no `/v2` path suffixes):** `<host>/<segments...>` (lowercase DNS host + clean slash segments). Major-version bumps keep the same module path; `/v1`-shaped segments are ordinary path segments.
- **Origin discovery & private transport (`git-go`):** Strict precedence: explicit `.git` segment -> HTTPS `<meta name="pb-import" content="<prefix> git <https-url>">` (`?pb-get=1`, `<head>` only) -> prefix `ls-remote` probing via `git-go` (never bare host). Private access via host-exact HTTPS `netrc` (no `default`, no cleartext) or `ssh` glob routing (`git-go` via SSH agent + `known_hosts`), preserving canonical origin identity.
- **Three seamless Git-to-module layouts:**
  1. Root `pb.yaml` (with optional `root: proto`): repo-level `vX.Y.Z` tags / pseudo-versions; `<root>/**` normalized to import paths.
  2. Subdirectory `<subpath>/pb.yaml`: `<subpath>/vX.Y.Z` tags / pseudo-versions.
  3. Manifest-free upstream synthesis (no `pb.yaml`): `<subpath>` (or `.`) as include root, repo-level `vX.Y.Z` tags / pseudo-versions, external imports resolved from the consumer's build list.
- **Canonical archive & stateless proxy:** Default `direct` (bounded selective `git-go` fetch) with opt-in Go-style stateless HTTP proxy list (`proxy` + `noproxy`). Canonical archive produces identical `h1:<base64-sha256>` digests from Git origin or proxy.

### D4 — Version Selection (Pure MVS), Minimal `deps` Graph & Lockfile
- **Pure MVS (no artificial SemVer major-crossing failure gate):** Maximum required version per module across the reachable graph under SemVer + ancestor-anchored commit-timestamp pseudo-versions. Real schema breaks are caught by closure compilation and `breaking` checks, not SemVer tag heuristics.
- **Zero `// indirect` spam in `pb.yaml`:** `deps` holds only direct module requirements plus any transitive module explicitly raised *above* what direct dependencies alone select via MVS. MVS stays a pure function of `pb.yaml` files alone while routine transitive nodes never clutter `pb.yaml`.
- **Honest upgrades, downgrades & `tidy`:** Explicit version requests perform both upgrades and downgrades (lowering/pruning owned requirements or reporting the exact external dependency chain blocking a downgrade; `@none` removes unused deps). `tidy` reconciles owned imports, prunes redundant indirect floors, preserves `replace`, and updates `pb.lock`.
- **Single resolution-root `pb.lock`:** Lives beside `pb.work` (in a workspace) or `pb.yaml` (standalone). Pins the complete resolved module, ruleset, and OCI plugin closure (`version`, `h1:` / `sha256:` digests, provenance state; local dir `replace` and local host binaries excluded). Verified fail-closed on every run; `--locked` rejects any config/lock drift in CI.

### D5 — Supply-Chain Integrity & Provenance (`provenance` & Trust Model)
- **Embedded public Sigstore root + 100% offline verification:** `pb` embeds the canonical public Sigstore TUF `trusted_root.json` (overridable via explicit `trusted_root` config for private Sigstore or offline rotation), working out of the box with zero setup.
- **Full evidence coverage:** Git modules verify both signed annotated tags and signed commits (covering lightweight tags and commit pseudo-versions across SHA-1 & SHA-256 via `git-go` + `provenance`) using Sigstore keyless (Fulcio + offline Rekor proof), pinned SSH keys, or pinned OpenPGP keys, bound through `signature -> tag/commit -> subtree Git tree hash -> canonical module archive`. OCI plugin images verify Sigstore bundles or cosign simple-signing referrers/tags over the exact manifest/index digest (Sigstore keyless or pinned public keys).
- **Existential multi-signature semantics:** Verification succeeds if *at least one* attached signature validates over the exact artifact and matches policy; stale or unrelated co-signatures never poison a valid match.
- **Posture & no-downgrade lock:** Default `allow-unsigned` with longest-prefix `require-provenance` rules (`{issuer, san}` globs or pinned keys) and automatic origin-CI OIDC derivation on known forges (GitHub Actions, GitLab CI). Verified provenance is recorded in `pb.lock` and held fail-closed against silent downgrade.

### D6 — Closure-Scoped Compilation, Unified Generation Inputs & Declarative Option Overrides
- **Closure-only compilation everywhere:** `build`, `generate`, `lint`/`breaking`, `export`, and `lsp` compile only the selected target `.proto` files and their transitive import closure (embedded WKTs first, then build list / `-I` roots, rejecting ambiguous multi-provider imports). Unimported broken files never block unrelated targets (`tidy` alone scans the full owned module tree).
- **Single unified generation pipeline:** `inputs -> linked FileDescriptorSet -> declarative overrides -> plugins (CodeGeneratorRequest -> CodeGeneratorResponse) -> atomic output writes (optional clean)`. `inputs` defaults to the enclosing module and can explicitly target workspace modules, external dependency modules (enabling proto-less SDK/client consumer repos), local `.proto` paths, or `.binpb` descriptor sets, with optional `files` globs and `include_imports` / `include_wkt`.
- **Declarative file-option overrides:** Exact assignments (built-in and custom extensions) plus deterministic package/path prefix/suffix derivations (`go_package`, `java_package`, `csharp_namespace`, etc.) scoped by `module` / `except` / `files` — zero per-plugin heuristics.
- **Protocol fidelity:** Full Proto2, Proto3, and Protobuf Editions support plus standard `insertion_point` merging committed atomically.

### D7 — Plugin Execution (`sandbox` + Container Fallback), Local Plugins, `pb plugin` & `pb-plugins`
- **Plugin schemes:** Standard `oci` images (`CodeGeneratorRequest` stdin -> `CodeGeneratorResponse` stdout, zero `pb`-proprietary metadata, zero privileged runtime registry, tag in config + `@sha256` pinned in `pb.lock`), explicit opt-in `local` host binaries (still sandboxed with network denied + bounds by default unless relaxed), and invocation-only `--plugin-override` for plugin dev.
- **Daemonless `sandbox` native runner first on all 6 platforms (`min-tier: OS` default):** Selects `Strong` (Linux namespaces + seccomp) where available and `OS` (`Seatbelt` on macOS, `AppContainer` + Job Object on Windows, `Landlock` in userns-disabled Linux containers), denying network, hiding `$HOME`/credentials/repo, scrubbing ambient `env`, and enforcing CPU/memory/PID/timeout bounds.
- **Zero-SDK subprocess container fallback (`docker` / `podman`):** Used only when explicitly requested (`--runner`) or when a third-party `oci` image ships `linux/*` only on macOS/Windows (or requires a full `/` rootfs on a userns-disabled Linux host), running `pb`-verified digests under `--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges`.
- **Daemonless `pb plugin` publisher + `pb-plugins`:** Reproducible, container-engine-free multi-platform OCI index builder/publisher (refusing tag overwrite unless `--force`), paired with `pb-plugins` building relocatable 6-platform trees signed keyless via GitHub Actions OIDC.

### D8 — Checking Engine (`lint` & `breaking`), Parameterized CEL Rules, Suppressions & `buf-rules`
- **Engine-only core + pinned module/local rulesets:** Versioned, bounded-cost CEL engine (`celEnv: 1`, isolated from host `protoregistry.GlobalTypes`, non-recursive typed functions) with zero built-in rules. External rulesets (`buf-rules`, org rulesets) are fetched and pinned (`version` + `h1:` digest + provenance) in `pb.lock` while staying out of the `.proto` MVS build list; local `.rules.yaml` files work directly in-repo.
- **Typed rule `params` + dynamic messages + quick-fixes + `pb test`:** Rules support typed parameters with defaults (eliminating `_STABLE` / `_ALLOW_*` rule cloning in `buf-rules` and mapping 100% of Buf rule options cleanly), dynamic CEL diagnostic messages, optional deterministic quick-fix edits, and declarative `.proto` fixture testing via `pb test`.
- **Scope & suppressions:** Only owned targets are judged by default; `lint` and `breaking` also accept optional `inputs` (parallel to `generate.inputs`, plus explicit multi-target CLI invocations) so a module or module-less consumer `pb.yaml` can check a combined multi-module population without adding check policy to `pb.work`. Suppressions support config waivers (`ignore` / `ignore_only`), inline `// pb:ignore <RULE> [reason]` comments (`pb migrate` rewrites legacy `// buf:lint:ignore` once), and `disallow_comment_ignores: true`.
- **In-process `breaking` baselines (`git-go`):** Supports local Git refs/commits (in-process via `git-go`, reconstructing historical imports from that commit's `pb.yaml`/`pb.lock` and failing honestly when insufficient), remote Git modules/URLs, directories, and `.binpb` sets, with engine-computed wire/name semantic alignment.

### D9 — Project File Topology (`pb.yaml` + `pb.lock`, plus `pb.work` for Monorepos)
- **Eliminate `pb.lint.yaml`, `pb.gen.yaml`, and `pb.trust.yaml`:** 95% of repositories use **two files at the root** (`pb.yaml` + `pb.lock`), plus `pb.work` only for multi-module monorepos.
- **`pb.yaml`:** Contains published distribution fields (`module` — optional for non-published consumer manifests, standalone or under `pb.work` `use` — `root`, `deps`) and authoring/build sections (`replace`, `lint` and `breaking` with optional `inputs`, `generate` with default & named jobs, `trust`). External dependency loading projects **only** `{module, root, deps}`, preventing policy leakage and preserving forward compatibility.
- **`pb.lock`:** Single resolution-root lockfile (beside `pb.work` in a workspace, else `pb.yaml`) pinning `modules`, `rulesets`, and `plugins`.
- **`pb.work`:** Multi-project workspace composition (`use` over module and module-less consumer directories, workspace `replace`, and optional workspace-root `trust` with unified `pb.work`-wins precedence).
- **Auxiliary & machine config:** `*.rules.yaml` for rulesets, `--config <path>` CLI override for manifest-free runs, and `$XDG_CONFIG_HOME/pb/config.yaml` + `PB*` env vars for machine-scoped settings (`proxy`, `noproxy`, `netrc`, `ssh`, `runner`, `trusted_root`, cache). Strict deterministic YAML everywhere.

### D10 — Formatting, Payload Utilities, Complete CLI Surface & Zero-Friction `buf -> pb` Migration
- **Zero-config formatter (`pb fmt`):** Deterministic, idempotent comment-preserving formatter over Proto2, Proto3, and Editions ASTs (plus canonical `pb.yaml`/`pb.work`/`*.rules.yaml` emission), supporting `-w`, `-d`, `--check`, and `stdin -> stdout`.
- **Complete day-1 CLI surface:**
  - Project: `pb init`, `pb migrate`.
  - Schema/Codegen/Rules: `pb build`, `pb generate [--job <name>]`, `pb lint [--fix]`, `pb breaking [--against <ref>]`, `pb check` (lint + breaking), `pb fmt`, `pb test` (rule fixture tests), `pb export`, `pb convert` (`bin <-> json <-> textproto`), `pb ls-files`.
  - Dependencies: `pb dep {get, update, tidy, download, verify, graph, why}`.
  - Plugins: `pb plugin {build, push}`.
  - Editor/Maintenance: `pb lsp`, `pb clean`, `pb version`.
  - Default target scope: `.` for `fmt`; enclosing module (or all `use` modules at a `pb.work` root) for `build`/`generate`/`lint`/`breaking`/`check`/`test`.
- **One-shot zero-friction `pb migrate`:** Converts Buf v1/v1beta1/v2 into the 2-file `pb.yaml` + `pb.lock` layout (using `root: <subdir>` instead of dummy `pb.work` files, and `pb.work` only for multi-module workspaces), maps 100% of Buf rules/options onto `buf-rules` + typed rule `params`, rewrites `// buf:lint:ignore` -> `// pb:ignore buf:<ID>` (unless `--no-rewrite-comments`), maps `buf.gen.yaml` (remote -> `pb-plugins`, `local` -> auto-enables `trust.allow_local: true`, managed mode -> declarative `overrides`), maps public BSR deps to Git origins (plus `--dep` override), runs `tidy`, and preserves `buf.*` unless `--remove-buf`.

### D11 — Editor Architecture (`pb lsp` Overlays, Language Intelligence, Refactoring & `vscode-pb`)
- **Multi-context `pb lsp`:** Single server process dynamically serves multi-folder workspaces, monorepos with multiple independent `pb.yaml` subtrees (with or without `pb.work`), and manifest-free `.proto` directories (`-I` settings).
- **Full immutable snapshot overlays:** Covers unsaved buffer edits and file create/delete/rename across `.proto`, `pb.yaml`, `pb.work`, and `*.rules.yaml`. Materializes already-pinned `pb.lock` dependencies for read-only navigation without ever mutating `pb.lock` silently (offering a 1-click `pb dep tidy` Code Action for unpinned imports).
- **Complete LSP 3.18 intelligence inside `pb lsp`:** Live compile/lint/config/CEL diagnostics, Go to Definition (into cached deps & WKTs), Find References, Document/Workspace Symbols, rich Hover (wire tags/types/Edition features), Completion (imports, types, options, `pb.yaml` keys, CEL env inside `*.rules.yaml`), Semantic Tokens, Folding, Formatting, safe cross-file Rename across owned modules, quick-fixes/`pb:ignore`/import cleanup/field-number assignment Code Actions, and `pb test` CodeLens.
- **Thin `vscode-pb` extension:** Lean TypeScript `vscode-languageclient` wrapper owning only `.proto` + embedded-CEL `*.rules.yaml` TextMate grammars, `pb lsp` lifecycle, VS Code Test Explorer (`pb test`), Command Palette tasks (`generate`, `dep tidy`, `breaking` diff view), and read-only guards on cached dependency files.

### D12 — Upstream Repo Overhaul & 9-Package `pb` Architecture
- **Overhaul `ocifs` as the single OCI owner (shared by `pb`, `pb-plugins`, and mount consumers):** Isolate FUSE/FSKit/ProjFS mounting into `ocifs/mount` (separate `go.mod` so non-mount consumers carry zero mount dependencies in `go.mod`/`go.sum`) while `ocifs` core (`go-containerregistry` + pure-Go `gmdb`) owns store, GC, whiteout layer unification, cached rootfs `Export` (with integrity verification), `DockerArchive`/`OCILayout` streaming, `ctx`-cancellable credential helpers, referrers/signature-carrier discovery, and deterministic multi-platform OCI image/index build & push.
- **Slim `provenance` (renamed from `gitprov`, plus `provenance/provtest`) into a zero-bloat pure-Go public module:** Purge `cosign/v3`, `gitsign` (`go-git/v5`), `rekor` OpenAPI, cloud KMS SDKs, and `vulncheck.exceptions`; implement pure-Go RFC 8785 JCS, TUF `trusted_root.json`, CMS/DSSE/simple-signing, Fulcio X.509 OIDC + RFC 6962 CT SCT + RFC 3161 TSA signed-time verification, Rekor v1/v2 RFC 6962 Merkle proofs + signed checkpoints, OCI & Git pinned public-key/SSH/OpenPGP verification, and existential multi-signature evaluation across both OCI carriers and multi-signature Git commits/tags (`provenance.Object{Kind, Format, Raw}`) over `stdlib` + `ProtonMail/go-crypto/openpgp` + `golang.org/x/{crypto,mod}` + `glob`, keeping `provenance` publicly buildable with zero private-repo dependencies while differentially testing against upstream reference libraries in an isolated `internal/difftest` module.
- **Upstream & adjacent alignment:** Minor `sandbox` polish (exported kill/resource accounting surface); additive-only alignment on shared `lsp` and `glob`; refactor `buf-rules` onto typed rule `params` + `pb test`; wire `pb-plugins` onto the overhauled `ocifs` / `pb plugin` pipeline.
- **Collapse `pb` from 51 packages to 9 cohesive internal packages + `cmd/pb`:**
  1. `internal/config` — strict YAML parsing, validation & canonical emission (`pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, user `config.yaml`).
  2. `internal/mod` — module paths, SemVer/pseudo-versions, pure MVS, canonical archives & `h1:` digests, workspace/`replace` composition.
  3. `internal/fetch` — origin discovery, `git-go` bounded direct fetch, stateless proxy client, module cache & `provenance` binding.
  4. `internal/schema` — unified source graph (`-I`, modules, workspaces, overlays, embedded WKTs), closure `protocompile` driver, `export` & `convert`.
  5. `internal/gen` — unified generation pipeline + plugin acquisition/execution/publishing over `ocifs`, `provenance`, and `sandbox`.
  6. `internal/check` — CEL rule engine (`celEnv: 1`, typed `params`, dynamic messages/fixes), `git-go` `breaking` baselines & alignment, suppressions, `pb test`.
  7. `internal/format` — zero-config comment-preserving AST formatter.
  8. `internal/migrate` — one-shot `buf` -> `pb` migrator.
  9. `internal/lsp` — multi-context, snapshot-overlay LSP 3.18 server & semantic refactoring.

---

## 5. Whole-Design Coherency Audit & Cross-Cutting Invariants

1. **C1 — Zero indirect mount leakage via `ocifs/mount/go.mod`:** Splitting `ocifs/mount` (and `cmd/ocifs`) into a nested Go module (`github.com/greatliontech/ocifs/mount`) ensures `github.com/greatliontech/ocifs` keeps `pb/go.mod` and `pb/go.sum` 100% free of `go-fuse/v2`, `fskit-go`, `projfs-go`, and `purego` — not even as uncompiled `// indirect` lines.
2. **C2 — Merkle tree-skeleton provenance binding across `root: <subdir>` and proxies:** Detached `.prov` evidence carries the signed tag/commit plus the Git tree objects along `<repo_root> -> <module_dir> -> <root>/**` (20/32-byte child OIDs only, zero omitted non-proto blobs). Verifiers check that `pb.yaml` and every `.proto` / `*.rules.yaml` file in those authenticated Git trees match the canonical archive 1-to-1 with zero injected or omitted schema/rule files — working identically for `root: .`, `root: proto`, `<subpath>/pb.yaml`, and synthesized upstream repos.
3. **C3 — Unified `pb dep` lockfile lifecycle:** `pb dep {get, update, tidy, download, verify}` manages all three external pinned artifact classes into the single resolution-root `pb.lock`: `.proto` `deps`, check `rulesets` (across `lint`, `breaking`, and `*.rules.yaml` ruleset `imports`), and OCI `plugins` (across default and named `generate` jobs).
4. **C4 — Unambiguous workspace vs. consumer-manifest layout:** `pb.work` stays strictly `{use, replace, trust}` where `use` admits both module directories and module-less consumer directories. A directory holding `pb.work` may also hold `pb.yaml` only if `.` is an explicit `use` member; multi-module SDK/check consumer manifests inside a workspace live in their own `use`-listed subdirectory (e.g. `sdk/go/pb.yaml` with no `module:`), preserving deterministic walk-up discovery and single-root `pb.lock` pinning.
5. **C5 — Security & correctness invariants carried forward from day 1:**
   - Bounded memory & context cancellation on all Git packs (`git-go`), HTTP/proxy streams, and OCI credential helpers (`ocifs`).
   - Mandatory cached-export integrity check and `Verifier` seam evaluation on every `ocifs` acquisition before `sandbox` execution.
   - Complete `protoregistry` isolation in `check`, `gen`, and `convert` (`pb`'s own runtime proto descriptors never shadow user schemas).
   - Symlink-safe root confinement (`os.Root`), lexical + case-collision rejection on plugin output paths (protecting macOS/Windows case-insensitive filesystems), and destination-parent temp staging for cross-volume Windows atomic writes.

---

## 6. Master Cross-Repo Execution Sequence

### Phase 1 — Upstream Foundations (Unblocked by `git-go`; Ready Immediately)
1. **Stage 1A — `sandbox`:** Bump to Go 1.27, export `KillExitCode`, serialize Windows AppContainer DACL updates across processes, unify `New` validation & update `docs/specs/sandbox.md`, close the open `gomutant` campaign, verify across platforms, and cut release.
2. **Stage 1B — `ocifs`:** Split projection mounts into `ocifs/mount` (`ocifs/mount/go.mod`); add `ctx`-cancellable credential helpers, cached-export integrity verification, OCI referrers/signature-carrier discovery, and deterministic multi-platform image/index `Build` & `Publish` to `ocifs` core; verify (`stipulator`, `rapid`, `gomutant`) and cut release.
3. **Stage 1C — `glob` & `lsp`:** Verify capabilities against `pb` / `pb lsp` 3.18 requirements (preserving `vig` and `gitprov` compatibility, and checking optional `CanMatchInSubtree` structural alignment with `git-go/pattern`), apply any additive enhancements + Go 1.27 bump, and tag if changed.

### Phase 2 — `provenance` Pure-Go Clean-Slate Slimming
4. **Stage 2 — `provenance` (`provtest`):** Rename `gitprov` to `provenance`, replace `cosign/v3`, `gitsign`, `rekor` OpenAPI, cloud KMS SDKs, and `vulncheck.exceptions` with pure-Go RFC 8785 JCS, TUF `trusted_root.json`, CMS/DSSE/simple-signing, Fulcio X.509 OIDC + CT SCT + RFC 3161 TSA timestamp verification, Rekor v1/v2 RFC 6962 Merkle + checkpoint verification, OCI & Git pinned-key/SSH/OpenPGP verification, existential multi-signature evaluation over OCI carriers and Git objects, and isolated `internal/difftest` differential verification against upstream reference libraries, then release `v0.1.1`.

### Phase 3 — `pb` Clean-Slate Specification & 9-Package Implementation
5. **Stage 3.0 — Canonical `pb` Specs:** Replace the 21 legacy legalese specs and stale notes/issues with crisp, falsifiable `stipulator` specs (`config`, `modules`, `provenance`, `schema`, `generation`, `checking`, `formatting`, `migrate`, `lsp`, `cli`) and an active implementation plan (`docs/plans/rederivation.md`).
6. **Stage 3.1 — `internal/config` & `internal/mod`:** Deterministic YAML schemas (`pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`), `root: <subdir>`, pure MVS (upgrades/downgrades/`tidy`, zero `// indirect`), canonical archives & Merkle skeleton binding.
7. **Stage 3.2 — `internal/fetch`:** Origin discovery, bounded `git-go` direct fetch, stateless proxy client, embedded Sigstore `trusted_root.json`, and `provenance` signed-tag/commit + existential multi-signature verification.
8. **Stage 3.3 — `internal/schema` & `internal/format`:** Unified source graph (`-I`, modules, workspaces, overlays, WKTs), closure `protocompile` driver, `build`, `export`, `convert`, `ls-files`, and zero-config comment-preserving `fmt`.
9. **Stage 3.4 — `internal/check`:** `celEnv: 1` engine (typed rule `params`, dynamic messages/fixes, `protoregistry` isolation, bounded cost), `git-go` `breaking` baselines & alignment, suppressions, and `pb test`.
10. **Stage 3.5 — `internal/gen`:** Unified generation pipeline (`inputs -> overrides -> plugins`), `sandbox` (`min-tier: OS`) + subprocess `docker`/`podman` fallback + gated `local` + `--plugin-override`, and `pb plugin {build, push}` on `ocifs`.
11. **Stage 3.6 — `internal/migrate`:** One-shot Buf v1/v1beta1/v2 -> 2-file `pb.yaml` + `pb.lock` (or `pb.work`), 100% rule/option mapping, `buf:lint:ignore` conversion, managed-mode -> `overrides`, and BSR -> Git origin mapping.
12. **Stage 3.7 — `internal/lsp` & `cmd/pb`:** Multi-context snapshot-overlay LSP 3.18 server (diagnostics, navigation, completion, hover, semantic tokens, cross-file rename, code actions, rule CodeLens), full CLI surface, full `stipulator` + `godst` + `gomutant` + `pew` verification, and lifting the release hold once `go-git`/`go-billy` closure is zero.

### Phase 4 — Adjacent Ecosystem & Editor
13. **Stage 4A — `buf-rules`:** Collapse `_STABLE`/`_ALLOW_*` cloned rules using typed `params`, add full `pb test` fixture suite, and release.
14. **Stage 4B — `pb-plugins`:** Switch catalog build/publish onto the overhauled `ocifs` / `pb plugin` pipeline, verify relocatable 6-platform recipes & keyless OIDC signing.
15. **Stage 4C — `vscode-pb`:** Replace provisional scratchpad docs with clean extension spec and implement the TypeScript VS Code / VSCodium extension (`vscode-languageclient` over `pb lsp`, `.proto` + embedded-CEL `*.rules.yaml` grammars, Test Explorer, baseline diff view, tasks, read-only cache guard).
