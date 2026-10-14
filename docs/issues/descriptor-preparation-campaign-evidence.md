# Descriptor preparation campaign attribution and completion

Lands: a gomutant regression over unchanged staged pb source inputs demonstrates
that the complete derived oracle for `genrequest.AllImports` merges its runtime
observations without `runtimeinputs: merge input 0 moved`; then remeasure the
descriptor-preparation targets and their uncapped remainder.

The descriptor-input boundary needs a complete attributable campaign over
`genrequest.AllImports`, `genrequest.MatchingImports`,
`genrequest.PrepareDescriptors`, `genrequest.compilePatterns`,
`genrequest.matchesAny`, `genrequest.prepareDescriptorJob`,
`genrequest.registerDescriptorExtensions` and `descriptorgraph.ProtoClosure`.
Preserve their full derived consumer oracles. Narrowing the oracle to the new
tests does not resolve the observation-merging failure.

The bounded run `4265b35a6e631509` measured staged tree
`1604bc0709fe7e78f569cb3afccbe89e6ccca88e` over base
`bbd844f893ec50e779402ecbc3d8a1b90a820fcc`. It used two workers, twelve candidates
per symbol, a thirty-second analysis budget per proof pass, a two-minute oracle
ceiling and a ten-minute command limit. The request functions retained 220 tests
across five packages; the raw descriptor traversal retained 240 across six.

Selection comprised 69 candidates: two for `AllImports`, one for
`MatchingImports`, six for `matchesAny`, and twelve for each other target. The
per-symbol cap excludes an additional population whose count the run did not
report. Fifteen candidate-completion ticks and eleven of twelve advertised
serial-full confirmation ticks preceded the deadline; ticks alone are not
retained verdicts. Three proof
passes exhausted their budgets with 227, 241 and 221 subjects unproven.

The only retained target was `AllImports`: two generated candidates, one discarded
statement deletion and one killed string-literal mutation. Its record was
machine-local, not committable: `runtime input observations could not be merged
for reuse: runtimeinputs: merge input 0 moved`, with 495 diverging inputs including
`cmd/pb`, `cmd/pb/build.go` and `cmd/pb/check.go`. No retained open survivor or
equivalence attestation exists. The other seven targets have no retained result
from this run; the 54 selected candidates without completion ticks and the
unretained results remain obligations alongside the uncapped remainder.

Reproduction uses an isolated worktree of the stated base with the descriptor
preparation changes staged, the selected godst wrapper on PATH, and:

```sh
mlock run gomutant run --staged --changed HEAD \
  --package github.com/greatliontech/pb/internal/plugin/genrequest \
  --package github.com/greatliontech/pb/internal/proto/descriptorgraph \
  --budget 12 --jobs 2 --analysis-budget 30s --oracle-timeout 2m --timeout 10m
```

The unchanged-input merge refusal is distinct from insufficient time to finish
the campaign. Fixing it does not establish results for unmeasured candidates;
finishing more execution does not make an unverifiable record committable.
The complete campaign must report attributable dispositions for its remaining
selection. Direct full checks and focused hand-mutant kills establish separate
evidence. Canonical contract/binding verification remains tracked in
`stipulator-execution-unavailable.md`; the earlier linked-descriptor consolidation
campaign remains in `request-construction-campaign-evidence.md`.
