# Issue docs — deferred follow-ups

Tracked deferrals carrying a concrete `Lands:` trigger. On resolution, load-bearing rationale is promoted inline to the governing spec or test and the issue doc is deleted.

| slug | summary | Lands |
|------|---------|-------|
| [docker-desktop-live](docker-desktop-live.md) | GitHub Actions macOS and Windows runners lack a Linux-container Docker Desktop daemon, so live container-fallback tests skip there while native `sandbox` (`Seatbelt` / `AppContainer`) runs demanded | Banked live Docker Desktop verification log on macOS and Windows hosts |
| [connectrpc-rust-buffa](connectrpc-rust-buffa.md) | `connectrpc/rust` generates code referencing `anthropics/buffa`, which `pb-plugins` does not currently mirror | User decision (authorized indefinite deferral) |
| [connectrpc-rust-v0.9.0-glibc](connectrpc-rust-v0.9.0-glibc.md) | `connectrpc/rust:v0.9.0` in `pb-plugins` was published glibc-linked before static musl builds landed; tag immutability leaves `v0.9.0` as published until upstream's next version unless waived | User decision (authorized indefinite deferral) |
| [lockless-resolution-unpinned](lockless-resolution-unpinned.md) | Upstream Swift/Dart plugins without committed lockfiles resolve dependencies at catalog build time unless `pb-plugins` maintains per-version lockfiles | User decision (authorized indefinite deferral) |
| [git-go-v0.3.0-ssh-swap](git-go-v0.3.0-ssh-swap.md) | `internal/fetch` implements the Windows OpenSSH agent named-pipe dialer and merged agent/keyfile `AuthProvider` locally over `git-go@v0.2.0` while `git-go` completes its `v0.3.0` topology overhaul | `github.com/greatliontech/git-go` `v0.3.0` release |
