# Captured-source request preparation

This boundary prepares requests from explicit captured source trees, bound starting
files, optional binary descriptor artifacts and named job intent. The canonical
[generation contract](../../../vscode-pb/docs/specs/generation.md), particularly
“Input binding”, “Composition and provider identity” and “Targets and request
preparation”, governs composition. Acquisition, module/workspace discovery,
acceptance, transformations, plugin execution and publication are outside this
boundary. A supplied context represents completed resolution, not permission to
fetch or read other providers.

## Local-file binding

An explicit local-file binding supplies an absolute invocation CWD, local file
patterns and optional ordered include directories. It performs no module discovery
or remote acquisition. Directory/module/workspace inputs, acquired provider trees
and stdin are separate binding kinds. The canonical generation contract governs
their composition; a directory is not loose-file recursion shorthand.

Local file patterns use the in-house glob language and its escaping, with slash
separators. Each pattern must select at least one file. Unsupported matched file
types fail; `.proto` selects source and `.binpb` or explicit `binpb` selects binary
descriptors. There is no content-based fallback. Repeated spellings of the same
artifact identify one occurrence; distinct artifact paths retain distinct provider
identities even when bytes agree. Logical source paths are relative to include
roots, whereas descriptor filenames do not name their protobuf declarations.

Omitted include roots select invocation CWD. Explicit roots replace it, retain
their order and are invalid without effective loose-file inputs. A source must
belong to a selected root; its parent is not implicitly added. Root aliases are
normalized without changing logical paths underneath them. Imports use only these
captured roots and bundled fallback, without ambient module resolution.
An enclosing root without ordinary membership does not prevent a later explicitly
selected root from supplying that member. The first ordinary provider still wins;
invalid content there does not authorize falling through to a later provider.

Aliases in explicitly selected source-root paths are resolved. Discovered links
beneath those roots supply no source content, irrespective of target location or
absolute/relative link spelling. Globs do not select link entries or traverse
linked directories. Imports use ordinary-file members; absence of such a provider
is reported rather than reading a discovered link target. Explicit include roots
or input binding express cross-directory source relationships.
Explicitly naming a source file does not grant a source alias: the file must be an
ordinary member of a selected include root, with no in-tree link in its path.
A linked explicit source input fails during binding with an input diagnostic.
Explicit binary descriptor artifacts retain their separate selection semantics.

Capture retains source bytes without parsing them. Subsequent preparation reads
only the retained binding; filesystem edits neither refresh it nor cancel it.
The capture does not promise an atomic multi-file filesystem transaction or require
post-capture freshness checks. Only selected job closures are parsed and validated;
invalid contents in unrelated source files do not expand compilation scope.
Starting-file format classification does not restrict import filenames. Required
imports with names such as `types.inc` participate in the same ordered lookup.
File glob traversal visits only directories that can contain a matching path;
a matched directory does not itself authorize recursion.

## Native local-module binding

Native directory binding uses an absolute invocation CWD for relative input and
explicit workfile paths. Each input selects ancestor workfile discovery, an
explicit workfile, or workspace-disabled standalone resolution. Explicit selection
and disabling conflict. Missing or malformed selected configuration fails without
fallback. Discovery walks native ancestors only; sibling workfiles require explicit
selection. An ordinary `pb.yaml` identifies the nearest containing module. A
nonordinary discovered configuration marker fails rather than falling through to
an enclosing declaration. Containing-module discovery does not escape an enclosing
selected workspace to adopt an outer module.

The source module declaration retains the `module`, `deps` and `replace` fields
of [the module-file contract](module-file.md). Workfiles use `use` and optional
`replace`; module/version replacement pairs use `module@version`. The canonical
[workspace model](../../../vscode-pb/docs/notes/product-model.md#workspace-membership-and-local-substitution)
governs resolution: members and replacements may name external directories,
relative paths retain their declaring-file anchor, and absolute paths retain their
native locations. This source projection introduces no combined authoring schema.
Separate authoring configuration is retained as source content without activation.

Every selected workspace member contributes to shared dependency selection, even
when only one member supplies starting files. Invalid participating manifests fail;
unrelated invalid protobuf contents remain outside selected job compilation.
Module membership is checked against the nearest containing declaration, including
nested modules. Subdirectory inputs select the containing module's own sources,
without implicit subdirectory narrowing. Workspace-only inputs require explicit
workspace scope or a module selector. Individual input `files` patterns must each
match. Binding-level include roots do not apply to module inputs.

Repeated selections of the same canonical workfile share one prepared source
context; repeated standalone selections of the same canonical module root also
reuse one context. Workspace-disabled selection is distinct from selection with
an active workspace, even when that workspace contains only the same module.
Different workfiles remain distinct contexts even when their members or bytes
coincide. Explicit root aliases resolve before identity
comparison. Ordinary-member capture excludes nested module subtrees, including
those carrying nonordinary module markers, and never follows discovered links.
Only graph-reached effective replacement directories are captured; unused or
overridden targets need not exist. Workfile replacements override member
replacements; dependencies' replacement declarations do not propagate. Portable
absolute replacement spellings retain their absolute meaning during decoding;
host applicability is required only when an effective replacement is reached.
An unavailable host path then fails clearly rather than becoming a local relative
path. Declaration shape remains eagerly validated.
UNC directory spellings retain their `//server/share` volume before native path
cleaning; parent traversal in the remaining path cannot escape that share.
Server and share components must be present and cannot be `.` or `..`.
Windows device-path prefixes are not UNC server/share declarations.
UNC selection requires a Windows host, even where another host treats a leading
double slash as an absolute local path. Workspace members and explicitly selected
roots require host applicability before capture; inactive replacement declarations
retain the reached-only rule.

Acquisition requires an explicitly supplied authority for each selected source
context. Discovery does not substitute a legacy session, generation lock or
source-author policy, and itself creates no acceptance records. The authority's
acceptance and verification obligations remain those of the canonical generation
contract. After binding, request preparation uses retained sources without further
filesystem or authority reads. Capture requires stable inputs during the call,
without promising an atomic multi-file filesystem transaction.

## Captured-context preparation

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
provider tree MUST fail, even with equal bytes. Explicitly supplied source schemas
MUST participate in collision checking regardless of filename suffix, as MUST all
descriptor-pool declarations and module/include-root `.proto` schema providers.
Independent contextual schema providers with overlapping paths MUST collide even
with equal content, independently of job target selection.

Other ordinary members captured from module directories or loose-file include
roots are initially incidental import candidates, not schema declarations merely
by their presence. Unused incidental members MUST NOT create schema collisions.
Explicitly binding one as a start MUST resolve any provider ambiguity and claim
its schema-provider identity before path deduplication and job selection. A bound
non-`.proto` start MUST NOT be refused or remain incidental because of its suffix.
Its conflicts with other explicit contextual schemas or descriptor declarations
MUST fail even when no selected job targets that start.

An incidental candidate required by an import MUST resolve within its context.
Ambiguous unordered module providers MUST fail when the candidate is explicitly
bound or imported. Ordered loose-file roots MUST select the first root containing
an ordinary-file provider; invalid selected source MUST fail rather than advancing
lookup. Distinct contextual providers actually supplying an incidental schema
path MUST collide on composition. Explicit standard-path files MUST remain
providers; bundled availability MUST NOT mask them. Bundled standards participate
only when actually used, as one shared provider across contexts.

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
