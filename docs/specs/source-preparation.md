# Captured-source request preparation

This boundary prepares requests from explicit captured source trees, bound starting
files, optional binary descriptor artifacts and named job intent. The canonical
[generation contract](../../../vscode-pb/docs/specs/generation.md), particularly
“Input binding”, “Composition and provider identity” and “Targets and request
preparation”, governs composition. Acquisition, module/workspace discovery,
acceptance, transformations, plugin execution and publication are outside this
boundary. A supplied context represents completed resolution, not permission to
fetch or read other providers.

**REQ-source-context** (behavior): Each bound source context MUST retain its
identity and explicit provider identities. Provider trees contain root-relative
logical paths and captured source bytes; directory and archive subtree roots
grant no access to parents, host files or ambient registrations. Only bound
contexts participate in schema resolution. Source imports MUST resolve within
their own context; co-listed contexts and descriptor artifacts cannot repair
missing imports. Bundled standard sources are the only fallback.

**REQ-source-providers** (behavior): Input occurrences MUST retain identity before
path deduplication. Repeated selection of one file in one context and repeated
identical provider/context snapshots MUST identify one provider. Conflicting
snapshots under one identity MUST fail. Duplicate path declarations within a
provider tree MUST fail, even with equal bytes. Module-provider roots MUST reject
overlapping paths. Ordered loose-file roots MUST select the first root containing
a path; invalid selected source MUST fail rather than advancing lookup. Explicit
standard-path files MUST remain providers; bundled availability MUST NOT mask
them. Independent contextual providers and descriptor providers with overlapping
paths MUST collide even with equal content. All effective explicit paths in bound
contexts and the descriptor pool participate in collision checking, independently
of job target selection. Bundled standards participate only when actually used,
as one shared provider across contexts.

**REQ-source-targets** (behavior): Bound starts MUST name explicit source files
in their context and form a deduplicated union. Every source input MUST select at
least one start. Jobs MUST retain distinct starts, generation targets and required
import context. Omitted job targets select bound source starts; explicitly empty
targets MUST fail. Any descriptor-containing binding MUST require explicit job
targets, including an empty descriptor artifact. Explicit target patterns select
the union of matching bound source starts and descriptor-pool paths; unmatched
individual patterns are permitted, but the overall selection MUST be nonempty.
Targets MUST be lexically ordered before import expansion. Import expansion MUST
use the same boolean/pattern semantics as
[descriptor preparation](descriptor-preparation.md), including standard imports
and traversal through nonmatching imports.

**REQ-source-requests** (behavior): Only a selected job's targets and complete
required import closure MUST be compiled and validated. Unrelated invalid source
contents and unselected job intent MUST NOT expand compilation scope. Binary
targets MUST validate their closure in the explicit descriptor pool before
composition, without source or bundled repair. Each request MUST contain exactly
its own dependency-first closure, visiting roots lexically and imports in
declaration order. Source information and full options MUST be retained.
Named-job selection, opaque options, job attribution, absence of partial results
and request isolation MUST follow descriptor preparation's job/request contract.
All selected requests MUST validate before any collection is returned.

**REQ-source-option-authority** (invariant): Every option use MUST satisfy its
definition's declared metadata, including target and feature-lifetime restrictions,
irrespective of source declaration or provider order. This applies to ordinary
option fields, extensions and fields nested within option values. Retention
metadata and source-retention option values MUST remain in requests. Option-type
lookup MUST NOT add schema import edges or turn an acyclic declared schema into
an import cycle; actual declared import cycles MUST fail.
