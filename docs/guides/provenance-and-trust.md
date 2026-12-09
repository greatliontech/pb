# Supply-Chain Provenance & Trust Policy

`pb` verifies cryptographic supply-chain provenance **100% offline** (zero Rekor, Fulcio, or keyserver network calls at verification time) across `.proto` modules, external CEL rulesets, and OCI code-generation plugins — binding every signature end-to-end to the exact Git Merkle tree or OCI manifest-list digest recorded in `pb.lock`.

---

## 1. How `pb` Verifies Artifacts Offline

### Git Modules and External Rulesets

`pb` verifies signed Git tags (`git-signed-tag`) and signed Git commits (`git-signed-commit`, covering lightweight tags and pseudo-versions) across both `sha1` and `sha256` Git object formats:

1. **Cryptographic Signature**: Evaluates Sigstore keyless bundles (embedded offline Rekor transparency proof + signed-time Fulcio leaf certificate against `pb`'s embedded Sigstore Public Good `trusted_root.json` or custom `PBTRUSTEDROOT`), OpenSSH signatures (`-----BEGIN SSH SIGNATURE-----`), or OpenPGP signatures.
2. **Merkle Tree-Skeleton Binding**: Recomputes the module archive's Git tree OID (`<module_dir>/pb.yaml` blob + `<root>` subtree) and walks the signed commit's `treePath` from `<repo_root>` down to `<module_dir>/<root>` — proving mathematically that the extracted `.proto` files and `pb.yaml` are byte-for-byte identical to the signed Git tree, even for subdirectory modules inside monorepos.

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
- **GitHub Actions keyless OIDC signing (`gitsign` — offline Rekor mode required!)**:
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

`pb plugin push` prints the full digest-qualified reference (`<registry>/<repo>:<tag>@sha256:<hex>`) to `stdout` — pass that reference directly to `cosign sign` (do **not** prepend `@` a second time):

```sh
REF=$(pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from dist/oci)

# Keyless Sigstore OIDC (in CI with id-token: write)
cosign sign --yes "${REF}"

# Or static PKIX keypair (verified via trust.plugins[].keys)
cosign sign --key cosign.key "${REF}"
```

---

## 3. Enforcing `trust` Policy in `pb.yaml` (or `pb.work`)

In a `pb.work` workspace, `pb.work`'s `trust` block governs the entire workspace (overriding member `pb.yaml` `trust` blocks; if `pb.work` omits `trust`, conflicting member `trust` blocks fail closed). Any `trust:` block present in an external dependency's `pb.yaml` is always ignored (only `{module, root, deps}` are projected from dependencies).

```yaml title="pb.yaml"
module: github.com/acme/payments
lint:
  rulesets:
    - path: github.com/greatliontech/pb-rules
      version: v0.1.1
      alias: pb
  enable:
    - pb:STYLE
breaking:
  against: main
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
    - buf:FILE
trust:
  posture: require-provenance
  min_tier: Strong
  modules:
    # First-party signed pb-rules & buf-rules tags (default GitHub Actions OIDC identity derived automatically)
    - prefix: github.com/greatliontech/pb-rules
      posture: require-provenance
    - prefix: github.com/greatliontech/buf-rules
      posture: require-provenance
    # GitHub Actions keyless OIDC (default GitHub workflow identity derived automatically when issuer/san omitted)
    - prefix: github.com/acme/
      posture: require-provenance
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
    # First-party pb-plugins catalog (explicit issuer + san required for image-signature verification)
    - prefix: ghcr.io/greatliontech/pb-plugins/
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main
    # Internal OCI plugin signed with a static PKIX public key (`cosign sign --key`; YAML `|-` block input is canonicalized by `pb fmt`)
    - prefix: ghcr.io/acme/protoc-gen-acme
      posture: require-provenance
      keys:
        - "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEAAAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=\n-----END PUBLIC KEY-----"
```

### Policy Evaluation Rules

| Rule | Behavior |
| :--- | :--- |
| **Precedence** | `trust.modules` (governing both `deps` modules and external `rulesets`) and `trust.plugins` select the longest matching `prefix`, falling back to `trust.posture` (`allow-unsigned` default). |
| **Default Git OIDC identity** | A `trust.modules` rule with `require-provenance` and no explicit `{issuer, san}` or `keys` automatically requires canonical GitHub Actions (`https://github.com/<owner>/<repo>/.github/workflows/*@refs/**`) or GitLab CI (`https://gitlab.com/<ns>/<proj>//.gitlab-ci.yml@refs/**`) workflow provenance matching the origin repository. |
| **Explicit OCI plugin identity** | OCI image names have no implicit source repository, so every `trust.plugins` rule with `require-provenance` **must** specify `{issuer, san}` or PEM SPKI `keys` (`-----BEGIN PUBLIC KEY-----`). Under default `allow-unsigned` without a matching rule, OCI plugins record `provenance: none` even when signed in the registry. |
| **Key kinds** | `trust.modules[].keys` accepts OpenSSH public-key lines and armored `PGP PUBLIC KEY BLOCK`s; `trust.plugins[].keys` accepts PEM `PUBLIC KEY` SPKI blocks. Cross-kind or fingerprint-only entries are rejected at config parse time. |

---

## 4. Private Sigstore Instances (`PBTRUSTEDROOT`)

Organizations running private Sigstore deployments (Fulcio + Rekor + TSA) can point `pb` to their TUF `trusted_root.json` via `PBTRUSTEDROOT` or `trusted_root` in `pb/config.yaml`:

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

| Existing `pb.lock` Pin | Incoming Artifact / Provenance | `pb dep tidy` / `download` | `pb dep update <target>` |
| :--- | :--- | :--- | :--- |
| `provenance: none` | Verified provenance on **identical** digest | Allowed (upgrades pin in place) | Allowed |
| Verified provenance | `provenance: none` (unsigned) | **Blocked** (downgrade refused) | Allowed if permitted by `trust` |
| Verified identity/key `A` | Different OIDC `{issuer, san}` or key `B` | **Blocked** (identity change refused) | Allowed (explicit rotation) |
| Pinned Git object / OCI digest `X` | Different signed Git object or re-tagged OCI digest `Y` | **Blocked** (silent re-tag refused) | Allowed (explicit rotation) |

Re-verify every cached module, ruleset, and OCI plugin offline at any time:

```sh
pb dep verify
```

---

## 6. Threat Model & Trust Boundaries

`pb` isolates untrusted external inputs across four explicit trust boundaries:

| Trust Boundary | Enforcement & Isolation |
| :--- | :--- |
| **External modules & rulesets** | Only `{module, root, deps}` are projected from dependency `pb.yaml` files (`replace`, `lint`, `breaking`, `generate`, and `trust` are discarded). Archives are bounded (`<= 500 MiB`) and validated against path traversal, Windows-illegal names, and Unicode case-folding collisions; symlinks (`120000`), gitlinks (`160000`), and executable bits are hashed strictly for Git tree-hash fidelity and never materialized on disk. |
| **Untrusted CEL rules (`celEnv: 1`)** | Zero filesystem, network, clock, or environment-variable access; isolated descriptor registry; recursion forbidden across user `functions`; deterministic dynamic cost ceiling (`1,000,000 + 10,000 * N_declarations`). |
| **Codegen plugins (`sandbox`)** | OCI and `local` plugins execute with network denied, ambient environment and host credentials scrubbed, `$HOME` and source trees hidden, bounded CPU/memory/wall-clock/PID limits, configurable `trust.min_tier` (`OS` or `Strong`), and outputs confined to `out` via `os.Root` atomic commits. |
| **Credentials & transport** | Repository files (`pb.yaml`, `pb.work`, `pb.lock`) never embed tokens or transport URLs. `.netrc` matches exact hosts only (`default` ignored); Git credential helpers are read strictly from protected user/system configs (never repo `.git/config`) over `https://` only; SSH host keys always fail closed against `known_hosts`. |

**Out of scope / residual risks**: Under default `trust.posture: allow-unsigned`, a first-time pin trusts the initial origin fetch (TOFU) until verified provenance is required; a compromised upstream signing key or CI workflow matching your configured `{issuer, san}` can still sign malicious schemas or plugin code (mitigated for plugins by the OS sandbox and for schemas by `pb.lock` diff review).

To report a security vulnerability privately, see [`SECURITY.md`](../../SECURITY.md).
