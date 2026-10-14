# Spec verification blocked by verifier resource behavior

Lands: when a repaired Stipulator completes pb's canonical check on the active
toolchain without memory-degraded witness processes or cancellation during
discovery, including the contract and binding updates from source-scope and
standalone module-replacement work.

Stipulator discovery on this corpus can retain a multi-gigabyte peak and delay
witness execution enough to require cancellation. A stock-Go pass initially
refused package processes based on its memory estimate; a bounded-memory retry
completed, but a later godst pass again stalled in discovery and was cancelled.
Those cancelled or degraded runs establish no passing verdict.

The user has authorized direct verification while the verifier is repaired.
Run the project's formatting, module tidiness, build, vet, cross-build, full
non-runner race suite and native-runner tasks directly, with focused regression
and property tests for changed behavior. Use the explicitly selected godst
toolchain for the known go/types race; do not change the machine default or
disable the race detector. Preserve independent review and manually check the
affected contract/enforcement correspondence.

Do not disable or weaken `task check`, alter its policy to pass, forge witness
records, or describe direct tests as a completed spec gate. After verifier repair,
compile the amended corpus, author/refresh the affected bindings and consent
records, execute the required witnesses, and run the canonical gate. Existing
mutation-campaign obligations remain separate and are not closed by this waiver.

The source-scope amendment changes the compilation/import-satisfaction meaning in
generation, module resolution, build, export, checks and LSP. Reconcile their
existing claims and the new witnesses `compile.TestSourceScopeProperty`,
`compile.TestScopeKeepsOnlyReachableSource`, `dep.TestGenSelectsSchemaBeforeCompilation`
and `lsp.TestUnreachableDependencySourceKeepsLint` against the actual requirement
clauses before refreshing consent. Passing their direct runs does not update
the verifier's records by itself.

The module-replacement extension also needs `REQ-modfile-replacements` bound to
its implementation and the module/workspace/dependency/editor witnesses, plus
updated schema/emission and root/LSP claims. Relevant new witnesses include
`workspace.TestStandaloneModuleDirectoryReplacement`,
`workspace.TestWorkfileOverrideSuppressesMemberReplacement`,
`dep.TestModuleReplacementKeepsSourceAndAuthoringContext`,
`dep.TestDependencyModuleReplacementsAreNotInherited`, and
`lsp.TestModuleReplacementSiblingNavigationAndOverlay`. The module-file round-trip
property and fuzz seeds now include replacement declarations.

Workspace composition adds `REQ-work-replace-composition`, with
`workspace.TestMemberReplacementComposition`,
`workspace.TestMemberDirectoryAnchorsProperty` and
`dep.TestWorkspaceComposesAbsoluteAndRelativeMemberReplacements` as new witnesses.
Refresh the module-replacement authority claims alongside this requirement;
the earlier member-inactive rule is deliberately replaced.

The adjacent descriptor-authority correction adds `REQ-env1-schema-authority`;
reconcile its implementation and `env1.TestRuntimeFamilyUsesSelectedSchema`
property witness as part of restoring contract verification.

This deferral concerns verification-tool execution, not a failure of pb's direct
tests. The verifier repair is being handled separately by the user; changing
Stipulator is not part of the source-scope correction.

Prepared local-module binding also requires canonical contract and binding
verification for `REQ-source-providers`, `REQ-source-targets`,
`REQ-modfile-identity`, `REQ-modfile-replacements`, `REQ-work-replace`,
`REQ-work-replace-composition` and `REQ-work-replace-names`. Reconcile the explicit
start promotion and incidental-provider distinction, reachable-only replacement
availability, and original-or-source fork declaration rules with
`genrequest.BindLocalModules`, `genrequest.CaptureModuleTree`,
`genrequest.PrepareSources` and their module-binding, provider-classification and
special-file witnesses. Direct verification does not refresh requirement pins or
bindings. Production source-context acceptance authority remains in feature-full
chunk 48.2.2.2.2.3; native discovery with injected authority does not establish
production acquisition or persistence.

Native discovery additionally requires reconciliation of `REQ-work-schema`,
`REQ-work-emission`, `REQ-work-replace-names`, `REQ-work-membership`, and the native
local-module section of `source-preparation.md` with `BindNativeModules` and its
configuration/path helpers. Witnesses include
`TestNativeModulesWorkspaceReuseAndSnapshot`,
`TestNativeModulesExplicitExternalAndDisabled`,
`TestNativeModulesReplacementAnchorsAndReachability`,
`TestNativeModulesDistinctSelectionsAndAliases`,
`TestNativeModulesDiscoveryRefusals`,
`TestNativeModulesNestedMarkerAndCancellation`,
`TestNativeModulesNearestWorkspaceBoundary`,
`TestNativeModulesSelectionUnionProperty`,
`TestNativeModulesTransitiveAuthorityAndLocalReplacement`,
`TestNativeModulesWorkspaceRequirementUnion`, `TestNativeModulesEmptyWorkspace`,
`TestNativeModulesReplacementHostApplicability`,
`TestNativeManifestPortableAbsoluteVolume`, `TestNativeConfigUNCNormalization`,
and `TestNativeModulesUNCDoesNotConsumeLocalSentinel`. The shared mapping-reader
nil boundary is witnessed by `contractfile.TestMappingNilNodes` and the native
empty-workfile test. Reconcile the canonical external/absolute workspace path
contract without inferring conformance of legacy workspace parsing/emission from
the new native decoder. Direct checks do not refresh consent, pins or bindings.

OCI override extraction cleanup also retains canonical verification debt:
reconcile `oci.TestAcquireOverrideFailureCleanup` and the strengthened
`oci.TestAcquireOverride` cleanup assertions with the override acquisition claims
when canonical execution resumes. Direct OCI race checks and targeted mutation
probes do not refresh those records. Exact-candidate campaign evidence remains
separately tracked in `oci-override-campaign-evidence.md`; the isolated OCI
candidate does not include the paused create-only publication implementation.

Request-construction consolidation also needs its contract/enforcement claims
reconciled with `descriptorgraph.Topological`, the revised `genrequest.Build`
and `genrequest.Targets` boundaries, and
`genrequest.TestStandardDescriptorRequest`. Direct tests and targeted invariant
probes do not refresh these records. Complete derived-oracle campaign evidence
remains separately tracked in `request-construction-campaign-evidence.md`.

Descriptor-input preparation adds `REQ-descriptor-pool`,
`REQ-descriptor-targets`, `REQ-descriptor-closure`, `REQ-descriptor-jobs` and
`REQ-descriptor-request`. Reconcile these with `genrequest.PrepareDescriptors`,
`genrequest.TestPrepareDescriptors`, `genrequest.TestPrepareDescriptorsFailures`,
`genrequest.TestPrepareDescriptorsStableRoots` and
`genrequest.TestPrepareDescriptorsGraphProperty`, together with
`genrequest.TestPrepareDescriptorsSuppliedTypes`. Direct race tests and targeted
mutation probes do not create binding claims or establish canonical verification.
Isolated decoding and complete descriptor-edge integrity also require
`genrequest.TestPrepareDescriptorsIsolatedDecode`,
`genrequest.TestPrepareDescriptorsOptionClosure`, and
`genrequest.TestPrepareDescriptorsWeakImports` against
`descriptorgraph.ProtoClosure` and the preparation boundary. The graph property
includes nonlexical ordinary/option-import orders and weak-import metadata.
Selected-closure extension identity is additionally witnessed by
`genrequest.TestPrepareDescriptorsExtensionIdentity`: file-level and nested
declarations share a job-local extendee/number registry without broadening
validation to unrelated pool files or sibling jobs.

Captured-source preparation adds `REQ-source-context`, `REQ-source-providers`,
`REQ-source-targets`, `REQ-source-requests` and `REQ-source-option-authority` in
`docs/specs/source-preparation.md`. Reconcile their claims with
`genrequest.PrepareSources`, contextual provider indexing, declared-closure
parsing/linking and option-definition bootstrap. Witnesses include
`TestPrepareSourcesProviderIdentityProperty`, `TestPrepareSourcesGraphProperty`,
`TestPrepareSourcesContextAndDescriptorSeparation`,
`TestPrepareSourcesOrderedRootsAndStandards`,
`TestPrepareSourcesClosureAndIsolation`, and
`TestPrepareSourcesDefaultsAndFailures` in `internal/plugin/genrequest`.
Descriptor override scope, acyclic helper imports, true cycle refusal and complete
option metadata additionally require `TestPrepareSourcesUnimportedDescriptorOverride`,
`TestPrepareSourcesDescriptorOverrideImportsHelper`,
`TestPrepareSourcesDescriptorHelperOptionSemantics`,
`TestPrepareSourcesDeclaredCyclesFailWithoutDeadline`,
`TestPrepareSourcesOverrideOptionTargets`,
`TestPrepareSourcesRecursiveOptionMetadata` and
`TestPrepareSourcesCustomFeatureMetadata`. Reconcile the shared `selectedJobs`,
`descriptorPool` and `prepareTargets` enforcement with descriptor-input claims
without changing source-specific target defaults. These claims cover captured
bytes and supplied resolution identities; concrete input-binding/acquisition
adapters remain required by `generation-target-policy.md`.
The bounded captured-source campaign's completion obligation is separately
tracked in `source-preparation-campaign-evidence.md`; its deadline is not a
canonical verification verdict or an observed attribution refusal.
