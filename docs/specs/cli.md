# pb — command-line interface and platform guarantees

`pb` ships as a single static `CGO_ENABLED=0` pure-Go binary across six first-class platforms (`linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`) with zero `go-git`, `go-billy`, FUSE/ProjFS/FSKit mount, or cloud-KMS SDK dependencies.

## Platform and dependency closure guarantees

**REQ-cli-platform-pure-go** (structural): `cmd/pb` MUST compile with `CGO_ENABLED=0` across `{linux, darwin, windows} × {amd64, arm64}` with zero direct or transitive imports of `github.com/bufbuild/protocompile/*`, `github.com/go-git/*`, `github.com/go-billy/*`, `github.com/hanwen/go-fuse/*`, `github.com/greatliontech/projfs-go`, `github.com/greatliontech/fskit-go`, `github.com/sigstore/*`, or cloud KMS SDKs.

## Command surface, target defaults, and flags

**REQ-cli-command-surface** (behavior): `pb` MUST expose the complete command surface — `pb init [<module-path>]` (writing a canonical `pb.yaml` in `.`, deriving `<module-path>` from Git `origin` when omitted, and failing if `pb.yaml` already exists), `pb migrate [--dir <dir>]`, `pb build [--retain-options]`, `pb generate [--job <name>...] [--all-jobs]`, `pb lint [--fix] [--format <text|json>]`, `pb breaking [--against <ref>] [--format <text|json>]`, `pb check [--against <ref>] [--format <text|json>]`, `pb fmt`, `pb test`, `pb export <dir>`, `pb convert`, `pb ls-files`, `pb dep {get, update, tidy, download, verify, graph, why}`, `pb plugin {build, push}`, `pb lsp`, `pb clean [--modcache] [--plugincache]` (removing unused or selected module/plugin cache state while respecting active `ocifs` and origin locks, defaulting to both caches when neither flag is given), `pb version`, and `pb completion {bash, zsh, fish, powershell}` — supporting `--config <path>` for explicit `pb.yaml` configuration overrides, repeatable `-I` / `--include <dir>` include roots, and `--locked` to reject missing or out-of-date `pb.lock` pins in CI.

**REQ-cli-default-targets** (behavior): Absent explicit target arguments, `pb fmt` MUST target `.` (the current directory subtree), while `pb build`, `pb generate`, `pb lint`, `pb breaking`, `pb check`, `pb test`, `pb export`, and `pb ls-files` target the enclosing module (or all `use` members when invoked at a `pb.work` root, or `.` under `-I` in manifest-free mode), writing primary command output to stdout, diagnostics/errors to stderr, and exiting `0` on success and non-zero on failure.
