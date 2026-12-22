# Time to the first x/tools answers on Linux

This checks [#526](https://github.com/go-extras/goplsd/issues/526). With ten clients attached one at a time, `a0c73030` stays within both limits in both states. The clock for each client starts before its connection opens and stops at the first correct definition and references. The service launch and project registration happen once, before this clock starts. The [eleventh worktree](../worktrees-5d6e02e4/x-tools-linux.md) has its own CPU test.

GoPLSD uses its embedded engine with package sharing. The baseline uses one private gopls daemon shared by all clients. Both must return the expected definitions and references. All runs used the same six-CPU Linux amd64 host, Go 1.27.5, private gopls v0.24.0-goplsd.4 and x/tools revision `1f9922d1dcc5836d5c5bcb552c8fed230f885372`. The two states start with independent edits or identical checkouts. Each trial copies the prepared Go build and module caches and starts with an empty gopls disk cache. The operating system's file cache was uncontrolled.

Each cell has five rounds with alternating arm order. The ratio is the median of the five same-round GoPLSD to gopls ratios. The limit is 1.10 for the first correct result at **each** attachment and 0.70 for steady memory across the process tree. Absolute columns show separate medians, so dividing them need not give the paired ratio. Attach CPU covers all ten attachments and is reported in seconds. The absolute answer times below refer to `a0c73030`.

The [eleventh worktree](x-tools-boundary.md) has its own measurement with a fixed background workload.

## Independent edits

| Run | Steady memory, GoPLSD / gopls (MiB) | Paired ratio | Attach CPU, GoPLSD / gopls (s) | First answers over 1.10 |
| --- | ---: | ---: | ---: | --- |
| [`022ce56c`](../worktrees-022ce56c/linux-amd64/mem-x-tools-diverged-warm-10-summary.json) | 1337.9 / 2485.3 | 0.540 | 39.30 / 38.62 | 1, 2, 3, 10 |
| [`adee1f3d`](../worktrees-adee1f3d/linux-amd64/mem-x-tools-diverged-warm-10-summary.json) | 1563.2 / 2471.2 | 0.635 | 31.11 / 39.67 | 1 |
| [`09b45cee`](../worktrees-09b45cee/linux-amd64/mem-x-tools-diverged-warm-10-summary.json) | 1567.8 / 2634.7 | 0.594 | 29.34 / 37.82 | 1 |
| [`a0c73030`](../worktrees-a0c73030/linux-amd64/mem-x-tools-diverged-warm-10-summary.json) | 1563.4 / 2612.4 | 0.598 | 29.84 / 38.40 | None |

| Attachment | `022ce56c` ratio | `adee1f3d` ratio | `09b45cee` ratio | `a0c73030` ratio | GoPLSD, ms | gopls, ms | Final verdict |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| 1 | 1.334 | 1.198 | 1.148 | 1.036 | 1395.1 | 1335.2 | PASS |
| 2 | 1.155 | 0.666 | 0.672 | 0.700 | 592.3 | 911.3 | PASS |
| 3 | 1.601 | 0.692 | 0.722 | 0.697 | 650.8 | 932.8 | PASS |
| 4 | 0.978 | 0.728 | 0.672 | 0.675 | 641.2 | 949.7 | PASS |
| 5 | 0.957 | 0.673 | 0.669 | 0.669 | 651.3 | 973.8 | PASS |
| 6 | 0.968 | 0.789 | 0.734 | 0.646 | 683.2 | 1064.5 | PASS |
| 7 | 1.042 | 0.606 | 0.651 | 0.667 | 608.3 | 986.5 | PASS |
| 8 | 1.058 | 0.583 | 0.540 | 0.536 | 497.1 | 945.8 | PASS |
| 9 | 1.023 | 0.722 | 0.675 | 0.721 | 617.9 | 874.8 | PASS |
| 10 | 1.128 | 0.630 | 0.590 | 0.568 | 491.5 | 865.2 | PASS |

## Identical trees

| Run | Steady memory, GoPLSD / gopls (MiB) | Paired ratio | Attach CPU, GoPLSD / gopls (s) | First answers over 1.10 |
| --- | ---: | ---: | ---: | --- |
| [`022ce56c`](../worktrees-022ce56c/linux-amd64/mem-x-tools-identical-warm-10-summary.json) | 976.6 / 2539.1 | 0.384 | 30.00 / 38.43 | 1, 3 |
| [`adee1f3d`](../worktrees-adee1f3d/linux-amd64/mem-x-tools-identical-warm-10-summary.json) | 1043.4 / 2529.7 | 0.421 | 21.40 / 39.65 | 1 |
| [`09b45cee`](../worktrees-09b45cee/linux-amd64/mem-x-tools-identical-warm-10-summary.json) | 1051.8 / 2463.2 | 0.429 | 21.00 / 38.38 | 1 |
| [`a0c73030`](../worktrees-a0c73030/linux-amd64/mem-x-tools-identical-warm-10-summary.json) | 1046.1 / 2561.4 | 0.423 | 21.67 / 37.58 | None |

| Attachment | `022ce56c` ratio | `adee1f3d` ratio | `09b45cee` ratio | `a0c73030` ratio | GoPLSD, ms | gopls, ms | Final verdict |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| 1 | 1.415 | 1.239 | 1.280 | 1.029 | 1318.4 | 1223.3 | PASS |
| 2 | 0.892 | 0.433 | 0.453 | 0.487 | 456.3 | 889.4 | PASS |
| 3 | 1.310 | 0.481 | 0.514 | 0.493 | 457.7 | 913.9 | PASS |
| 4 | 0.881 | 0.542 | 0.505 | 0.469 | 487.2 | 1103.9 | PASS |
| 5 | 0.801 | 0.494 | 0.493 | 0.504 | 503.1 | 965.4 | PASS |
| 6 | 0.750 | 0.495 | 0.502 | 0.531 | 509.1 | 958.0 | PASS |
| 7 | 0.846 | 0.474 | 0.556 | 0.510 | 533.1 | 935.9 | PASS |
| 8 | 0.806 | 0.406 | 0.479 | 0.464 | 443.6 | 883.7 | PASS |
| 9 | 0.808 | 0.459 | 0.437 | 0.428 | 379.6 | 880.6 | PASS |
| 10 | 0.838 | 0.477 | 0.489 | 0.454 | 390.3 | 855.0 | PASS |

## First client by round

| Build | State | 1 | 2 | 3 | 4 | 5 | Median |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 022ce56c | diverged | 1.334 | 1.472 | 1.370 | 1.305 | 1.307 | 1.334 |
| 022ce56c | identical | 1.455 | 1.137 | 1.415 | 1.349 | 1.430 | 1.415 |
| adee1f3d | diverged | 1.198 | 1.182 | 1.344 | 1.191 | 1.313 | 1.198 |
| adee1f3d | identical | 1.376 | 1.259 | 0.747 | 1.110 | 1.239 | 1.239 |
| 09b45cee | diverged | 1.172 | 1.071 | 1.148 | 1.210 | 1.148 | 1.148 |
| 09b45cee | identical | 1.283 | 1.471 | 1.066 | 1.280 | 1.173 | 1.280 |
| a0c73030 | diverged | 1.059 | 0.958 | 0.995 | 1.184 | 1.036 | 1.036 |
| a0c73030 | identical | 0.944 | 1.029 | 1.059 | 1.416 | 1.027 | 1.029 |

## Service launch outside the gate

The last column adds setup and first-client time within each trial, then takes each arm's median. This estimate excludes work between the timers. It helps show what a user starting from a stopped service would wait for.

| Build | State | Launch and registration, GoPLSD / gopls (ms) | Including first client, GoPLSD / gopls (ms) |
| --- | --- | ---: | ---: |
| 022ce56c | diverged | 175.9 / 61.4 | 1921.6 / 1392.7 |
| 022ce56c | identical | 177.3 / 20.9 | 1896.4 / 1254.9 |
| adee1f3d | diverged | 187.0 / 31.2 | 1925.1 / 1445.3 |
| adee1f3d | identical | 174.0 / 31.1 | 1774.1 / 1419.5 |
| 09b45cee | diverged | 181.3 / 31.0 | 1669.4 / 1338.9 |
| 09b45cee | identical | 175.5 / 31.1 | 1745.0 / 1290.5 |
| a0c73030 | diverged | 169.8 / 61.4 | 1564.9 / 1397.2 |
| a0c73030 | identical | 173.4 / 61.4 | 1490.6 / 1248.7 |

## Builds and load

The two Go modules for each measurement came from a local file proxy. The links identify their source trees. The reports carry full digests. The ZIP version for a broker is `v0.0.0-team.` followed by the first 12 hexadecimal digits of the commit.

| Broker | Fork source | ZIP digest prefix | Broker digest prefix | Raw and reduced results |
| --- | --- | --- | --- | --- |
| [`022ce56c`](https://github.com/go-extras/goplsd/commit/022ce56c319cfa7b6355b07d0a9ef14ef10e0bb0) | [`.14` at `6f2b16b0`](https://github.com/go-extras/golang-tools/commit/6f2b16b096284a21012d0909da9470caab117d9f) | `3fe0e64c594b` | `b1c14782b9b1` | [Directory](../worktrees-022ce56c/linux-amd64/) |
| [`adee1f3d`](https://github.com/go-extras/goplsd/commit/adee1f3d8a537b90188e3effe90853e655bf889b) | [`.17` at `a5c8c9b3`](https://github.com/go-extras/golang-tools/commit/a5c8c9b33a50d5927a1dc0327beef7b124b9bd0e) | `97dc5c57b4e0` | `a0c8a3572286` | [Directory](../worktrees-adee1f3d/linux-amd64/) |
| [`09b45cee`](https://github.com/go-extras/goplsd/commit/09b45cee29c6afce0ebc5de28224d33707103bb8) | [`.18` at `b7e31ca3`](https://github.com/go-extras/golang-tools/commit/b7e31ca36071c7798ecb161ab7c28e275d062f9c) | `599c48489808` | `7cf6b78d698b` | [Directory](../worktrees-09b45cee/linux-amd64/) |
| [`a0c73030`](https://github.com/go-extras/goplsd/commit/a0c73030da67272db105068720455b247b9fbb42) | [`.19` at `45c186f7`](https://github.com/go-extras/golang-tools/commit/45c186f717a81e8cc383e8e782dcdbbe187e5936) | `a19646acc245` | `0a16390cfcf9` | [Directory](../worktrees-a0c73030/linux-amd64/) |

The first change after .14 allows parallel source checks and uses Go’s default garbage collection target for the shared engine on Linux. The .17 fork also bounds speculative analysis. Version .18 defers dependency symbol tables until needed. Version .19 avoids hashing the executable twice and lets metadata processing overlap the final source check. More than one variable changed across builds. These runs measure the combined result.

The starting load limit was 1.5 for each arm. Other Docker workloads sometimes ran during a cell. Their CPU is outside both product trees but can affect elapsed time. The table covers the whole series, including waits. All five pairs count, including the slowest.

| Broker | One-minute load before each arm, range | Other containers, CPU seconds | Load trace |
| --- | ---: | ---: | --- |
| 022ce56c | 1.2344 to 1.4893 | 0.00 | [Five-second samples](../worktrees-022ce56c/linux-amd64/x-tools-attach-load.tsv) |
| adee1f3d | 1.2202 to 1.4990 | 1684.10 | [Five-second samples](../worktrees-adee1f3d/linux-amd64/x-tools-attach-load.tsv) |
| 09b45cee | 0.3525 to 1.4995 | 0.00 | [Five-second samples](../worktrees-09b45cee/linux-amd64/x-tools-attach-load.tsv) |
| a0c73030 | 0.7598 to 1.4814 | 25.67 | [Five-second samples](../worktrees-a0c73030/linux-amd64/x-tools-attach-load.tsv) |

## Recheck the results

The first pair is the first definition and references for a worktree. The driver also verifies the rest of the initial probes and four warm rounds. Each raw record includes the oracle answer digests. Both states use the original x/tools checkout and probes. The driver file changed between .14 and .17. The source that prepares independent edits and the resulting patch digests agree across all four runs.

To repeat a trial, prepare the [x/tools fixture](../../../../docs/shared-engine-qualification.md#arms) and run `scripts/scale_indexed_mcp.py x-tools` with `--arms shared-gopls shared-engine --contexts 10 --rounds 8 --extended --scenarios saved --repeats 5 --max-reference-load1 1.5` and either `--worktree-state identical` or `--worktree-state diverged`. Pass the SDK, broker, prepared fixture, backend, manifest, oracle and output paths. Archive verification uses `scripts/scale_engine_navigation_report.py` with the original ZIP and its digest.

Run this from the repository root to reproduce the memory ratio followed by the ten first-answer ratios. This only uses the published observations.

```sh
python3 - <<'PY'
import gzip, hashlib, json
from pathlib import Path
from statistics import median

for rev in ("022ce56c", "adee1f3d", "09b45cee", "a0c73030"):
    folder = Path("research/qualification/results") / f"worktrees-{rev}" / "linux-amd64"
    for state in ("identical", "diverged"):
        name = f"mem-x-tools-{state}-warm-10"
        summary = json.loads((folder / f"{name}-summary.json").read_bytes())
        raw = gzip.decompress((folder / f"{name}.json.gz").read_bytes())
        assert hashlib.sha256(raw).hexdigest() == summary["observationSHA256"]
        rows = json.loads(raw)["observations"]
        assert len(rows) == 10 and all(r["complete"] for r in rows)
        values = {(r["repeat"], r["arm"]): [r["steadyPSSBytes"]] +
                  [x["firstCorrectMs"] for x in r["initial"]] for r in rows}
        assert len(values) == 10 and all(len(a) == 11 for a in values.values())
        gates = [summary["steadyMemoryGate"], *summary["firstCorrectMsByAttachment"]]
        assert len(gates) == 11
        ratios = []
        for i, gate in enumerate(gates):
            ratio = median(values[k, "shared-engine"][i] / values[k, "shared-gopls"][i] for k in range(5))
            assert abs(gate["medianRatio"] - ratio) < 1e-8
            assert (ratio <= (0.70 if i == 0 else 1.10)) == (gate["status"] == "PASS")
            ratios.append(round(ratio, 3))
        print(rev, state, ratios)
PY
```
