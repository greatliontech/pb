# Generation target-policy reconstruction

Lands: feature-full chunk 48, canonical generation request preparation.

The authoritative [generation contract](../../../vscode-pb/docs/specs/generation.md),
"Targets and request preparation", permits unmatched individual patterns,
requires nonempty overall targets, and includes standard imports under
`include_imports: true` without a WKT switch. Pattern-list `include_imports`
adds matching imports while traversal continues through unmatched imports.
"Descriptor inputs" requires
explicit job targets and complete descriptor-pool import closure.

Existing `genrequest` selection rejects every unmatched pattern, admits empty
default targets, retains repeated roots as targets and excludes well-known
imports unless `IncludeWKT` is set; pattern-list import expansion is unavailable.
`dep.Gen` applies legacy selection before
compilation. The shared descriptor traversal preserves this policy; it neither
implements canonical selection nor validates competing providers. These gaps
require generation reconstruction, separately from policy-neutral consolidation.

The canonical "Descriptor transformations and CEL" section applies declared
file selectors within the job's descriptor closure, imports included, without
adding targets. `genrequest.applyOverrides` instead skips every file identified
by `wellKnown`, even when a declared rule matches it. A job importing a standard
descriptor and declaring a matching file-option assignment therefore silently
omits that assignment. This exclusion predates the traversal consolidation;
request reconstruction must remove it and witness matching standard imports
receiving job-local transformations without changing the original schema.

Reconstruction must retain distinct starts, selected targets and descriptor
context, with job-local closure and transformations. Validate provider collisions
before selection deduplication; equal paths from distinct providers cannot be
silently merged. Cover source and standard descriptor inputs, repeated selection
within one context, and explicit descriptor targets. Response insertion assembly
belongs to the plugin-response boundary, not schema ordering.

## Consumer integration

The [captured-source preparation contract](../specs/source-preparation.md) covers
explicit context/provider snapshots, ordered include-root lookup, source starts,
mixed descriptor bindings and named request intent. The remaining source work in
chunk 48.2.2 must complete local module/workspace source authority and caller
integration, and connect independent published contexts to those snapshots,
retaining context identity, explicit standard paths and acceptance ownership.
Complete binding dispatch must implement locator/file-glob
classification, directory/archive subtree capture, input `files` selectors and
include-root/default-CWD binding without ambient lookup. Acquisition requiring
Git/Billy capabilities remains dependent on chunk 47; byte/provider preparation
does not. These are still required canonical behaviors, not implied by accepting
already-captured source trees.

The concrete adapter obligations are divided into explicit binding kinds:

1. Native local-file binding (48.2.2.2.1): file/glob source and descriptor capture,
   ordered includes and CWD defaults, rooted reads and retained bytes consumed by
   named request preparation.
2. Local directory/module/workspace binding (48.2.2.2.2): normal discovery,
   module/scope/files selectors, working-tree source and source-owned acceptance.
3. Published and directory/archive provider acquisition (48.2.2.2.3): independent
   resolution, bounded extraction/subtree access, provenance and acceptance gates.
4. Complete binding dispatch (48.2.2.2.4): structured records, stdin descriptors,
   replacement of declared inputs/includes, composition across these binding kinds
   and snapshot reporting for canonical callers.

Each numbered adapter obligation lands in its corresponding numbered
sub-chunk above; the issue remains open until canonical callers and transformations
also satisfy their existing close-out conditions. A local-file preparation API
does not establish published-module or workspace completion.

Canonical verification of the local-file contract and its filesystem witnesses
remains subject to `stipulator-execution-unavailable.md`; direct checks and manual
contract correspondence do not update verification records. The source-preparation
campaign close-out must include this adapter's derived oracles as well as the
captured-context boundary.

Native module/workspace discovery and decoding feed `BindLocalModules` and the
returned binding's `Prepare` method through `BindNativeModules`. This covers
ancestor discovery, explicit workfiles, workspace-disabled selection, external
members, module/scope/files selection, context reuse, retained working-tree bytes
and reached-only local replacements. Existing source-only module/workspace fields
remain strict; no combined authoring schema or automatic job activation is added.
Portable drive and UNC volumes retain their identity without host-local rebasing.

Production source-context acquisition and persistence remain in 48.2.2.2.2.3;
native binding currently requires an explicitly injected authority. Complete
caller integration, mixed adapters and snapshot reporting remain in
48.2.2.2.2.4. Published/archive and binding-dispatch obligations retain their
numbered landing chunks above. Their native source adapters must
preserve canonical ordinary-member selection and explicitly selected root aliases;
explicit source-file spelling does not introduce a target-alias mechanism.

At the 48.4 evidence close-out, execute `TestLocalFilesWindowsPipeRejected` and
the source-membership/alias regressions on Windows and retain their results.
Linux execution and six-target cross-compilation do not establish Windows runtime
behavior. The existing [Docker Desktop platform issue](docker-desktop-live.md)
tracks separate live runner coverage and does not discharge this native-source
witness; these source tests require no Docker daemon.
Also execute `TestNativeConfigUNCNormalization`,
`TestNativeManifestPortableAbsoluteVolume` and the native module-context witnesses
on Windows at that gate. Cross-compilation establishes compilation alone; UNC
normalization tests require no live share, and the host-inapplicable sentinel
witness applies only on non-Windows hosts.

The descriptor preparation API has its own contract in
`docs/specs/descriptor-preparation.md`. Source-context integration lands in
feature-full chunk 48.2.2; canonical operation callers land in 48.2.3, and
transformations in 48.3. The issue closes only with all target-policy and
transformation obligations enforced through the canonical operation.

The current command and preparation boundaries cannot express the canonical
operation. `cmd/pb/generate.go` rejects positional inputs and loads a module/workspace
session before generation. `internal/dep/dep.go`'s `Session.GenFile` reads the
resolution-root definition. `internal/plugin/genfile/genfile.go` parses a legacy
`plugins` list, boolean import expansion and `include_wkt`, without independent
input binding or named jobs. Its encoder and migration consumers emit that same
public format. Replacing selection inside these entries alone would leave
descriptor targets and canonical input/context ownership unavailable, and would
give an obsolete configuration new semantics instead of rejecting it.

The schema boundary also needs reconciliation before composition:
`internal/proto/modfiles/modfiles.go`'s `Module.Protos` removes explicit standard
paths before `compile.Providers` builds its path index. Flattening independent
contexts into that module list loses their provider identity; a downstream
path-deduplicating descriptor traversal cannot restore it. Canonical preparation
must retain explicit providers, use the bundled provider only on fallback, and
keep descriptor-pool closure independent of source lookup. A path-only target
resolver is valid only after this contextual collision judgment.

The coordinator's generation contract explicitly authorizes replacement of the
old interface, including clear rejection of obsolete forms and preservation of
retained acceptance records. This is not a request for compatibility adapters.
The local generation contract still specifies the old format and selection rules;
its affected consumer contracts and enforcement claims must be reconciled when
replacing the operation callers. This does not block the independently usable
descriptor preparation boundary. Pure descriptor traversal and target selection
do not themselves require Git/Billy replacement, but source acquisition
and filesystem integrations must retain their own resolution and acceptance
guarantees rather than introducing substitute stubs.
