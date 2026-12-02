# Swap local host SSH agent dialer and merged auth provider onto `git-go` `v0.3.0`

Lands: `github.com/greatliontech/git-go` `v0.3.0` release

## Context

`pb/internal/fetch` assembles host SSH authentication — combining Unix `SSH_AUTH_SOCK` sockets, Windows OpenSSH agent named pipes (`\\.\pipe\openssh-ssh-agent` or `\\.\pipe\...` in `SSH_AUTH_SOCK`), and readable unencrypted `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` key files into a single deduplicated `golang.org/x/crypto/ssh` `PublicKeys(...)` `AuthMethod`, while filtering unrecognized post-quantum/custom host-key algorithm lines out of OpenSSH `known_hosts` files before `golang.org/x/crypto/ssh/knownhosts` parsing — over `git-go@v0.2.0`'s public `transport/ssh` (`AgentDialerFunc`, `ListAgentPublicKeys`, `AuthProviderFunc`) seams while `git-go` completes its in-progress `v0.3.0` API topology overhaul.

## Resolution

Once `github.com/greatliontech/git-go` tags `v0.3.0` with `DefaultWindowsOpenSSHAgentPipe`, `WindowsPipeAgentDialer`, `NewHostSSHAgentDialer`, and `NewDefaultSSHAuthProvider`:

1. Upgrade `go.mod` to `github.com/greatliontech/git-go@v0.3.0`.
2. Replace the local Windows named-pipe dialer and merged agent/keyfile `AuthProvider` in `internal/fetch` with `git-go`'s upstream helpers while preserving `pb`'s `SSHMatcherList` endpoint overrides (`<glob>[=[<user>@]<host>[:<port>]]`), post-quantum OpenSSH `known_hosts` compatibility, and existing hermetic SSH transport tests.
3. Delete this issue doc and its row in `docs/issues/README.md`.
