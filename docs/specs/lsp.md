# pb — Language Server Protocol 3.18 (`pb lsp`)

`pb lsp` serves editors over stdio JSON-RPC 2.0 (`Content-Length` framing via `github.com/greatliontech/lsp`) with exact CLI semantic parity: diagnostics, navigation, completions, hover, refactoring, formatting, and rule authoring run directly over `pb`'s unified schema, config, check, and format engines without ever mutating project files or `pb.lock` behind the user's back.

## Multi-context sessions, position encoding, and immutable snapshot overlays

**REQ-editor-multi-context** (behavior): A single `pb lsp` process MUST dynamically serve multi-folder workspaces (`workspaceFolders` + `workspace/didChangeWorkspaceFolders`), monorepos containing multiple independent `pb.yaml` or `pb.work` roots, and manifest-free `.proto` directories (using configured `-I` include roots or the folder root), negotiating position encoding in `utf-8` > `utf-32` > `utf-16` order and releasing any origin/cache locks at the end of each evaluation turn.

**REQ-editor-snapshot-overlays** (invariant): Every evaluation turn MUST operate over an immutable snapshot combining disk state with open buffer contents (`didOpen`/`didChange`/`didClose`) and watched/workspace file lifecycle events (create, delete, rename) across `.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and machine `pb/config.yaml` — never writing to disk directly and never fetching unpinned modules or mutating `pb.lock` (surfacing `unpinned` diagnostics with a `pb dep tidy` / `pb dep download` Code Action when declared requirements lack `pb.lock` pins).

## Live diagnostics and read-only dependency navigation

**REQ-editor-diagnostics** (behavior): After `initialized` and after every overlay or watched-file change (dropping superseded in-flight evaluations unpublished), `pb lsp` MUST publish exact `textDocument/publishDiagnostics` sets — withdrawing cleared files with `[]` — covering YAML/config schema errors on `pb.yaml`/`pb.work`/`pb.lock`/`*.test.yaml` and machine `pb/config.yaml`, CEL compile/type errors on `*.rules.yaml` and `pb.yaml` `generate` `cel` overrides, schema compilation errors on `.proto` files, and live `lint` findings (matching `pb lint` verbatim).

**REQ-editor-navigation** (behavior): `textDocument/definition`, `textDocument/references`, `textDocument/documentSymbol`, and `workspace/symbol` MUST resolve declarations and references across owned modules, `replace` directories, materialized read-only cached dependencies (at deterministic cache file URIs), and embedded `google/protobuf/*.proto` WKTs, falling back to the last compiling snapshot of an unmodified document when an edit elsewhere breaks compilation.

## Hover, completion, semantic tokens, formatting, rename, code actions, and CodeLens

**REQ-editor-intelligence** (behavior): `pb lsp` MUST serve rich Markdown `textDocument/hover` (declaration signature, wire field tag/type, resolved Editions features, and stripped leading comments), context-aware `textDocument/completion` (visible import paths, message/enum/service types, built-in and custom options, `pb.yaml`/`pb.work`/`*.rules.yaml`/`*.test.yaml`/`pb/config.yaml` schema keys, and `celEnv: 1` variables/functions inside `*.rules.yaml` and `pb.yaml` `generate` `cel` overrides), `textDocument/semanticTokens/full`, `textDocument/foldingRange`, and `textDocument/formatting` (`pb fmt` over `.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, and `pb/config.yaml`).

**REQ-editor-refactoring-and-actions** (behavior): `pb lsp` MUST provide `textDocument/prepareRename` and `textDocument/rename` performing safe cross-file symbol and package renames across owned workspace modules (updating qualified/unqualified type references while refusing to edit read-only external dependencies or WKTs, or when the rename creates a declaration collision), `textDocument/codeAction` (deterministic rule `fix` edits, `// pb:ignore <RULE>` insertion, unused-import removal, next available field-number assignment, and `pb dep tidy` invocation), and `textDocument/codeLens` for running `pb test` rule suites over `*.rules.yaml` rules and fixtures.
