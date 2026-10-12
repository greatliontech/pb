# Git fixtures distinguish repository roots from the shared loader root

Lands: feature-full chunk 47, when the replacement gittest fixture confines raw writes to its selected repository while its loader still serves sibling repositories independently.

`internal/testing/gittest.NewAt` chroots storage but retains the original filesystem
in `Repo.FS`; `WriteFile` writes through that shared filesystem. Thus its documented
raw repository write can land outside the selected nested repository. The audit
confirmed this helper mismatch without establishing a currently affected consumer
combination; do not claim a production corruption reproduction.

Replacement uses complete public
[Repository assembly](../../../git-go/docs/specs/repository/assembly.md),
[Object stores](../../../git-go/docs/specs/object/store.md),
[References](../../../git-go/docs/specs/references/store.md) and
[File trees](../../../git-go/docs/specs/worktree/filesystem.md), especially
`REQ-fs-confined`, rather than preserving go-git's helper API.

Exercise raw corrupt-file writes at two sibling repository roots, unchanged shared
root/sibling sentinels, independent objects/refs, and local transport access to
both repositories. Preserve hermetic configuration/discovery and the loader's
shared root; merely replacing Repo.FS with the chroot would break that loader role.
Migrate dependent fetch/breaking/provenance fixtures without retaining go-git as a
test-only dependency or using the implementation itself as the sole oracle.
