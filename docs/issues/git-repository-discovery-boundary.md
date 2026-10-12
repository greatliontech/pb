# Preserve the nearest repository boundary during discovery

Lands: feature-full chunk 47, when git-go replaces internal/gitdir for migration and breaking and a broken nearer .git marker cannot select an enclosing repository.

The retained audit regression `TestAuditBrokenGitMarkerDoesNotSelectParent`
demonstrated that a dangling nearer `.git` link is treated as absence by
`internal/gitdir`, selecting an outer repository. Migration can infer its origin
and breaking can read its history. The regression is retained in sibling
`vscode-pb/docs/issues/audit-probes/internal/gitdir/audit_regression_test.go`.

The replacement feature is
[Repository directory opening and discovery](../../../git-go/docs/specs/repository/directory.md):
`REQ-rd-gitfile-target`, `REQ-rd-gitfile-invalid`, `REQ-rd-exact`, `REQ-rd-walk`
and `REQ-rd-ceilings`, together with
[File trees](../../../git-go/docs/specs/worktree/filesystem.md) `REQ-fs-final-link`.
Pin the dangling-link boundary explicitly in the consumer: valid gitfile handling
alone is not evidence for this case. Preserve valid repositories, linked worktrees,
explicit opening and genuinely absent markers without unbounded host discovery.

Keep isolated discovery ceilings and fixture-only configuration. Historical root
and ambient-config reads in `check-campaign-evidence-machine-local.md` were already
repaired; their remaining campaign evidence must not be reported as a new runtime
defect or silently lost during replacement.
