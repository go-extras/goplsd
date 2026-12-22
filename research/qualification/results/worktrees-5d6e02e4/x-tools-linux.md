# Adding the eleventh x/tools worktree on Linux

[Issue #519](https://github.com/go-extras/goplsd/issues/519) compares a single shared private gopls daemon with one standalone GoPLSD process running the embedded engine. Both serve ten connected worktrees while an eleventh attaches. The clients ask for definitions and references, including one pair on each existing worktree. The extra worktree is either identical, has a change inside a function, or has an API edit.

## Results

The [earlier run](../worktrees-022ce56c/x-tools-linux.md) missed the CPU targets for the first two cases. Each run has five alternating pairs with four scenarios on each side, including a ten-worktree control. For each pair, subtract the CPU used by that side's control. Divide the engine increment by the private gopls increment. The target applies to the median of those five ratios. The absolute columns are independent medians.

| Build | Worktree 11 | Engine CPU (s) | gopls CPU (s) | CPU ratio | Limit | CPU | Engine first answer (ms) | gopls first answer (ms) | Time ratio | Limit | First answer |
| --- | --- | ---: | ---: | ---: | ---: | --- | ---: | ---: | ---: | ---: | --- |
| 022ce56c | Identical | 2.36 | 3.41 | 0.7390 | 0.50 | FAIL | 988.0 | 1026.1 | 0.9014 | 1.10 | PASS |
| 022ce56c | Function body | 2.50 | 3.55 | 0.7042 | 0.50 | FAIL | 901.1 | 1055.5 | 0.8626 | 1.10 | PASS |
| 022ce56c | Exported API | 2.42 | 3.62 | 0.6732 | 1.00 | PASS | 908.8 | 1079.3 | 0.8705 | 1.10 | PASS |
| 5d6e02e4 | Identical | 1.29 | 3.52 | 0.3665 | 0.50 | PASS | 596.4 | 1044.8 | 0.5113 | 1.10 | PASS |
| 5d6e02e4 | Function body | 1.46 | 3.84 | 0.3946 | 0.50 | PASS | 683.2 | 1100.2 | 0.5834 | 1.10 | PASS |
| 5d6e02e4 | Exported API | 1.58 | 3.69 | 0.4065 | 1.00 | PASS | 702.2 | 1069.3 | 0.6701 | 1.10 | PASS |

First answer measures elapsed time through the first correct definition and references for the new worktree. CPU accounts for the product process tree. A missing, partial or incorrect answer invalidates the run. Both recordings have 40 complete observations and passed the independent answer check.

## Work done during admission

The fork now recognizes declarations that actually start a line directive and can reuse a verified package list from another checkout. The broker supplies a bounded inventory of the checkout and rechecks the SDK and module cache. A new path, changed imports, a build constraint or uncertainty about the donor falls back to a normal load. When a list is reusable, changed code still has to be analyzed.

These are process-wide median increases in counters over the interval with the new worktree, including the ten background requests.

| Build | Worktree 11 | Package loads | Syntax checks | Import checks | Parses | Shared bindings |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 022ce56c | Identical | 1 | 84 | 9 | 213 | 34 |
| 022ce56c | Function body | 1 | 121 | 21 | 318 | 36 |
| 022ce56c | Exported API | 1 | 121 | 23 | 324 | 36 |
| 5d6e02e4 | Identical | 0 | 4 | 2 | 39 | 36 |
| 5d6e02e4 | Function body | 0 | 109 | 12 | 258 | 36 |
| 5d6e02e4 | Exported API | 0 | 109 | 11 | 257 | 36 |

## Conditions

Both runs used the same six-CPU Linux amd64 host, x/tools at `1f9922d1dcc5836d5c5bcb552c8fed230f885372`, Go 1.27.5, the same private gopls v0.24.0-goplsd.4 and the same independent answers. The broker build at `5d6e02e4` used both modules at [2cb0637a](https://github.com/go-extras/golang-tools/commit/2cb0637a9026680dd92921e21fa456b822121039) through a local module proxy.

Both runs checked the one-minute load immediately before each arm. The largest value on the second run was 1.49268 against the 1.5 ceiling. The load check is a starting condition. A separate five-second sample of Docker CPU usage recorded no competing container work in the first two pairs. Other containers ran during parts of pairs 3 through 5. Their processes are outside both product trees but can affect elapsed time. All five pairs count toward the verdict. Using just the two quiet pairs as a sensitivity check gives CPU ratios of 0.3231, 0.4616 and 0.4491 in the order below. The second body edit exceeded 0.50 on its own. The predeclared limit applies to the five-pair median.

| Pair | Identical | Function body | Exported API |
| ---: | ---: | ---: | ---: |
| 1 | 0.3665 | 0.3946 | 0.3885 |
| 2 | 0.2798 | 0.5287 | 0.5097 |
| 3 | 0.3929 | 0.2854 | 0.4593 |
| 4 | 0.2922 | 0.2738 | 0.4065 |
| 5 | 0.4023 | 0.4792 | 0.3989 |

## Check the numbers

These are measurements of the two named builds with the .14 and .16
module pairs. The current broker also includes later changes. To recheck
the stored answers, load limits, trial order and paired ratios without
starting either program, run the following command from the repository root.

```sh
python3 -B -m unittest discover -s scripts -p test_linux_worktree_admission.py
```

The [summary](linux-amd64/boundary-x-tools-summary.json) includes the host, candidate, tool and archive digests. The [observation](linux-amd64/boundary-x-tools.json.gz) has SHA-256 `460d289058f16b0322a4e65f8dba3a028c9e099cf7f2a5786a1f44009bee9777` after decompression. The [oracle](linux-amd64/x-tools-oracle.json.gz) and [private gopls manifest](linux-amd64/backend.json) are unchanged.

Run this from the repository root to recompute the two ratios from the ledgers. Rechecking an archive additionally requires the corresponding ZIP, as described in the [qualification protocol](../../../../docs/shared-engine-qualification.md).

```sh
python3 -B - <<'PY'
import gzip, hashlib, json, statistics
from pathlib import Path

for build in ("022ce56c", "5d6e02e4"):
    folder = Path("research/qualification/results") / f"worktrees-{build}" / "linux-amd64"
    data = gzip.decompress((folder / "boundary-x-tools.json.gz").read_bytes())
    summary = json.loads((folder / "boundary-x-tools-summary.json").read_bytes())
    assert hashlib.sha256(data).hexdigest() == summary["observationSHA256"]
    rows = json.loads(data)["observations"]
    cells = {(x["repeat"], x["arm"], x["scenario"]): x["boundary"] for x in rows if x["complete"]}
    assert len(cells) == len(rows) == 40
    for case in ("identical", "body", "api"):
        cpu, time = [], []
        for n in range(5):
            def values(arm):
                point = cells[n, arm, case]
                delta = point["cpuSeconds"] - cells[n, arm, "ten-only"]["cpuSeconds"]
                assert delta > 0
                return delta, point["added"]["firstCorrectMs"]
            c, t = values("shared-gopls")
            cc, tt = values("shared-engine")
            cpu.append(cc / c)
            time.append(tt / t)
        for key, ratios in (("incrementalCPUGates", cpu), ("firstCorrectAnswerGates", time)):
            gate = summary[key][case]
            assert abs(statistics.median(ratios) - gate["medianRatio"]) < 1e-7
            print(build, case, key, gate["status"], round(gate["medianRatio"], 4))
PY
```
