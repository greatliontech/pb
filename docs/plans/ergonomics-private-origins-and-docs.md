# Ergonomics Hardening, Private Origins & Comprehensive Documentation Roadmap

Derived from `docs/specs/*.md`.

- [x] **Chunk 1 — Sibling Primitives in `ocifs` (`v0.14.0`) & Cross-Repo `git-go` Handoff**
  - [x] In `ocifs`, add `WithGetenv(func(string) string)` and `NewKeychain(opts ...Option) authn.Keychain` so `DOCKER_AUTH_CONFIG`, `DOCKER_CONFIG`, `REGISTRY_AUTH_FILE`, `XDG_RUNTIME_DIR`, `XDG_CONFIG_HOME`, `HOME`/`USERPROFILE`, and helper `PATH` honor injected environment lookups, update `docs/specs/api.md`, pass `task check` + `gomutant ephemeral` + independent review, push `main`, and release `v0.14.0`.
  - [x] Coordinate cross-repo `git-go` handoff (keep `pb` on `git-go@v0.2.0`, implement the host Windows named-pipe dialer and merged SSH agent/keyfile `AuthProvider` over `git-go/transport/ssh` in `pb/internal/fetch`, and track the one-pass swap to `git-go@v0.3.0` in `docs/issues/git-go-v0.3.0-ssh-swap.md`).

- [x] **Chunk 2 — `pb` Ergonomics, Private Git/OCI Support, CLI `--help`, LSP YAML Validation & JSON Schemas**
  - [x] Update `docs/specs/{config,formatting,modules,generation,cli,migrate,lsp}.md` for `overrides[].files` (`[]string`), `pb migrate --dir`, `PBSSH` `<glob>[=[<user>@]<host>[:<port>]]` endpoint overrides and `?pb-get=1` skip, HTTPS Git credential-helper + `.git-credentials` fallback, Windows/Unix SSH agent + `~/.ssh/id_*` fallback, `ocifs` `Getenv` keychain, `pb fmt` + `pb lsp` `*.test.yaml` & `pb/config.yaml` validation, and `schemas/*.schema.json`.
  - [x] Upgrade `pb/go.mod` to `ocifs@v0.14.0`; implement `OverrideSpec.Files []string` across `internal/{config,gen,migrate,pbtest}`, `pb migrate --dir`, full private-origin Git/OCI auth & SSH endpoint overrides in `internal/{fetch,gen,migrate}`, rich Cobra `Long` + `Example` help across `cmd/pb/*.go`, `pb fmt` + `pb lsp` validation/completion/formatting for `*.test.yaml` + `pb/config.yaml`, and verified Draft 2020-12 JSON Schemas in `schemas/*.schema.json`.
  - [x] Pass `stipulator pin`, `task cross`, `task test`, `task test:runner`, `task check`, `gomutant ephemeral` probes, and independent review; commit and push `pb`.

- [x] **Chunk 3 — Exhaustive User Reference & Automated Surface-Sync Tests (`docs/README.md`, `docs/reference/*`, `cmd/pb/docs_sync_test.go`)**
  - [x] Write `docs/README.md`, `docs/reference/cli.md`, `docs/reference/configuration.md`, and `docs/reference/cel-env-1.md`.
  - [x] Add `cmd/pb/docs_sync_test.go` verifying 1:1 parity between the live Cobra command/flag tree, schema keys, and `celEnv: 1` vocabulary against `docs/reference/*.md`, plus `pb fmt --check` / parser cleanliness on every fenced YAML and `.proto` snippet.
  - [x] Pass verification gates and independent review; commit and push `pb`.

- [ ] **Chunk 4 — Task-Oriented Guides, Rewritten `README.md`, Executable Doc Examples & Close-Out (`docs/guides/*`, `README.md`, `cmd/pb/doc_examples_test.go`)**
  - [ ] Write `docs/guides/{getting-started,migrating-from-buf,modules-and-workspaces,private-origins-and-registries,provenance-and-trust,lint-breaking-and-rules,code-generation-and-plugins,editors-and-ci}.md` and rewrite `README.md`.
  - [ ] Add `cmd/pb/doc_examples_test.go` executing documented end-to-end workflows and verifying `pb fmt --check` cleanliness across all fenced snippets in `README.md` and `docs/guides/*.md`.
  - [ ] Retire `docs/plans/ergonomics-private-origins-and-docs.md` at completion, pass full gates + independent review, commit and push `pb`, and run `task install`.
