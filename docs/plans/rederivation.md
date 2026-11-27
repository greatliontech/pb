# Clean-Slate Rederivation Roadmap

- [x] **Chunk 1 — Configuration & Module Core (`internal/config`, `internal/mod`)**
  - [x] Implement strict deterministic YAML parsing, validation, external dependency projection (`{module, root, deps}`), and canonical emission across `pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, and machine `config.yaml` (`docs/specs/config.md`).
  - [x] Implement module path syntax, `root: <subdir>`, workspace/`replace` composition (including module-less consumer manifests), SemVer and ancestor-anchored commit-timestamp pseudo-versions, pure MVS (upgrades, downgrades, `@none`, `tidy`, zero `// indirect`), canonical `pb-module-manifest/v1` + `h1:` ZIP archives, and Git Merkle tree-hash recomputation (`docs/specs/modules.md`).
  - [x] Bind and verify `stipulator` witnesses for `config.md` and `modules.md` core clauses and prune resolved gaps.

- [x] **Chunk 2 — Origin Acquisition, Stateless Proxy & Git Provenance (`internal/fetch`)**
  - [x] Implement origin discovery (`.git`, `?pb-get=1` `<head>`, prefix `ls-remote`), `git-go` bounded selective fetch (`netrc` HTTPS + SSH agent/`known_hosts`), stateless HTTP module proxy client (`proxy` + `noproxy`), and content-addressed module cache (`docs/specs/modules.md`).
  - [x] Embed public Sigstore `trusted_root.json` (with `trusted_root` override), implement `provenance` `v0.1.1` offline `VerifyObject` (`RequireTransparency: true`) existential multi-signature verification across signed annotated tags and signed commits (SHA-1 & SHA-256), Merkle tree-skeleton provenance binding across `root: <subdir>` and synthesized modules, longest-prefix `trust` policy + GitHub/GitLab origin OIDC derivation, and `pb.lock` no-downgrade enforcement (`docs/specs/provenance.md`).
  - [x] Bind and verify `stipulator` witnesses for `modules.md` acquisition clauses and `provenance.md` Git/policy clauses (`REQ-trust-offline-root`, `REQ-trust-git-evidence`, `REQ-trust-merkle-skeleton`, `REQ-trust-existential`, `REQ-trust-policy-eval`, `REQ-trust-no-downgrade`), and prune resolved gaps.

- [x] **Chunk 3 — Schema Compilation, Export, Payload Conversion & Formatter (`internal/schema`, `internal/format`)**
  - [x] Implement unified source graph (`-I`, standalone module, `pb.work`, `replace`, immutable snapshot overlays, embedded unshadowable `google/protobuf/*.proto` WKTs), closure-only `protocompile` compilation (Proto2, Proto3, Editions, `protoregistry` isolation), `build`, `export`, `convert` (`bin <-> json <-> textproto`), and `ls-files` (`docs/specs/schema.md`).
  - [x] Implement zero-config deterministic idempotent comment-preserving AST formatter (`pb fmt` over Proto2, Proto3, Editions, and canonical YAML files) with Buf golden corpus conformance (`docs/specs/formatting.md`).
  - [x] Bind and verify `stipulator` witnesses for `schema.md` and `formatting.md`, and prune resolved gaps.

- [x] **Chunk 4 — Parameterized CEL Checking Engine, Baselines & Rule Testing (`internal/check`)**
  - [x] Implement bounded-cost `celEnv: 1` engine (typed non-recursive `functions`, ruleset `imports`, typed rule `params` with defaults and tag-level overrides, dynamic `message`, deterministic quick-fix `fix`, isolated `protoregistry`), `lint` & `breaking` selection + `inputs`, `ignore` / `ignore_only` / `// pb:ignore` / `disallow_comment_ignores`, in-process `git-go` historical `breaking` baselines & semantic alignment, and `pb test` fixture runner (`docs/specs/checking.md`).
  - [x] Bind and verify `stipulator` witnesses for `checking.md`, and prune resolved gaps.

- [ ] **Chunk 5 — Code Generation Pipeline, Sandbox Runner & Plugin Publisher (`internal/gen`)**
  - [ ] Implement unified generation pipeline (`inputs` across modules/deps/paths/`.binpb`, declarative & derived file-option `overrides` including `preserve: true`, `CodeGeneratorRequest`/`CodeGeneratorResponse`, `insertion_point` merging, `os.Root` confinement + case-collision rejection, destination-parent atomic writes, `clean`, default & `--job` runs) (`docs/specs/generation.md`).
  - [ ] Integrate `ocifs` `v0.13.1` (`Hold`, `ExportVerified`, `DiscoverCarriers`, `BuildIndex`, `Publish`), `provenance` `v0.1.1` (`VerifyImageCarriers`), 6-platform native `sandbox` `v0.10.0` (`min-tier: OS`), subprocess `docker`/`podman` fallback, gated `local`, `--plugin-override`, and daemonless `pb plugin {build, push}` (`docs/specs/generation.md`, `docs/specs/provenance.md`).
  - [ ] Bind and verify `stipulator` witnesses for `generation.md` and `REQ-trust-oci-evidence`, and prune resolved gaps.

- [ ] **Chunk 6 — Zero-Friction `buf -> pb` Migrator (`internal/migrate`)**
  - [ ] Implement one-shot Buf v1/v1beta1/v2 migration (`buf.yaml`, `buf.work.yaml`, `buf.lock`, `buf.gen.yaml`, `buf.gen.*.yaml`) into `pb.yaml` + `pb.lock` (`root: <subdir>` for single-module subdirs, `pb.work` only for multi-module workspaces), 100% Buf rule/option mapping onto `buf-rules` + typed `params`, `// buf:lint:ignore` -> `// pb:ignore buf:<ID>`, managed-mode -> `overrides`, BSR -> Git origin mapping, `tidy`, and `--remove-buf` (`docs/specs/migrate.md`).
  - [ ] Bind and verify `stipulator` witnesses for `migrate.md`, and prune resolved gaps.

- [ ] **Chunk 7 — Multi-Context LSP 3.18 Server, Complete CLI & Release Gate (`internal/lsp`, `cmd/pb`)**
  - [ ] Implement multi-context snapshot-overlay LSP 3.18 server over `lsp` `v0.1.2` (live diagnostics, Go to Definition, Find References, Document/Workspace Symbols, Hover, Completion, Semantic Tokens, Folding, Formatting, cross-file Rename, Code Actions, `pb test` CodeLens) (`docs/specs/lsp.md`).
  - [ ] Implement complete `cmd/pb` CLI (`docs/specs/cli.md`), delete all superseded legacy packages, upgrade `go.mod` to Go 1.27.2 (`git-go`, `provenance v0.1.1`, `ocifs v0.13.1`, `sandbox v0.10.0`, `glob v0.3.0`, `lsp v0.1.2`) with zero `go-git`/`go-billy`/mount/cloud-SDK dependencies, verify `README.md` examples against `cmd/pb`, complete `stipulator check --full` (zero gaps), `gomutant`, `govulncheck`, and `pew` verification, update `.github/workflows/{ci.yaml,vulncheck.yml,create-release.yaml}` (lifting the release hold), and close `docs/issues/git-dependency-replacement.md`.
