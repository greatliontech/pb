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
  If you release with [`greatliontech/semrel-action@v0`](https://github.com/greatliontech/semrel-action) (`v0.1.1+`), set `sign-tag: gitsign` alongside `id-token: write` (`sign-tag` defaults to `none`), and offline Rekor mode is configured automatically.

### Signing OCI Plugin Images (`pb plugin` + `cosign`)

`pb plugin push` prints the full digest-qualified reference (`<registry>/<repo>:<tag>@sha256:<hex>`) to `stdout` — pass that reference directly to `cosign sign` (do **not** prepend `@` a second time):

```sh
REF=$(pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 --from dist/oci)
cosign sign --yes "${REF}"
```

Use `id-token: write` in CI for keyless Sigstore OIDC, or pass `--key` for PKIX public-key verification (`trust.plugins[].keys`).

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
```

### Policy Evaluation Rules

- **Longest-Prefix Match**: `trust.modules` (governing both `deps` modules and external `rulesets`) and `trust.plugins` select the rule with the longest matching `prefix`, falling back to `trust.posture` (`allow-unsigned` by default).
- **Default Module OIDC Derivation**: When a `trust.modules` rule enforces `require-provenance` without explicit `{issuer, san}` or `keys`, `pb` automatically requires canonical GitHub Actions (`https://github.com/<owner>/<repo>/.github/workflows/*@refs/**`) or GitLab CI (`https://gitlab.com/<ns>/<proj>//.gitlab-ci.yml@refs/**`) OIDC workflow provenance matching the module's origin repository.
- **Explicit Plugin Identity Required**: OCI image names do not imply a single source repository, so every `trust.plugins` rule with `require-provenance` **must** specify either `{issuer, san}` or PEM SPKI `keys` (`-----BEGIN PUBLIC KEY-----`). Under the default `allow-unsigned` posture (without an explicit `trust.plugins` rule naming `{issuer, san}` or `keys`), OCI plugins record `provenance: none` in `pb.lock` even when signed in the registry.

---

## 4. Private Sigstore Instances (`PBTRUSTEDROOT`)

Organizations running private Sigstore deployments (Fulcio + Rekor + TSA) can point `pb` to their TUF `trusted_root.json` via `PBTRUSTEDROOT` or `trusted_root` in `pb/config.yaml`:

```yaml title="pb/config.yaml"
trusted_root: /etc/pb/corp-trusted-root.json
```

If `PBTRUSTEDROOT` / `trusted_root` is configured and unreadable or malformed, `pb` fails closed rather than silently falling back to the public Sigstore root.

---

## 5. Lockfile No-Downgrade Protection & `pb dep verify`

`pb.lock` records verified provenance facts (`git-signed-tag`, `git-signed-commit`, `git-pinned-key`, `image-signature`, `image-pinned-key`, or `none`) alongside every digest. Unlocked reconciliation (`pb dep tidy` / `pb dep download`) upgrades a previously unsigned (`none`) pin in place when valid provenance becomes available for the identical digest, while `pb` refuses any silent transition from verified provenance to `none`, to a different OIDC identity or key fingerprint, or to a re-tagged OCI digest unless explicitly authorized with `pb dep update <target>`.

Re-verify every cached module, ruleset, and OCI plugin offline at any time:

```sh
pb dep verify
```

---

## 6. Threat Model & Trust Boundaries

`pb` isolates untrusted external inputs across four explicit trust boundaries:

1. **External Module & Ruleset Archives (`{module, root, deps}` projection)**: Dependency `pb.yaml` files cannot inject `replace`, `lint`, `breaking`, `generate`, or `trust` directives. Module ZIP entries are bounded (`<= 500 MiB`), validated against path traversal, Windows-illegal characters, and Unicode case-folding collisions; symlinks (`120000`), gitlinks (`160000`), and executable bits are hashed solely for Git tree-hash fidelity and are never followed or materialized onto disk.
2. **Untrusted CEL Rules (`celEnv: 1`)**: Rule evaluation has zero filesystem, network, clock, or environment-variable access, runs in an isolated descriptor registry, forbids recursion across user `functions`, and enforces a deterministic dynamic cost ceiling (`1,000,000 + 10,000 * N_declarations`).
3. **Code-Generation Plugins (`sandbox` / hardened containers)**: OCI and `local` plugins execute with network access denied, ambient environment variables and host credentials scrubbed, `$HOME` and source trees hidden, bounded CPU/memory/wall-clock/PID limits, and outputs confined to `out` via `os.Root` atomic commits.
4. **Credentials & Transport**: Repository files (`pb.yaml`, `pb.work`, `pb.lock`) never embed tokens or transport URLs. `.netrc` lookups match exact hosts (`default` ignored); Git credential helpers are read strictly from protected user/system Git configs (never repository-local `.git/config`) and never invoked over cleartext HTTP; SSH host keys always fail closed against `known_hosts`.

**Out of scope / residual risks**: Under default `trust.posture: allow-unsigned`, a first-time pin trusts the initial origin fetch (TOFU) until verified provenance is required; a compromised upstream signing key or CI workflow matching your configured `{issuer, san}` can still sign malicious schemas or plugin code (mitigated for plugins by the OS sandbox and for schemas by `pb.lock` diff review).

To report a security vulnerability privately, see [`SECURITY.md`](../../SECURITY.md).
