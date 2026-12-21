# Editor completion on the Ptah schedule

The completion target for [#492](https://github.com/go-extras/goplsd/issues/492)
is p95 at or below 300 ms. The workload runner separately checks the answers
and the five-second start deadline. A run can meet those checks and still
miss the completion target, as the .13 build did. Both .16 runs
use the same archive as the Linux [x/tools comparison](../worktrees-5d6e02e4/x-tools-linux.md).

| Linux amd64, ten worktrees | [`c19d0c7f`](./c19d0c7f.json.gz) | [`7690cf3e`](./7690cf3e.json.gz) | [`022ce56c`](./022ce56c.json.gz) | [`5d6e02e4`](./5d6e02e4.json.gz) | [`5d6e02e4` (repeat)](./5d6e02e4-repeat.json.gz) | [`09b45cee`](./09b45cee.json.gz) | [`a0c73030`](./a0c73030.json.gz) | [`d69c4749`](./d69c4749.json.gz) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Fork suffix | .12 | .13 | .14 | .16 | .16 | .18 | .19 | .19 |
| Correct operations | 8300 | 8300 | 8300 | 8300 | 8300 | 8300 | 8300 | 8300 |
| Starts over 5 s late | 123 | 0 | 0 | 41 | 1 | 11 | 57 | 0 |
| Completion p50, ms | 46.67 | 52.61 | 14.17 | 20.03 | 25.46 | 14.88 | 16.66 | 14.28 |
| Completion p95, ms | 312.2 | 378.94 | 220.93 | 319.98 | 473.37 | 87.94 | 364.95 | 65.94 |
| Completion samples over 300 ms | 27 | 41 | 6 | 27 | 50 | 9 | 36 | 0 |
| Slowest completion, ms | 675.92 | 791.63 | 1156.19 | 1424.98 | 978.71 | 733.85 | 1999.46 | 153.3 |
| Hover p95, ms | 9.19 | 7.53 | 2.47 | 16.49 | 24.09 | 11.1 | 107.83 | 9.85 |
| Editor diagnostics p95, ms | 824.35 | 447.1 | 459.08 | 861.48 | 840.51 | 563.28 | 992.7 | 431.34 |
| First workspace attachment, ms | 8486.41 | 7753.49 | 7920.88 | 9206.65 | 8107.73 | 8318.4 | 7896.89 | 7187.93 |
| Sum of ten attachments, ms | 18804.69 | 18064.7 | 18058.31 | 19595.34 | 18389.9 | 16179.06 | 16243.49 | 14991.72 |
| Workload CPU, seconds | 1154.32 | 1034.93 | 993.44 | 1057.89 | 1100.48 | 852.34 | 918.64 | 857.96 |
| Steady PSS, MiB | 6479 | 6078 | 6057 | 5642 | 5871 | 7557 | 7687 | 7777 |
| Peak PSS during workload, MiB | 7786 | 7183 | 7485 | 7365 | 7089 | 10181 | 10047 | 10140 |
| Starting load, 1 minute | 1.446 | 1.346 | 1.325 | 0.995 | 1.015 | 0.621 | 1.377 | 1.118 |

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

## First minute after opening the editor sessions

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

## Recheck the observations

Each compressed report includes the operation ledger, binary identity,
archive digest and the source report digest. The public copy omits the
host's kernel release. To rebuild the plan and recompute each distribution
from individual replies, run this from the repository root. The printed
fields are the filename, workload verdict, late starts and completion p95
in milliseconds. The .12 report keeps its original timing failure.

```sh
PYTHONPATH=scripts python3 -B - <<'PY'
import gzip, json
from pathlib import Path
import steady_mix as mix
import scale_steady_mix_report as checks

base = Path("research/qualification")
plan = mix.schedule(json.loads((base / "steady-mix/ptah.json").read_bytes()), 8675309, 10, 10)
for f in sorted((base / "results/ptah-completion").glob("*.json.gz")):
    row = json.loads(gzip.decompress(f.read_bytes()))
    assert row["scheduleSHA256"] == plan["scheduleSHA256"]
    assert row["expectationsSHA256"] == "8b55f2db7848d2c2d640709bda39daa340de0b41f398000979fdf63b22b9da64"
    checks.check_attachments(row, 10)
    for k in ("topologyBefore", "topologyAfter"):
        t = row[k]
        assert t["brokerSHA256"] == row["brokerSHA256"] and t["backendProcesses"] == 0
        assert t["engine"] == "embedded" and t["editorSessions"] == t["indexedClients"] == 10
    ledger = mix.Ledger(plan)
    for x in row["ledger"]:
        assert x["outcome"] == "correct" and x["id"] not in ledger.rows
        event = ledger.expected[x["id"]]
        assert all(x[k] == event[k] for k in ("kind", "worktree", "client", "minute"))
        ledger.rows[x["id"]] = x
    assert len(ledger.rows) == 8300 and not ledger.missing()
    summary = mix.reduce(ledger)
    assert summary == row["mix"]
    if row["status"] == "PASS":
        checks.check_ledger(row, plan)
    completion = summary["kinds"]["completion"]
    assert completion["samples"] == 500
    print(f.name, summary["status"], summary["lateCount"], round(completion["p95Ms"], 2))
PY
```

See [the full workload protocol](../../../../docs/shared-engine-qualification.md)
for reference capture, the load gate and paired comparisons.
