# SSH greeting and agent cancellation

Lands: feature-full chunk 47, when direct listing/fetch uses git-go carriers and credential sources and both stalled-peer cases terminate with owned activity joined and the origin hold released.

The coordinator audit traced `source/direct` listing through the pinned go-git
handshake to `gossh.NewClientConn` after context-aware TCP dialing, without a
cancellation closer or connection deadline. A peer accepting TCP and withholding
its greeting retains the call and pb's origin lock. Separately, pb's Signers
callback reaches x/crypto's pipelined agent reply wait; closing the remote SSH
connection alone cannot release a stalled agent. These are source-derived faults,
not claimed executed hang reproductions. Evidence is in sibling
`vscode-pb/docs/notes/pb-audit-coverage.md`, “SSH authentication/handshake synchronous lifetime.”

Replacement features are git-go's
[Transport carriers](../../../git-go/docs/specs/transport/carriers.md), especially
`REQ-ca-bound-inputs`, `REQ-ca-idle`, `REQ-ca-ownership`, `REQ-ca-close` and
`REQ-ca-ssh-forms`, and [Credentials and server checks](../../../git-go/docs/specs/transport/credentials.md),
`REQ-cr-ssh-sources` and `REQ-cr-release`, under
[Operations](../../../git-go/docs/specs/contracts/operations.md)
`REQ-op-cancel-prompt`, `REQ-op-nothing-outlives` and `REQ-op-ends`.

Retain separate deterministic fixtures for a stalled greeting and an agent stalled
during key lookup/signing. Exercise each at its carrier or supplied-source boundary
and together through listing/fetch, covering cancellation and declared idle bounds.
Assert cancellation return, owned resource teardown/join, origin reacquisition and
preserved host verification. Borrowed shared agents must
remain open under `REQ-cr-release`; a fix cannot globally close caller-owned agents
or detach a blocked callback. Preserve agent restart, returned authentication errors,
successful authenticated listing/fetch and reuse of the borrowed shared agent.
These witnesses exercise the canonical carrier, credential and operation requirements
linked above; they do not establish a separate git-go design gap.

A stalled library-supplied agent exchange is distinct from an arbitrary caller
callback that never returns: `REQ-op-ends` expressly assumes caller functions return.
The [callback contract](../../../git-go/docs/specs/contracts/architecture.md)
requires declared cancellation and ownership duties and forbids detached callback
execution (`REQ-api-callback-contract`, `REQ-api-callback-join`). Do not turn that
caller duty into an exemption for the supplied agent source, or promise to forcibly
terminate arbitrary caller code.

Do not repair the old transport during the replacement pause. Registry credential
helpers are a different subprocess lifetime fault and remain independently tracked
in the coordinator audit.
