# Security Policy

## Reporting a Vulnerability

**Please do not report security vulnerabilities through public GitHub issues, discussions, or pull requests.**

Report vulnerabilities privately through GitHub's [Private Vulnerability Reporting](https://github.com/greatliontech/pb/security/advisories/new) for this repository — especially issues involving:

- **Supply-chain provenance or lockfile bypasses**: Offline Sigstore/SSH/OpenPGP/PKIX verification bypasses, Git Merkle tree-skeleton mismatches, OCI carrier/digest confusion, or silent `pb.lock` provenance downgrades (`docs/specs/provenance.md`).
- **Archive & workspace path escapes**: Path traversal, symlink/gitlink materialization, Windows reserved-name or Unicode case-folding collisions, or external dependency `pb.yaml` escaping `{module, root, deps}` projection (`docs/specs/modules.md`, `docs/specs/config.md`).
- **Plugin sandbox or output-confinement escapes**: Network access, host environment/credential leaks, `os.Root` escape, `generate.clean: true` destroying protected source/config/rule/test files, or `pb lsp` mutating project files/lockfiles during passive evaluation (`docs/specs/generation.md`, `docs/specs/lsp.md`).
- **Credential & transport leaks**: Credentials sent over cleartext HTTP, `.netrc` `default` stanza leakage, repository-local `.git/config` credential-helper execution, or SSH `known_hosts` bypass (`docs/specs/modules.md`).
- **CEL or parser DoS / resource exhaustion**: Panics, unbounded memory/CPU usage, or cost-limit bypasses on untrusted `.proto`, YAML, or `*.rules.yaml` inputs (`docs/specs/checking.md`, `docs/specs/schema.md`).

Please include:

- Affected `pb` version (`pb version`) or commit SHA, OS/arch (`GOOS`/`GOARCH`), and runner mode (`auto`, `native`, `docker`, `podman`).
- Minimal reproduction steps, `pb.yaml`/`pb.lock`, `.proto`/YAML input, or test case.
- Observed behavior versus the relevant contract in [`docs/specs/`](docs/specs) and estimated impact.

We aim to acknowledge reports promptly, coordinate a fix and regression test, and arrange disclosure timing in the private GitHub Security Advisory thread before public release.

## Security Boundaries

- **External dependency projection**: External dependency `pb.yaml` files project only `{module, root, deps}`; `replace`, `lint`, `breaking`, `generate`, and `trust` sections in dependencies are ignored.
- **Default `allow-unsigned` posture (TOFU)**: Unless `trust.posture: require-provenance` or matching `trust.modules` / `trust.plugins` rules are configured, first-time pins trust the initial origin fetch (subsequent fetches remain digest-pinned and protected against provenance downgrades in `pb.lock`). OCI plugins require explicit `{issuer, san}` or PEM `keys` in `trust.plugins` because OCI image names imply no source repository identity.
- **Hermetic CEL (`celEnv: 1`)**: Rule and override evaluation has zero filesystem, network, clock, or environment access and enforces a deterministic dynamic cost ceiling.
- **Sandboxed code generation**: OCI and `local` (`trust.allow_local: true`) plugins run with network denied, ambient environment scrubbed, `$HOME` and project trees hidden, and outputs staged and committed atomically inside `os.Root`. See [Supply-Chain Provenance & Trust Policy](docs/guides/provenance-and-trust.md) for the full threat model.

## Verifying Release Artifacts

Starting at `v0.15.0`, `pb` GitHub Releases attach `checksums.txt` and a keyless Sigstore `cosign` bundle (`checksums.txt.sigstore.json`) signed by `.github/workflows/create-release.yaml@refs/heads/main` (`https://token.actions.githubusercontent.com`). Verify `checksums.txt` with `cosign verify-blob` and check your downloaded binary digest before running it.

## Supported Versions

During pre-`v1.0` (`v0.x`) development, security fixes land on `main` and ship in the next `v0.x` release.
