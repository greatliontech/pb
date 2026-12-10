# Modules, Workspaces & Publishing

`pb` manages `.proto` dependencies directly from Git repositories (and optional stateless HTTPS module proxies) using **Pure Minimal Version Selection (MVS)** with zero central registry lock-in and zero SAT solver nondeterminism.

---

## 1. Module Identity, Origin Discovery & Repository Layouts

Every published `pb` module is identified by its canonical Git module path:

```text
<host>/<owner>/<repo>[/<subpath>]
```

The `<host>` must be a lowercase DNS hostname with at least two dot-separated labels (no scheme, port, query, or fragment).

### Origin Discovery Precedence

When resolving a module path directly to its canonical HTTPS Git repository URL and repository-relative `<subpath>`, `pb` applies three rules in strict order:

1. **Explicit `.git` segment**: If a path segment ends in `.git`, that segment explicitly splits the repository URL from `<subpath>` without any HTTP probing (ideal for nested GitLab groups or firewalled hosts):
   ```sh
   # Splits into repo https://gitlab.corp.internal/org/team/monorepo.git + subpath apis/orders
   pb dep get gitlab.corp.internal/org/team/monorepo.git/apis/orders@v1.0.0
   ```
2. **Vanity HTTPS meta tag (`?pb-get=1`)**: Unless the module path matches a configured `PBSSH` / `ssh:` rule (which skips HTTPS probing), `pb` issues `GET https://<module-path>?pb-get=1` (bounded HTTPS-only redirects, zero cookies) and inspects only the parsed HTML `<head>` (longest segment-exact `<prefix>` wins):
   ```html
   <!-- Served at https://proto.acme.dev/orders?pb-get=1 (resolves proto.acme.dev/orders/v1 -> subpath v1) -->
   <meta name="pb-import" content="proto.acme.dev/orders git https://github.com/acme/orders.git">
   ```
3. **`ls-remote` prefix probing**: Otherwise, `pb` probes path prefixes in increasing segment length via in-process `git-go` `ls-remote` (never probing the bare hostname) and picks the first answering repository.

### Single-Module Repositories (`pb.yaml` + `pb.lock`)

Most repositories contain a single module and need only `pb.yaml` and `pb.lock` at the repository root, even when `.proto` files live inside `proto/` or `api/proto/`:

```yaml title="pb.yaml"
module: github.com/acme/payments
root: api/proto
deps:
  github.com/acme/common: v1.3.0
```

Because `root: api/proto` anchors `.proto` import paths relative to `<repo>/api/proto`, a file at `api/proto/acme/payments/v1/charge.proto` is imported as `"acme/payments/v1/charge.proto"` both locally and by downstream consumers. If you omit `root:` (default `"."`) while storing files under `proto/`, their import paths start with `"proto/..."`. Conversely, when `root:` is set, `.proto` files outside `<root>` are excluded from the module unless passed via explicit `inputs: [{path: ...}]`. Nested `pb.yaml` files strictly below `<module_dir>/<root>` are rejected.

### Subdirectory Modules in Monorepos

When one repository publishes multiple independently versioned modules (`apis/common/pb.yaml` with `module: github.com/acme/platform/apis/common`), Git tags for each subdirectory module follow `<subpath>/vMAJOR.MINOR.PATCH` (for example `apis/common/v1.3.0`), while root modules use `vMAJOR.MINOR.PATCH` (`v1.3.0`, `v2.0.0`). If both `<subpath>/vX.Y.Z` and a repository-level `vX.Y.Z` tag point to commits containing `<subpath>/pb.yaml`, resolution fails closed.

Major versions (`v2+`) never append `/v2` suffixes to module paths. See [How `pb` Works](concepts.md#4-git-module-paths-tags--why-there-is-no-v2-suffix).

### Consuming Raw `.proto` Git Repositories (Root or Subpath)

Upstream Git repositories do **not** need a `pb.yaml` file to be consumed by `pb`: when a fetched tag or commit has no `pb.yaml` at `<subpath>`, `pb` reads repository-level `vX.Y.Z` tags (or pseudo-versions), synthesizes an isolated module using `<subpath>` (or `.` for the repo root) as its include root with zero transitive `deps`, and pins its `h1:` archive digest and Git provenance in `pb.lock` (omitting `modfile`). If `<subpath>` does not exist in the target commit, resolution fails.

```sh
# Raw root repository (untagged default branch -> canonical pseudo-version)
pb dep get github.com/googleapis/googleapis@main

# Raw subdirectory inside an upstream repo (uses repo tag v0.10.0, root = proto/protovalidate)
pb dep get github.com/bufbuild/protovalidate/proto/protovalidate@v0.10.0
```

Resulting `pb.yaml` and `.proto` imports:

```yaml title="raw/pb.yaml"
module: github.com/acme/orders
root: proto
deps:
  github.com/bufbuild/protovalidate/proto/protovalidate: v0.10.0
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
```

```protobuf title="proto/acme/orders/v1/order.proto"
edition = "2023";

package acme.orders.v1;

import "buf/validate/validate.proto";
import "google/type/money.proto";

message Order {
  string order_id = 1 [(buf.validate.field).string.min_len = 1];
  google.type.Money total = 2;
}
```

### Layout Permutations at a Glance

Every dependency layout is judged at the target commit against `<subpath>` (`.` when the module path names the repository root):

| Layout | `pb.yaml` at `<subpath>` | Git release tags | Effective `.proto` include root | Transitive `deps` & `pb.lock` `modfile` |
| :--- | :--- | :--- | :--- | :--- |
| **Root module** | `<repo>/pb.yaml` (optional `root:`) | `vX.Y.Z` (or pseudo-version) | `.` or `<root>` | Projected from `pb.yaml` (`modfile` pinned) |
| **Subdirectory module** | `<repo>/<subpath>/pb.yaml` (optional `root:`) | `<subpath>/vX.Y.Z` (or pseudo-version). Bare `vX.Y.Z` is rejected | `<subpath>` or `<subpath>/<root>` | Projected from `<subpath>/pb.yaml` (`modfile` pinned) |
| **Raw repo root** | Absent | `vX.Y.Z` (or pseudo-version) | `.` | Synthesized empty `deps` (`modfile` omitted) |
| **Raw repo subpath** | Absent (`<subpath>` dir must exist) | Repo-level `vX.Y.Z` (or pseudo-version). `<subpath>/vX.Y.Z` is rejected | `<subpath>` | Synthesized empty `deps` (`modfile` omitted) |

Any of these layouts combines cleanly with an explicit `.git` split segment (for example `gitlab.corp.internal/org/team/repo.git/proto@v1.0.0`) or `?pb-get=1` vanity discovery when the repository path does not follow the standard two-segment `<owner>/<repo>` form.

---

## 2. Managing Dependencies (`pb dep` & `pb clean`)

### Adding, Upgrading, Downgrading, and Removing

```sh
# Add or upgrade to the highest SemVer release tag (or HEAD pseudo-version if untagged)
pb dep get github.com/acme/common@latest

# Pin an exact SemVer release tag
pb dep get github.com/acme/common@v1.4.2

# Pin a branch or commit hash as a canonical pseudo-version
pb dep get github.com/acme/common@main

# Explicitly downgrade (lowers owned floors that exceed v1.2.0)
pb dep get github.com/acme/common@v1.2.0

# Remove a dependency
pb dep get github.com/acme/common@none
```

Untagged commits and branch refs resolve to deterministic 3-form SemVer pseudo-versions (`v0.0.0-YYYYMMDDHHMMSS-<12hex>`, `vX.Y.(Z+1)-0.YYYYMMDDHHMMSS-<12hex>`, or `vX.Y.Z-pre.0.YYYYMMDDHHMMSS-<12hex>`) using the commit's UTC timestamp and 12-character commit prefix, so MVS compares tags and commits under one total SemVer order. Unlike Go (`go mod tidy`), `.proto` import paths (`"google/api/annotations.proto"`) do not embed Git repository domains, so new external modules must be added with `pb dep get <module>@<version>` before running `pb dep tidy` (`tidy` promotes directly imported transitive modules, prunes unused requirements, and pins `pb.lock`). Commit `pb.lock` to version control.

### Reconciling, Updating, Inspecting, and Cleaning Caches

```sh
pb dep tidy                         # reconcile minimal deps in pb.yaml + prune/pin pb.lock
pb dep outdated                     # check for newer module, ruleset, and OCI plugin versions (read-only)
pb dep update                       # advance direct modules/rulesets (non-downgrade) + refresh plugin tags
pb dep graph                        # print all MVS edges (<from> <to>@<version>)
pb dep why github.com/acme/common   # print shortest requirement chain from an owned root
pb dep verify                       # offline digest + Merkle + provenance verification
pb clean                            # evict both module and OCI plugin caches under PBCACHE
pb clean --modcache                 # evict only cached modules and WKTs
pb clean --plugincache              # evict only cached OCI plugins and provenance carriers
```

> [!NOTE]
> Running `pb dep update` with **no arguments** advances direct `deps` and external `rulesets` strictly forward (it never downgrades a version already above `@latest`, such as a newer prerelease or pseudo-version) and re-checks all declared OCI plugin tags from their remote registries using `plugin_pull: always` without silently authorizing digest re-tags or provenance downgrades. Pass explicit arguments (`pb dep update github.com/acme/common` or `pb dep update ghcr.io/acme/plugin:v1.0.0`) to explicitly authorize digest rotation or provenance changes for that pin.

---

## 3. Multi-Module Workspaces (`pb.work`) & Replacements (`replace`)

Use `pb.work` when co-developing multiple interdependent `pb.yaml` modules (and/or `.proto`-less consumer services) inside one repository, and `replace` to redirect a dependency either to a local directory or to a pinned remote fork (`<module-path>@<version>`):

```yaml title="pb.work"
use:
  - apis/common
  - apis/orders
  - services/checkout
replace:
  github.com/acme/experimental: ./experimental/proto
  github.com/acme/foo: github.com/myfork/foo@v1.4.1
```

Each member in `use:` carries its own `pb.yaml`, either as a schema-owning module or as a `.proto`-less consumer service:

```yaml title="apis/orders/pb.yaml"
module: github.com/acme/platform/apis/orders
deps:
  github.com/acme/platform/apis/common: v1.3.0
```

```yaml title="services/checkout/pb.yaml"
deps:
  github.com/acme/platform/apis/orders: v1.0.0
generate:
  inputs:
    - module: github.com/acme/platform/apis/orders
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
```

Choose between `pb.work` and `replace` based on ownership and lockfile expectations:

| Mechanism | Pinned in `pb.lock`? | Owned by `lint` / `generate`? | Best For |
| :--- | :--- | :--- | :--- |
| **`pb.work` (`use:`)** | Sibling sources are live, and external deps share one root `pb.lock` | Yes (all `use:` members) | Co-developing sibling modules & consumer services in one monorepo |
| **Local `replace` (`./...`, `../...`, `/...`)** | No (read directly from `<dir>/<root>` on disk) | No (treated as dependency) | Testing an unpublished checkout outside the workspace without touching `pb.lock` |
| **Remote fork `replace` (`<mod>@<ver>`)** | Yes (digest + provenance pinned under replacement coordinate) | No (treated as dependency) | Temporarily patching an upstream dependency from a tagged Git fork |

Key workspace and `replace` invariants:

1. **One shared MVS build list and one root `pb.lock`**: `pb.lock` lives solely beside `pb.work` (never inside member directories).
2. **Sibling modules win at local source**: Workspace `use` members satisfy imports of their `module` paths across all sibling members without network fetches, while `pb dep tidy` still records minimal `deps` floors in each member's `pb.yaml` so members publish cleanly as standalone modules.
3. **Root-only `replace` precedence**: `pb.work` `replace` overrides member `pb.yaml` `replace` entries (conflicting member entries without a `pb.work` override fail closed). Remote-fork replacements accept a fork declaring either the replaced or replacement module path, external dependencies' `replace` directives are always ignored, and self-replacement of an active root/workspace module is rejected.

---

## 4. Publishing & Versioning a `.proto` Module

Publishing a `pb` module requires **zero registry upload steps**. Any Git tag pushed to your origin repository is immediately consumable by `pb dep get`:

1. **Verify formatting, tidy state, and backwards compatibility against the previous release tag**:
   ```sh
   pb fmt --check -d
   pb dep tidy --locked
   pb lint --locked
   pb breaking --locked --against v1.2.0
   ```
2. **Tag and push**:
   - **Root module** (`pb.yaml` at repo root):
     ```sh
     git tag -s v1.3.0 -m "Release v1.3.0"
     git push origin v1.3.0
     ```
   - **Subdirectory module** (`apis/orders/pb.yaml` with `module: github.com/acme/platform/apis/orders`):
     ```sh
     pb lint --locked ./apis/orders
     pb breaking --locked --against apis/orders/v1.2.0 ./apis/orders
     git tag -s apis/orders/v1.3.0 -m "apis/orders v1.3.0"
     git push origin apis/orders/v1.3.0
     ```

> [!TIP]
> Signing release tags (via SSH keys, OpenPGP, or GitHub Actions keyless Sigstore `gitsign` in offline Rekor mode) allows downstream consumers to enforce `posture: require-provenance` completely offline. See [Supply-Chain Provenance & Trust Policy](provenance-and-trust.md).

---

## 5. Reproducible CI Builds (`--locked`)

Every build, check, and generation command accepts `--locked`, which fails closed if `pb.lock` is missing, lacks any reachable module/ruleset/plugin pin, or disagrees with `pb.yaml` / `pb.work`:

```sh
pb dep tidy --locked
pb lint --locked
pb breaking --locked --against origin/main
pb generate --locked
```
