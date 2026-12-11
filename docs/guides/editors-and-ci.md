# Editor Integration (`pb lsp`) & CI Pipelines

---

## 1. Language Server (`pb lsp`)

`pb` embeds a full LSP server (`pb lsp`) over `stdio` with zero external daemons. A single `pb lsp` process dynamically serves **multi-folder workspaces** (`workspaceFolders`), **monorepos** containing multiple independent `pb.yaml` or `pb.work` roots, and **manifest-free `.proto` directories** (with or without `-I` flags), negotiating position encoding in **`utf-8` > `utf-32` > `utf-16`** order.

Passive evaluation runs strictly offline and read-only over cached dependencies, `.binpb` `descriptor_set` inputs, and unsaved in-memory editor buffers, preventing surprise background network calls, credential prompts, or silent `pb.lock` edits while typing (falling back to the last compiling snapshot of an unmodified document when an edit elsewhere temporarily breaks compilation):

| Feature Area | `.proto` (`proto2`, `proto3`, Editions `2023`–`2026`) & `pb` YAML Support |
| :--- | :--- |
| **Diagnostics & lint** | Live syntax, type, and `celEnv: 1` lint diagnostics (`pb lint` parity) on `.proto`. Strict-YAML, JSON Schema, `pb.lock`, and `celEnv: 1` compile/type diagnostics on `pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml`. |
| **Navigation & outline** | Go-to-definition (including read-only materialized `PBCACHE` dependency `.proto` files and embedded WKTs), find-references, `documentSymbol`, `workspace/symbol`, document highlights, selection ranges, and folding ranges. |
| **Hover & completions** | Wire numbers, deprecation, and resolved Editions `FeatureSet` hover. Auto-import `additionalTextEdits`, descriptor-driven `{ ... }` / `[ext]` / `[type.googleapis.com/...]` option aggregate completions, and scope-aware `.proto` snippets (with automatic next field tag computation), plus dynamic rule ID/tag, `FileOptions`, `celEnv: 1` function call, and YAML scaffold snippets across `pb.yaml`, `*.rules.yaml`, and `*.test.yaml`. |
| **Refactoring & Quick Fixes** | Semantic tokens and safe cross-file symbol & package rename. Rule `fix.replacement_cel`, `// pb:ignore <RULE>`, missing/unused import, and next-field-number actions, plus explicit `pb.dep.tidy` / `pb.dep.download` Quick Fixes on `unpinned` diagnostics *(save modified files first)*. |
| **Testing & formatting** | Read-only `pb test` CodeLens (`Run rule tests` / `Run test <ID>`) over live buffers, and canonical `pb fmt` document formatting across `.proto` and all `pb` YAML files except `pb.lock`. |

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

Because `pb lsp` speaks standard LSP over `stdio`, any LSP-capable editor works directly:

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

Add `# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json` at the top of `pb.yaml` (preserved across `pb fmt -w`). See [Editor JSON Schemas](../README.md#editor-json-schemas) for all 5 schema URLs and [Configuration Reference](../reference/configuration.md#editor-json-schema-setup) for workspace `yaml.schemas` mappings.

---

## 2. Shell Completions & `pre-commit` Hooks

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

### `pre-commit` Configuration

`pb` ships official [`pre-commit`](https://pre-commit.com) hooks in [`.pre-commit-hooks.yaml`](../../.pre-commit-hooks.yaml) in two variants:
- **Default IDs (`language: golang`)**: `pre-commit` compiles and caches `pb` pinned to `rev:` automatically.
- **`-system` IDs (`language: system`)**: Runs the `pb` already installed on `PATH` (for example via GitHub Releases, Homebrew, Scoop, `apt`/`dnf`, Nix, `mise`, or `go install`) with zero Go build while reusing the same `entry` flags and `files` filters.

Add the hooks you want in `.pre-commit-config.yaml`:

```yaml title=".pre-commit-config.yaml"
repos:
  - repo: https://github.com/greatliontech/pb
    rev: v0.5.0
    hooks:
      - id: pb-fmt
      - id: pb-lint
      - id: pb-dep-tidy
      # Use -system variants (pb-fmt-system, pb-lint-system, ...) if pb is already on PATH.
      # Optional:
      # - id: pb-fmt-check
      # - id: pb-breaking
      #   args: [--against, origin/main]
      # - id: pb-test
      # - id: pb-generate-check
```

Available hook IDs (each also has a `-system` counterpart):

| Hook ID (`golang` / `system`) | Command | `pass_filenames` | Purpose |
| :--- | :--- | :--- | :--- |
| `pb-fmt` / `pb-fmt-system` | `pb fmt -w` | `true` | Auto-formats staged `.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`, and `*.test.yaml` files in place |
| `pb-fmt-check` / `pb-fmt-check-system` | `pb fmt --check -d` | `true` | Non-mutating format check with unified diffs |
| `pb-lint` / `pb-lint-system` | `pb lint --locked` | `false` | Runs configured lint rules over the module or workspace graph |
| `pb-breaking` / `pb-breaking-system` | `pb breaking --locked` | `false` | Runs breaking-change checks using `breaking.against` in `pb.yaml` (or `args: [--against, origin/main]`) |
| `pb-dep-tidy` / `pb-dep-tidy-system` | `pb dep tidy --locked` | `false` | Verifies `pb.yaml` `deps` are minimal and `pb.lock` is synchronized |
| `pb-test` / `pb-test-system` | `pb test --locked` | `false` | Runs local `*_test.proto` and `*.test.yaml` rule test suites |
| `pb-generate-check` / `pb-generate-check-system` | `pb generate --check -d --locked` | `false` | Verifies committed generated code has zero drift without writing files |

---

## 3. Continuous Integration Pipelines

### Recommended CI Gate Sequence

1. **`pb fmt --check -d`**: Reject unformatted `.proto` or `pb` YAML files with a unified diff.
2. **`pb dep tidy --locked`**: Verify `pb.yaml` `deps` are minimal and `pb.lock` is 100% synchronized.
3. **`pb dep download --locked` + `pb dep verify`**: Warm `PBCACHE` and verify every archive digest, Git Merkle tree binding, OCI digest, and provenance signature offline.
4. **`pb test --locked`** *(when authoring custom `*.rules.yaml` rules)*: Run local `*_test.proto` and `*.test.yaml` rule suites (exits `1` if invoked with zero rule test fixtures).
5. **`pb lint --locked`** and **`pb breaking --locked --against origin/main`** *(or `--against https://github.com/<org>/<repo>.git#main` in shallow clones)*: Run lint and breaking-change checks.
6. **`pb generate --check -d --locked`**: Verify committed generated code matches on disk without modifying files or `pb.lock` (flagging missing, modified, and stale `clean`-directory extra files with unified diffs).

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

Keep direct `.proto` module versions and external rulesets fresh automatically on a weekly schedule (while failing closed if any upstream module or OCI plugin silently drops provenance or re-tags an immutable digest):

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
          pb lint --locked
          pb breaking --locked --against HEAD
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
    - pb lint --locked
    - pb breaking --locked --against "https://gitlab-ci-token:${CI_JOB_TOKEN}@${CI_SERVER_HOST}/${CI_PROJECT_PATH}.git#${CI_DEFAULT_BRANCH}"
```

For subdirectory modules in shallow clones (`fetch-depth: 1`), append `,subdir=<rel>` to the remote `.git#<ref>` baseline. See [Troubleshooting](troubleshooting.md#pb-breaking-fails-in-a-shallow-ci-clone-fetch-depth-1).
