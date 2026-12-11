# `pb`

`pb` is a self-contained Protocol Buffers toolchain in a single static binary: compiler, decentralized Git module manager, CEL rule engine, sandboxed OCI code generator, canonical formatter, and LSP language server.

Zero `protoc`, zero host `git`, zero central registry account, and zero container daemon required for native multi-platform plugins.

---

## Core Capabilities

1. **Single static binary across 6 platforms**: Pure Go (`CGO_ENABLED=0`) for `{linux, darwin, windows} × {amd64, arm64}`, embedding `proto2`, `proto3`, Protobuf Editions (`2023`–`2026`), and all 20 standard `google/protobuf/*.proto` Well-Known Types.
2. **Decentralized Git modules with pure MVS**: Import `.proto` modules directly from any public or private Git repository (HTTPS or SSH) or stateless HTTPS mirror proxy, versioned with SemVer tags (no `/v2` path suffixes) and deterministic Minimal Version Selection.
3. **100% offline supply-chain provenance**: Verify Sigstore keyless OIDC, OpenSSH, OpenPGP, and PKIX signatures completely offline against `pb.lock` digests and end-to-end Git Merkle tree bindings, with automatic no-downgrade holds.
4. **Parameterized CEL rules with `--fix` & `pb test`**: No hardcoded lint rules. Import [`pb-rules`](https://github.com/greatliontech/pb-rules) (83 Editions-first rules, 12 auto-fixing) or write custom `*.rules.yaml` suites tested with `pb test`.
5. **Native OS-sandboxed OCI codegen**: Execute digest-pinned multi-platform plugin images ([`pb-plugins`](https://github.com/greatliontech/pb-plugins)) locally with network denied, ambient environment scrubbed, explicit declarative/CEL `generate.overrides`, repeatable `--job` / `--all-jobs`, and atomic output commits.
6. **Zero-config formatter & offline LSP**: Format `.proto` and `pb` YAML files deterministically (`pb fmt`) and drive VS Code, Neovim, JetBrains, Helix, Emacs, or Zed via `pb lsp` over unsaved buffers without silent background fetches.

---

## Quickstart

Most repositories commit only **`pb.yaml`** and **`pb.lock`** at the repository root (with `pb.work` reserved for multi-module monorepos):

```yaml title="pb.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
module: github.com/acme/weather
root: proto
deps:
  github.com/googleapis/googleapis: v0.0.0-20260115120000-0123456789ab
rulesets:
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - pb:EDITIONS
    - pb:STRUCTURE
    - pb:STYLE
breaking:
  against: main
  enable:
    - pb:SOURCE
  params:
    pb:SOURCE:
      ignore_unstable_packages: true
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**/*.proto"
      except:
        - github.com/googleapis/googleapis
      option: go_package
      cel: "'github.com/acme/weather/gen/go/' + dir(file)"
```

```sh
pb dep tidy                  # resolve minimal MVS deps and pin digests + provenance in pb.lock
pb fmt -w                    # format .proto and pb YAML files canonically
pb lint --fix                # apply deterministic quick-fixes atomically
pb breaking --against main   # run CEL breaking-change checks against main
pb generate                  # run verified OCI plugins inside the native OS sandbox
```

---

## Security & Supply-Chain Trust

`pb` verifies dependencies, rulesets, and code-generation plugins **100% offline** (using a compiled-in Sigstore Public Good `trusted_root.json` with zero TUF, Rekor, Fulcio, or keyserver calls, not even on first fetch), collects zero telemetry or update checks, and isolates every plugin execution inside a native OS sandbox:

| Pillar | Guarantee |
| :--- | :--- |
| **Offline Git provenance** | Verifies Sigstore keyless OIDC (`gitsign` offline Rekor mode with embedded Fulcio X.509/PKIX proofs), OpenSSH, and OpenPGP signatures on tags and commits (`sha1` & `sha256`), mathematically bound to the archive's Git Merkle tree (`PBTRUSTEDROOT` supported for private or updated Sigstore roots). |
| **Offline OCI plugin provenance** | Pins multi-platform OCI plugin manifest-list `sha256` digests and verifies attached OCI 1.1 Sigstore keyless bundles (automatically for `ghcr.io/greatliontech/pb-plugins/*`, including under default `allow-unsigned`) or static PEM PKIX public keys offline from cached carriers. |
| **No-downgrade `pb.lock` holds** | Records verified provenance alongside every digest and refuses silent transitions to `none` (on both pinned coordinates and version/tag bumps of already-verified modules or plugin repos), a different OIDC identity or key fingerprint, or a re-tagged OCI digest unless explicitly authorized with `pb dep update <target>` or an explicit `allow-unsigned` rule. |
| **Native OS / namespace sandbox** | Runs OCI plugins inside an isolated rootfs (hiding `$HOME`/source trees) and `local` plugins with network denied, ambient host credentials scrubbed, bounded CPU/memory/PID limits (`2m` / `2 GiB` / `120s` CPU / `256` PIDs), atomic `os.Root` commits, and enforceable `trust.min_tier` (`OS` default, or `Strong` for Linux userns / `--runner docker\|podman`). |

```yaml title="trust/pb.yaml"
module: github.com/acme/weather
trust:
  posture: require-provenance
  modules:
    - prefix: github.com/googleapis/googleapis
      posture: allow-unsigned
```

Under both default `allow-unsigned` (opportunistic verify-and-lock with no-downgrade ratcheting) and `posture: require-provenance`, signed GitHub/GitLab modules (including `pb-rules`, `buf-rules`, and your own repos) and official `ghcr.io/greatliontech/pb-plugins/*` images derive canonical workflow OIDC identities automatically without repeating `trust.modules` or `trust.plugins` boilerplate, and embedded `google/protobuf/*` Well-Known Types need no trust rules. Add `min_tier: Strong` when enforcing Linux user-namespace or container-only isolation (omit it for cross-platform macOS/Windows/Linux repos). See [Supply-Chain Provenance & Trust Policy](docs/guides/provenance-and-trust.md) for signing workflows, SSH/OpenPGP/PKIX key pinning, `PBTRUSTEDROOT`, and the full threat model.

---

## Install

### 1. GitHub Releases (Static Binary + Keyless `cosign`)

Download `pb-<os>-<arch>[.exe]` (`{linux, darwin, windows} × {amd64, arm64}`) from [GitHub Releases](https://github.com/greatliontech/pb/releases) and verify `checksums.txt` against its keyless Sigstore bundle (`checksums.txt.sigstore.json`):

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/greatliontech/pb/.github/workflows/create-release.yaml@refs/heads/main \
  checksums.txt
sha256sum -c --ignore-missing checksums.txt
# macOS: shasum -a 256 -c --ignore-missing checksums.txt
```

### 2. Homebrew (macOS & Linux)

```sh
brew install greatliontech/tap/pb
```

Installs the static binary and shell completions (`bash`, `zsh`, `fish`).

### 3. Scoop (Windows)

```powershell
scoop bucket add greatliontech https://github.com/greatliontech/scoop-bucket
scoop install greatliontech/pb
```

### 4. APT & DNF / YUM (Debian, Ubuntu, Fedora, RHEL)

Linux `.deb` and `.rpm` packages (`amd64` and `arm64`, including shell completions) are published via Gemfury:

```sh
# Debian / Ubuntu (APT)
echo "deb [trusted=yes] https://apt.fury.io/greatliontech/ /" | sudo tee /etc/apt/sources.list.d/greatliontech.list
sudo apt-get update && sudo apt-get install -y pb

# Fedora / RHEL (DNF / YUM)
cat <<'EOF' | sudo tee /etc/yum.repos.d/greatliontech.repo
[greatliontech]
name=Great Lion Tech
baseurl=https://yum.fury.io/greatliontech/
enabled=1
gpgcheck=0
EOF
sudo dnf install -y pb
```

### 5. Nix (Flakes)

```sh
# Run directly
nix run github:greatliontech/pb -- version

# Install into your Nix profile (includes bash, zsh, and fish completions)
nix profile install github:greatliontech/pb
```

The flake also exports `overlays.default` (`pkgs.pb`) and `devShells.default`.

### 6. `mise`

```sh
mise use -g github:greatliontech/pb
```

### 7. Go Toolchain (`go install`)

```sh
go install github.com/greatliontech/pb/cmd/pb@latest
```

### 8. Per-Repository Go `tool` (`tools.mod`)

Pin `pb` per repository without adding its dependencies to `go.mod` (requires `Go 1.27.4+`, with `GOWORK=off` inside a `go.work` workspace) and commit `tools.mod` + `tools.sum`:

```sh
test -f tools.mod || printf 'module tools\n' > tools.mod
go get -modfile=tools.mod -tool github.com/greatliontech/pb/cmd/pb@latest
go tool -modfile=tools.mod pb version
```

### 9. Container Image (GHCR Distroless OCI)

Multi-arch (`linux/amd64`, `linux/arm64`) keyless-signed distroless `nonroot` (`65532`) image with entrypoint `/pb` and **no `/bin/sh`** (do not use as a shell-assuming CI job `image:`):

```sh
# Verify keyless Sigstore signature on ghcr.io/greatliontech/pb
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/greatliontech/pb/.github/workflows/create-release.yaml@refs/heads/main \
  ghcr.io/greatliontech/pb:latest

# Run pb directly against the current workspace
docker run --rm -v "$PWD:/work" -w /work ghcr.io/greatliontech/pb:latest lint --locked
```

Or copy the static binary into a multi-stage `Dockerfile`:

```dockerfile
COPY --from=ghcr.io/greatliontech/pb:latest /pb /usr/local/bin/pb
```

### GitHub Actions

Run formatting, lockfile verification, offline provenance checks, rule tests, and PR-aware lint/breaking checks in CI with [`greatliontech/pb-action`](https://github.com/greatliontech/pb-action):

```yaml title=".github/workflows/proto.yml"
name: Protobuf CI
on: [push, pull_request]
jobs:
  proto:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: greatliontech/pb-action@v0
```

---

## Commands Overview

| Command | Purpose |
| :--- | :--- |
| `pb init [<module-path>]` | Initialize a canonical `pb.yaml` (deriving `<module-path>` from Git `origin` when omitted) |
| `pb migrate [--dir <dir>]` | One-shot conversion of `buf.yaml`, `buf.work.yaml`, `buf.lock`, and `buf.gen*.yaml` into `pb.yaml` + `pb.lock` |
| `pb build`, `pb export`, `pb ls-files`, `pb convert` | Compile `FileDescriptorSet`s, export `.proto` closures, list files, and transcode `bin` / `json` / `textproto` payloads |
| `pb lint`, `pb breaking`, `pb test` | Run parameterized `celEnv: 1` lint/breaking checks (`--fix`, `--against`) and declarative rule test suites |
| `pb generate [--job <name>...] [--all-jobs] [--check] [-d\|--diff]` | Execute sandboxed OCI or `local` plugins with declarative and CEL `FileOptions` overrides (or check/diff generated outputs read-only) |
| `pb dep {get,update,outdated,tidy,download,verify,graph,why}` | Manage `.proto` module requirements, external rulesets, OCI plugin pins, and offline `pb.lock` verification |
| `pb plugin {build,push}` | Build and publish reproducible multi-platform OCI plugin image indexes without a container daemon |
| `pb fmt [-w] [-d] [--check]` | Zero-configuration comment-preserving `.proto` and `pb` YAML formatter |
| `pb lsp` | Start the offline LSP language server over `stdio` |
| `pb clean`, `pb version`, `pb completion` | Evict module/plugin caches safely, print version, or generate shell completions |

---

## Ecosystem

- **[`pb-rules`](https://github.com/greatliontech/pb-rules)**: Native Protobuf Editions-first (`2023`–`2026`) `celEnv: 1` ruleset with 83 rules (`STYLE`, `STRUCTURE`, `DOCS`, `EDITIONS` for lint, and `WIRE`, `WIRE_JSON`, `SOURCE` for breaking), 12 deterministic `--fix` rules, and 91 exported reusable CEL helpers. Signed keyless with offline-verifiable Sigstore `gitsign`.
- **[`pb-plugins`](https://github.com/greatliontech/pb-plugins)**: 73 reproducible, keyless-signed multi-platform OCI codegen plugins (`ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<tag>`) across Go, Connect, gRPC, TypeScript/ES, Python, Rust, Swift, Dart, JVM, C++, C#, OpenAPI, and JSON Schema.
- **[`buf-rules`](https://github.com/greatliontech/buf-rules)**: Buf migration compatibility adapter (thin layer over `pb-rules`) preserving all 113 Buf rule IDs, tags, and typed `params` (`MINIMAL`, `BASIC`, `STANDARD`, `COMMENTS`, `UNARY_RPC`, `FILE`, `PACKAGE`, `WIRE_JSON`, `WIRE`).
- **[`pb-action`](https://github.com/greatliontech/pb-action)**: Official GitHub Action (`greatliontech/pb-action@v0`) for cross-platform installation, `PBCACHE` persistence, shallow-clone PR breaking checks, and inline PR annotations.
- **Editor Extensions (`pb lsp`)**: [`vscode-pb`](https://github.com/greatliontech/vscode-pb) (VS Code / VSCodium / Cursor), [`pb.nvim`](https://github.com/greatliontech/pb.nvim) (Neovim `0.11+`), and [`intellij-pb`](https://github.com/greatliontech/intellij-pb) (JetBrains `2026.2+`), plus generic `pb lsp` setup for Helix, Emacs (`eglot`), and Zed.

---

## How `pb` Compares

| Capability | `protoc` + scripts | `buf` + BSR | `pb` |
| :--- | :--- | :--- | :--- |
| **Runtime footprint** | C++ `protoc` + host plugins + shell glue | CLI + BSR account / remote calls (or Docker) | **One static binary** (`linux`, `darwin`, `windows` × `amd64`, `arm64`) with no `protoc`, `git`, or container daemon |
| **Dependencies** | Manual `-I` paths or vendored `.proto` copies | Central Buf Schema Registry (`buf.build`) | **Decentralized Git repos** (plus optional stateless HTTPS proxies) with Go-style **pure MVS** |
| **Supply-chain security** | None | Registry-trusted | **100% offline provenance** (Sigstore keyless OIDC, SSH, OpenPGP, PKIX) + Git Merkle tree binding in `pb.lock` |
| **Lint & breaking rules** | External plugins | Hardcoded Go rule set + global toggles | **Parameterized CEL (`celEnv: 1`)**: import `pb-rules`, write custom `*.rules.yaml` with `--fix` & `pb test`, or use `buf-rules` during migration |
| **File-option overrides** | Manual edits in `.proto` files | Implicit "managed mode" heuristics | **Explicit `generate.overrides`** (`value`, `cel`, `preserve: true`, including `features.(pb.go).*`) with zero hidden magic |
| **Codegen plugins** | Unsandboxed host binaries | Remote BSR execution or Docker containers | **Digest-pinned multi-platform OCI images** (`pb-plugins`) run locally in **native OS sandboxes** with network denied |
| **Migration** | Manual | Proprietary `buf.*` config family | **One-shot `pb migrate`** converts `buf.yaml`, `buf.work.yaml`, `buf.lock`, and `buf.gen*.yaml` into `pb.yaml` + `pb.lock` |

Coming from an existing Buf `v1`, `v1beta1`, or `v2` repository? Convert your `buf.*` files and `// buf:lint:ignore` comments in one command, then read [Migrating from Buf](docs/guides/migrating-from-buf.md):

```sh
pb migrate --remove-buf
```

---

## Documentation

Full documentation lives in **[`docs/`](docs/README.md)**:

- **Start & Migrate**: [Getting Started](docs/guides/getting-started.md) · [How `pb` Works (Concepts)](docs/guides/concepts.md) · [Migrating from Buf](docs/guides/migrating-from-buf.md)
- **Workflows & Recipes**: [Modules & Workspaces](docs/guides/modules-and-workspaces.md) · [Code Generation & Plugins](docs/guides/code-generation-and-plugins.md) · [Lint, Breaking & Custom Rules](docs/guides/lint-breaking-and-rules.md) · [Compiling, Exporting & Payloads](docs/guides/compiling-and-payloads.md)
- **Security, Infra & Tooling**: [Provenance & Trust](docs/guides/provenance-and-trust.md) · [Private Origins & Registries](docs/guides/private-origins-and-registries.md) · [Editors & CI](docs/guides/editors-and-ci.md) · [Troubleshooting](docs/guides/troubleshooting.md)
- **Reference**: [CLI Reference](docs/reference/cli.md) · [Configuration & File Formats](docs/reference/configuration.md) · [`celEnv: 1` Reference](docs/reference/cel-env-1.md)
- **Schemas & Specs**: [`schemas/*.schema.json`](schemas) · [`docs/specs/`](docs/specs)

---

## License

Apache License 2.0. See [LICENSE](LICENSE).
