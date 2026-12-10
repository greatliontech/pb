# Supply-Chain Provenance & Trust Policy

`pb` verifies cryptographic supply-chain provenance **100% offline** across `.proto` modules, external CEL rulesets, and OCI code-generation plugins, binding every signature end-to-end to the exact Git Merkle tree or OCI manifest-list digest recorded in `pb.lock`.

- **No trusted-root network fetch (even on first run)**: The canonical Sigstore Public Good `trusted_root.json` (Fulcio CAs, Rekor v1/v2 logs, CT logs, and TSA) is **compiled directly into the `pb` binary** via `//go:embed`. `pb` contains no TUF network client and never contacts Sigstore, Rekor, Fulcio, CT logs, or keyservers, not even during an initial fetch. Public root updates ship with `pb` releases, or can be overridden immediately via a local `PBTRUSTEDROOT` file.
- **Fetch time vs. verification time**: On a cold cache, `pb` talks *only* to your Git origin / `PBPROXY` and OCI registry to download the artifact and its attached signature carrier into `PBCACHE`. Once cached, `pb dep verify` and warm-cache builds perform **`0` network I/O** and are completely immune to Rekor or Fulcio outages.

---

## 1. How `pb` Verifies Artifacts Offline

### Git Modules and External Rulesets

`pb` verifies signed Git tags (`git-signed-tag`) and signed Git commits (`git-signed-commit`, covering lightweight tags and pseudo-versions) across both `sha1` and `sha256` Git object formats:

1. **Cryptographic Signature**: Evaluates Sigstore keyless bundles (embedded offline Rekor transparency proof + signed-time Fulcio leaf certificate against `pb`'s compiled-in Sigstore Public Good `trusted_root.json` or local `PBTRUSTEDROOT` override), OpenSSH signatures (`-----BEGIN SSH SIGNATURE-----`), or OpenPGP signatures.
2. **Merkle Tree-Skeleton Binding**: Recomputes the module archive's Git tree OID (`<module_dir>/pb.yaml` blob + `<root>` subtree) and walks the signed commit's `treePath` from `<repo_root>` down to `<module_dir>/<root>`, proving mathematically that the extracted `.proto` files and `pb.yaml` are byte-for-byte identical to the signed Git tree, even for subdirectory modules inside monorepos.

### OCI Plugin Images

For every `oci` plugin reference (`<registry>/<repo>:<tag>`), `pb` resolves the multi-platform manifest-list `sha256` digest, discovers attached OCI 1.1 Sigstore bundle referrers (with cosign tag fallback) and cosign simple-signing carriers, caches verified carrier bytes locally under `PBCACHE`, and verifies them offline against `pb.lock` and the active `trust.plugins` policy.

### Existential Multi-Signature Semantics

When a Git tag/commit or OCI image carries multiple signatures (for example a developer SSH signature alongside a CI Sigstore signature, or rotated keys), verification succeeds as soon as **at least one** cryptographically valid signature over the exact artifact satisfies the matching `trust` rule.

---

## 2. Signing & Publishing Artifacts (For Module & Plugin Authors)

### Signing Git Module & Ruleset Releases

Downstream consumers can enforce `require-provenance` on your Git modules when tags or commits are signed with **SSH**, **OpenPGP**, or **Sigstore keyless OIDC (`gitsign`)**:

- **Developer SSH signing** (`git 2.34+`):
  ```sh
  git config gpg.format ssh
  git config user.signingkey ~/.ssh/id_ed25519.pub
  git tag -s v1.3.0 -m "Release v1.3.0"
  git push origin v1.3.0
  ```
- **GitHub Actions keyless OIDC signing (`gitsign`, offline Rekor mode required!)**:
  By default, `sigstore/gitsign` runs in **online** Rekor mode, which logs the signature remotely without embedding the Rekor inclusion proof inside the Git CMS signature. Because `pb` verifies strictly offline (requiring an embedded Rekor transparency proof with zero Rekor network calls), you **must** enable offline Rekor mode so `gitsign` embeds the `TransparencyLogEntry` unsigned CMS attribute (OID `1.3.6.1.4.1.57264.3.1`) directly inside the Git tag signature:
  ```sh
  GITSIGN_REKOR_MODE=offline git -c gitsign.rekorMode=offline tag -s v1.3.0 -m "Release v1.3.0"
  git push origin v1.3.0
  ```
  In GitHub Actions, [`greatliontech/semrel-action@v0`](https://github.com/greatliontech/semrel-action) (`v0.1.1+`) configures offline Rekor mode automatically when `sign-tag: gitsign` is paired with `id-token: write` (`sign-tag` defaults to `none`):
  ```yaml title=".github/workflows/release.yml"
  name: Release
  on:
    push:
      branches: [main]
  permissions:
    contents: write
    id-token: write
  jobs:
    release:
      runs-on: ubuntu-latest
      steps:
        - uses: actions/checkout@v7
          with:
            fetch-depth: 0
            fetch-tags: true
        - uses: greatliontech/semrel-action@v0
          with:
            release: true
            sign-tag: gitsign
            release-token: ${{ secrets.GITHUB_TOKEN }}
  ```

### Signing OCI Plugin Images (`pb plugin` + `cosign`)

`pb plugin push` prints the full digest-qualified reference (`<registry>/<repo>:<tag>@sha256:<hex>`) to `stdout`. Pass that reference directly to `cosign sign` (do **not** prepend `@` a second time):

```sh
REF=$(pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from dist/oci)

# Keyless Sigstore OIDC (in CI with id-token: write)
cosign sign --yes "${REF}"

# Or static PKIX keypair (verified via trust.plugins[].keys)
cosign sign --key cosign.key "${REF}"
```

---

## 3. Enforcing `trust` Policy in `pb.yaml` (or `pb.work`)

In a `pb.work` workspace, `pb.work`'s `trust` block governs the entire workspace, overriding member `pb.yaml` `trust` blocks (if `pb.work` omits `trust`, conflicting member `trust` blocks fail closed). Any `trust:` block present in an external dependency's `pb.yaml` is always ignored (only `{module, root, deps}` are projected from dependencies).

```yaml title="pb.yaml"
module: github.com/acme/payments
rulesets:
  buf: github.com/greatliontech/buf-rules@v0.3.0
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - pb:STYLE
breaking:
  against: main
  enable:
    - buf:FILE
trust:
  posture: require-provenance
  modules:
    # Narrower explicit OIDC workflow identity for sensitive schemas
    - prefix: github.com/acme/ledger
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/ledger/.github/workflows/release.yml@refs/tags/**
    # Pinned SSH release signing keys for an internal Git server
    - prefix: git.corp.internal/platform/
      posture: require-provenance
      keys:
        - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILM+H8J1q5h3vX4u9J7kL2mN8pQ1rS4tU6vW8xY0zA1B
    # Explicit opt-out for unsigned upstream repositories
    - prefix: github.com/googleapis/googleapis
      posture: allow-unsigned
  plugins:
    # Third-party OCI plugin verified via explicit keyless Sigstore OIDC
    - prefix: ghcr.io/acme/protoc-gen-custom
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/protoc-gen-custom/.github/workflows/release.yml@refs/tags/**
    # Internal OCI plugin signed with a static PKIX public key (`cosign sign --key`; YAML `|-` block input is canonicalized by `pb fmt`)
    - prefix: ghcr.io/acme/protoc-gen-acme
      posture: require-provenance
      keys:
        - "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEAAAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=\n-----END PUBLIC KEY-----"
```

### Policy Evaluation Rules

| Rule | Behavior |
| :--- | :--- |
| **Precedence & defaults** | `trust.modules` (governing all direct and transitive `deps` modules and external `rulesets`) and `trust.plugins` select the longest matching `prefix`, falling back to `trust.posture` (`allow-unsigned` default, while individual `modules[]`/`plugins[]` entries omitting `posture:` default to `require-provenance`). Embedded `google/protobuf/*` Well-Known Types are compiled into `pb` and never need trust rules. |
| **Default Git OIDC identity** | For `github.com/<owner>/<repo>` and `gitlab.com/<ns>/<proj>` modules (direct or transitive, including `pb-rules` and `buf-rules`), `pb` derives canonical GitHub Actions (`https://github.com/<owner>/<repo>/.github/workflows/*@refs/**`) or GitLab CI (`https://gitlab.com/<ns>/<proj>//.gitlab-ci.yml@refs/**`) OIDC identities automatically, even with no `trust.modules` entry and even under default `allow-unsigned` (locking verified provenance into `pb.lock` automatically when a GitHub/GitLab tag is signed). Non-GitHub/GitLab hosts require explicit `{issuer, san}` or `keys` under `require-provenance`. |
| **Default `pb-plugins` & third-party OCI plugin identity** | For official `ghcr.io/greatliontech/pb-plugins/*` images, `pb` derives the canonical Sigstore OIDC identity (`issuer: https://token.actions.githubusercontent.com`, `san: https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main`) automatically, verifying and locking `image-signature` provenance into `pb.lock` even under default `allow-unsigned` with zero `trust.plugins` boilerplate, and working seamlessly under `trust.posture: require-provenance`. Third-party OCI images have no implicit source repository, so third-party `trust.plugins` rules with `require-provenance` **must** specify `{issuer, san}` or PEM SPKI `keys` (`-----BEGIN PUBLIC KEY-----`). |
| **Sandbox tier (`min_tier`)** | Defaults to `OS` (Linux Landlock+seccomp, macOS Seatbelt, Windows AppContainer, or Linux `Strong` userns when available). Setting `min_tier: Strong` requires Linux unprivileged user namespaces or explicit `--runner docker\|podman`. It fails closed without auto-fallback on macOS, Windows, and userns-restricted Linux, so keep `OS` in portable cross-platform `pb.yaml` files. |
| **Key kinds** | `trust.modules[].keys` accepts OpenSSH public-key lines and armored `PGP PUBLIC KEY BLOCK`s, and `trust.plugins[].keys` accepts PEM `PUBLIC KEY` SPKI blocks. Cross-kind or fingerprint-only entries are rejected at config parse time. |

---

## 4. Custom & Rotated Sigstore Roots (`PBTRUSTEDROOT`)

`pb` embeds the Sigstore Public Good `trusted_root.json` in the binary itself and refreshes it with `pb` releases. Organizations running private Sigstore deployments (Fulcio + Rekor + TSA), or teams needing to adopt a public Sigstore root rotation before upgrading `pb`, can point `pb` to a local TUF `trusted_root.json` via `PBTRUSTEDROOT` or `trusted_root` in `pb/config.yaml`:

```sh
PBTRUSTEDROOT=/etc/pb/corp-trusted-root.json pb dep verify
```

```yaml title="pb/config.yaml"
trusted_root: /etc/pb/corp-trusted-root.json
```

If `PBTRUSTEDROOT` / `trusted_root` is configured and unreadable or malformed, `pb` fails closed rather than silently falling back to the public Sigstore root.

---

## 5. Lockfile No-Downgrade Protection & `pb dep verify`

`pb.lock` records verified provenance facts (`git-signed-tag`, `git-signed-commit`, `git-pinned-key`, `image-signature`, `image-pinned-key`, or `none`) alongside every digest and enforces no-downgrade holds on every reconciliation and read:

| Existing `pb.lock` Pin | Incoming Artifact / Provenance | `pb dep tidy` / `download` / `get` / bulk `update` | Named `pb dep update <target>` |
| :--- | :--- | :--- | :--- |
| `provenance: none` | Verified provenance on **identical** digest | Allowed (upgrades pin in place) | Allowed |
| Verified provenance (same version/tag) | `provenance: none` (unsigned) | **Blocked** (downgrade refused) | Allowed if permitted by `trust` |
| Verified provenance (same module path or OCI repo) | Newer/other version or tag with `provenance: none` | **Blocked** (cross-version ratchet: requires explicit `allow-unsigned` prefix rule or named update) | Allowed if permitted by `trust` |
| Verified identity/key `A` (same version/tag) | Different OIDC `{issuer, san}` or key `B` | **Blocked** (identity change refused) | Allowed (explicit rotation) |
| Pinned Git object / OCI digest `X` (same version/tag) | Different signed Git object or re-tagged OCI digest `Y` | **Blocked** (silent re-tag refused) | Allowed (explicit rotation) |

Re-verify every cached module, ruleset, and OCI plugin offline at any time (requires a populated `PBCACHE`, so run `pb dep download --locked` first on a fresh CI runner):

```sh
pb dep verify
```

---

## 6. Threat Model & Trust Boundaries

`pb` isolates untrusted external inputs across four explicit trust boundaries:

| Trust Boundary | Enforcement & Isolation |
| :--- | :--- |
| **External modules & rulesets** | Only `{module, root, deps}` are projected from dependency `pb.yaml` files (`replace`, `rulesets`, `lint`, `breaking`, `generate`, and `trust` are discarded). Archives are bounded (`<= 500 MiB`) and validated against path traversal, Windows-illegal names, and Unicode case-folding collisions. Symlinks (`120000`), gitlinks (`160000`), and executable bits are hashed strictly for Git tree-hash fidelity and never materialized on disk. |
| **Untrusted CEL rules (`celEnv: 1`)** | Zero filesystem, network, clock, or environment-variable access. Uses an isolated descriptor registry, forbids recursion across user `functions`, and enforces a deterministic dynamic cost ceiling (`1,000,000 + 10,000 * N_declarations`). |
| **Codegen plugins (`sandbox`)** | OCI plugins execute inside an isolated image rootfs (hiding `$HOME` and host source trees) with network denied, ambient environment and host credentials scrubbed, hardcoded resource bounds (`2m` wall-clock, `2 GiB` memory, `120s` CPU, `256` processes/threads), configurable `trust.min_tier` (`OS` or `Strong`), and outputs confined to `out` via `os.Root` atomic commits. Opt-in `local` plugins run with network denied, scrubbed env, an empty temp working directory, and the same resource bounds, but without a container rootfs (on Linux across both `OS` and `Strong` tiers and on macOS they have no host filesystem isolation and can read/write user-accessible files, while on Windows AppContainer limits access to the executable directory, temp working directory, and system files). |
| **Credentials & transport** | Repository files (`pb.yaml`, `pb.work`, `pb.lock`) never embed tokens or transport URLs. `.netrc` matches exact hosts only (`default` ignored), Git credential helpers are read strictly from protected user/system configs (never repo `.git/config`) over `https://` only, and SSH host keys always fail closed against `known_hosts`. `pb` collects zero telemetry and performs zero update checks. |

**Out of scope / residual risks**: Under default `trust.posture: allow-unsigned`, a first-time pin trusts the initial origin fetch (TOFU) until verified provenance is required. A compromised upstream signing key or CI workflow matching your configured `{issuer, san}` can still sign malicious schemas or plugin code (mitigated for plugins by the OS sandbox and for schemas by `pb.lock` diff review).

To report a security vulnerability privately, see [`SECURITY.md`](../../SECURITY.md).
