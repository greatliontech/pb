# Modules, Dependencies & Workspaces

`pb` manages `.proto` dependencies directly from Git repositories (and optional stateless HTTPS module proxies) using **Pure Minimal Version Selection (MVS)** — with no central registry requirement and no SAT solver nondeterminism.

---

## Module Identity & Repository Layout

Every published `pb` module is identified by its canonical module path:

```text
<host>/<owner>/<repo>[/<subpath>]
```

### Single-Module Repositories (`pb.yaml` + `pb.lock`)

Most repositories contain a single module and need only `pb.yaml` and `pb.lock` at the repository root — even when `.proto` files live in a subdirectory such as `proto/` or `api/proto/`:

```yaml title="pb.yaml"
module: github.com/acme/payments
root: api/proto
deps:
  github.com/acme/common: v1.3.0
```

Because `root: api/proto` anchors `.proto` import paths relative to `<repo>/api/proto`, a file at `api/proto/acme/payments/v1/charge.proto` is imported as `"acme/payments/v1/charge.proto"` by both local files and downstream consumers.

### Subdirectory Modules & Tag Conventions

When a monorepo publishes independent modules at subdirectories (`apis/common/pb.yaml` with `module: github.com/acme/platform/apis/common`), Git tags for that subdirectory module follow the `<subpath>/vMAJOR.MINOR.PATCH` convention (for example `apis/common/v1.3.0`), while root modules use `vMAJOR.MINOR.PATCH` (`v1.3.0`, `v2.0.0`). Unlike Go modules, `pb` module paths **never** append `/v2`..`/vN` suffixes across major versions: `github.com/acme/payments` remains `github.com/acme/payments` at `v2.x.y` (any `/v2` segment in a `pb` module path denotes a literal `v2/` directory in the repository).

### Consuming Raw `.proto` Git Repositories

External Git repositories do **not** need a `pb.yaml` file to be consumed by `pb`: when a fetched Git tag or commit has no `pb.yaml`, `pb` synthesizes an isolated module with `root: "."` and zero transitive `deps` (omitting `modfile` in `pb.lock` while still recording the `h1:` archive digest and Git provenance).

---

## Pure Minimal Version Selection (MVS) & Pseudo-Versions

### Adding, Upgrading, Downgrading, and Removing Dependencies

```sh
# Add or upgrade to the highest SemVer release tag (or HEAD pseudo-version if untagged)
pb dep get github.com/acme/common@latest

# Pin an exact release tag
pb dep get github.com/acme/common@v1.4.2

# Pin a branch or commit hash as a canonical pseudo-version
pb dep get github.com/acme/common@main

# Explicitly downgrade (lowers owned floors that exceed v1.2.0)
pb dep get github.com/acme/common@v1.2.0

# Remove a dependency
pb dep get github.com/acme/common@none
```

Untagged commits and branch refs resolve to deterministic 3-form SemVer pseudo-versions (`v0.0.0-YYYYMMDDHHMMSS-<12hex>`, `vX.Y.(Z+1)-0.YYYYMMDDHHMMSS-<12hex>`, or `vX.Y.Z-pre.0.YYYYMMDDHHMMSS-<12hex>`) using the commit's UTC timestamp and 12-character commit prefix, so MVS compares tags and commits under one total SemVer order.

### Reconciling and Inspecting the Graph

```sh
pb dep tidy                         # reconcile minimal deps in pb.yaml + prune/pin pb.lock
pb dep update                       # advance direct modules and rulesets to latest releases
pb dep graph                        # print all MVS edges (<from> <to>@<version>)
pb dep why github.com/acme/common   # print shortest requirement chain from an owned root
pb dep verify                       # offline digest + Merkle + provenance verification
```

---

## Multi-Module Workspaces (`pb.work`)

Use `pb.work` when developing multiple interdependent `pb.yaml` modules (or `.proto`-less consumer projects) together in one monorepo:

```yaml title="pb.work"
use:
  - apis/common
  - apis/orders
  - services/checkout
replace:
  github.com/acme/experimental: ./experimental/proto
```

Key workspace invariants:

1. **One shared MVS build list and one root `pb.lock`**: `pb.lock` lives solely beside `pb.work` (never inside individual member directories).
2. **Sibling modules win at local source**: Workspace `use` members automatically satisfy imports of their `module` paths across all sibling members without network fetches, while `pb dep tidy` still records minimal `deps` floors in each member's `pb.yaml` so members publish cleanly as standalone modules.
3. **Consumer members without `.proto` files**: `services/checkout/pb.yaml` can omit `module:` entirely and declare `generate.inputs: [{module: github.com/acme/orders}]` to generate service stubs directly from workspace siblings or external `deps`.
4. **Root-only `replace`**: `pb.work` `replace` overrides member `pb.yaml` `replace` entries across the workspace; external dependencies' `replace` directives are always ignored.

---

## Reproducible CI Builds (`--locked`)

Every build, check, and generation command accepts `--locked`, which refuses to run if `pb.lock` is missing, lacks any reachable module/ruleset/plugin pin, or disagrees with `pb.yaml` / `pb.work`:

```sh
pb dep tidy --locked
pb check --locked --against origin/main
pb generate --locked
```
