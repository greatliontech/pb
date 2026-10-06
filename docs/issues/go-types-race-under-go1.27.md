# go1.27.1's go/types races under go/packages' concurrent loader

`internal/dep`'s TestPairReadsGoThroughTheDriver loads every package
of the module through go/packages with syntax and types. Under
go1.27.1 the race detector reports a read of an instantiated Named
type's right-hand side (`go/types/cycles.go`, `Checker.isComplete`)
against its write under the type's lock (`go/types/named.go`,
`Named.unpack`) from two root packages type-checked at once: every
fifteen-iteration process under `-race -count=15` reports it, on this
host and on the CI row. The earlier comparison under go1.26.6 was clean;
golang.org/x/tools v0.49.0 and v0.50.0 raced alike, with the conflicting
accesses in the standard library.

The module now selects Go 1.27.1. CI and Task use that selection, and the
race remains reproducible with:

```sh
mlock run env GOTOOLCHAIN=go1.27.1 go test -race ./internal/dep -run '^TestPairReadsGoThroughTheDriver$' -count=15 -timeout=20m
```

The current trace still names the read in `go/types/cycles.go:122` and the
write in `go/types/named.go:244`, reached through concurrent `go/packages`
loading. A passing non-race spec-witness run does not close this issue.
The test and race detector remain enabled; the toolchain upgrade does not
resolve the upstream concurrency fault.

The matching public report is [golang/go#81122](https://github.com/golang/go/issues/81122).
The proposed upstream correction is [CL 841585](https://go.dev/cl/841585).

An explicit local alternative is godst `go1.27.1-dst.13`, built from
`dc7839c95d483b16a340ec34896724b042149b54`, which carries its own fix. The rebuilt
distribution passed both type-checker race regressions for 100 iterations and
pb's fifteen-iteration reproducer; pb's full non-runner race suite and native
runner task also passed with that toolchain selected. It is installed in an
isolated prefix, not as the machine default, and CI still selects stock Go.
These results establish a usable local verification path, not an upstream fix
or a change to CI's selected toolchain.

Lands: when the toolchain selected for pb's normal development and CI checks
avoids the unsynchronized go/types access, and the fifteen-iteration reproducer
and required race-enabled suite pass with that selection.
