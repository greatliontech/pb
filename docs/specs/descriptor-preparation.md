# Descriptor-input request preparation

This contract governs schema/request preparation from explicitly supplied binary
descriptor artifacts and named job intent. The canonical
[generation contract](../../../vscode-pb/docs/specs/generation.md) governs operation
ownership, input binding, targets and transformations. Preparation produces
requests; it does not authorize plugin execution, perform transformations or
publish output. Callers must complete all applicable preparation before execution.
Mixed source/descriptor bindings additionally follow
[captured-source preparation](source-preparation.md); their binary closures retain
the explicit-pool authority defined here.

**REQ-descriptor-pool** (behavior): Inputs MUST decode as standard binary
`FileDescriptorSet` artifacts without format sniffing or source fallback. Artifact
identity identifies a selected artifact, not byte equality. Repeating one artifact
identity with identical bytes MUST be deduplicated; conflicting bytes for that
identity MUST fail. Distinct declarations of a protobuf path MUST fail even if
their descriptors agree or the path is unused. Duplicate declarations within one
artifact MUST also fail. Errors MUST identify the artifact or competing providers.
Decoding MUST NOT consult process-global extension registrations. Undecoded custom
option fields MUST retain their supplied wire representation; an ambient extension
with a conflicting type MUST NOT reinterpret or invalidate those fields.

**REQ-descriptor-targets** (behavior): Every selected job MUST supply explicit,
nonempty target patterns. Omission and an explicitly empty list MUST fail.
Patterns use the shared glob language and select logical protobuf paths by union;
individual unmatched patterns are allowed, but an empty overall selection MUST
fail. Repeated matches MUST NOT duplicate targets. Omitted/false import expansion
and an empty import-pattern list add no targets. True adds the entire transitive
closure, including standard imports; a pattern list adds matching imports without
stopping traversal through nonmatching imports. Starting targets MUST be ordered
lexically by logical path, then additional imports in dependency-first traversal
order, with roots visited in starting-target order and imports in declaration order.
For descriptor inputs, ordinary dependency declarations are visited first, then
option dependency declarations, each in its supplied list order. The two separate
lists do not supply a cross-list source ordering to reconstruct.

**REQ-descriptor-closure** (behavior): Selected targets MUST be linked and
validated with their complete import closures from the explicit pool alone.
Missing standard imports MUST fail just like other missing declarations; ambient
registrations, bundled standards, filesystem sources and modules MUST NOT repair
the pool. Unrelated invalid schema declarations MUST NOT expand linking scope.
The complete closure includes both `dependency` and `option_dependency` edges,
transitively through either kind, and rejects cycles involving either. A missing
option import MUST fail even if a linker could represent it as a placeholder.
Every `weak_dependency` index on a required descriptor MUST address an entry of
that descriptor's `dependency` list; negative and out-of-range indices MUST fail.
Weak imports remain required members of the explicit closure, not optional
permission to omit a declaration.
Every request MUST contain exactly its own required closure in dependency-first
order, irrespective of which other jobs are selected.

**REQ-descriptor-jobs** (behavior): Jobs MUST be selected by exact name; omission
of a selection selects all jobs, repeated names select once, and unknown names
or no selected jobs MUST fail. Semantic errors in unselected job intent MUST NOT
block selected jobs. A failure in any selected job MUST identify that job and
return no partial request collection. Pool decoding and collision failures apply
to the shared explicit inputs independently of job filtering.

**REQ-descriptor-request** (wire): Requests MUST preserve supplied descriptor
information, including options and source information, in job-local copies.
Mutation of one returned request MUST NOT affect another request or a subsequent
preparation from the same inputs. `file_to_generate` MUST contain selected targets;
`source_file_descriptors` MUST carry their descriptors in that same order.
`proto_file` MUST contain the complete job-local closure. Ordered opaque options
MUST be comma-joined as `parameter`, preserving duplicates and empty elements;
no options omits parameter, while one empty option supplies an empty parameter.
No compiler version, timestamp or environment information is added.
