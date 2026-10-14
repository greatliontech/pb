# Published fork declaration validation in acquisition callers

The contract in workspace.md REQ-work-replace permits an explicit replacement
`X: Y@v` to declare either X or Y. Any unrelated declaration fails. Acquisition,
verification, provenance, acceptance and reporting retain the actual Y@v source
identity. Validation belongs to each required-to-source relationship: acquiring
Y@v once for X does not authorize that declaration for an unrelated requirement.

The prepared generation binder validates that relationship, including cached
source reuse. The production source acquisition caller must also admit the
original declaration without relabeling the source or weakening verification.
Legacy acquisition still imposes source-path-only declaration validation; it
cannot be wired into this boundary unchanged. Verify both permitted declarations,
unrelated mismatches, cached cross-role uses and source-identity retention through
the actual acquisition and acceptance implementation.

Lands: feature-full chunk 48.2.2.2.2.3, production source-context acquisition authority.
