# Editor completion on the Ptah schedule

The completion target for [#492](https://github.com/go-extras/goplsd/issues/492)
is p95 at or below 300 ms. The workload runner separately checks the answers
and the five-second start deadline. A run can meet those checks and still
miss the completion target, as the .13 build did.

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
through a local module proxy. The ledger records the archive digest
and both module versions. The [checksums](https://github.com/go-extras/goplsd/blob/022ce56c319cfa7b6355b07d0a9ef14ef10e0bb0/go.sum) match the .14 build.

Compared with .13, the .14 run had fewer completions over 300 ms. Its
slowest completion took 1.16 seconds, up from 0.79 seconds. Peak memory
rose by 302 MiB while steady memory stayed within 1% of the .13 result.
Editor diagnostics p95 increased by 12 ms.

An edit with zero diagnostics delay could leave completion waiting for
the workspace check to reach the edited package.
The .14 fork checks the package of a single edited Go file before running
immediate workspace diagnostics. A type check reuses completed parses inline.
Other broker changes also landed between the builds. Individual runs cannot
isolate the contribution of each change or establish the five-pair result
against shared gopls required by [#341](https://github.com/go-extras/goplsd/issues/341).

## Four runs on the same .21 build

The runs below all used `c249dac43e906b22799713f854705bd2c2b4f92c`,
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
