# pb — deterministic AST formatting (`pb fmt`)

`pb fmt` rewrites Protobuf source files (`proto2`, `proto3`, and `editions`) and `pb` YAML contract files (`pb.yaml`, `pb.work`, `*.rules.yaml`) into one zero-configuration canonical form that preserves all tokens, semantics, and comments.

## Invocation and file safety

**REQ-fmt-verb** (behavior): `pb fmt` (accepting optional path arguments defaulting to `.`, stdin-to-stdout when `-` is given, `-w` / `--write` for atomic mode-preserving in-place rewrites, `-d` / `--diff` for 3-line unified diffs, and `--check` / `--exit-code` to exit `1` when any target file is unformatted) MUST parse and verify every target file before modifying disk, refuse to overwrite symbolic links, skip external dependency caches, and produce output that is a pure idempotent function of each file's token stream and comment attachments (`fmt(fmt(x)) == fmt(x)`).

## Header, declaration, and expression normalization

**REQ-fmt-normalization** (wire): Canonical `.proto` formatting MUST strip leading UTF-8 BOMs and bare `;` empty declarations, order the file header as `syntax`/`edition` -> `package` -> sorted `import` lines (`public` < plain < `weak`, dropping uncommented exact duplicates) -> sorted file-level `option` lines (standard options before parenthesized custom options, each byte-sorted) separated by single blank lines, format semicolon-terminated RPCs as `rpc Name(In) returns (Out);`, format empty blocks/lists (including brace-bodied RPCs) without inner comments as `{}` / `[]`, rewrite message literals from `<...>` to `{...}` with explicit `:` after field names and optional `,`/`;` separators omitted (preserving any attached comments), place single-element simple compact options/arrays/message literals inline (including single uncommented compact options whose value is a compound string or literal) and multi-element or commented ones across indented lines with commas on non-final option/array items and none after the final item, and format compound adjacent string literals one token per indented line.

## Layout, comments, and golden corpus conformance

**REQ-fmt-layout-and-comments** (wire): Canonical `.proto` output MUST use `\n` line endings, two spaces per indentation level, zero trailing horizontal whitespace, at most one consecutive blank line, exact single-space token separation (omitting spaces inside `()`, `[]`, `{}`, `<>`, before `,`/`;`/`:`, around `.` in qualified names and `/` in type URLs, before `(` in `rpc Name(` and `<` in `map<`, and between `-`/`+` and numeric literals), and complete comment preservation (attaching trailing comments on the token's line and leading comments above line-opening tokens, converting inline comments between mid-line tokens to `/* ... */` unless containing `*/`, re-indenting multi-line block comments consistently, and matching every `.proto`/`.golden` pair in the Buf compatibility corpus and `pb`'s editions/comment corpus byte-for-byte).
