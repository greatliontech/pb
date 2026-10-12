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
