# Editor completion on the Ptah schedule

The completion target for [#492](https://github.com/go-extras/goplsd/issues/492)
is p95 at or below 300 ms. The workload runner separately checks the answers
and the five-second start deadline. A run can meet those checks and still
miss the completion target, as the .13 build did. Both .16 runs
use the same archive as the Linux [x/tools comparison](../worktrees-5d6e02e4/x-tools-linux.md).

| Linux amd64, ten worktrees | [`c19d0c7f`](./c19d0c7f.json.gz) | [`7690cf3e`](./7690cf3e.json.gz) | [`022ce56c`](./022ce56c.json.gz) |
| --- | ---: | ---: | ---: |
| Fork suffix | .12 | .13 | .14 |
| Correct operations | 8300 | 8300 | 8300 |
| Starts over 5 s late | 123 | 0 | 0 |
| Completion p50, ms | 46.67 | 52.61 | 14.17 |
| Completion p95, ms | 312.2 | 378.94 | 220.93 |
| Completion samples over 300 ms | 27 | 41 | 6 |
| Slowest completion, ms | 675.92 | 791.63 | 1156.19 |
| Hover p95, ms | 9.19 | 7.53 | 2.47 |
| Editor diagnostics p95, ms | 824.35 | 447.1 | 459.08 |
| First workspace attachment, ms | 8486.41 | 7753.49 | 7920.88 |
| Sum of ten attachments, ms | 18804.69 | 18064.7 | 18058.31 |
| Workload CPU, seconds | 1154.32 | 1034.93 | 993.44 |
| Steady PSS, MiB | 6479 | 6078 | 6057 |
| Peak PSS during workload, MiB | 7786 | 7183 | 7485 |
| Starting load, 1 minute | 1.446 | 1.346 | 1.325 |

Each column records one ten-minute run of a standalone archive. Ten agents and
ten editors used ten worktrees of Ptah at
`e4bfb85d0da1aa1ca4ab3090301e0517c48b6980` on the same six-CPU host with
Go 1.27.5. The schedule, typing events, expected answers, load ceiling of
1.5 and timing definitions were fixed before measurement. The driver
reported the embedded broker and zero gopls backends. Attachment ends at
the first correct definition and references pair. CPU and steady memory
cover the full measured product tree during the workload.

All runs used the driver at [e2d4e15](https://github.com/go-extras/goplsd/tree/e2d4e15d6041b07ca893b937ee024c9af98e7011/scripts),
seed 8675309 and one set of answers captured from independent gopls.
The .14 archive was built from the two modules at
[6f2b16b](https://github.com/go-extras/golang-tools/commit/6f2b16b096284a21012d0909da9470caab117d9f)
through a local module proxy. The .16 archive uses the fork at
[2cb0637a](https://github.com/go-extras/golang-tools/commit/2cb0637a9026680dd92921e21fa456b822121039)
from an isolated module proxy. The ledgers record each archive digest
and both module versions. The .16 checksums are in `go.sum` at `5d6e02e4`.

Compared with .13, the .14 run had fewer completions over 300 ms. Its
slowest completion took 1.16 seconds, up from 0.79 seconds. Peak memory
rose by 302 MiB while steady memory stayed within 1% of the .13 result.
Editor diagnostics p95 increased by 12 ms.

## Changes to package loading

| Linux amd64, ten worktrees | [`5d6e02e4`](./5d6e02e4.json.gz) | [`5d6e02e4` (repeat)](./5d6e02e4-repeat.json.gz) | [`09b45cee`](./09b45cee.json.gz) |
| --- | ---: | ---: | ---: |
| Fork suffix | .16 | .16 | .18 |
| Correct operations | 8300 | 8300 | 8300 |
| Starts over 5 s late | 41 | 1 | 11 |
| Completion p50, ms | 20.03 | 25.46 | 14.88 |
| Completion p95, ms | 319.98 | 473.37 | 87.94 |
| Completion samples over 300 ms | 27 | 50 | 9 |
| Slowest completion, ms | 1424.98 | 978.71 | 733.85 |
| Hover p95, ms | 16.49 | 24.09 | 11.1 |
| Editor diagnostics p95, ms | 861.48 | 840.51 | 563.28 |
| First workspace attachment, ms | 9206.65 | 8107.73 | 8318.4 |
| Sum of ten attachments, ms | 19595.34 | 18389.9 | 16179.06 |
| Workload CPU, seconds | 1057.89 | 1100.48 | 852.34 |
| Steady PSS, MiB | 5642 | 5871 | 7557 |
| Peak PSS during workload, MiB | 7365 | 7089 | 10181 |
| Starting load, 1 minute | 0.995 | 1.015 | 0.621 |

The first .16 run missed both deadlines. All 8,300 answers were correct.
Sixteen operations started over five seconds late in minute 1, eighteen
in minute 5 and seven in minute 6. The one-minute load was 0.995 at
admission and 3.037 when clients began the mix. A
[separate sample of other containers](./5d6e02e4-load.tsv)
recorded 425.2 CPU seconds in intervals ending between the run's start
and finish. The busiest five-second interval averaged 3.91 of the six
cores. The ledger contains late starts even in the first minute, when
the other containers used little CPU. The measurement does not establish
the cause of each delay.

A repeat with the same .16 archive also missed both deadlines. A
references request in the first minute started 5.049 seconds late.
All answers were correct. Of 500 completions, 50 exceeded 300 ms,
including nine in the first two minutes. During those two minutes
[the other containers](./5d6e02e4-repeat-load.tsv) used less than
0.1 CPU second in total. Over the whole run they used 416.4 CPU
seconds, with up to 1.95 cores busy in a single sample. Both attempts
are included because a quiet start did not guarantee a quiet run.

Each row of a load file ends at a UTC Unix timestamp. It records the
one-minute host load, count of Docker cgroups, arrivals, departures,
sum of positive CPU deltas for groups already present, and seconds
since the last sample. New or disappearing groups can be undercounted.
The broker and its clients ran directly on Linux. None of the other
containers are included in the product CPU totals.

An edit with zero diagnostics delay could leave completion waiting for
the workspace check to reach the edited package.
The .14 fork checks the package of a single edited Go file before running
immediate workspace diagnostics. A type check reuses completed parses inline.
Other broker changes also landed between the builds. Individual runs cannot
isolate the contribution of each change or establish the five-pair result
against shared gopls required by [#341](https://github.com/go-extras/goplsd/issues/341).

The .18 archive at [09b45cee](https://github.com/go-extras/goplsd/commit/09b45cee29c6afce0ebc5de28224d33707103bb8)
used [b7e31ca3](https://github.com/go-extras/golang-tools/commit/b7e31ca36071c7798ecb161ab7c28e275d062f9c)
through the same local proxy procedure. Completion p95 fell to 87.94 ms,
but the workload failed its timing check. All eleven late starts were due
in the first ten seconds. Three searches took over seven seconds. A symbol
references request took 9.31 seconds. The next request in that worktree
started 8.23 seconds late. The [load samples](./09b45cee-load.tsv) record
zero CPU seconds in other containers throughout the run.
See [#536](https://github.com/go-extras/goplsd/issues/536) for the initial delay.

## First minute after opening the editor sessions

| Linux amd64, ten worktrees | [`a0c73030`](./a0c73030.json.gz) | [`d69c4749`](./d69c4749.json.gz) | [07d6af99](./07d6af99.json.gz) |
| --- | ---: | ---: | ---: |
| Fork suffix | .19 | .19 | .21 |
| Correct operations | 8300 | 8300 | 8300 |
| Starts over 5 s late | 57 | 0 | 0 |
| Completion p50, ms | 16.66 | 14.28 | 16.13 |
| Completion p95, ms | 364.95 | 65.94 | 104.85 |
| Completion samples over 300 ms | 36 | 0 | 3 |
| Slowest completion, ms | 1999.46 | 153.3 | 367.07 |
| Hover p95, ms | 107.83 | 9.85 | 3.47 |
| Editor diagnostics p95, ms | 992.7 | 431.34 | 190.01 |
| First workspace attachment, ms | 7896.89 | 7187.93 | 7200.08 |
| Sum of ten attachments, ms | 16243.49 | 14991.72 | 15182.37 |
| Workload CPU, seconds | 918.64 | 857.96 | 854.73 |
| Steady PSS, MiB | 7687 | 7777 | 5771 |
| Peak PSS during workload, MiB | 10047 | 10140 | 6783 |
| Starting load, 1 minute | 1.377 | 1.118 | 0.839 |

On [a0c73030](https://github.com/go-extras/goplsd/commit/a0c73030da67272db105068720455b247b9fbb42),
all 8,300 answers were correct. Completion p95 and the start deadline both
failed. Of the late starts, 47 occurred in minute one, one in minute two
and nine in minute three.
The first three searches began within 450 ms and took 9.79 to 10.19 seconds.
The [container samples](./a0c73030-load.tsv) record 834 CPU seconds in
other containers in intervals ending within the run. The initial load
was 0.42, but the competing CPU usage during the run makes it hard to
attribute the differences to the code alone.

[Rebuild the five fork previews](../worktrees-a0c73030/rebuild.md)
from their recorded source revisions.

On [d69c4749](https://github.com/go-extras/goplsd/commit/d69c4749581206ed640aa43d93f6653a0db2be11),
all 8,300 operations met the schedule. The three early searches finished
in 3.77 to 3.89 seconds. The latest start was 2.90 seconds behind its
scheduled time, within the five-second allowance. All 500 completions
finished within 154 ms. The [container log](./d69c4749-load.tsv) shows
zero CPU seconds in other containers over 135 intervals during this run.

The first calls to tools such as search start saved-file sessions while
the editors already have those checkouts open. In a separate diagnostic
build, checkout verification during session startup took 1.07 to 7.06
seconds. Collecting file contents for reuse by a different checkout added
work on this path. When two sessions already overlap at one root, this
build skips the optional inventory for relocation. It still checks the
checkout, SDK and module cache. A caller that needs unavailable contents
must load the packages normally.

Compared with the quiet .18 observation that missed eleven starts, the
ten attachments totaled 14.99 instead of 16.18 seconds. Workload CPU rose
by 5.62 seconds and peak PSS fell by 41 MiB. The fork also changed between
these observations. The two .19 builds ran under different host loads.
These single observations verify the [#536](https://github.com/go-extras/goplsd/issues/536)
workload and the completion target. The five paired runs against shared
gopls in [#341](https://github.com/go-extras/goplsd/issues/341) are a
separate comparison.

A later integration build (`07d6af9915f9ea39e2c76789429ae767e9670556`)
included the same change along with other work on the verifier and the
.21 fork. Its latest start was 2.602 seconds late. All 8,300 answers
were correct. Three of the 500 completions exceeded 300 ms. The
[container samples](./07d6af99-load.tsv) record zero competing container
CPU seconds. The comparison below uses the same fork but a different
broker without the overlapping-session change.

## Four runs of the .21 fork without the inventory change

All four runs in this section used `c249dac43e906b22799713f854705bd2c2b4f92c`,
with both Go modules built locally from
[d4d1683e](https://github.com/go-extras/golang-tools/commit/d4d1683e60e68c10205b18a4bd449578c2f0ae64).
The checksums are in that build's `go.sum`. Each ledger records the
same ZIP digest, broker digest and independent answers.

| Linux amd64, ten worktrees | [First](./c249dac4.json.gz) | [Second](./c249dac4-repeat.json.gz) | [Third](./c249dac4-third.json.gz) | [Fourth](./c249dac4-fourth.json.gz) |
| --- | ---: | ---: | ---: | ---: |
| Correct operations | 8300 | 8300 | 8300 | 8300 |
| Starts over 5 s late | 3 | 0 | 10 | 0 |
| Completion p50, ms | 18.78 | 20.44 | 21.43 | 12.50 |
| Completion p95, ms | 322.61 | 399.17 | 335.56 | 137.96 |
| Completion samples over 300 ms | 28 | 42 | 29 | 11 |
| Slowest completion, ms | 715.23 | 873.06 | 1419.49 | 368.28 |
| Hover p95, ms | 10.99 | 30.88 | 26.51 | 13.99 |
| Editor diagnostics p95, ms | 782.84 | 654.92 | 1150.74 | 430.03 |
| First workspace attachment, ms | 8543.55 | 8290.67 | 8711.25 | 9025.94 |
| Sum of ten attachments, ms | 18849.06 | 18858.25 | 18984.92 | 19170.25 |
| Workload CPU, seconds | 1075.99 | 1022.92 | 1044.79 | 1012.70 |
| Steady PSS, MiB | 4306 | 4521 | 4618 | 4525 |
| Peak PSS during workload, MiB | 5126 | 5131 | 5067 | 5056 |
| Starting load, 1 minute | 0.828 | 1.102 | 0.720 | 0.882 |
| Other containers, CPU seconds across the recording | [642.41](./c249dac4-load.tsv) | [937.97](./c249dac4-repeat-load.tsv) | [742.54](./c249dac4-third-load.tsv) | [165.58](./c249dac4-fourth-load.tsv) |
| Other containers, CPU seconds between start and finish | 641.24 | 545.99 | 719.37 | 0.00 |

All four starts met the load gate. The first three missed the completion
target. The second met the start deadline for every operation. We tried
to isolate the third run by pausing an idle container before starting.
It was running again during the measurement. The samples show overlapping
work, but they cannot tell us how much any one request waited for a CPU.

Before the fourth run we waited for three minutes with no new containers
and less than 0.1 CPU cores in use by the containers we sampled every
five seconds. No sample ending during the run recorded any container
CPU time. The same binary on the same schedule met both targets. All
8,300 operations started within five seconds and completion p95 was
137.96 ms. One run cannot establish how much the other workloads
contributed to the earlier misses.

On the fourth .21 run the first worktree took 9.03 s to attach, up from
7.75 s on .13. The sum for ten worktrees rose from 18.06 to 19.17 s.
During the scheduled work the process tree used 1,013 CPU seconds and
4,525 MiB of steady PSS, down from 1,035 CPU seconds and 6,078 MiB.
These comparisons describe two observations on different builds.
All four .21 runs used less steady memory than .13, but only one met
the completion target.

Each sample reports the Unix end time, one-minute load, container count,
arrivals, departures, sum of positive CPU deltas for groups already
present and elapsed seconds. Arrivals and departures can lead to
undercounting. The first total includes the wait for low load and the
time to start and stop the harness. The second sums samples ending in
the report's half-open interval from `startedAt` to `finishedAt`. The
broker and clients ran outside Docker. Their CPU numbers cover the
workload interval only.

## Recheck the observations

Each compressed report includes the operation ledger, binary identity,
archive digest and the source report digest. The public copy omits the
host's kernel release. From the repository root, run

```sh
python3 -B -m unittest discover -s scripts -p 'test_ptah_editor_results.py'
```

The test reconstructs the schedule, checks all answers against the
recorded outcomes and frozen plan, verifies the client counts and
recomputes the timing distributions. It keeps both passing and failing
observations. The ledger contains results of comparisons with the oracle,
so this offline check cannot replay the original language server calls.

See [the full workload protocol](../../../../docs/shared-engine-qualification.md)
for reference capture, the load gate and paired comparisons.
