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
and both module versions. The matching checksums are in `go.sum`.

Compared with .13, the .14 run had fewer completions over 300 ms. Its
slowest completion took 1.16 seconds, up from 0.79 seconds. Peak memory
rose by 302 MiB while steady memory stayed within 1% of the .13 result.
Editor diagnostics p95 increased by 12 ms.

The .14 fork checks the package of a single edited Go file before running
immediate workspace diagnostics. A type check reuses completed parses inline.
Other broker changes also landed between the builds. Individual runs cannot
isolate the contribution of each change or establish the five-pair result
against shared gopls required by [#341](https://github.com/go-extras/goplsd/issues/341).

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
