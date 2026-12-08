# Editor Integration (`pb lsp`) & CI Pipelines

---

## 1. Language Server (`pb lsp`)

`pb` embeds a full LSP 3.18 server (`pb lsp`) over `stdio` with zero external daemons. A single `pb lsp` process dynamically serves **multi-folder workspaces** (`workspaceFolders`), **monorepos** containing multiple independent `pb.yaml` or `pb.work` roots, and **manifest-free `-I` directories**, negotiating position encoding in **`utf-8` > `utf-32` > `utf-16`** order.

Passive evaluation runs strictly offline and read-only over cached dependencies, `.binpb` `descriptor_set` inputs, and unsaved in-memory editor buffers (falling back to the last compiling snapshot of an unmodified document when an edit elsewhere temporarily breaks compilation):

- **`.proto`** (`proto2`, `proto3`, and Editions `2023`..`2026`):
  - Live syntax, type, and `celEnv: 1` lint diagnostics (exact `pb lint` parity)
  - Go-to-definition (including jumping into read-only materialized `PBCACHE` dependency `.proto` files and embedded WKTs), find-references, `documentSymbol` outline, and `workspace/symbol` search
  - Single-file `read`/`write` document highlights, inner-to-outer selection ranges, and folding ranges
  - Hover documentation with wire field numbers, types, deprecation tags, and resolved Editions `FeatureSet` details
  - Context-aware completions with `gopls`-style auto-import `additionalTextEdits` across unimported messages, enums, services, WKTs, and custom options, plus descriptor-driven `{ ... }` / `< ... >` / `[...]` / `[ext]` / `[type.googleapis.com/...]` textformat option aggregates
  - Semantic tokens, safe cross-file **symbol and package rename** (refusing to edit read-only external dependencies or introduce declaration collisions)
  - Quick Fix code actions (`fix.replacement_cel`, `// pb:ignore <RULE>` suppression insertion, missing `import "..."` insertion, unused-import removal, automatic next available field-number assignment) and canonical `pb fmt` formatting
- **`pb.yaml`, `pb.work`, `pb.lock`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml`**:
  - Live strict-YAML, schema, and `pb.lock` diagnostics, plus `celEnv: 1` compile/type diagnostics on `*.rules.yaml` and `pb.yaml` `generate.overrides[].cel`
  - Context-aware key, enum, and `celEnv: 1` variable/helper completions (including inside `generate.overrides[].cel`), plus dynamic `lint`/`breaking` rule ID & tag completions, `*.test.yaml` rule completions, and `generate.overrides[].option` `FileOptions` completions
  - Explicit `pb.dep.tidy` / `pb.dep.download` Quick Fix commands on `unpinned` diagnostics *(note: these commands mutate files on disk and read saved files, so save modified `pb.yaml` and `.proto` buffers first)*
  - `pb test` CodeLens (`Run rule tests` / `Run test <ID>`, read-only over live buffer overlays) and canonical `pb fmt` formatting (excluding `pb.lock`)

### Official Editor Extensions

- **VS Code / VSCodium / Cursor**: Install [`vscode-pb`](https://github.com/greatliontech/vscode-pb) (launches `pb lsp` automatically and wires `pb.test` / `pb.test.rule` CodeLens actions, tasks, and TextMate CEL highlighting).
- **Neovim (`0.11+`)**: Install [`pb.nvim`](https://github.com/greatliontech/pb.nvim), or configure `vim.lsp.config` directly:
  ```lua
  vim.lsp.config('pb', {
    cmd = { 'pb', 'lsp' },
    filetypes = { 'proto', 'yaml' },
    root_markers = { 'pb.work', 'pb.yaml', '.git' },
  })
  vim.lsp.enable('pb')
  ```
- **JetBrains IDEs (`2026.2+`: IntelliJ, GoLand, CLion)**: Install [`intellij-pb`](https://github.com/greatliontech/intellij-pb).

### Generic LSP Clients (Helix, Emacs, Zed)

Because `pb lsp` speaks standard LSP 3.18 over `stdio`, any LSP-capable editor works directly:

- **Helix** (`~/.config/helix/languages.toml`):
  ```toml
  [language-server.pb]
  command = "pb"
  args = ["lsp"]

  [[language]]
  name = "protobuf"
  roots = ["pb.work", "pb.yaml", ".git"]
  language-servers = ["pb"]
  auto-format = true
  ```
- **Emacs (`eglot`)** (`init.el`):
  ```elisp
  (with-eval-after-load 'eglot
    (add-to-list 'eglot-server-programs
                 '((protobuf-mode protobuf-ts-mode) . ("pb" "lsp"))))
  ```
- **Zed** (`~/.config/zed/settings.json`): Zed's `"lsp"` block overrides the binary of an already-registered language server ID from an installed Protobuf extension (for example `protols`) rather than registering an arbitrary new server ID directly from `settings.json`:
  ```json
  {
    "lsp": {
      "protols": {
        "binary": {
          "path": "pb",
          "arguments": ["lsp"]
        }
      }
    },
    "languages": {
      "Proto": {
        "language_servers": ["protols", "!bufls"],
        "format_on_save": "on",
        "formatter": "language_server"
      }
    }
  }
  ```

### JSON Schemas for YAML Tooling

Draft 2020-12 JSON Schemas for `yaml-language-server` and IDEs ship in [`schemas/`](../../schemas) and are hosted at `https://greatliontech.github.io/pb/schemas/`:

- [`schemas/pb.schema.json`](../../schemas/pb.schema.json) (`pb.yaml`)
- [`schemas/pb.work.schema.json`](../../schemas/pb.work.schema.json) (`pb.work`)
- [`schemas/pb.rules.schema.json`](../../schemas/pb.rules.schema.json) (`*.rules.yaml`)
- [`schemas/pb.test.schema.json`](../../schemas/pb.test.schema.json) (`*.test.yaml`)
- [`schemas/pb.config.schema.json`](../../schemas/pb.config.schema.json) (`pb/config.yaml`)

Add `# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json` at the top of `pb.yaml` (preserved across `pb fmt -w`).

---

## 2. Shell Completions & Local `pre-commit` Hook

### Shell Completions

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

### Local `pre-commit` Configuration

With `pb` installed on `PATH`, add local repository hooks in `.pre-commit-config.yaml`:

```yaml title=".pre-commit-config.yaml"
repos:
  - repo: local
    hooks:
      - id: pb-fmt
        name: pb fmt --check
        entry: pb fmt --check -d
        language: system
        files: (\.proto$|(^|/)pb\.(yaml|work)$|\.(rules|test)\.yaml$)
        pass_filenames: false
      - id: pb-lint
        name: pb lint --locked
        entry: pb lint --locked
        language: system
        files: (\.proto$|(^|/)pb\.(yaml|work|lock)$|\.rules\.yaml$)
        pass_filenames: false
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

Use [`greatliontech/pb-action@v0`](https://github.com/greatliontech/pb-action) to install and SHA-256-verify `pb` across `{linux, darwin, windows} × {amd64, arm64}`, persist `PBCACHE`, run the full CI gate with inline PR annotations, and automatically compare pull requests against the target branch over `fetch-depth: 1` shallow clones:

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
      - uses: actions/checkout@v7
      - uses: greatliontech/pb-action@v0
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
      - uses: actions/checkout@v7
      - uses: greatliontech/pb-action@v0
        with:
          generate: check
          token: ${{ secrets.ORG_PROTO_READ_TOKEN }}
```

### Scheduled `pb dep update` Pull Request Workflow

Keep direct `.proto` module versions, external rulesets, and OCI plugin digests fresh automatically on a weekly schedule:

```yaml title=".github/workflows/proto-update.yml"
name: Update Protobuf Dependencies
on:
  schedule:
    - cron: "0 6 * * 1"
  workflow_dispatch:

permissions:
  contents: write
  pull-requests: write

jobs:
  update:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: greatliontech/pb-action@v0
        with:
          setup-only: true
      - name: Update dependencies and check schemas
        run: |
          pb dep update
          pb dep verify
          pb check --locked
      - name: Open or update pull request
        env:
          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}
        run: |
          if [ -z "$(git status --porcelain)" ]; then
            echo "Dependencies are already up to date."
            exit 0
          fi
          git config user.name "github-actions[bot]"
          git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
          git checkout -B chore/pb-dep-update
          git add -- ':(glob)**/pb.yaml' pb.lock
          git commit -m "chore(proto): update pb dependencies"
          old_sha=$(git ls-remote --heads origin chore/pb-dep-update | awk '{print $1}')
          git push --force-with-lease="chore/pb-dep-update:${old_sha}" origin chore/pb-dep-update
          gh pr list --head chore/pb-dep-update --state open --json number --jq '.[0].number' | grep -q . || \
            gh pr create --title "chore(proto): update pb dependencies" --body "Automated weekly \`pb dep update\`."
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

Whenever your CI runner checks out with `fetch-depth: 1`, pass a remote Git baseline URL to `pb check` / `pb breaking` so `pb` fetches only the baseline tree in-process (add `,subdir=<rel>` for subdirectory modules in monorepos):

```sh
pb check --locked --against https://github.com/acme/orders.git#main
```
