# Troubleshooting

Quick diagnoses and fixes for the most common errors and sharp edges encountered when adopting `pb`.

---

## Onboarding & CLI Muscle Memory

### `unknown command "mod"` (`pb mod init` vs. `pb init`)

`pb` has no `mod` subcommand group:
- Initialize a manifest with **`pb init [<module-path>]`**.
- Manage dependencies with **`pb dep {get,update,tidy,download,verify,graph,why}`**.

### `pb build -o /dev/null` rejected (`invalid output target`)

`pb build -o` and `pb convert -o` perform atomic regular-file replacement and refuse character devices (`/dev/null`, `/dev/stdout`), FIFOs, and symlinks. Stream to stdout instead:

```sh
pb build -o - > /dev/null
```

### `pb build -o build/orders.binpb` fails when `build/` does not exist

`pb build` does not auto-create missing parent directories. Create the directory first:

```sh
mkdir -p build && pb build -o build/orders.binpb
```

### `pb fmt foo.proto` prints a filename instead of formatted source

With no `-w`, `-d`, or `--check` flag, `pb fmt <path>` prints the path of each file that differs from canonical form. Only `pb fmt -` (`stdin`, paired with `--stdin-name` for YAML) writes formatted bytes to `stdout`.

### `pb fmt` fails with symlink error or rejects `pb.lock`

- **Symlinks (`refusing to overwrite symbolic link`)**: `pb fmt` refuses symlinks encountered while walking target directories (even in read-only `--check` mode) so it cannot be tricked into rewriting outside paths. Pass explicit non-symlink subdirectories (for example `pb fmt --check proto pb.yaml`) if your repo contains testdata or Bazel symlinks.
- **`pb.lock`**: `pb.lock` is generated canonically by `pb dep {tidy,get,update,download}` and is intentionally rejected by `pb fmt`.

---

## Dependencies, Workspaces & Proxies

### Unreferenced sibling `pb.yaml` under `pb.work`

When an ancestor `pb.work` exists, `pb` walks upward to that workspace root and **fails closed** if your working directory sits inside a sibling `pb.yaml` directory not listed in `pb.work`'s `use:` list, or outside all `use:` members. Similarly, if `pb.work` and `pb.yaml` coexist in the same directory, `.` must appear in `use:`. Add the directory to `pb.work` `use:`, or pass `-I` / `--config` explicitly for an isolated run.

### Duplicate `.proto` import providers (`ambiguous import`)

`pb` never resolves colliding `.proto` import paths silently by declaration order — neither across modules/workspace members nor across multiple `-I` roots. Two roots supplying the same logical path (such as `google/api/http.proto` appearing in both `google/` and a vendored `preview/` copy of `googleapis`) fail with an ambiguous-import error naming every provider. Scope your target directories (e.g., `pb build google grafeas`), set `root:` cleanly, or remove the duplicate copy.

### `pb dep get <module>@<older>` refused (blocked downgrade)

Under pure MVS, `pb dep get` lowers or prunes your owned `deps` floors above `<older>`, but refuses with the shortest blocking dependency chain if an **external** transitive dependency still requires a higher version. Inspect the chain with `pb dep why <module>`, update or remove the blocking parent dependency, or override temporarily with `replace:`.

### `pb.lock` provenance or digest downgrade refused

`pb` rejects any silent transition in `pb.lock` from verified provenance to `none`, to a different OIDC `{issuer, san}` or public-key fingerprint, or to a re-tagged OCI digest. If an upstream maintainer legitimately rotated signing keys or re-tagged an image, authorize the update explicitly after auditing the change:

```sh
pb dep update github.com/acme/common
pb dep update ghcr.io/acme/protoc-gen-acme:v1.0.0
```

> [!NOTE]
> Untargeted `pb dep update` (with no arguments) **never** downgrades a module or ruleset pinned to a newer pseudo-version or prerelease ahead of the latest release tag, and refreshes all locked OCI plugin tags with `plugin_pull: always`. Targeted `pb dep update <owned-workspace-module>` is rejected because workspace members are edited locally.

### Where are `PBDIRECT` and `PBNOSUM`?

They do not exist in `pb`:
- Bypass proxies for private paths with **`PBNOPROXY`** (e.g., `PBNOPROXY="github.com/acme/*,git.corp.internal/*"`).
- Force direct Git fetching globally with **`PBPROXY=direct`** (already the default), or forbid network fetches with **`PBPROXY=off`**.
- Integrity verification uses `pb.lock` `h1:` digests + offline Git Merkle provenance rather than a central checksum database (`sumdb`).

### Explicit `--config <path>` does not update `pb.lock`

Passing `--config <path>` reads `pb.lock` beside the `--config` file (in its directory) and disables automatic lockfile writes so ad-hoc config overrides cannot accidentally dirty a repository's `pb.lock`. Because `pb dep tidy` does not accept `--config`:
- To give an alternate manifest **its own** managed `pb.lock`, name it `pb.yaml` inside its own directory **outside any enclosing `pb.work` (and outside any parent module's `root:`)** and run `cd <dir> && pb dep tidy`.
- Inside a `pb.work` workspace (where member directories cannot hold their own `pb.lock`), either list the directory in `pb.work`'s `use:` and run commands directly inside it without `--config` (sharing the workspace root's `pb.lock`), or keep the alternate manifest file beside `pb.work` and `pb.lock` at the workspace root when passing `--config`.

### Nested GitLab groups or vanity domains fail discovery

If your host puts repositories more than two segments deep (e.g. `gitlab.corp.internal/org/team/sub/repo`) or behind an unauthenticated firewall that blocks `?pb-get=1` HTML probing, insert an explicit `.git` split segment (`gitlab.corp.internal/org/team/sub/repo.git/apis/orders`) or configure a `PBSSH` rule — see [Modules & Workspaces](modules-and-workspaces.md) and [Private Origins & Registries](private-origins-and-registries.md).

### SSH fails on `ssh.github.com:443` or custom port `:2222`

`pb` enforces strict OpenSSH `known_hosts` verification and never disables host-key checking. For non-port-22 endpoints, your `known_hosts` file (`SSH_KNOWN_HOSTS`, `~/.ssh/known_hosts`, or system `ssh_known_hosts`) must contain bracketed `[host]:port` entries:

```sh
ssh-keyscan -p 443 ssh.github.com >> ~/.ssh/known_hosts
ssh-keyscan -p 2222 git.corp.internal >> ~/.ssh/known_hosts
```

---

## Sandboxing & Code Generation (`pb generate`)

### Linux AppArmor `unprivileged_userns` restriction (Ubuntu 24.04+)

Recent Linux distributions restrict unprivileged user namespaces via AppArmor (`kernel.apparmor_restrict_unprivileged_userns=1`):
- Under the default `trust.min_tier: OS` and `--runner auto`, statically linked OCI plugins drop cleanly to **Landlock + seccomp** (`OS` tier) without needing user namespaces or Docker.
- Plugins that require a full `/` rootfs (dynamic libc, Node, Python, JVM) automatically fall back to hardened `docker` or `podman` (`--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges`) when available.
- If `trust.min_tier: Strong` or `--runner native` is forced on a restricted host, enable unprivileged user namespaces for `pb` (for example via an AppArmor profile, or `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0` in ephemeral CI runners) or use `--runner docker` / `podman`.

### `clean: true` rejected or deleted hand-written files

- **Refused overlap**: `pb` blocks `clean: true` if an `out:` directory is `.`, equals or overlaps a module/resolution root, overlaps an input `path:` subtree or contains a `descriptor_set:` `.binpb` file (including across sibling jobs or workspace members), traverses a symlink, overlaps an uncleaned sibling plugin's `out:` directory within the same job, or overlaps any sibling job/workspace unit's `out:` directory in a multi-job (`--job`/`--all-jobs`) or workspace run.
- **`plugins[].clean: false` does not disable job-level `clean: true`**: The effective flag is additive (`job.clean || plugin.clean`). Move `clean: true` onto individual plugin entries when only some outputs should be wiped.
- **Hand-written files inside `out:`**: `pb` protects `.proto`, `pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, `*.test.yaml`, and declared `descriptor_set` / `path` inputs — it does **not** protect hand-written target-language files like `doc.go`, `go.mod`, `lib.rs`, or `index.ts`. Always point `clean: true` at a dedicated generated-only directory (such as `gen/go` or `src/gen`).

### Bare `pb generate` fails when only `generate.jobs.*` exist

When `pb.yaml` defines named jobs under `generate.jobs` with no top-level `generate.plugins`, run `pb generate --job <name>` (repeatable) or `pb generate --all-jobs`.

---

## Lint, `--fix` & Breaking Baselines

### `pb lint` succeeds immediately with zero checks

`pb` has zero hardcoded rules. Verify your `pb.yaml` lists at least one ruleset under `lint.rulesets` (unimported local `*.rules.yaml` files are ignored by `pb lint`; `pb test` discovers them directly). Note that on a `root: proto` module, `path: .` refers to `proto/`, so rules outside `proto/` must use `path: ./rules`.

### `pb lint --fix` fails with `overlapping quick-fix edits`

When two enabled auto-fixing rules propose overlapping edits on the same declaration span (for example fixing both casing and prefix/suffix on the same enum value), `pb lint --fix` refuses atomically instead of corrupting the file. Fix one rule first or pass a single rule temporarily via `enable:` / manual edit, then re-run `pb lint --fix`.

### `pb breaking` fails in a shallow CI clone (`fetch-depth: 1`)

Local branch names like `main` are absent or truncated in shallow clones. Pass a remote Git baseline URL instead (including optional `,subdir=<rel>` for subdirectory modules), or use `greatliontech/pb-action@v0` which configures this automatically:

```sh
pb breaking --locked --against https://github.com/acme/orders.git#main
pb breaking --locked --against https://github.com/acme/monorepo.git#main,subdir=api
```

### `pb breaking` on a sparse/partial clone does not fail on unrelated subtrees

`pb` scopes historical Git baseline tree reads strictly to the active manifest, workspace `use` members, `replace` roots, `-I` roots, and configured `inputs`, avoiding unrelated promisor blobs (such as `contrib/` in large monorepos). If a missing promisor object lives *inside* the active module subtree, fetch that subtree or use a remote `.git#<ref>` baseline.

---

## Provenance (`gitsign` & `cosign`)

### `gitsign`-signed Git tag fails offline verification in `pb`

Upstream `gitsign v0.18.0` defaults to `rekorMode=online`, which omits the embedded Rekor inclusion proof (CMS unsigned attribute OID `1.3.6.1.4.1.57264.3.1`). Because `pb` verifies 100% offline (requiring an embedded Rekor transparency proof with zero network calls), tags **must** be signed in offline Rekor mode:

```sh
export GITSIGN_REKOR_MODE=offline
git -c gitsign.rekorMode=offline tag -s v1.0.0 -m "Release v1.0.0"
```

Or use [`greatliontech/semrel-action@v0`](https://github.com/greatliontech/semrel-action) (`v0.1.1+`) with `sign-tag: gitsign` and `id-token: write` (`sign-tag` defaults to `none`), which enables offline Rekor mode automatically.

### OCI plugin shows `provenance: none` in `pb.lock` even though it is signed

Under `trust.posture: allow-unsigned` with no matching `trust.plugins` rule, OCI plugins record `provenance: none` because OCI image names have no implicit source-repo OIDC identity. Add an explicit `trust.plugins` rule naming `{issuer, san}` (or `keys:`) and re-run `pb dep tidy` to upgrade the pin in place to `image-signature` (or `image-pinned-key` for `keys:`) — see [Provenance & Trust](provenance-and-trust.md).

### `buf-rules@v0.3.0` fails under `trust.posture: require-provenance`

`buf-rules@v0.3.0` transitively imports `github.com/greatliontech/pb-rules@v0.1.1`. Allow or pin **both** `github.com/greatliontech/buf-rules` and `github.com/greatliontech/pb-rules` in `trust.modules` (both tags are keyless-signed in offline Rekor mode by their `create-release.yaml` workflow).

---

## Buf Migration (`pb migrate`)

### Re-running `pb migrate --remove-buf` fails with `already exists`

`pb migrate` writes `pb.yaml` (and `pb.work` / `pb.lock` and rewritten `// pb:ignore` comments) on the **first** run even when unmapped `!!` items cause exit code `1`. Re-running refuses to overwrite existing `pb.*` files. Either:
- Revert/remove the generated `pb.*` files (`rm -f pb.yaml pb.work pb.lock` and `git checkout -- '*.proto'` if comments were rewritten) before re-running with `--dep` / `--plugin` / `--remove-buf`, **or**
- Edit the generated `pb.yaml` directly, run `pb dep tidy`, and remove `buf.*` with `git rm --ignore-unmatch buf.yaml buf.work.yaml buf.lock buf.gen*.yaml`.

### Migrated OCI plugin returns `MANIFEST_UNKNOWN`

`pb migrate` preserves explicit `:vX.Y.Z` plugin tags from `buf.gen.yaml` verbatim. If your old `buf.gen.yaml` pinned a tag older than what [`pb-plugins`](https://github.com/greatliontech/pb-plugins) currently publishes (for example `protocolbuffers/go:v1.36.6` instead of `v1.36.12`), bump the tag in `pb.yaml` to a published tag and re-run `pb dep tidy`.

### Unmapped `modules[].excludes` or `PROTOVALIDATE`

- `pb` modules map `<root>` 1:1 to `.proto` import paths without `excludes` globs (see [Modules & Workspaces](modules-and-workspaces.md)). Move test-only fixtures outside `root:` (or narrow `lint.inputs` / `generate.inputs` with `files:` globs).
- Runtime `PROTOVALIDATE` expression lint is an explicit non-goal; remove the `PROTOVALIDATE` entry after migration while keeping `github.com/bufbuild/protovalidate/proto/protovalidate` in `deps:`.

---

## Editor / `pb lsp`

### `pb.dep.tidy` / `pb.dep.download` Quick Fix does not reflect my latest edit

Passive `pb lsp` evaluation runs strictly offline over unsaved in-memory editor buffers, while the explicit `pb.dep.tidy` and `pb.dep.download` commands mutate files on disk and read **saved** files. Save `pb.yaml` / `.proto` first, then trigger the Quick Fix (or run `pb dep tidy` from a terminal).
