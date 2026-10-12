# Native output destinations retain their requested volume

Lands: feature-full chunk 42, before native output routing is accepted; the Billy-free boundary must also satisfy the chunk 47 release prerequisite.

On Windows, CLI assembly roots Billy at the current volume while build/export can
accept a destination on another volume. The pinned Billy osfs fallback strips that
other volume. With the corresponding C-drive parent present, a D-drive request can
overwrite C's file while reporting D. This is the source-derived, unexecuted Windows
case in sibling `vscode-pb/docs/issues/deep-audit-findings.md`, “Remaining command,
platform and editor paths”; no Windows runtime result is claimed.

git-go's [File trees](../../../git-go/docs/specs/worktree/filesystem.md) supplies
rooted confinement and path admission (`REQ-fs-confined`, `REQ-fs-no-escape`,
`REQ-fs-path-first`), not selection of pb's destination volume or all native path
semantics. pb must resolve the intended native root explicitly before using a
confined provider. Do not silently redirect, strip a volume or assume a generic
Billy replacement is part of git-go's contract.

Exercise Windows build and export from one volume to another, with sentinels at
both corresponding paths, including unavailable-volume refusal. Require correct
destination/report identity and no mutation on the other volume. Retain UNC,
native-separator containment and ancestor-substitution witnesses appropriate to
chunk 42; cross-compilation or Linux memory-tree tests do not discharge them.
