# Editor Integration (`pb lsp`) & CI Pipelines

---

## 1. Language Server (`pb lsp`)

`pb` embeds a full LSP 3.18 server (`pb lsp`) over `stdio` with zero external daemons. Passive evaluation runs strictly offline and read-only over cached dependencies, `.binpb` `descriptor_set` inputs, and unsaved in-memory editor buffers across:

- **`.proto`** (`proto2`, `proto3`, and Editions `2023`..`2026`):
  - Live syntax, type, and `celEnv: 1` lint diagnostics
  - Go-to-definition (including jumping into read-only `PBCACHE` dependency `.proto` files) and find-references
  - Single-file `read`/`write` document highlights, inner-to-outer selection ranges, and folding ranges
  - Hover documentation with wire field numbers, types, and resolved Editions `FeatureSet` details
  - Context-aware completions with `gopls`-style auto-import `additionalTextEdits` across unimported messages, enums, WKTs, and custom options, plus descriptor-driven `{ ... }` / `[...]` / `[ext]` / `[type.googleapis.com/...]` textformat option aggregates
  - Semantic tokens, cross-file rename, Quick Fix code actions (`fix.replacement_cel`, missing `import "..."` insertion, automatic field-number assignment, Organize Imports), and `pb fmt` formatting
- **`pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml`**:
  - Live strict-YAML and schema diagnostics
  - Context-aware key, enum, and `celEnv: 1` helper completions, plus dynamic `lint`/`breaking` rule ID & tag completions, `*.test.yaml` rule completions, and `generate.overrides[].option` `FileOptions` completions
  - Explicit `pb.dep.tidy` / `pb.dep.download` Quick Fix commands on `unpinned` diagnostics
  - `pb test` CodeLens (`Run rule tests`) and canonical `pb fmt` formatting

### Editor Extensions

- **VS Code / Cursor**: Install [`vscode-pb`](https://github.com/greatliontech/vscode-pb) (launches `pb lsp` automatically and wires `pb.test` / `pb.test.rule` CodeLens actions).
- **Neovim (`0.11+`)**: Install [`pb.nvim`](https://github.com/greatliontech/pb.nvim), or configure `vim.lsp.config` directly:
  ```lua
  vim.lsp.config('pb', {
    cmd = { 'pb', 'lsp' },
    filetypes = { 'proto', 'yaml' },
    root_markers = { 'pb.work', 'pb.yaml', '.git' },
  })
  vim.lsp.enable('pb')
  ```
- **JetBrains IDEs (IntelliJ, GoLand, CLion)**: Install [`intellij-pb`](https://github.com/greatliontech/intellij-pb).

### JSON Schemas for YAML Tooling

Draft 2020-12 JSON Schemas for `yaml-language-server` and IDEs ship in [`schemas/`](../../schemas) and are hosted at `https://greatliontech.github.io/pb/schemas/`:

- [`schemas/pb.schema.json`](../../schemas/pb.schema.json) (`pb.yaml`)
- [`schemas/pb.work.schema.json`](../../schemas/pb.work.schema.json) (`pb.work`)
- [`schemas/pb.rules.schema.json`](../../schemas/pb.rules.schema.json) (`*.rules.yaml`)
- [`schemas/pb.test.schema.json`](../../schemas/pb.test.schema.json) (`*.test.yaml`)
- [`schemas/pb.config.schema.json`](../../schemas/pb.config.schema.json) (`pb/config.yaml`)

Add `# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json` at the top of `pb.yaml` (preserved across `pb fmt -w`).

---

## 2. Shell Completions

```sh
# Bash
source <(pb completion bash)

# Zsh
mkdir -p ~/.local/share/zsh/site-functions
pb completion zsh > ~/.local/share/zsh/site-functions/_pb

# Fish
mkdir -p ~/.config/fish/completions
pb completion fish > ~/.config/fish/completions/pb.fish

# PowerShell
pb completion powershell | Out-String | Invoke-Expression
```

---

## 3. Continuous Integration Pipelines

### Recommended CI Gate Sequence

1. **`pb fmt --check -d`** — Reject unformatted `.proto` or `pb` YAML files with a unified diff.
2. **`pb dep tidy --locked`** — Verify `pb.yaml` `deps` are minimal and `pb.lock` is 100% synchronized.
3. **`pb dep download --locked` + `pb dep verify`** — Warm `PBCACHE` and verify every archive digest, Git Merkle tree binding, OCI digest, and provenance signature offline.
4. **`pb test --locked`** *(when authoring custom `*.rules.yaml` rules)* — Run local `*_test.proto` and `*.test.yaml` rule suites (exits `1` if invoked with zero rule test fixtures).
5. **`pb check --locked --against origin/main`** (or `--against https://github.com/<org>/<repo>.git#main` in shallow clones) — Run lint and breaking-change checks.
6. **`pb generate --locked && test -z "$(git status --porcelain -uall)"`** — Verify committed generated code is up to date with zero modified or untracked files.

### GitHub Actions (`pb-action`)

Use [`greatliontech/pb-action`](https://github.com/greatliontech/pb-action) to install and SHA-256-verify `pb` across `{linux, darwin, windows} × {amd64, arm64}`, persist `PBCACHE`, run the full CI gate with inline PR annotations, and automatically compare pull requests against the target branch over `fetch-depth: 1` shallow clones:

```yaml title=".github/workflows/proto.yml"
name: Protobuf CI
on:
  push:
    branches: [main]
  pull_request:
    branches: [main]

jobs:
  proto:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v5
      - uses: greatliontech/pb-action@main
```

Verify committed code generation outputs (`generate: check`) and authenticate private org dependencies (`token` + `PBNOPROXY`):

```yaml title=".github/workflows/proto-private.yml"
name: Protobuf CI (Private Deps & Codegen)
on:
  push:
    branches: [main]
  pull_request:
    branches: [main]

jobs:
  proto:
    runs-on: ubuntu-latest
    env:
      PBNOPROXY: github.com/acme/*
    steps:
      - uses: actions/checkout@v5
      - uses: greatliontech/pb-action@main
        with:
          generate: check
          token: ${{ secrets.ORG_PROTO_READ_TOKEN }}
```

### GitLab CI / Generic CI Runners

In GitLab CI or any POSIX runner (including `GIT_DEPTH: 1` shallow clones):

```yaml title=".gitlab-ci.yml"
proto-check:
  stage: test
  variables:
    GIT_DEPTH: 1
    PBCACHE: $CI_PROJECT_DIR/.cache/pb
  cache:
    key:
      files:
        - pb.lock
    paths:
      - .cache/pb
  script:
    - pb fmt --check -d
    - pb dep tidy --locked
    - pb dep download --locked
    - pb dep verify
    - pb check --locked --against "https://gitlab-ci-token:${CI_JOB_TOKEN}@${CI_SERVER_HOST}/${CI_PROJECT_PATH}.git#${CI_DEFAULT_BRANCH}"
```

### Shallow Clones Without Full Git History

Whenever your CI runner checks out with `fetch-depth: 1`, pass a remote Git baseline URL to `pb check` / `pb breaking` so `pb` fetches only the baseline tree in-process:

```sh
pb check --locked --against https://github.com/acme/orders.git#main
```
