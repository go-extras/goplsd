# Rechecking the eleventh x/tools worktree on Linux

This checks whether the [startup change](x-tools-attach.md) kept the
[improvement in incremental CPU](../worktrees-5d6e02e4/x-tools-linux.md).
These three builds use the same x/tools source at
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`, Go 1.27.5, one shared private gopls
daemon for comparison and the same independent navigation answers.
Ten clients keep working in every trial. The measurement of the
eleventh client ends on its first correct definition and references.

## Results

Subtract the CPU seconds spent on ten clients alone in the matching
control for each arm. Divide GoPLSD's remaining CPU time by that of
shared gopls within each pair. The limit is 0.50 for an identical tree
or an edit to a function body, and 1.00 for an API change. Time to a
correct result has a limit of 1.10. Absolute columns and ratios have
separate medians across the five pairs.

| Build | Change | GoPLSD CPU s | gopls CPU s | CPU ratio | GoPLSD ms | gopls ms | Time ratio | CPU | Time |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| [022ce56c](../worktrees-022ce56c/linux-amd64/boundary-x-tools-summary.json) | Identical | 2.36 | 3.41 | 0.7390 | 988 | 1026 | 0.9014 | FAIL | PASS |
| [022ce56c](../worktrees-022ce56c/linux-amd64/boundary-x-tools-summary.json) | Function body | 2.50 | 3.55 | 0.7042 | 901 | 1056 | 0.8626 | FAIL | PASS |
| [022ce56c](../worktrees-022ce56c/linux-amd64/boundary-x-tools-summary.json) | Exported API | 2.42 | 3.62 | 0.6732 | 909 | 1079 | 0.8705 | PASS | PASS |
| [5d6e02e4](../worktrees-5d6e02e4/linux-amd64/boundary-x-tools-summary.json) | Identical | 1.29 | 3.52 | 0.3665 | 596 | 1045 | 0.5113 | PASS | PASS |
| [5d6e02e4](../worktrees-5d6e02e4/linux-amd64/boundary-x-tools-summary.json) | Function body | 1.46 | 3.84 | 0.3946 | 683 | 1100 | 0.5834 | PASS | PASS |
| [5d6e02e4](../worktrees-5d6e02e4/linux-amd64/boundary-x-tools-summary.json) | Exported API | 1.58 | 3.69 | 0.4065 | 702 | 1069 | 0.6701 | PASS | PASS |
| [a0c73030](../worktrees-a0c73030/linux-amd64/boundary-x-tools-summary.json) | Identical | 1.00 | 3.56 | 0.2967 | 446 | 1089 | 0.4140 | PASS | PASS |
| [a0c73030](../worktrees-a0c73030/linux-amd64/boundary-x-tools-summary.json) | Function body | 1.62 | 3.70 | 0.4038 | 551 | 1183 | 0.4702 | PASS | PASS |
| [a0c73030](../worktrees-a0c73030/linux-amd64/boundary-x-tools-summary.json) | Exported API | 1.26 | 4.08 | 0.3088 | 546 | 1238 | 0.4406 | PASS | PASS |
| [repeat](../worktrees-a0c73030/linux-amd64/boundary-x-tools-repeat-summary.json) | Identical | 1.03 | 3.47 | 0.3492 | 470 | 1012 | 0.4478 | PASS | PASS |
| [repeat](../worktrees-a0c73030/linux-amd64/boundary-x-tools-repeat-summary.json) | Function body | 1.59 | 3.70 | 0.4302 | 539 | 1061 | 0.5040 | PASS | PASS |
| [repeat](../worktrees-a0c73030/linux-amd64/boundary-x-tools-repeat-summary.json) | Exported API | 1.63 | 3.58 | 0.4553 | 518 | 1073 | 0.4991 | PASS | PASS |

The work counters cover the whole engine during the admission interval,
including the clients that were already connected. These are medians
before subtracting the ten-client control.

| Build | Change | Package loads | Syntax checks | Import checks | Parses | Shared binds |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| [022ce56c](../worktrees-022ce56c/linux-amd64/boundary-x-tools-summary.json) | Identical | 1 | 84 | 9 | 213 | 34 |
| [022ce56c](../worktrees-022ce56c/linux-amd64/boundary-x-tools-summary.json) | Function body | 1 | 121 | 21 | 318 | 36 |
| [022ce56c](../worktrees-022ce56c/linux-amd64/boundary-x-tools-summary.json) | Exported API | 1 | 121 | 23 | 324 | 36 |
| [5d6e02e4](../worktrees-5d6e02e4/linux-amd64/boundary-x-tools-summary.json) | Identical | 0 | 4 | 2 | 39 | 36 |
| [5d6e02e4](../worktrees-5d6e02e4/linux-amd64/boundary-x-tools-summary.json) | Function body | 0 | 109 | 12 | 258 | 36 |
| [5d6e02e4](../worktrees-5d6e02e4/linux-amd64/boundary-x-tools-summary.json) | Exported API | 0 | 109 | 11 | 257 | 36 |
| [a0c73030](../worktrees-a0c73030/linux-amd64/boundary-x-tools-summary.json) | Identical | 0 | 4 | 2 | 39 | 36 |
| [a0c73030](../worktrees-a0c73030/linux-amd64/boundary-x-tools-summary.json) | Function body | 0 | 109 | 11 | 257 | 36 |
| [a0c73030](../worktrees-a0c73030/linux-amd64/boundary-x-tools-summary.json) | Exported API | 0 | 109 | 12 | 258 | 36 |
| [repeat](../worktrees-a0c73030/linux-amd64/boundary-x-tools-repeat-summary.json) | Identical | 0 | 4 | 2 | 39 | 36 |
| [repeat](../worktrees-a0c73030/linux-amd64/boundary-x-tools-repeat-summary.json) | Function body | 0 | 109 | 12 | 254 | 36 |
| [repeat](../worktrees-a0c73030/linux-amd64/boundary-x-tools-repeat-summary.json) | Exported API | 0 | 109 | 12 | 258 | 36 |

## All five pairs in the repeat on `a0c73030`

| Pair | Identical CPU | Body CPU | API CPU | Identical time | Body time | API time |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 0.3602 | 0.4641 | 0.5706 | 0.4459 | 0.4951 | 0.5311 |
| 2 | 0.2366 | 0.4073 | 0.4857 | 0.4103 | 0.5082 | 0.6939 |
| 3 | 0.3782 | 0.3108 | 0.4553 | 0.4954 | 0.4005 | 0.4991 |
| 4 | 0.3492 | 0.4302 | 0.3401 | 0.4478 | 0.5795 | 0.4443 |
| 5 | 0.2911 | 0.5179 | 0.3702 | 0.4735 | 0.5040 | 0.4785 |

In the repeat, the six-CPU host had a one-minute load of at most 1.497 at the
start of any trial. The limit was 1.5. The [separate load trace](linux-amd64/x-tools-boundary-repeat-load.tsv)
records 0.00 CPU seconds in other containers over 868 intervals.
0 intervals exceeded 0.1 CPU seconds of that work. This samples container CPU and does not rule out other host activity.

The [original run](linux-amd64/boundary-x-tools.json.gz) recorded
[2,190.54 CPU seconds in other containers](linux-amd64/x-tools-boundary-load.tsv).
The repeat kept the same binary, driver, supported answers, number of
background clients and preflight limit. Both runs passed every gate.
The tables keep their results separate. No pair was discarded.

The [repeat observation](linux-amd64/boundary-x-tools-repeat.json.gz) has
SHA-256 `f5fa3253c692da5bfc48a80a5330aabe8feb4e5cb775dd89d4bd41f6acc37d50` after decompression. The
[summary](linux-amd64/boundary-x-tools-repeat-summary.json) includes full
build, SDK, oracle and host identities. Use the same binary as in the
[ten-client trial](x-tools-attach.md). See the [earlier measurements](../worktrees-5d6e02e4/x-tools-linux.md)
for the first two builds and their host conditions.

## Check the numbers

Run from the root of the repository.

```sh
python3 - <<'PY'
import gzip, hashlib, json
from pathlib import Path
from statistics import median

revisions = ("022ce56c", "5d6e02e4", "a0c73030", "repeat")
identity = None
for key in revisions:
    rev = key if key != "repeat" else "a0c73030"
    prefix = "boundary-x-tools" + ("-repeat" if key == "repeat" else "")
    folder = Path("research/qualification/results") / f"worktrees-{rev}" / "linux-amd64"
    raw = gzip.decompress((folder / (prefix + ".json.gz")).read_bytes())
    summary = json.loads((folder / (prefix + "-summary.json")).read_bytes())
    assert summary["candidateRevision"].startswith(rev)
    assert hashlib.sha256(raw).hexdigest() == summary["observationSHA256"]
    assert summary["referenceLoadGate"]["status"] == summary["oracleAnswerGate"]["status"] == "PASS"
    pins = (summary["fixture"], summary["tools"], summary["oracleSHA256"])
    if identity is None:
        identity = pins
    assert identity == pins
    assert hashlib.sha256(gzip.decompress((folder / "x-tools-oracle.json.gz").read_bytes())).hexdigest() == pins[2]
    arms = ("shared-gopls", "shared-engine")
    rows = json.loads(raw)["observations"]
    assert len(rows) == 40 and all(r["complete"] and r["referenceLoadBefore"][0] <= 1.5 for r in rows)
    trials = {(r["arm"], r["repeat"], r["scenario"]): r["boundary"] for r in rows}
    assert len(trials) == 40
    for case in ("identical", "body", "api"):
        values = []
        answers = []
        for i in range(5):
            baseline, engine = (trials[a, i, case]["cpuSeconds"] - trials[a, i, "ten-only"]["cpuSeconds"] for a in arms)
            assert baseline > 0 and engine >= 0
            values.append(engine / baseline)
            baseline_ms, engine_ms = (trials[a, i, case]["added"]["firstCorrectMs"] for a in arms)
            answers.append(engine_ms / baseline_ms)
        for group, samples, ceiling in (("incrementalCPUGates", values, 1.0 if case == "api" else 0.5),
                                        ("firstCorrectAnswerGates", answers, 1.1)):
            gate = summary[group][case]
            assert abs(gate["medianRatio"] - median(samples)) < 1e-8
            assert gate["maxRatio"] == ceiling
            assert gate["status"] == ("PASS" if median(samples) <= ceiling else "FAIL")
        print(key, case, round(median(values), 4), round(median(answers), 4))
    if key == "a0c73030":
        candidate = summary
    if key == "repeat":
        for tag in ("candidateRevision", "brokerSHA256", "archiveSHA256", "fixture", "tools", "oracleSHA256", "harnessSHA256"):
            assert candidate[tag] == summary[tag]
        assert candidate["observationSHA256"] != summary["observationSHA256"]
        loadlog = (folder / "x-tools-boundary-repeat-load.tsv").read_text().splitlines()[1:]
        assert len(loadlog) == 868
        assert all(float(row.split()[5]) == 0 for row in loadlog)

PY
```
