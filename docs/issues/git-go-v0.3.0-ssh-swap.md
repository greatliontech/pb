# Upgrade onto `git-go` `v0.3.0` (host SSH auth helpers and Windows `OSTree`)

Lands: `github.com/greatliontech/git-go` `v0.3.0` release

## Context

1. `pb/internal/fetch` assembles host SSH authentication — combining Unix `SSH_AUTH_SOCK` sockets, Windows OpenSSH agent named pipes (`\\.\pipe\openssh-ssh-agent` or `\\.\pipe\...` in `SSH_AUTH_SOCK`), and readable unencrypted `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` key files into a single deduplicated `golang.org/x/crypto/ssh` `PublicKeys(...)` `AuthMethod`, while filtering unrecognized post-quantum/custom host-key algorithm lines out of OpenSSH `known_hosts` files before `golang.org/x/crypto/ssh/knownhosts` parsing — over `git-go@v0.2.0`'s public `transport/ssh` (`AgentDialerFunc`, `ListAgentPublicKeys`, `AuthProviderFunc`) seams while `git-go` completes its in-progress `v0.3.0` API topology overhaul.
2. `git-go@v0.2.0`'s `lib/filetree/os_other.go` (`//go:build !unix`) stubs `filetree.OpenOS` with `"filetree: OSTree requires unix openat support on this build"`, failing `gitdir/init.go`, `gitdir/open.go`, `stores/worktree/fs`, `stores/index/file`, and `stores/credential/file/store.go` on Windows (`pb init` / `pb migrate` Git `origin` inference, `pb breaking --against <local-git-ref>`, `.git-credentials` store loading, and `gittest.InitRepoWithOrigin`). Per project verification rules, affected Windows tests are intentionally left unskipped so `portable (windows-2025)` and `Create Release` hold release tagging until `git-go@v0.3.0` ships `lib/filetree/os_windows.go`.

## Resolution

Once `github.com/greatliontech/git-go` tags `v0.3.0` with `lib/filetree/os_windows.go` (`OSTree` on Windows) plus `DefaultWindowsOpenSSHAgentPipe`, `WindowsPipeAgentDialer`, `NewHostSSHAgentDialer`, and `NewDefaultSSHAuthProvider`:

1. Upgrade `go.mod` to `github.com/greatliontech/git-go@v0.3.0` and verify the `windows-2025` CI job passes all local `.git` and `.git-credentials` tests.
2. Replace the local Windows named-pipe dialer and merged agent/keyfile `AuthProvider` in `internal/fetch` with `git-go`'s upstream helpers while preserving `pb`'s `SSHMatcherList` endpoint overrides (`<glob>[=[<user>@]<host>[:<port>]]`), post-quantum OpenSSH `known_hosts` compatibility, and existing hermetic SSH transport tests.
3. Delete this issue doc and its row in `docs/issues/README.md`.
