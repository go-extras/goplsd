# Indexed analysis target measurements

The index and retained shared gopls returned the oracle's exact definition and
reference locations in all 30 cells. On this small fixture, the index used
28–32% less median proportional set size (PSS). Shared gopls completed the measured attach and
answered warm queries faster on all five target profiles. These are Linux host
measurements for five **analysis targets**. They measure a small saved-file
workload, outside the large-corpus acceptance matrix in issue #44.

## Paired observations

Each value is indexed MCP batch / retained shared gopls. Attach includes client
initialization and two verified semantic probes. A warm pair consists of one
`goplsd_index_batch` call or the corresponding definition and references LSP
requests. Latency medians pool 15 attaches and 120 warm pairs per arm and target.
CPU seconds and PSS are medians across the three cells in each arm. The CPU
interval covers the warm phase for all five clients in a cell.

| Analysis target | Attach and probes, ms | Warm pair, ms | Process-tree PSS, MiB | Warm CPU, s |
| --- | ---: | ---: | ---: | ---: |
| Linux amd64 | 265.55 / 72.22 | 85.51 / 6.08 | 41.8 / 59.0 | 1.28 / 0.10 |
| Linux arm64 | 410.33 / 52.71 | 119.72 / 3.47 | 43.0 / 59.4 | 2.91 / 0.11 |
| macOS amd64 | 402.85 / 46.49 | 112.22 / 3.13 | 41.3 / 59.4 | 2.85 / 0.08 |
| macOS arm64 | 492.39 / 75.00 | 164.51 / 6.28 | 42.1 / 59.9 | 3.09 / 0.09 |
| Windows amd64 | 959.42 / 179.34 | 277.72 / 10.32 | 41.2 / 60.4 | 4.08 / 0.12 |

PSS apportions shared pages across their users. These samples cover the product
process trees and exclude the harness. Each cell has one PSS sample taken one
second after the warm phase. Shared gopls ranged from 58.9 to 154.9 MiB across
cells. The upper values occurred in one cell each for macOS amd64, macOS arm64,
and Windows amd64. The short sampling interval limits conclusions about
long-running memory. The index ranged from 40.2 to 44.6 MiB. In each indexed
cell, the service counted 40 proof attempts and 40 complete worktree inventory
scans for 40 warm pairs. The Linux journal was unavailable on the overlay
filesystem. The measurements capture end-to-end latency and proof frequency.

[Per-cell evidence](../research/qualification/results/index-target-cost-linux-amd64.json)
includes timings, tree PSS and process counts, proof counters, executable and
oracle digests, and paired answer digests. All cells completed without an OOM
kill. The native differential test also checked profile isolation across the five
targets, amd64 v3, an ARM64 feature alias, an edit, and a profile change.

## Ten-worktree Linux amd64 regression control

Five fresh-process pairs compared master `adb4e42` and the target-profile
candidate `010c002` on the frozen large qualification corpus. Each build
attached ten agents to ten clean linked worktrees and answered eight sequential
batches per agent while the agents ran concurrently. Build order alternated.
Both builds used Go 1.27.4 and the same `v0.24.0-goplsd.3` backend as the native
oracle. The Linux amd64 container had six CPUs of quota, 6 GiB of memory, and
no swap. Worktrees were on tmpfs with an active Linux snapshot journal. The
prepared Go caches were on disk. Each cell started with an empty gopls disk
cache. Host load and the filesystem page cache were uncontrolled.

| Build | Ten attaches and probes, median s | Warm batch pooled p50 / p95, ms | Steady PSS, median MiB | Warm phase CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Master | 22.08 | 37.11 / 73.72 | 500.12 | 0.86 |
| Candidate | 23.69 | 43.17 / 122.50 | 492.97 | 0.74 |

All 800 warm batches matched the independent native oracle. Each of the ten
cells recorded 80 proof attempts and zero complete inventory scans. With one
ratio per pair, the median candidate/master ratio was 0.99 for attach time,
0.99 for steady PSS, 0.94 for warm CPU, and 0.98 for batch p50. The paired median
ratio for batch p95 was **1.25**. The five individual p95 ratios ranged from
0.62 to 4.52. The candidate had a higher p95 in three pairs. This run establishes
higher observed tail latency with substantial variation between rounds. It
provides a same-host regression control. The #44 latency threshold uses the
retained shared-gopls arm as its denominator.

At a 512-descriptor limit, first attach failed on both builds with
`unavailable_root`. A diagnostic build recorded `EMFILE` when opening a root
for the external dependency inventory. Both builds completed attach and
returned the correct answer at 4096 descriptors. The ten-worktree comparisons
use that same per-process limit for both arms. The host descriptor limit stayed the same.

[Raw A/B observations](../research/qualification/results/index-target-primary-ab-linux-amd64.json)
retain all rounds and binary identities. The [validated summary](../research/qualification/results/index-target-primary-ab-linux-amd64-summary.json)
reports paired ratios, CPU times, PSS ranges, and proof counts. For batch
cadence, use `driverInputs.samples.warmSchedule` in the raw data. The outer
A/B wrapper's schedule label describes the single-operation workload.

### Ten-worktree comparison at 6 GiB

At the same six-CPU and 6 GiB limits, the candidate completed a ten-worktree
cell with 80 verified warm batches. Retained shared gopls failed twice, in each
case after two verified attaches. Both failed cells recorded one cgroup OOM kill.
The series stopped after the second failure. This records the capacity boundary
of the constrained run. The #44 latency comparison needs complete paired cells.

[Raw capacity observations](../research/qualification/results/index-target-primary-6g-linux-amd64.json)
retain the successful indexed cell and both failed shared-gopls cells.

### Ten clean worktrees against retained shared gopls

Five fresh-process pairs on a separate Linux amd64 host used 12 CPUs of quota,
44 GiB of memory, and no swap. Both arms completed all ten attaches in every cell. All
400 warm definition/reference pairs per arm matched the independent native
oracle. The corpus, Go SDK,
backend, candidate executable, and oracle digests match the earlier constrained
run. Each pair alternated start order. The table gives medians across the five
cells. For warm p50 and p95, it gives the median of the five per-cell quantiles.

| Arm | Ten attaches and probes, s | Warm batch p50 / p95, ms | Steady PSS, MiB | Warm phase CPU, s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 12.88 | 86.05 / 162.73 | 542.24 | 5.71 |
| Retained shared gopls | 34.34 | 248.11 / 466.34 | 13,616.08 | 19.14 |

The candidate used **96.0% less steady PSS**, took **62.5% less time to attach
and verify the probes**, and spent **70.2% less warm CPU**. The batch p50 and
p95 were both about **35%** of their shared-gopls counterparts. The clean attach
and batch comparisons meet the 110% limits, and the available steady samples
are below the memory limit of 70% of shared gopls. One shared-gopls cell lost a
PSS sample, so its steady result is missing and the reported shared-gopls PSS
median uses four cells. All five indexed cells had steady measurements.

The checkout filesystem was tmpfs. For each indexed cell, 80 proof attempts
covered the 80 warm batches. Five contexts reused their snapshot journal with
zero complete scans, and the other five each performed eight complete scans.
The resource and latency results therefore include both proof modes.

[Raw direct observations](../research/qualification/results/index-target-primary-direct-linux-amd64.json)
retain every cell and its process-tree samples. The [validated summary](../research/qualification/results/index-target-primary-direct-linux-amd64-summary.json)
reports pooled batch p50 and p95 of 89.37 / 162.48 ms for indexed batch and
244.52 / 480.16 ms for shared gopls, alongside resource and proof counters.

To reproduce, use the primary corpus prepared with the default qualification
manifest, the same backend as the independent oracle, and fresh runtime state
for each arm.

```sh
ulimit -n 4096
python3 scripts/scale_indexed_mcp.py ptah \
  --prepared "$prepared" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-batch shared-gopls --scenarios saved --contexts 10 \
  --repeats 5 --rounds 8 --extended --pss-by-role --memory-settle-seconds 3 \
  --shared-prepared-go-caches --timeout 240 --output "$raw_direct"
```

Add `--worktree-state diverged` and a fresh output path to measure cold attach
with four modified Go files across four packages and one new Go file per
worktree. Each worktree has different marker content. The edits leave the fixed
query answers unchanged, so both modes use the same independent oracle.

### Ten independently diverged worktrees

The same 12-CPU, 44 GiB Linux cohort also exercised five cold-daemon pairs with
four modified Go files across four packages and one new Go file per worktree.
The marker contents differed by worktree. Both arms completed every attach, with
no OOM kills, and all 800 warm definition/reference pairs matched the oracle.
The table uses the same per-cell statistics as the clean-worktree table.

| Arm | Ten attaches and probes, s | Warm batch p50 / p95, ms | Steady PSS, MiB | Warm phase CPU, s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 27.25 | 95.33 / 165.90 | 612.24 | 5.99 |
| Retained shared gopls | 35.88 | 296.94 / 489.65 | 13,381.95 | 19.46 |

The five-round attach median was **76%** of shared gopls. Variation in indexed
attach was concentrated in the first round, when the changed packages had yet
to populate the shared Go build cache. Indexed batch ran first in that round
and took **142.11 s** and **1,269.58 CPU-seconds**. The four subsequent indexed
rounds took **27.01–27.25 s** including verified probes, and their attach CPU
was **42.28–43.19 CPU-seconds**. All five indexed cells recorded exactly ten
metadata jobs and 951 type checks. Two additional indexed runs of master on the
same diverged layout with the warmed Go build cache took **27.04–28.81 s** and
used **42.44–44.43 CPU-seconds**. The measured five-round median meets the 110% attach limit for this
shared-cache, cold-daemon series. The separate build-cache comparison below
measures fresh diverged export actions.

The Linux snapshot journal was available on tmpfs. In each indexed cell, five
contexts used it without a complete scan and the other five scanned on each
of their eight warm batches. All 80 batches recorded freshness proof attempts.

[Raw diverged observations](../research/qualification/results/index-target-primary-diverged-linux-amd64.json)
retain the first-round cost and every later cell. The [validated summary](../research/qualification/results/index-target-primary-diverged-linux-amd64-summary.json)
reports the pooled latency, resource ranges and proof counters. The [master control](../research/qualification/results/index-target-primary-diverged-master-linux-amd64.json)
records the two warmed repeats separately.

### Diverged worktree attachment with isolated Go build caches

The driver gave each of the three cells its own copies of the same prepared
Go build and offline module caches. The build cache was primed at the base
checkout and contained no export actions for the ten diverged checkout paths.
The cells ran the [candidate CI package](https://github.com/go-extras/goplsd/actions/runs/47572091493)
(PR head `ec6c0f8`, merge revision `907d25c`), the retained shared daemon,
and the [master CI package](https://github.com/go-extras/goplsd/actions/runs/47559741240)
(`adb4e42`) in that order. Each used a fresh process and an empty gopls disk
cache, with the same worktree paths, edits, SDK, qualified backend, and oracle.
The Linux amd64 limits were 12 CPUs, 44 GiB of memory, 4,096 descriptors,
and no swap. All 240 warm query pairs matched the oracle. Each indexed cell used
the journal for five worktrees and performed 40 warm full scans across the
other five.

| Arm | Ten attaches and probes, s | Attach CPU, s | Slowest individual attach and probes, s | Warm batch p50 / p95, ms | Steady PSS, MiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Indexed candidate | 164.42 | 1493.38 | 35.37 | 116.20 / 227.69 | 617.70 |
| Retained shared gopls | 39.05 | 270.89 | 5.27 | 217.49 / 390.55 | 12806.91 |
| Indexed master | 169.40 | 1511.50 | 36.28 | 124.18 / 205.68 | 617.25 |

Fresh diverged exports were expensive on both indexed builds. The candidate
spent 4.21 times the shared daemon's attach time and 5.51 times its attach
CPU. Master showed a similar cold cost on the same inputs. This diagnostic
has one observation per arm in a fixed order. The five-round shared-cache
series above remains the measured #44 comparison.

To reproduce, use the diverged comparison command above with `--repeats 1`
and `--timeout 300`. Omit `--shared-prepared-go-caches`. Before timing, prime the prepared Go
build cache from the pinned base checkout with `go list -deps -export -tags= ./...`
under the offline profile and prepared module cache. Run `indexed-batch`
with the candidate binary, `shared-gopls` with the same backend, and
`indexed-batch` with the master binary. Use a fresh output file for each cell.
The default driver copies both prepared caches before each cell and deletes
those copies afterward. The raw headers record `copied prepared fixture cache`
and `copied offline cache`.

The raw observations retain per-agent timing and answer digests for the
[candidate](../research/qualification/results/index-target-isolated-export-candidate-linux-amd64.json),
[shared gopls](../research/qualification/results/index-target-isolated-export-shared-linux-amd64.json),
and [master](../research/qualification/results/index-target-isolated-export-master-linux-amd64.json).

### Go export work after a checkout path changes

A separate Go 1.27.4 control moved one diverged worktree to a fresh absolute
path with the same source bytes and prepared module cache. It measured Go
commands outside the product. The package metadata query took about one second
at both paths and started no compilers.

| Export command | Checkout path | Wall time, s | CPU time, s | Compiler commands |
| --- | --- | ---: | ---: | ---: |
| `go list -deps -export` | Prepared path | 0.97 | 2.35 | 0 |
| `go list -deps -export` | New path, first call | 13.57 | 141.06 | 820 |
| `go list -deps -export` | New path, repeat | 0.97 | 2.35 | 0 |
| `go list -deps -export -trimpath` | Prepared path, first use of this flag | 39.78 | 444.77 | 2,036 |
| `go list -deps -export -trimpath` | New path, after the preceding preparation | 1.02 | 2.43 | 0 |

The Go compile action key includes the absolute package directory for ordinary
non-GOROOT packages. The new-path export cost is on the scale of the additional
CPU and wall time seen on each worktree during the first diverged indexed cell.
With `-trimpath`, Go uses module identity in the origin portion of the action
key and rewrites recorded source locations. The control demonstrates reuse for
identical source at different paths after priming that flag's cache namespace.
Worktrees with genuinely different inputs and navigation that uses imported
source locations need separate correctness and performance checks. The measured
product binaries use their ordinary flags.

To reproduce, use the same prepared Go build and module caches for the two
paths. Apply the fixed diverged edits to one owned worktree and run `go list`
with `-x -deps -tags= ./...`, then with `-export` twice. Prime `-export -trimpath`
at the original path before moving the worktree with `git worktree move` and
running the same command sequence at the fresh path. Count compiler commands
from Go's `-x` trace. The [command observations](../research/qualification/results/index-target-export-path-control-linux-amd64.json)
record the metadata, export and `-trimpath` samples and their exit statuses.

### CPU for the eleventh worktree

All 30 cells completed on the same Linux amd64 host, with 12 CPUs of quota,
44 GiB of memory, and no swap. Each of five rounds used separate fresh processes to measure ten background
query pairs alone and ten background pairs with an eleventh worktree being
attached and queried. The two additions used identical source and a
function-body edit. Both arms matched the independent oracle in every cell.
The incremental figures are medians of the per-round CPU differences from
the same arm's ten-only control.

| Scenario | Indexed MCP CPU, s | Shared gopls CPU, s | Indexed share |
| --- | ---: | ---: | ---: |
| Ten-only background control | 1.39 | 2.23 | 62.3% |
| Incremental CPU for an identical eleventh worktree | 1.66 | 26.21 | **6.3%** |
| Incremental CPU for the eleventh worktree with a body edit | 4.33 | 25.49 | **17.0%** |

Both additions meet the #44 limit of half the incremental CPU of shared gopls.
The [raw boundary observations](../research/qualification/results/index-target-primary-boundary-linux-amd64.json)
and [validated summary](../research/qualification/results/index-target-primary-boundary-linux-amd64-summary.json)
retain the total CPU, the paired baseline subtraction and all ranges.

```sh
ulimit -n 4096
python3 scripts/scale_indexed_boundary.py ptah \
  --prepared "$prepared" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-mcp shared-gopls --scenarios ten-only identical body \
  --repeats 5 --output "$raw_boundary"
```

### Individual definition and references requests

Each series ran five alternating pairs on the same Linux amd64 host, corpus,
and binaries as the ten-worktree batch comparison. One agent per worktree
called `goplsd_index_definition` or `goplsd_index_references` through
`goplsd mcp --indexed`. The shared-gopls arm sent the corresponding LSP
request. With a load of eight, each agent sent eight requests concurrently.
All reported responses matched the independent native oracle. Percentiles
pool the end-to-end times across agents and rounds.

| Operation | Concurrent requests per agent | Samples per arm | Indexed p50 / p95, ms | Shared gopls p50 / p95, ms |
| --- | ---: | ---: | ---: | ---: |
| Definition | 1 | 50 | 111.84 / 203.79 | 40.38 / 63.33 |
| Definition | 8 | 400 | 90.09 / 168.52 | 432.70 / 705.71 |
| References | 1 | 50 | 129.97 / 202.99 | 133.19 / 310.45 |
| References | 8 | 400 | 91.17 / 160.00 | 1104.62 / 1864.21 |

All four indexed p95 values met the #44 limit of 300 ms.
With one request per agent, every warm cell recorded ten proof attempts
and five full inventory scans. At eight requests per agent, every cell
recorded 80 proof attempts and five full scans. Five worktrees used the
tmpfs journal. Each of the other five performed one full scan. In the
concurrent series, 67–70 definition requests and 65–70 references requests
per cell joined a proof cohort. All cohort waiters completed within budget.

The raw observations and summaries retain the sample ranges and proof counters.

| Operation and load | Observations | Summary |
| --- | --- | --- |
| Definition, one | [JSON](../research/qualification/results/index-target-primary-definition-r1-linux-amd64.json) | [JSON](../research/qualification/results/index-target-primary-definition-r1-linux-amd64-summary.json) |
| Definition, eight | [JSON](../research/qualification/results/index-target-primary-definition-r8-linux-amd64.json) | [JSON](../research/qualification/results/index-target-primary-definition-r8-linux-amd64-summary.json) |
| References, one | [JSON](../research/qualification/results/index-target-primary-references-r1-linux-amd64.json) | [JSON](../research/qualification/results/index-target-primary-references-r1-linux-amd64-summary.json) |
| References, eight | [JSON](../research/qualification/results/index-target-primary-references-r8-linux-amd64.json) | [JSON](../research/qualification/results/index-target-primary-references-r8-linux-amd64-summary.json) |

To repeat a series, use the direct comparison command above with
`--arms indexed-mcp shared-gopls --operation definition` or
`--arms indexed-mcp shared-gopls --operation references` and select
`--rounds 1` or `--rounds 8` for the concurrent load.

### Reproduce the master/candidate control

To reproduce, prepare the primary corpus and its separate native oracle with
the default qualification manifest. Run this command with the two exact
broker executables and the same recorded Go and backend binaries.

```sh
ulimit -n 4096
python3 scripts/scale_indexed_binary_ab.py ptah \
  --prepared "$prepared" --oracle "$oracle" --go "$go" \
  --baseline "$master_broker" --candidate "$broker" \
  --backend "$backend" --manifest "$backend_manifest" \
  --operation batch --contexts 10 --requests-per-agent 8 --repeats 5 \
  --service-request-timeout 30 --timeout 600 --output "$raw_ab"
```

## Reproduction

Use a Linux amd64 environment with six CPUs of quota, 8 GiB of memory, and swap
disabled, and allow the runner to read process-tree PSS. The run used Go 1.27.4,
private gopls `v0.24.0-goplsd.3`, and broker source revision `c29a7f6`. The five
linked worktrees per cell use the pinned, identical `small` synthetic fixture
with one client per tree and no editor. Go build and module caches are prepared
before timing and shared across cells. Each cell starts with an empty gopls disk
cache. The OS page cache is uncontrolled. The two arms alternate order across
three rounds. Each agent sends eight warm pairs sequentially while its peers run
in parallel.

Use the default qualification manifest. Set `go`, `broker`, `backend`, and
`backend_manifest` to the corresponding absolute executable and sidecar paths.
Set `scratch` to a private, empty directory on the filesystem being measured.

```sh
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
  cell="$scratch/${target%/*}-${target#*/}"
  mkdir -p "$cell"
  python3 scripts/shared_index_oracle.py prepare small --go "$go" \
    --prepared "$cell/prepared" --analysis-target "$target"
  python3 scripts/shared_index_oracle.py oracle small --go "$go" \
    --prepared "$cell/prepared" --analysis-target "$target" \
    --backend "$backend" --output "$cell/oracle.json" --smoke
  python3 scripts/scale_indexed_mcp.py small --go "$go" \
    --prepared "$cell/prepared" --analysis-target "$target" \
    --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
    --oracle "$cell/oracle.json" --output "$cell/measurements.json" \
    --contexts 5 --repeats 3 --rounds 8 --timeout 60 \
    --arms indexed-batch shared-gopls --scenarios saved \
    --memory-settle-seconds 1 --shared-prepared-go-caches --smoke
done
```
