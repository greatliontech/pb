# Troubleshooting

Quick diagnoses and fixes for the most common errors and sharp edges encountered when adopting `pb`.

---

## Onboarding & CLI Muscle Memory

### `unknown command "mod"` (`pb mod init` vs. `pb init`)

`pb` has no `mod` subcommand group. Initialize manifests with `pb init` and manage dependencies with `pb dep`:

```sh
pb init github.com/acme/orders
pb dep tidy
```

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

With no `-w`, `-d`, or `--check` flag, `pb fmt <path>` prints the path of each file that differs from canonical form. Write in place with `-w`, or stream formatted output from `stdin`:

```sh
pb fmt -w foo.proto
pb fmt --stdin-name foo.proto - < foo.proto
```

### `pb fmt` fails with symlink error or rejects `pb.lock`

- **Symlinks (`refusing to overwrite symbolic link`)**: `pb fmt` refuses symlinks encountered while walking target directories (even in `--check` mode). Target explicit non-symlink paths instead:
  ```sh
  pb fmt --check proto pb.yaml
  ```
- **`pb.lock`**: `pb.lock` is generated canonically by `pb dep {tidy,get,update,download}` and is intentionally rejected by `pb fmt`.

---

## Dependencies, Workspaces & Proxies

### Unreferenced sibling `pb.yaml` under `pb.work`

When an ancestor `pb.work` exists (discovery walks all the way to the filesystem root `/` and does not stop at `.git`, with no `PBWORK=off` toggle), `pb` walks upward to that workspace root and **fails closed** if your working directory sits inside a sibling `pb.yaml` directory not listed in `pb.work`'s `use:` list (or when `pb.work` and `pb.yaml` coexist in `.` without `.` in `use:`). Register the directory in `pb.work` (or pass `--config` / `-I` for an isolated run):

```yaml title="pb.work"
use:
  - .
  - apis/orders
```

```sh
# Or run outside workspace discovery
pb check --config ./sandbox/pb.yaml
```

### Duplicate `.proto` import providers (`ambiguous import`)

`pb` never resolves colliding `.proto` import paths silently by declaration order, neither across modules/workspace members nor across multiple `-I` roots. Two roots supplying the same logical path (such as `google/api/http.proto` appearing in both `google/` and a vendored `preview/` copy of `googleapis`) fail with an ambiguous-import error naming every provider. Scope your target directories, anchor `root:` cleanly, or remove the duplicate copy:

```sh
pb build google grafeas
```

### `pb dep get <module>@<older>` refused (blocked downgrade)

Under pure MVS, `pb dep get` lowers or prunes your owned `deps` floors above `<older>`, but refuses with the shortest blocking dependency chain if an **external** transitive dependency still requires a higher version. Inspect the chain with `pb dep why`, update the blocking parent, or override temporarily with `replace:`:

```sh
pb dep why github.com/acme/common
```

```yaml title="replace/pb.yaml"
module: github.com/acme/orders
replace:
  github.com/acme/common: github.com/acme/common@v1.2.0
```

### `pb.lock` provenance or digest downgrade refused

`pb` rejects any silent transition in `pb.lock` from verified provenance to `none`, to a different OIDC `{issuer, san}` or public-key fingerprint, or to a re-tagged OCI digest. If an upstream maintainer legitimately rotated signing keys or re-tagged an image, authorize the update explicitly after auditing the change:

```sh
pb dep update github.com/acme/common
pb dep update ghcr.io/acme/protoc-gen-acme:v1.0.0
```

> [!NOTE]
> Untargeted `pb dep update` (with no arguments) **never** downgrades a module or ruleset pinned to a newer pseudo-version or prerelease ahead of the latest release tag, and re-checks all locked OCI plugin tags with `plugin_pull: always` while still refusing silent digest re-tags or provenance drops (pass explicit named targets to authorize rotation or provenance downgrades). Targeted `pb dep update <owned-workspace-module>` is rejected because workspace members are edited locally.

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

If your host puts repositories more than two segments deep (e.g. `gitlab.corp.internal/org/team/sub/repo`) or behind an unauthenticated firewall that blocks `?pb-get=1` HTML probing, insert an explicit `.git` split segment (`gitlab.corp.internal/org/team/sub/repo.git/apis/orders`) or configure a `PBSSH` rule. See [Modules & Workspaces](modules-and-workspaces.md) and [Private Origins & Registries](private-origins-and-registries.md).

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
- Plugins requiring a full `/` rootfs (dynamic libc, Node, Python, JVM) automatically fall back to hardened `docker` or `podman` (`--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges`) when available.
- If `trust.min_tier: Strong` or `--runner native` is forced on a restricted host, either enable user namespaces on ephemeral CI runners or run via Docker/Podman:

```sh
# Ephemeral CI runner: permit unprivileged user namespaces for Strong tier
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0

# Or execute via hardened Docker/Podman container
pb generate --runner docker
```

### `clean: true` rejected or deleted hand-written files

- **Refused overlap**: `pb` blocks `clean: true` if an `out:` directory is `.`, equals or overlaps a module/resolution root, contains or traverses a `.git` VCS root/file, overlaps an input `path:` subtree or contains a `descriptor_set:` `.binpb` file, traverses a symlink, or overlaps an uncleaned sibling plugin/job `out:` directory. Regular `.gitattributes`, `.gitignore`, and `.gitkeep` files at each cleaned `out:` root and in surviving generated subdirectories are preserved automatically (unless overwritten by a plugin output).
- **`plugins[].clean: false` does not disable job-level `clean: true`**: The effective flag is additive (`job.clean || plugin.clean`). Move `clean: true` onto individual plugin entries pointing at dedicated generated-only directories (never directories holding hand-written `doc.go`, `lib.rs`, or `index.ts`):

```yaml title="clean/pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
      clean: true
    - ref: ghcr.io/greatliontech/pb-plugins/community/sudorandom-connect-openapi:v0.28.0
      out: docs/openapi
```

### Bare `pb generate` fails when only `generate.jobs.*` exist

When `pb.yaml` defines named jobs under `generate.jobs` with no top-level `generate.plugins`, select one or more jobs explicitly:

```sh
pb generate --job web-sdk
pb generate --all-jobs
```

---

## Lint, `--fix` & Breaking Baselines

### `pb lint` succeeds immediately with zero checks

`pb` has zero hardcoded rules, and unimported local `*.rules.yaml` files are ignored by `pb lint` (on a `root: proto` module, `.` refers to `proto/`, so rules outside `proto/` must use `./rules`). Import at least one ruleset in `pb.yaml`:

```yaml title="lint/pb.yaml"
module: github.com/acme/orders
root: proto
rulesets:
  local: ./rules
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - local:CUSTOM_RULE
    - pb:EDITIONS
    - pb:STRUCTURE
    - pb:STYLE
```

### `pb lint --fix` fails with `quick-fix oscillated/cycled` or `did not converge`

`pb lint --fix` converges composed quick-fixes iteratively in memory (up to 8 passes, applying maximal non-overlapping atomic finding edit groups per pass). If two enabled rules undo each other's rewrites (oscillation/cycle) or keep mutating past 8 passes, `pb lint --fix` aborts with the offending rule IDs and writes zero files to disk. Inspect the cited rules for contradictory rewrites (or exclude one rule in `lint.exclude`), then re-run `pb lint --fix`.

### `pb breaking` fails in a shallow CI clone (`fetch-depth: 1`)

Local branch names like `main` are absent or truncated in shallow clones. Pass a remote Git baseline URL instead (including optional `,subdir=<rel>` for subdirectory modules), or use `greatliontech/pb-action@v0` which configures this automatically:

```sh
pb breaking --locked --against https://github.com/acme/orders.git#main
pb breaking --locked --against https://github.com/acme/monorepo.git#main,subdir=api
```

---

## Provenance (`gitsign` & `cosign`)

### `gitsign`-signed Git tag fails offline verification in `pb`

Upstream `gitsign v0.18.0` defaults to `rekorMode=online`, which omits the embedded Rekor inclusion proof (CMS unsigned attribute OID `1.3.6.1.4.1.57264.3.1`). Because `pb` verifies 100% offline (requiring an embedded Rekor transparency proof with zero network calls), tags **must** be signed in offline Rekor mode:

```sh
export GITSIGN_REKOR_MODE=offline
git -c gitsign.rekorMode=offline tag -s v1.0.0 -m "Release v1.0.0"
```

Or use [`greatliontech/semrel-action@v0`](https://github.com/greatliontech/semrel-action) (`v0.1.1+`) with `sign-tag: gitsign` and `id-token: write` (`sign-tag` defaults to `none`), which enables offline Rekor mode automatically.

### Third-party OCI plugin shows `provenance: none` in `pb.lock` even though it is signed

Official `ghcr.io/greatliontech/pb-plugins/*` images verify and lock `image-signature` automatically (even under default `allow-unsigned`). Third-party OCI image names have no implicit source-repo OIDC identity, so under default `allow-unsigned` without a matching rule they record `provenance: none`. Add an explicit `trust.plugins` rule naming `{issuer, san}` (or `keys:`) and re-run `pb dep tidy` to upgrade the pin in place to `image-signature` (or `image-pinned-key`):

```yaml title="oci-trust/pb.yaml"
module: github.com/acme/orders
trust:
  posture: allow-unsigned
  plugins:
    - prefix: ghcr.io/acme/protoc-gen-custom
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/protoc-gen-custom/.github/workflows/release.yml@refs/tags/**
```

```sh
pb dep tidy
```

### `buf-rules@v0.3.0` fails under custom `trust.modules` rules

`buf-rules@v0.3.0` transitively imports `github.com/greatliontech/pb-rules@v0.1.1`. On standard `github.com` with top-level `trust.posture: require-provenance`, both tags verify automatically via derived GitHub Actions OIDC. If a broader prefix rule (such as `github.com/`) narrows `issuer`/`san` or pins `keys:`, or if you mirror rulesets on a non-GitHub host, add explicit `trust.modules` entries covering **both** `buf-rules` and its transitive `pb-rules` dependency:

```yaml title="buf-rules-trust/pb.yaml"
module: github.com/acme/orders
trust:
  posture: require-provenance
  modules:
    - prefix: github.com/greatliontech/buf-rules
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/greatliontech/buf-rules/.github/workflows/create-release.yaml@refs/heads/main
    - prefix: github.com/greatliontech/pb-rules
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/greatliontech/pb-rules/.github/workflows/create-release.yaml@refs/heads/main
```

---

## Buf Migration (`pb migrate`)

### Re-running `pb migrate --remove-buf` fails with `already exists`

`pb migrate` writes `pb.yaml` (and `pb.work` / `pb.lock` and rewritten `// pb:ignore` comments) on the **first** run even when unmapped `!!` items cause exit code `1`. Re-running refuses to overwrite existing `pb.*` files. Either revert and re-run with explicit `--dep` / `--plugin` mappings, or edit `pb.yaml` directly and remove `buf.*`:

```sh
# Option A: clean generated files and re-run with explicit mappings
rm -f pb.yaml pb.work pb.lock
git checkout -- '*.proto'
pb migrate --dep buf.build/acme/common=github.com/acme/common@v1.4.0 --remove-buf

# Option B: finish editing pb.yaml directly
pb dep tidy
git rm --ignore-unmatch buf.yaml buf.work.yaml buf.lock buf.gen*.yaml
```

### Migrated OCI plugin returns `MANIFEST_UNKNOWN`

When the OCI registry's tag listing is reachable, `pb migrate` catches unpublished explicit `:vX.Y.Z` catalog tags up front as `!!` lines naming the highest published tag and `--plugin` override. If `MANIFEST_UNKNOWN` still occurs during `pb dep tidy` — for example because `plugin_pull: never` was set, a registry mirror disabled `/tags/list`, or an explicit `--plugin` override named an unpublished tag in [`pb-plugins`](https://github.com/greatliontech/pb-plugins) — update the tag in `pb.yaml` to a published version and re-run `pb dep tidy`.

### Unmapped `modules[].excludes` or `PROTOVALIDATE`

- `pb` modules map `<root>` 1:1 to `.proto` import paths without `excludes` globs (see [Modules & Workspaces](modules-and-workspaces.md)). Move test-only fixtures outside `root:` (or narrow `lint.inputs` / `generate.inputs` with `files:` globs).
- Runtime `PROTOVALIDATE` expression lint is an explicit non-goal. Remove the `PROTOVALIDATE` entry after migration while keeping `github.com/bufbuild/protovalidate/proto/protovalidate` in `deps:`.

---

## Editor / `pb lsp`

### `pb.dep.tidy` / `pb.dep.download` Quick Fix does not reflect my latest edit

Passive `pb lsp` evaluation runs strictly offline over unsaved in-memory editor buffers, while the explicit `pb.dep.tidy` and `pb.dep.download` commands mutate files on disk and read **saved** files. Save `pb.yaml` / `.proto` first, then trigger the Quick Fix (or run `pb dep tidy` from a terminal).
