# Complete Git dependency replacement before release

Lands: feature-full chunk 47, when the complete production and test dependency closure is free of go-git and go-billy, the replacement integration has its required evidence, and the release prerequisite is reviewed before publication is re-enabled.

## Release prerequisite

pb MUST NOT release until its Git capabilities have been fully switched to the
independently rederived git-go library and its remaining Billy uses have been
replaced by conforming filesystem capabilities. This prohibits manual releases,
tag publication and release-asset uploads/repairs as well as automatic publication.
Ordinary development, CI and validation continue. The automatic release job in
`.github/workflows/create-release.yaml` is held before any publishing step.

This authorizes replacement, not further go-git/go-billy repairs or a renamed
fork. Preserve the existing fork pin until removal; do not ship from the paused
create-only implementation. Neither a successful CI run nor completion of
git-go's first object/snapshot deliverable satisfies this prerequisite.

## Canonical capability owners

Paths below resolve to sibling `../../../git-go/` from this issue. The canonical
entrance is [Specifications](../../../git-go/docs/specs/README.md), then
[Programmatic capabilities and compatibility](../../../git-go/docs/specs/contracts/architecture.md)
and [Operations](../../../git-go/docs/specs/contracts/operations.md).
`REQ-api-compose`, `REQ-api-substitution` and `REQ-api-direct` require independent
public capabilities, not go-git source compatibility or a pb-shaped library.

Required replacement surfaces include:

- [Object identity](../../../git-go/docs/specs/object/identity.md),
  [sources](../../../git-go/docs/specs/object/source.md),
  [syntax](../../../git-go/docs/specs/object/syntax.md),
  [views](../../../git-go/docs/specs/object/views.md) and
  [builders](../../../git-go/docs/specs/object/builders.md): IDs, hashes, raw
  commit/tag/tree content, mode interpretation, snapshots and fixture construction.
- [Semantic object stores](../../../git-go/docs/specs/object/store.md),
  [sessions](../../../git-go/docs/specs/object/sessions.md),
  [directory storage](../../../git-go/docs/specs/object/directory.md),
  [references](../../../git-go/docs/specs/references/store.md),
  [repository assembly](../../../git-go/docs/specs/repository/assembly.md) and
  [directory opening](../../../git-go/docs/specs/repository/directory.md): persistent
  cache storage, independent fixtures, discovery and explicit opening.
- [Graph interpretations](../../../git-go/docs/specs/revisions/graph.md),
  [ancestry](../../../git-go/docs/specs/revisions/ancestry.md),
  [walks](../../../git-go/docs/specs/revisions/walk.md) and
  [revision expressions](../../../git-go/docs/specs/revisions/expressions.md):
  advertised-root reachability, pseudo-version selection and breaking baselines.
- [Transport clients](../../../git-go/docs/specs/transport/clients.md),
  [carriers](../../../git-go/docs/specs/transport/carriers.md),
  [credentials](../../../git-go/docs/specs/transport/credentials.md),
  [pack interchange](../../../git-go/docs/specs/object/packs.md), shallow and
  promised-object capabilities: explicit-origin listing, bounded selective fetch,
  filtering/fallback, SSH/HTTP authentication and operation-owned cancellation.
- [Object signatures](../../../git-go/docs/specs/object/signatures.md): exact
  signed-byte splitting/placement. Cryptography and pb's trust/evidence policy
  remain separate; replacing a parser must preserve gitprov verification semantics.
- [File trees](../../../git-go/docs/specs/worktree/filesystem.md): confined native
  and memory access, concurrent create-only entry addition and publication where
  those semantics fit. This is not a promise of Billy API compatibility, full
  native permission bits, arbitrary volume routing or pb target identity. Derive
  the remaining pb filesystem boundary from its own contracts without extending
  git-go's design by assumption.

The active git-go `docs/plans/object-snapshot.md` ends at read-only object/snapshot
access. Storage, graph, transport and credentials needed here require their own
complete capabilities; do not expose stubs to accelerate consumer migration.
Conversely, unrelated Git porcelain is not a prerequisite for pb release.

## Removal inventory

Remove every production import, public/internal type dependency, adapter and test
helper dependency on all go-git/go-billy major versions and their forks:

- Git consumers: `internal/source/{direct,origin,netrc}`, `internal/gitdir`,
  `internal/check/breaking`, `internal/dep/check.go` and `cmd/pb/check.go`.
- Billy consumers beyond Git: `internal/{atomicfile,rootpath,localtree,dep,migrate,lsp}`,
  `internal/source/fetch`, `internal/provenance/image/evidence` and CLI
  session/LSP/clean assembly. Include native-volume and isolated-memory semantics.
- Fixtures and tests: `internal/testing/{gittest,fetchtest,fetchtest/assemble}`,
  SSH/backend fixtures, pack generators/indexing oracles, and all
  memfs/osfs/util/iofs users in breaking, migration, provenance, source, dep and LSP
  tests. Preserve hermetic loader roots and independent expected-value oracles.
- Transitive imports: pinned gitprov imports `github.com/sigstore/gitsign/pkg/git`,
  whose `verify.go` imports `github.com/go-git/go-git/v5/plumbing`. The same package
  is used by gitprov's signature fixtures. Replacing only pb's direct v6 imports
  leaves this route. Inspect the selected package and module closures rather than
  inferring linked Billy v5 packages merely from a dependency's go.mod.
- Remove direct/indirect module requirements and the
  `github.com/thegrumpylion/go-git/v6` replacement once no selected consumer needs
  them. Reconcile go.sum with the resulting graph, including platform/test paths.

This inventory is a starting set, not an exemption for imports found by the final
closure check. Include supported build tags and all six release platforms.

## Acceptance evidence

1. Source/import and resolved production/test dependency inventories show no
   go-git/go-billy package or fork; module requirements/replacements no longer retain
   them. Check external verification and fixture paths, not only the pb binary.
2. Every capability pb uses is implemented under its canonical contract, with
   applicable direct, race, platform, conformance and mutation evidence. Existing
   canonical verification debt remains explicit; this issue does not waive it.
3. `REQ-proxy-direct-fetch` remains enforced for every fetch, including probes:
   advertised identities and origin authority, snapshot/history semantics,
   cancellation/release and decoded-size-independent indexing memory. Preserve
   `TestPackIndexBounded` and `TestLiveWholeFetchBounded` as behavior oracles through
   replacement. The unresolved quantitative contract belongs to existing
   [pack receipt memory bound](../../../git-go/docs/issues/pack-receipt-memory-bound.md);
   one-pass receipt alone is insufficient. Do not narrow that issue or pb's bound.
4. The specific linked issues below are resolved with their stated regressions;
   preserved chunk 41 expected-red tests are not skipped or declared passing.
   Reconcile implementation-specific partial-write assertions with the stronger
   atomic file-tree contract without weakening existing-entry preservation.
5. Review release creation and repair independently before removing the hold.
   Preserve the audit's separate wrong-revision and incomplete-asset-set repair
   obligations; replacement does not establish their correctness. Publication
   must use the intended revision and complete expected asset set.

Specific obligations: [memory creation](billy-memory-exclusive-create.md),
[pack fork](go-git-fork-pin.md), [SSH lifetime](git-ssh-operation-lifetime.md),
[discovery](git-repository-discovery-boundary.md),
[cache origin](git-cache-origin-authority.md),
[fixture roots](git-fixture-root-ownership.md) and
[native volumes](native-volume-output-routing.md).

Registry credential-helper cancellation, sandbox failures and OCI cached-export
authenticity remain independent findings; Git replacement closes none of them.
On resolution, promote the lasting dependency/release rule to kept-current
documentation and enforcement, retarget the workflow comment, then delete this
issue and its index entry. No manual publication exception is implied by the
workflow hold applying only to automatic paths.
