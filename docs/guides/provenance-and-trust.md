# Supply-Chain Provenance & Trust Policy

`pb` verifies cryptographic supply-chain provenance **100% offline** (zero Rekor, Fulcio, or keyserver network requests at verification time) across `.proto` modules, external CEL rulesets, and OCI code-generation plugins — binding every signature end-to-end to the exact Git Merkle tree or OCI manifest-list digest recorded in `pb.lock`.

---

## How `pb` Verifies Artifacts

### Git Modules and External Rulesets

`pb` verifies signed Git tags (`git-signed-tag`) and signed Git commits (`git-signed-commit`, covering lightweight tags and pseudo-versions) across both `sha1` and `sha256` Git object formats:

1. **Cryptographic Signature**: Evaluates Sigstore keyless bundles (embedded offline Rekor transparency proof + signed-time Fulcio leaf certificate against `pb`'s embedded Sigstore Public Good `trusted_root.json` or custom `PBTRUSTEDROOT`), OpenSSH signatures (`-----BEGIN SSH SIGNATURE-----`), or OpenPGP signatures.
2. **Merkle Tree-Skeleton Binding**: Recomputes the module archive's Git tree OID (`<module_dir>/pb.yaml` blob + `<root>` subtree) and walks the signed commit's `treePath` from `<repo_root>` down to `<module_dir>/<root>` — proving mathematically that the extracted `.proto` files and `pb.yaml` are byte-for-byte identical to the signed Git tree even for subdirectory modules inside monorepos.

### OCI Plugin Images

For every `oci` plugin reference (`<registry>/<repo>:<tag>`), `pb` resolves the multi-platform manifest-list `sha256` digest, discovers attached OCI 1.1 Sigstore bundle referrers (with cosign tag fallback) and cosign simple-signing carriers via `ocifs.DiscoverCarriers`, caches verified carrier bytes locally under `PBCACHE`, and verifies them offline against `pb.lock` and the active `trust.plugins` rules.

### Existential Multi-Signature Semantics

When a Git tag/commit or OCI image carries multiple signatures (for example a developer SSH signature alongside a CI Sigstore signature, or rotated keys), verification succeeds as soon as **at least one** cryptographically valid signature over the exact artifact satisfies the matching `trust` rule.

---

## Configuring `trust` in `pb.yaml` (or `pb.work`)

In a `pb.work` workspace, `pb.work`'s `trust` block governs the entire workspace (overriding member `pb.yaml` `trust` blocks; if `pb.work` omits `trust`, conflicting member `trust` blocks fail closed).

```yaml title="pb.yaml"
module: github.com/acme/payments
trust:
  posture: require-provenance
  min_tier: Strong
  modules:
    # GitHub Actions keyless OIDC (default GitHub workflow identity derived automatically when issuer/san omitted)
    - prefix: github.com/greatliontech/
      posture: require-provenance
    # Explicit OIDC workflow identity for an internal org
    - prefix: github.com/acme/
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/**/.github/workflows/release.yml@refs/tags/**
    # Pinned SSH release signing keys
    - prefix: git.corp.internal/platform/
      posture: require-provenance
      keys:
        - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILM+H8J1q5h3vX4u9J7kL2mN8pQ1rS4tU6vW8xY0zA1B
    # Explicit opt-out for an unsigned upstream repository
    - prefix: github.com/googleapis/googleapis
      posture: allow-unsigned
  plugins:
    - prefix: ghcr.io/greatliontech/pb-plugins/
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/greatliontech/pb-plugins/.github/workflows/*@refs/tags/**
```

### Rule Evaluation Rules

- **Longest-Prefix Match**: `trust.modules` (which covers both `deps` modules and external `rulesets`) and `trust.plugins` match the rule with the longest `prefix`, falling back to `trust.posture` (`allow-unsigned` by default).
- **Default Module OIDC Derivation**: When a `trust.modules` rule enforces `require-provenance` without explicit `{issuer, san}` or `keys`, `pb` automatically requires canonical GitHub Actions (`https://github.com/<owner>/<repo>/.github/workflows/*@refs/**`) or GitLab CI (`https://gitlab.com/<ns>/<proj>//.gitlab-ci.yml@refs/**`) OIDC workflow provenance matching the module's origin repository.
- **Explicit Plugin Identity Required**: OCI image names do not imply a single source repository, so every `trust.plugins` rule with `require-provenance` must specify either `{issuer, san}` or PEM SPKI `keys` (`-----BEGIN PUBLIC KEY-----`).

---

## Private Sigstore Instances (`PBTRUSTEDROOT`)

Organizations running private Sigstore deployments (Fulcio + Rekor + TSA) can point `pb` to their TUF `trusted_root.json` via `PBTRUSTEDROOT` or `trusted_root` in `pb/config.yaml`:

```yaml title="pb/config.yaml"
trusted_root: /etc/pb/corp-trusted-root.json
```

If `PBTRUSTEDROOT` / `trusted_root` is configured and unreadable or malformed, `pb` fails closed rather than silently falling back to the public Sigstore root.

---

## Lockfile No-Downgrade Protection & `pb dep verify`

`pb.lock` records verified provenance facts (`git-signed-tag`, `git-signed-commit`, `git-pinned-key`, `image-signature`, `image-pinned-key`, or `none`) alongside every digest. Unlocked reconciliation (`pb dep tidy` / `pb dep download`) upgrades a previously unsigned (`none`) pin in place when valid provenance becomes available for the identical digest, while `pb` refuses any silent transition from verified provenance to `none`, to a different OIDC identity or key fingerprint, or to a re-tagged OCI digest unless explicitly authorized with `pb dep update <target>`.

Re-verify every cached module, ruleset, and OCI plugin offline at any time:

```sh
pb dep verify
```
