# In-memory filesystem concurrent exclusive creation

Lands: feature-full chunk 41 resumes only when a Billy-free native and memory publication boundary is available; before create-only publication is accepted, all three faults below pass replacement conformance and consumer regressions. Complete dependency removal also gates release in chunk 47.

The pinned go-billy v6.0.0-alpha.2 in-memory adapter does not implement concurrent
exclusive creation atomically. `memfs.Memory.OpenFile` first calls storage.Get;
two callers observing absence both enter storage.New. In `memfs/storage.go`, New
checks existence through s.get at lines 35–43, constructs a file, then separately
locks and assigns s.files[path] at lines 56–58. Two callers can both pass the
check and install different files at one name. The locks protect the map but not
the check-and-create operation. This is a source-derived reachable interleaving,
not a reported race-detector failure or a native-filesystem defect.

There are also two defects reachable through direct creation of the final name:

- New installs s.files[path] before validating/creating its parent. If the parent
  is a regular file, OpenFile returns an error but the target remains accessible
  through Lstat. Create and its callers incorrectly report that open error without
  the retained target effect.
- If MkdirAll creates a directory at the final name between OpenFile's first
  lookup and New's lookup, New returns `(nil, nil)` for that directory. OpenFile
  then dereferences `f.mode` and panics. The old temporary-file path did not make
  the final-name directory race reachable at that dereference.

These are introduced blockers for final-name creation, not adjacent work that
can land after it. Native evidence cannot discharge them. Deterministic real-memfs
invalid-parent regressions cover the primitive, Init and migration reporting.

The inspected storage and OpenFile paths also occur in v6.0.0-beta.1 and upstream
main 43077f29f67b. Billy exposes no conditional no-replace publication primitive
beyond OpenFile, and its in-memory Rename replaces destinations. Repairs to that
dependency are paused in favor of full replacement under
[the release prerequisite](git-dependency-replacement.md).

The canonical replacement feature is git-go's
[File trees](../../../git-go/docs/specs/worktree/filesystem.md),
`REQ-fs-create-only`, `REQ-fs-add-entry` and `REQ-fs-concurrent`, together with
[Operations](../../../git-go/docs/specs/contracts/operations.md) `REQ-op-no-panic`.
The [entry-add failure issue](../../../git-go/docs/issues/file-tree-entry-add-failure.md)
tracks the intrinsic publication/persistence and cleanup ambiguity, retaining these
counterexamples only as witnesses for already-required guarantees, not git-go bugs. This
does not make git-go a generic Billy API replacement: pb must separately preserve
native mode, volume, identity and mutation semantics its callers require.

Retain the dirty chunk 41 implementation and the real-memfs primitive, Init and
migration invalid-parent tests as expected-red evidence. Require distinct witnesses
for concurrent file creators, invalid-parent failure and a directory winning the
creation race, including raw users of the same underlying provider. Native-only
creator tests do not prove memory-provider conformance. Reconcile the current
streaming Create/IncompleteError shape with git-go's write-capable whole-entry
visibility guarantee and the resolution of its failed-add wording across publication,
persistence acknowledgement and cleanup failure, without weakening existing-target
preservation or choosing either contract to fit the old implementation.

A mutex only inside pb's writer does not protect against other users of the same
underlying filesystem. Post-error Lstat cannot establish ownership for removal,
and panic recovery cannot establish what was published. Preserve in-memory
isolation and raw creator interoperability; do not substitute host paths or
accept unsupported concurrent semantics. A local fork, pb-only mutex or recovered
panic is not the authorized replacement. Keep chunk 41 unchecked until its
replacement boundary and applicable evidence are complete.

## Native directory enumeration conformance

The pinned Billy `Dir.ReadDir` contract (`fs.go:110–112`) requires entries sorted
by filename. Its native `osfs.RootOS.ReadDir` instead returns `f.ReadDir(-1)`
(`osfs/os_rootfs.go:141`), which enumerates in directory order. A native store can
therefore return `notes,lock` rather than `lock,notes`, violating the adapter's
interface contract even though cleanup preserved exactly the required entries.

Retain a sorted-enumeration conformance witness when replacing the consumer
filesystem boundary: create entries in nonlexical order and verify the ordering
that boundary promises. This is a Billy adapter defect and a replacement
conformance obligation, not a reported git-go defect. The cleanup witnesses sort
names themselves to assert their own exact-membership contract without depending
on this broken adapter guarantee; sorting retains cardinality and duplicate checks.

## Dependent OCI cleanup verification

The OCI cleanup delta still needs attributable mutation evidence and complete
direct verification. Its derived oracle includes consumers outside OCI, so the
paused publication regressions prevent a passing baseline in the mixed working
tree. This is not a hard dependency of OCI cleanup on Git/Billy replacement:
an isolated snapshot containing the exact OCI candidate and its prerequisite
changes can verify the complete derived oracle without the unrelated paused
publication delta. Alternatively, verify after the replacement boundary restores
the mixed-tree baseline.

Preserve the expected-red publication tests in the working tree. Do not filter
consumer tests from the mixed-tree oracle to obtain a pass. Evidence must identify
the exact candidate snapshot and retain the complete applicable oracle; reconcile
attribution and freshness before accepting the OCI cleanup verification.
