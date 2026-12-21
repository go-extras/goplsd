# What does it cost to check the cgo cache on macOS?

Loading the KZG package from a warm Go cache is still cheaper. It only
loads part of the graph and can reuse cgo outputs after changes to an
external header. A hybrid query must also establish that the saved C
inputs are current. On go-ethereum, retaining verified inputs for ordinary
C actions cut the median cost of a **repeat check** by 86% and 91%.

## Results in milliseconds

Each column compares builds on the same macOS 15 arm64 runner with Go
1.27.5 and Apple Clang 17.0.0. Each profile had its own runner. Times are
medians, except for initial checks and individual first answers.

| Measurement | [native-cgo][plain] | [native-cgo-ckzg][ckzg] |
| --- | ---: | ---: |
| Initial check, before → after | 9,261 → 15,515 | 14,328 → 12,970 |
| Repeat check, before → after | 10,208 → 1,447 | 12,751 → 1,209 |
| Actions replayed per repeat, before → after | 198 → 22 | 207 → 23 |
| Repeat hybrid definition, after (16 calls) | 3,003 | 2,215 |
| Repeat hybrid references, after (10 calls) | 2,740 | 2,377 |
| KZG definition, first → repeat, after | 3,062 → 2,993 | 2,548 → 2,266 |
| Load `./crypto/kzg4844`, warm → empty build cache | 116 → 325 | 213 → 5,905 |
| Load module and `builtin`, warm → empty build cache | 943 → 27,563 | 1,556 → 35,403 |
| New gopls process through KZG definition, warm → empty caches | 1,484 → 28,497 | 2,882 → 43,853 |

Both original runs timed out in the first round, on `block-header` and
`crypto-verify-signature` respectively. Neither produced a repeat round.
Both new runs matched the independent answers on all 53 navigation calls
with the normal request timeout. The comparison workflow reports failure
if **either** build fails. A successful response from the transport alone
does not establish that the answer matched.

A query commonly pays for a check on each side of the operation. In
the new build a repeat hybrid KZG definition was slower than starting
a fresh gopls process with warm caches in the plain profile and faster
in the ckzg profile. The initial check still replays the whole journal.
In the plain run it took 6.25 seconds longer. A single initial check per
build cannot establish a typical startup cost.

## Where the time went

| Part of a repeat check | Plain before → after | ckzg before → after |
| --- | ---: | ---: |
| Independent actions run in batches | 5,936 → 286 | 7,060 → 255 |
| Serial generated input checks | 3,022 → 70 | 4,252 → 61 |
| Serial link plan checks | 130 → 0 | 247 → 0 |
| Three object checks | 750 → 874 | 1,054 → 687 |
| Outside the action loop | <1 → 104 | <1 → 85 |

Link plans with private placeholders moved into the batch. The last row
includes the retained input checks. Each row has its own median, so the
rows need not sum to the total. The timer covers the journal callback,
including both retained input checks when any action needs replay.
It excludes reading the directory listing before the callback.

## Method and replay

Run `python3 research/cgo-study/clang_replay.py` from the repository root.
It reads the [recorded samples](clang-replay.json.gz) without a Go build.
The file contains the journal and action timers in microseconds, hybrid
operations in milliseconds, verdicts, archive digests and control samples
from the two linked jobs. It retains partial checks. The repeat medians
omit the first complete check and any action loop that did not finish
all recorded actions. This gives 20 and 5 repeats before the change and
106 and 105 after it, respectively.

The [comparison harness][harness] instruments `7e7ef730` and `d24c5045`
in disposable worktrees. It times the action loop and the enclosing journal
callback in both builds. It records only the hybrid client as the candidate
and uses the private gopls oracle for the [pinned go-ethereum source][corpus]
at `849a9dfa`. The [job definition][workflow] includes the package load
mode, build flags and tool setup. To repeat the measurement, check out
`3f1a6a38e92f6d7b5edc2d5ca189b7e78f37cbd2` with six ancestors on
a disposable Mac and run the two preparation and measurement steps for
each profile with a fresh `RUNNER_TEMP`. The order was after then before
for plain and before then after for ckzg.

Each direct control has five warm and five empty-cache samples, with
the order alternating after a priming call. The load control measures
`packages.Load` inside the process with tests and cgo metadata enabled.
It checks for the selected KZG implementation, compiled cgo inputs and
package errors. The gopls control starts a new process per sample and
checks the KZG definition against the oracle. Its empty case also clears
the gopls cache. The module cache is prepared throughout. These controls
do not establish freshness after an edit. The [input checks][inputs]
and their regression tests cover that separately.

[plain]: https://github.com/go-extras/goplsd/actions/runs/50863385931/job/156990870128
[ckzg]: https://github.com/go-extras/goplsd/actions/runs/50863385931/job/156990870566
[harness]: https://github.com/go-extras/goplsd/blob/3f1a6a38e92f6d7b5edc2d5ca189b7e78f37cbd2/scripts/cgo_cost_trial.py
[workflow]: https://github.com/go-extras/goplsd/blob/3f1a6a38e92f6d7b5edc2d5ca189b7e78f37cbd2/.github/workflows/acceptance-campaign.yml
[corpus]: ../qualification/acceptance-sources.json
[inputs]: ../../docs/cgo.md#embedded-engine-cache-and-invalidation
