# pb

`pb` is a pure-Go Protocol Buffers toolchain for `{linux, darwin, windows} × {amd64, arm64}`: decentralized Git-origin modules selected by pure MVS, offline supply-chain provenance verification (`provenance` over embedded Sigstore `trusted_root.json` and pinned SSH/OpenPGP/PKIX keys), parameterized CEL lint and breaking-change rules (`celEnv: 1`), sandboxed OCI plugin code generation (`ocifs` + `sandbox`), zero-config comment-preserving formatting (`pb fmt`), one-shot Buf migration (`pb migrate`), and an LSP 3.18 language server (`pb lsp`).

Canonical contracts live in [docs/specs/](docs/specs/):

- [config.md](docs/specs/config.md) — `pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, and machine `pb/config.yaml`
- [modules.md](docs/specs/modules.md) — module identity, `root`, `replace`, origin discovery, pure MVS, `h1:` archives, and stateless proxy
- [provenance.md](docs/specs/provenance.md) — offline Sigstore/SSH/OpenPGP/PKIX verification, Merkle tree-skeleton binding, and `trust` policy
- [schema.md](docs/specs/schema.md) — `-I` / module / workspace / overlay source graph, closure compilation, `build`, `export`, `convert`, and `ls-files`
- [generation.md](docs/specs/generation.md) — unified `inputs`, declarative/CEL `overrides`, `sandbox` execution, and daemonless `pb plugin`
- [checking.md](docs/specs/checking.md) — `celEnv: 1` engine, typed rule `params`, quick-fixes, `breaking` baselines, suppressions, and `pb test`
- [formatting.md](docs/specs/formatting.md) — zero-config AST formatter (`pb fmt`)
- [migrate.md](docs/specs/migrate.md) — one-shot `buf` to `pb` migration (`pb migrate`)
- [lsp.md](docs/specs/lsp.md) — multi-context snapshot-overlay LSP 3.18 server (`pb lsp`)
- [cli.md](docs/specs/cli.md) — 6-platform pure-Go CLI surface and target defaults

## Install

```sh
task install   # builds ./cmd/pb into ~/.local/bin and installs shell completion
```

## Project Layout (`pb.yaml` + `pb.lock`)

Most repositories require only two files at the repository root — `pb.yaml` and `pb.lock` (plus `pb.work` only for multi-module monorepos):

```yaml
module: github.com/acme/weather
root: proto

deps:
  github.com/googleapis/googleapis: v0.0.0-20260101000000-abcdef123456

lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
    - buf:STANDARD

breaking:
  against: main
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.3.0
      alias: buf
  enable:
    - buf:FILE
  params:
    buf:FILE:
      ignore_unstable_packages: true

generate:
  clean: true
  overrides:
    - files: "**"
      option: go_package
      cel: "'github.com/acme/weather/gen/go/' + dir(file)"
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
```

## Migrating from Buf

```sh
pb migrate                # converts buf.yaml / buf.work.yaml / buf.gen.yaml into pb.yaml + pb.lock
pb check --against main   # runs parameterized CEL lint + breaking checks
pb generate               # runs verified OCI plugins inside the native OS sandbox
pb fmt -w                 # formats .proto and pb YAML files canonically
```

## Private Origins & Machine Configuration

`pb` reads host-level settings from CLI flags, `PB*` environment variables (`PBPROXY`, `PBNOPROXY`, `PBCACHE`, `PBTRUSTEDROOT`, `PBNETRC`, `PBSSH`, `PBRUNNER`, `PBPLUGINPULL`), and `pb/config.yaml` under the platform user configuration directory (`$XDG_CONFIG_HOME/pb/config.yaml` on Linux, `Application Support/pb/config.yaml` on macOS, `%AppData%\pb\config.yaml` on Windows); see [docs/specs/config.md](docs/specs/config.md) and [docs/specs/modules.md](docs/specs/modules.md).
