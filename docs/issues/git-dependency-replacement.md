# Complete Git dependency replacement before release

Lands: `docs/plans/rederivation.md` Chunk 7, when the complete production and test dependency closure is free of `go-git` and `go-billy`, the `git-go` and stdlib `os`/`os.Root`/`io/fs` replacement integration carries full verification evidence across all six platforms, and `.github/workflows/create-release.yaml` is reviewed before automatic publication is re-enabled.

## Release prerequisite

`pb` MUST NOT publish any release tag or release assets until:

1. All production, fixture, and transitive `go-git` (`v5` and `v6`, including fork replacements) and `go-billy` imports are removed from `go.mod` and `go.sum` across all six target platforms (`{linux, darwin, windows} × {amd64, arm64}`).
2. `git-go` owns all local Git discovery/history reading (`breaking` baselines, `migrate` origin inference) and bounded remote `ls-remote` / selective fetch (`netrc` HTTPS + SSH agent/`known_hosts`, cancellable operation lifetimes, broken-nearer-marker refusal, and cache-independent origin authority).
3. Stdlib `os` / `os.Root` / `io/fs` + explicit in-memory overlays replace all `go-billy` usage (preserving exclusive atomic creation and destination-parent Windows volume routing).
4. `.github/workflows/create-release.yaml` is independently reviewed for tip verification and complete 6-platform asset attachment before lifting `if: ${{ false }}`.
