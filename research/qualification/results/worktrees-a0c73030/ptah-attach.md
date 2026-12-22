# Ptah first answers on Linux

[Issue #551](https://github.com/go-extras/goplsd/issues/551) concerns the
third editor to join ten independently edited copies of Ptah. On
`022ce56c`, its first correct answer took 8,901 ms, against 6,883 ms on
one shared private gopls server. On `a0c73030` those medians were 3,485 ms
and 6,527 ms. All ten editors on the latter build met the time limit in
both states. The faster build used more steady memory on edited trees.
Its median ratio was 68.6%, with one pair at 72.1%.

## Five pairs per state

Each row links the raw recording and the result. Steady memory is the
median process-tree PSS in MiB. The budget applies to the median of the
five paired ratios. The limit is 70% for memory and 110% for **each**
editor's first correct definition and references. The slowest column
identifies the editor with the highest median ratio. A ratio below 100%
favors the engine. Ratios use the individual pairs, so dividing the
rounded columns need not give the same answer.

| Build | Trees | Engine MiB | gopls MiB | Memory | Slowest editor | Time | Result |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `022ce56c` | [diverged](../worktrees-022ce56c/linux-amd64/mem-ptah-diverged-warm-10.json.gz) | 5276 | 10209 | 51.7% | 3 | 128.4% | [FAIL](../worktrees-022ce56c/linux-amd64/mem-ptah-diverged-warm-10-summary.json) |
| `022ce56c` | [identical](../worktrees-022ce56c/linux-amd64/mem-ptah-identical-warm-10.json.gz) | 3272 | 10656 | 34.6% | 1 | 99.5% | [PASS](../worktrees-022ce56c/linux-amd64/mem-ptah-identical-warm-10-summary.json) |
| `a0c73030` | [diverged](linux-amd64/mem-ptah-diverged-warm-10.json.gz) | 7852 | 11344 | 68.6% | 1 | 74.5% | [PASS](linux-amd64/mem-ptah-diverged-warm-10-summary.json) |
| `a0c73030` | [identical](linux-amd64/mem-ptah-identical-warm-10.json.gz) | 5124 | 11114 | 46.9% | 1 | 76.1% | [PASS](linux-amd64/mem-ptah-identical-warm-10-summary.json) |

| Build | Trees | 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 | 9 | 10 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `022ce56c` | diverged | 95.7% | 74.9% | 128.4% | 79.2% | 62.7% | 60.4% | 54.1% | 41.3% | 40.9% | 37.2% |
| `022ce56c` | identical | 99.5% | 51.0% | 82.4% | 85.4% | 50.3% | 39.8% | 29.0% | 19.2% | 25.9% | 29.5% |
| `a0c73030` | diverged | 74.5% | 51.4% | 53.1% | 53.0% | 54.1% | 50.6% | 46.1% | 41.7% | 38.5% | 35.2% |
| `a0c73030` | identical | 76.1% | 32.4% | 43.6% | 39.9% | 41.5% | 37.6% | 29.1% | 30.4% | 36.4% | 25.2% |

The ten paired observations for editor three on edited trees show how
much time it took to initialize the client. The first-answer columns
also include readiness and the first correct pair of queries.

| Build | Pair | Engine initialize, ms | Engine first, ms | gopls first, ms | Time | Memory |
| --- | --- | --- | --- | --- | --- | --- |
| `022ce56c` | 1 | 3188 | 9093 | 6883 | 132.1% | 51.7% |
| `022ce56c` | 2 | 2486 | 8192 | 12121 | 67.6% | 57.7% |
| `022ce56c` | 3 | 3038 | 8901 | 6934 | 128.4% | 50.7% |
| `022ce56c` | 4 | 760 | 6731 | 5653 | 119.1% | 52.7% |
| `022ce56c` | 5 | 3196 | 8922 | 6576 | 135.7% | 46.4% |
| `a0c73030` | 1 | 796 | 3706 | 7360 | 50.4% | 68.6% |
| `a0c73030` | 2 | 341 | 3447 | 5889 | 58.5% | 63.9% |
| `a0c73030` | 3 | 748 | 3849 | 7245 | 53.1% | 72.1% |
| `a0c73030` | 4 | 320 | 3141 | 6027 | 52.1% | 57.6% |
| `a0c73030` | 5 | 643 | 3485 | 6527 | 53.4% | 69.6% |

## Startup and CPU

The attachment clock starts after process launch and project registration.
The last two columns include that separate setup cost for editor one,
added within each trial before taking the median. These values are in ms.

| Build | Trees | Engine setup | gopls setup | Engine first | gopls first | Engine total | gopls total |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `022ce56c` | diverged | 315 | 72 | 10212 | 9720 | 10540 | 9791 |
| `022ce56c` | identical | 314 | 62 | 9500 | 9271 | 9814 | 9334 |
| `a0c73030` | diverged | 305 | 83 | 7197 | 9331 | 7514 | 9414 |
| `a0c73030` | identical | 248 | 52 | 6877 | 9098 | 7126 | 9129 |

The following medians cover CPU seconds during attachment and peak
sampled PSS in MiB for the full process trees.

| Build | Trees | Engine CPU | gopls CPU | Engine peak | gopls peak |
| --- | --- | --- | --- | --- | --- |
| `022ce56c` | diverged | 200.8 | 310.7 | 5276 | 10213 |
| `022ce56c` | identical | 153.3 | 328.7 | 3448 | 10718 |
| `a0c73030` | diverged | 179.6 | 296.9 | 7852 | 11373 |
| `a0c73030` | identical | 139.9 | 315.6 | 5138 | 11125 |

## Host and interpretation

All observations used six logical CPUs, Go 1.27.5, the same SDK and
private backend, the same [oracle](linux-amd64/ptah-oracle.json.gz)
and Ptah at `e4bfb85d0da1aa1ca4ab3090301e0517c48b6980`. All 40
preflight load readings were within 1.5. Other containers ran during
the earlier edited-tree comparison. The logs show their aggregate CPU
usage at five-second intervals over each series, including setup and
load waits. A busy interval averaged more than 0.1 cores.

| Load log | Trees | Elapsed s | Other CPU s | Other cores | Busy intervals |
| --- | --- | --- | --- | --- | --- |
| [`022ce56c`](../worktrees-022ce56c/linux-amd64/q251ep-load.tsv) | diverged | 1798 | 593.81 | 0.330 | 82/360 |
| [`022ce56c`](../worktrees-022ce56c/linux-amd64/q251ep-load.tsv) | identical | 1511 | 2.86 | 0.002 | 1/302 |
| [`a0c73030`](linux-amd64/q251nx-load.tsv) | diverged | 1486 | 1.69 | 0.001 | 2/297 |
| [`a0c73030`](linux-amd64/q251nx-load.tsv) | identical | 1440 | 0.00 | 0.000 | 0/287 |

The [later build](x-tools-attach.md) also changed the collector target,
package and symbol reuse, and startup work. The comparison measures
the combined result. It cannot isolate the contribution of any one
change from the different background load.

## Reproduction

[Rebuild the archives](rebuild.md) from their recorded revisions. For each
revision use its scripts with `scale_indexed_boundary_report.py`,
`engine_corpus_budget.py` and `steady_admission.py` from
`d4f1e59b69e47befe37d2e10aa6b34a845d74cbb`, and
`scale_engine_navigation_report.py`, `scale_shared_index.py` and
`scale_indexed_mcp.py` from
`f796cd829e49b51274a352a7e56cf43286f524e9`. Keep the original fixture builder.
Use the [saved-worktree procedure](../../../../docs/shared-engine-qualification.md)
for the pinned Ptah fixture with `--contexts 10 --rounds 8 --extended
--scenarios saved --repeats 5 --arms shared-gopls shared-engine
--max-reference-load1 1.5`. Run once with `--worktree-state diverged` and
again with `--worktree-state identical`. Each arm starts a fresh process
with an isolated copy of the prepared build cache. Each report includes
SHA-256 digests of the archive, broker, oracle and uncompressed observation.

To recheck all forty recorded editor trials, including the original miss,
run this command from the repository root.

```sh
python3 -B -m unittest discover -s scripts -p test_ptah_attachments.py
```
