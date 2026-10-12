# Cached Git configuration must not choose acquisition authority

Lands: feature-full chunk 47, when git-go-backed direct acquisition derives every destination from selected origin authority and altered-cache-origin regressions pass.

A local cache writer can edit a VCS repository's `origin` to another repository
with matching declaration/version. Current direct acquisition can use that
configuration for a new unsigned first use. Existing pins and required signer
policy still constrain acceptance; this is conditional origin substitution, not
a universal signature bypass. The causal route is recorded in sibling
`vscode-pb/docs/issues/deep-audit-findings.md`, the VCS-cache origin finding.

[Transport clients](../../../git-go/docs/specs/transport/clients.md) accept explicit
destinations for listing and fetch. [Transport carriers](../../../git-go/docs/specs/transport/carriers.md)
`REQ-ca-policy`, `REQ-ca-policy-origin` and `REQ-ca-policy-before` preserve indirect
address provenance and consent. pb must supply the authorized origin rather than
promote cache configuration into caller authority. This integration obligation
also follows pb `docs/specs/module-proxy.md` `REQ-proxy-direct-fetch`: the repositories
are caches, never sources of truth.

Verify cold and reopened caches with an altered remote, unchanged selected origin,
matching alternate version/declaration and permissive unsigned first use. Require
contact only with the authorized destination or a classified refusal, preserving
existing pin/signer checks and advertised-identity binding. Replacing the library
without changing authority assembly does not close this issue.
