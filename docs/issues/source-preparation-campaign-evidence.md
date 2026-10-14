# Captured-source preparation campaign completion

Lands: feature-full chunk 48.4, captured-source preparation campaign close-out.

The captured-source preparation boundary still needs retained, attributable
mutation dispositions over its complete derived consumer oracles. Completion
requires records for `genrequest.PrepareSources`, `genrequest.sourceClosure`,
`genrequest.compileSourceClosure`, `genrequest.linkSourceGraph` and
`genrequest.interpretSourceGraph`, with every surviving candidate strengthened or
justifiably dispositioned. The complete close-out also covers the other executable
source-preparation changes: provider indexing, job preparation, option-source
adapter methods and shared job/pool/request helpers. Existing descriptor campaign
obligations remain tracked separately in `descriptor-preparation-campaign-evidence.md`.

The bounded run `cbd296b77cf26483` selected twelve candidates for each of the five
named functions: sixty candidates total. It retained the full derived oracle of
237 tests across `cmd/pb`, `internal/dep`, `internal/lsp`, `internal/migrate` and
`internal/plugin/genrequest`. It measured staged tree
`c55653586d5d078892d8301ef5c9f6f0a90c59ac` over base
`c834c95754d576cc00e8ae7b6bc688fc39b21cfb` with godst `go1.27.1-dst.13`, two
workers, a thirty-second analysis budget, a two-minute per-oracle ceiling and a
ten-minute command limit. The verification environment supplied no real Docker
CLI or daemon; the full derived oracle was not replaced with focused tests.

The freshness pass exhausted its thirty-second budget with 242 subjects unproven.
All 35 advertised coverage-probe batches completed. Eight candidate-completion
ticks followed, all under `PrepareSources`, before the command deadline. The
ending report banked zero target records in both repository and machine-local
layers, with zero retained kill or survivor verdicts. A completion tick is not a
retained verdict; the eight ticks do not establish eight kills. The other 52
selected candidates had no completion tick. The per-symbol cap also leaves an
uncounted population outside the bounded selection.

No runtime-input merge or attribution refusal was reported by this run. Its
demonstrated limits are exhausted analysis and execution budgets, not evidence of
the earlier descriptor campaign's observation-merging failure. Repeated unchanged
bounded runs are not a substitute for completing and retaining the measurement.

Reproduce in an isolated candidate at the stated base, with its source changes
staged, an enforced godst wrapper first on PATH and Docker unavailable:

```sh
mlock run gomutant run --staged --changed HEAD \
  --package github.com/greatliontech/pb/internal/plugin/genrequest \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.PrepareSources \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.sourceClosure \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.compileSourceClosure \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.linkSourceGraph \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.interpretSourceGraph \
  --budget 12 --jobs 2 --analysis-budget 30s --oracle-timeout 2m --timeout 10m --json
```

The closing campaign must retain the complete derived oracles, finish the scoped
selection and measure the uncapped remainder and other changed functions. Direct
race checks and hand-mutant kills remain separate evidence. Canonical contract
and binding verification remains tracked in `stipulator-execution-unavailable.md`.

## Native local-file adapter

Run `70487a6065a13572` selected eight candidates for each of six symbols:
`CaptureLocalFiles`, `localMatches`, `selectLocalRoot`, `directoryPatterns`,
`readMemberFile` and `openLocalRead`, all in `internal/plugin/genrequest`.
The selection was 48 candidates, retaining the full derived oracle of 256 tests
across `cmd/pb`, `internal/dep`, `internal/lsp`, `internal/migrate` and
`internal/plugin/genrequest`. It measured isolated staged tree
`a5cb4968af775466a95b165a400c45a5bfbfc10d` over base
`607271563c2bb518ea2f3230856b0d8ea725a05d`, excluding the paused create-only
publication work. Godst was enforced through a PATH wrapper, with no real Docker
CLI or daemon, two workers, a thirty-second analysis budget, two-minute oracle
ceiling and ten-minute command limit.

The analysis budget expired with 262 subjects unproven. All 36 advertised
coverage-probe batches completed. Eight candidate-completion ticks belonged to
`CaptureLocalFiles`, followed by two of three serial-full confirmations. The
command deadline ended that target before retention: zero repository records,
zero machine-local records, zero retained kill or survivor verdicts. The other
40 selected candidates had no completion tick. Eight ticks do not establish
eight kills. Candidates beyond the per-symbol cap and the other changed adapter
functions remain outside this bounded selection; that remainder was not counted.

Reproduce under the same enforced toolchain and no-Docker environment:

```sh
mlock run gomutant run --staged --changed HEAD --toolchain local \
  --package github.com/greatliontech/pb/internal/plugin/genrequest \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.CaptureLocalFiles \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.localMatches \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.selectLocalRoot \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.directoryPatterns \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.readMemberFile \
  --symbol github.com/greatliontech/pb/internal/plugin/genrequest.openLocalRead \
  --budget 8 --jobs 2 --analysis-budget 30s --oracle-timeout 2m --timeout 10m --json
```

At the existing 48.4 landing gate, retain attributable dispositions for this
selection and measure the uncapped adapter remainder with the full derived
oracles. The demonstrated interruption is an exhausted command budget, not an
observed oracle-merge defect. Repeating the same interrupted budget alone does not
discharge the obligation.

## Prepared module binding and ordinary-member classification

Run `84b9d6160d1bf3e3` selected eight candidates each for `BindLocalModules`,
`resolveModuleContext`, `CaptureModuleTree`, `indexSources`, `PrepareSources`
and `CaptureLocalFiles`: 48 candidates over the complete derived oracle of 279
tests across `cmd/pb`, `internal/dep`, `internal/lsp`, `internal/migrate` and
`internal/plugin/genrequest`. The isolated staged tree was
`385ba18964aed5855924b0aba581ed46dd6a0595` over base
`349281760979535fce45480bb3dbe49e1ac42816`. The environment enforced godst
`go1.27.1-dst.13`, excluded real Docker, and used two workers, thirty-second
analysis budgets, two-minute oracle ceilings and a ten-minute command limit.

The initial proof budget left 285 subjects unproven. All 37 coverage-probe
batches completed. Only `CaptureLocalFiles` reached candidate completion: eight
candidates generated seven mutants and one discarded candidate. One machine-local
record was retained, reporting three kills and four open survivors. There are
zero repo-committable records, not zero retained records. The four survivors
are `unstable-oracle` observations at `localfiles.go:53:2` (statement deletion),
`:53:23` (condition forced false), `:53:34` (empty block), and `:54:3` (statement
deletion). The reported kills at `:53:23` (negation and forced true) and `:53:27`
(equality inversion) lack finalized observation because their test process
panicked. The retained target is runtime-unverifiable: observation finalization
reported `runtimeinputs: state moved before absolute identity conversion`.
These results are not stable, attributable kill/survivor dispositions.

The command timed out after ten minutes. The other forty selected candidates
were not measured. `CaptureLocalFiles` alone had 336 available candidates, leaving
328 outside its cap; the uncapped remainder of the other five targets and other
changed helpers remains unmeasured. The bounded campaign was not retried.

At chunk 48.4, reproduce against the complete derived oracle with attributable
runtime observations, resolve the four unstable cancellation-guard observations,
retain trustworthy dispositions for the full selected set, and measure and
disposition the uncapped remainder and changed helpers. The checkable close-out
condition is complete retained evidence with no unresolved unstable or
runtime-unverifiable candidates. Focused hand-mutant kills and passing direct
gates do not discharge that condition.

## Native module discovery and configuration decoding

Run `9d6de44f8ce538ed` selected eight candidates each for
`genrequest.BindNativeModules`, `decodeNativeManifest`, `decodeNativeWorkspace`,
`anchorNativeDirectory`, `nativeAbsoluteDirectory`, `nativeAncestor`, and
`contractfile.Walk`: 56 candidates over isolated staged tree
`6a144e858b3cee0fffddaf0fb396cf26a6a9a891`, based on
`9d38e755f384e74705677ff050af57e4f0845eaa`. The paused create-only publication
changes were absent. Godst `go1.27.1-dst.13` was enforced through the Go command
wrapper, with no real Docker access, two workers, thirty-second analysis budgets,
two-minute oracle ceilings and a ten-minute command limit.

The complete derived oracle for shared `Walk` contained 734 tests across 31
packages; each native target retained 294 tests across five packages. No consumer
package or paused-work test was filtered from those derived oracles. The initial
proof budget left 735 subjects unproven; the native-target proof left 300, and a
later shared-reader proof again left 735. All 122 advertised shared-reader
coverage-probe batches completed. Eight candidate-completion ticks belonged to
`Walk`, followed by three reported completions out of four serial-full
confirmations before its record was retained.

The command timed out after ten minutes. Inspection reports one machine-local
`Walk` record and zero repo-committable records: eight of 81 available candidates,
four generated mutants, four reported kills, four discarded candidates, and no
open or attested survivors. The record is runtime-unverifiable: runtime-input
observations could not be merged for reuse because input 0 moved, with 85
diverging inputs. Two candidates additionally lack finalized observation because
their test processes panicked: `contractfile.go:207:9` (`logical: || -> &&`) and
`:207:12` (`boolean operand: -> false`). These reported kills do not establish
complete attributable campaign evidence.

The other 48 selected candidates were not measured. Shared `Walk` has 73 candidates
outside this run's cap; the uncapped remainder of the six native targets was not
counted. Other changed helpers and replacement-resolution changes remain part of
the complete close-out scope rather than being waived by this bounded selection.
At the existing chunk 48.4 gate, obtain attributable observations and dispositions
for this selection, its uncapped remainder and the remaining changed helpers,
retaining the complete derived oracles. The separate exact-candidate hand probes
for empty workfiles, UNC local-target redirection and workfile-override precedence
each killed; those three targeted kills and passing direct gates do not discharge
the campaign obligation.
