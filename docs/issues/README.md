# Issue docs — deferred follow-ups

Tracked deferrals carrying a concrete `Lands:` trigger. On resolution, load-bearing rationale is promoted inline to the governing spec or test and the issue doc is deleted.

| slug | summary | Lands |
|------|---------|-------|
| [docker-desktop-live](docker-desktop-live.md) | GitHub Actions macOS and Windows runners lack a Linux-container Docker Desktop daemon, so live container-fallback tests skip there while native `sandbox` (`Seatbelt` / `AppContainer`) runs demanded | Banked live Docker Desktop verification log on macOS and Windows hosts |
| [git-go-v0.3.0-ssh-swap](git-go-v0.3.0-ssh-swap.md) | `internal/fetch` implements the Windows OpenSSH agent named-pipe dialer and merged agent/keyfile `AuthProvider` locally over `git-go@v0.2.0`, while Windows local `.git` / `.git-credentials` `filetree.OpenOS` support awaits `git-go`'s `v0.3.0` release | `github.com/greatliontech/git-go` `v0.3.0` release |
