# Indexed vendor profiles

The saved-file index accepts vendor mode, directory exclusions, and a finite set
of gopls settings. The [runtime guide](runtime.md#indexed-saved-file-queries)
lists the supported profile options and refusal conditions.

## Correctness

- `TestIndexedMCPVendorSelection` checks automatic and explicit vendor mode,
  a saved vendor edit, and refusal of missing or inconsistent vendor metadata.
  Definition and references also refuse query positions in vendor files.
- `TestIndexedMCPSymlinkedVendor` checks canonical locations and observes a
  saved change when the selected vendor directory points outside the checkout.
  A changed alias target invalidates the old connection. Reconnecting selects
  the new physical tree.
- `TestIndexedMCPVendoredReplacementWithoutOriginal` resolves a vendored
  dependency after its original local replacement is gone, in both module
  and workspace mode.
- `TestVendorWorkspaceRejectsModuleAliasRetargetDuringPublication` verifies
  that a retargeted main-module alias cannot publish a new generation.
- `TestNativeIndexedVendorMatchesNative` compares exact definition and
  reference locations with the qualified native gopls on a single module and
  a multi-module `go.work`. Each case applies the same vendor mode, settings,
  and directory filter to both products. The comparison covers simultaneous
  live sibling worktrees and a saved edit in one of them.
- `TestIndexedMCPWorkspaceDirectoryExclusions` checks parent exclusion and
  separate selection of an independently registered nested worktree.
- `TestIndexedMCPRejectsUnknownOrInvalidSettings` checks explicit diagnostics
  for unknown source-selection settings and invalid values of supported settings.

The Go SDK validates `vendor/modules.txt` against the effective module graph.
The index binds the inspected manifest bytes and the selected vendored sources
to the input observation before publication. Vendor mode and source-affecting
settings contribute to the profile identity. Package artifacts also key their
selected source and dependency inputs. Paths used by the Go SDK can contain an
alias. Inventories and returned locations use the corresponding physical paths.

## Vendor workspace comparison

This fixed synthetic fixture has two main modules, 24 generated package pairs,
one selected vendored dependency, and two probes. The probes cover a symbol in
another main module and one in vendor. The timing cohort held one or five linked
worktrees concurrently. Each arm ran with a fresh process tree in five paired
rounds. Run order alternated between indexed MCP batch and retained shared gopls.
The native comparison and independent oracle used the same
[`v0.24.0-goplsd.4` backend build](https://github.com/go-extras/goplsd/actions/runs/47620318228/artifacts/15975278203). The indexed arm had no native gopls session.

The measured broker was `27eeb0d` with Go 1.27.4 on macOS arm64, 11 logical CPUs,
and 36 GiB of physical memory. The worktrees and prepared Go caches were on APFS.
The driver used `GOMAXPROCS=4`, a per-process limit of 224 descriptors, and a
3 GiB product-tree footprint stop. It retained the prepared Go build cache and
used a fresh gopls disk cache per cell. OS cache state and host load were
uncontrolled. No editor was running in the measured workload.

All 20 cells completed and all 600 definition/reference pairs matched the
independent oracle, including initial probes. Each worktree then performed
8 warm pairs. The indexed arm made one `goplsd_index_batch` call per pair. The
shared daemon handled one definition call and one references call per pair.
Attach includes initialization and the first two verified pairs per worktree.
Ranges show the observed minimum and maximum across five cells. Warm p50 and
p95 pool the 40 or 200 measured pairs per arm and context count.

| Worktrees | Arm | Total attach median (range), ms | Warm p50 / p95, ms | Steady physical footprint median (range), MiB | Attach / warm CPU, s | Peak sampled product FDs |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 1 | Indexed batch | 820 (725–904) | 101.59 / 176.42 | 21.77 (19.20–22.05) | 0.57 / 0.58 | 48 |
| 1 | Shared gopls | 162 (130–184) | 0.84 / 3.47 | 40.10 (38.67–137.47) | 0.29 / 0.02 | 13 |
| 5 | Indexed batch | 2,890 (2,781–3,156) | 94.71 / 137.08 | 55.33 (54.44–55.69) | 2.23 / 2.76 | 106 |
| 5 | Shared gopls | 572 (546–583) | 1.14 / 2.25 | 71.20 (70.58–166.20) | 1.15 / 0.06 | 35 |

Indexed batch used 46% less median steady physical footprint with one worktree
and 22% less with five. It took more CPU and had higher attach and warm latency
in both cohorts. In every indexed cell there were 10 proof attempts and 10
inventory scans per worktree. Initial type checks stayed at 51 for both context
counts. This fixture measures vendor workspaces. The existing large-corpus Linux
qualification covers the read-only module scope.

The raw files preserve every observation and the tool and manifest identities.
See [one worktree](../research/qualification/results/indexed-vendor-1-v4-darwin-arm64.json.gz),
[five worktrees](../research/qualification/results/indexed-vendor-5-v4-darwin-arm64.json.gz),
and the [independent oracle](../research/qualification/results/indexed-vendor-oracle-v4-darwin-arm64.json).
The earlier `.3` pilot at `5c8efd5` showed the same memory and latency tradeoff.
It also matched all 600 pairs. See the
[one-worktree pilot](../research/qualification/results/indexed-vendor-1-darwin-arm64.json.gz),
[five-worktree pilot](../research/qualification/results/indexed-vendor-5-darwin-arm64.json.gz),
and [pilot oracle](../research/qualification/results/indexed-vendor-oracle-darwin-arm64.json).


## Read-only module regression control

An exploratory control ran five alternating broker-binary pairs with ten linked
worktrees of the original `small` corpus and eight sequential batch pairs per
agent. The binaries were the workspace baseline `06d3271` and vendor candidate
`5c8efd5`. The prepared fixture, backend, and oracle were shared. Both binaries
completed 400 warm and 100 initial pairs, with 80 proof attempts and 80 inventory
scans in each warm cell. The Linux PSS counter is unavailable for this macOS
control. Both arms used the APFS benchmark volume. The raw driver carries a
fixed volume-class label. Its effective warm scheduling is recorded as
`sequential-per-agent`.

| Broker | Median total attach, ms | Pooled warm p50, ms | Pooled warm p95, ms |
| --- | ---: | ---: | ---: |
| Workspace baseline | 6,811 | 185.82 | 257.65 |
| Vendor candidate | 6,543 | 217.96 | 379.41 |

The first comparison recorded a higher warm tail in four of five pairs. The
median paired p95 ratio was 1.27, with a range of 0.85–2.46. See the
[original A/B observations](../research/qualification/results/indexed-vendor-readonly-ab-darwin-arm64.json.gz).

The follow-up used the same fixture, process cap, and work schedule. It used
master `e8fd23b`, candidate `27eeb0d`, and the qualified `.4` backend. The A/A
control ran the exact same master binary in both positions. Each row has 400
warm pairs. Each indexed cell again recorded 80 proof attempts and 80 scans.

| Control | Baseline / second-arm warm p50, ms | Baseline / second-arm warm p95, ms | Median paired p95 ratio (range) |
| --- | ---: | ---: | ---: |
| Master vs. the same master | 188.17 / 187.71 | 265.69 / 247.75 | 0.95 (0.65–1.28) |
| Master vs. vendor candidate | 253.79 / 193.03 | 451.28 / 477.28 | 0.61 (0.58–0.88) |

Every follow-up A/B pair had a lower candidate p95. Pooling all samples across
rounds yielded a candidate p95 5.8% higher. The initial result was sensitive to
round and host conditions. The one-minute load sampled before the follow-up A/B
cells ranged from 11.95 to 30.24 on 11 logical CPUs. These controls describe the
small read-only corpus and leave the large-corpus acceptance measurements scoped
to their original workload. See the
[same-binary observations](../research/qualification/results/indexed-vendor-readonly-aa-v4-darwin-arm64.json.gz)
and [master and candidate observations](../research/qualification/results/indexed-vendor-readonly-ab-v4-darwin-arm64.json.gz).

## Original profile on macOS after vendor support

Five alternating pairs compared indexed MCP batch with retained shared gopls
on ten clean linked worktrees of the original, pinned large corpus. The indexed
arm used `goplsd` from the `v0.1.1-rc.3` qualified package at `ffd3255`. Both arms
used the same `v0.24.0-goplsd.4` backend, Go 1.27.4, and independent oracle. The
frozen corpus profile targets `linux/amd64` with cgo disabled. The binaries
ran locally on macOS ARM64. The Go build and module caches were shared across
cells, and each cell started with a fresh native disk cache. The Apple Silicon
host had 11 logical CPUs. Its one-minute load was 39.38 at the start and 41.83
at the end. [Qualified package
run](https://github.com/go-extras/goplsd/actions/runs/47646486367/attempts/2).

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady physical footprint, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 22.09 | 246.38 / 372.08 | 488.79 | 8.19 |
| Retained shared gopls | 90.68 | 381.76 / 862.18 | 13,147.01 | 13.02 |

All ten cells completed. Both arms matched the oracle for all 1,000 pairs,
including 400 warm pairs per arm. The indexed arm used 96.3% less steady
physical footprint, completed the initial probes 4.11 times as fast, and
spent 37.1% less warm CPU. The displayed batch percentiles pool all warm
observations. The standard summary also gives the median and range of the
individual cell percentiles.
[Sanitized raw cells](../research/qualification/results/indexed-vendor-post-clean-darwin-arm64.json.gz)
and [validated summary](../research/qualification/results/indexed-vendor-post-clean-darwin-arm64-summary.json).

![Original-profile clean worktree comparison on macOS](scale-figures/indexed-vendor-post-clean-darwin-arm64.svg)

The corpus and Go caches were on APFS. The benchmark kept its private socket
directory in the system temporary directory. A setup attempt with the socket
directory under a group-writable volume was refused before any measurement.
This series covers the clean part of the [frozen workload and
qualification gates](https://github.com/go-extras/goplsd/issues/44#issuecomment-7385978615).

### Ten diverged worktrees after a service restart

The second series used the same binaries, platform, analysis profile, and
oracle. Before connecting any agents, the driver edited four Go files in four
packages and added one Go file in each worktree. The ten worktrees had distinct
edit contents. Each cell opened a fresh daemon with the worktrees already
changed. The driver reused the same worktree paths and prepared Go build and
module caches across rounds. The first round was the first use of those
diverged paths in this series. The one-minute load was 52.75 at the start and
40.04 at the end. Each process had a limit of 224 descriptors. The highest
sampled product process used 210, and system headroom stayed above 202,000.

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady physical footprint, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 54.71 | 198.61 / 307.30 | 547.10 | 7.40 |
| Retained shared gopls | 86.87 | 300.71 / 797.86 | 12,445.82 | 10.30 |

All 1,000 query pairs matched the oracle, including 400 warm pairs per arm.
Indexed used 95.6% less steady physical footprint and 28.2% less warm CPU.
Median initialization and probe time was 37.0% lower. Indexed lost the first
round by 2.60× and won each subsequent round.

| Round | First arm | Indexed initialization and probes, s | Shared gopls initialization and probes, s | Indexed / shared attach CPU, s |
| ---: | --- | ---: | ---: | ---: |
| 1 | Indexed batch | 219.10 | 84.34 | 869.65 / 230.05 |
| 2 | Shared gopls | 54.71 | 86.89 | 56.97 / 237.73 |
| 3 | Indexed batch | 46.30 | 86.87 | 52.57 / 232.67 |
| 4 | Shared gopls | 57.05 | 75.15 | 59.67 / 211.74 |
| 5 | Indexed batch | 37.59 | 89.45 | 52.10 / 217.18 |

All five indexed rounds recorded 10 metadata jobs, 543 compiler export loads,
951 type checks, and 100 each of proof attempts and inventory scans. Indexed
attach CPU fell from 869.65 s to 52.10–59.67 s with those counts unchanged.
The [first-use stage timings](#first-use-stage-timings-for-diverged-worktrees)
below locate the added delay.

[Sanitized raw cells](../research/qualification/results/indexed-vendor-post-diverged-darwin-arm64.json.gz)
and [validated summary](../research/qualification/results/indexed-vendor-post-diverged-darwin-arm64-summary.json).

![Original-profile diverged worktree comparison on macOS](scale-figures/indexed-vendor-post-diverged-darwin-arm64.svg)

### Ten diverged worktrees on an idle host

The two series above ran the `v0.1.1-rc.3` broker on a heavily loaded 11-CPU
host. An otherwise idle macOS host is the reference for the warm batch p50
verdict in [#228](https://github.com/go-extras/goplsd/issues/228). This series
repeated the diverged workload on an Apple Silicon host with 18 logical CPUs and
48 GiB of memory, without other benchmark work. `goplsd` and the private backend
were built from master at `21df37f` with Go 1.27.4, and the native oracle was
recorded with that backend. The artifact store was off. Worktree edits, caches,
descriptor limit, and rounds were as in the previous series. The benchmark's
own processes raised the one-minute load to 22.64 at the start of the first
cell and 12.74 at the end of the last; the fifteen-minute average was 1.39
before setup.

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady physical footprint, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 95.33 | 150.26 / 183.97 | 517.27 | 4.89 |
| Retained shared gopls | 107.09 | 121.22 / 454.06 | 11,043.90 | 5.61 |

All 1,000 query pairs matched the oracle, including 400 warm pairs per arm.
Indexed batch answered warm requests more slowly at the median and faster at
p95. On the loaded host it was faster at both. The two series differ in host
hardware, load, and broker revision, so this comparison does not attribute
the reversal to any one of them. The pooled warm p50 was 124.0% of shared gopls. The paired statistic of
#228 takes the nearest-rank warm p50 of each cell and the median of the five
per-round ratios: 131.6%, from ratios of 1.374, 1.357, 1.316, 1.147, and 1.108.
The pooled p95 was 40.5% of shared gopls, and the paired p95 51.7%.

| Round | First arm | Indexed initialization and probes, s | Shared gopls initialization and probes, s | Indexed / shared attach CPU, s |
| ---: | --- | ---: | ---: | ---: |
| 1 | Indexed batch | 95.33 | 110.74 | 88.85 / 193.10 |
| 2 | Shared gopls | 96.79 | 107.09 | 86.08 / 184.14 |
| 3 | Indexed batch | 96.41 | 110.99 | 86.52 / 200.74 |
| 4 | Shared gopls | 88.82 | 104.02 | 75.77 / 171.24 |
| 5 | Indexed batch | 87.74 | 99.84 | 73.77 / 162.83 |

The first use of the diverged paths took 86.1% of the shared gopls time, and
every later round also met the 110% limit. Each indexed round recorded 20 metadata jobs,
864 type checks, and 100 inventory scans. The highest sampled process used 215
of its 224 descriptors.

[Sanitized raw cells](../research/qualification/results/indexed-vendor-idle-diverged-darwin-arm64.json.gz)
and [validated summary](../research/qualification/results/indexed-vendor-idle-diverged-darwin-arm64-summary.json).

![Original-profile diverged worktree comparison on an idle macOS host](scale-figures/indexed-vendor-idle-diverged-darwin-arm64.svg)

### Warm batch retest on the idle macOS host

`bbf181ce` passed [#228](https://github.com/go-extras/goplsd/issues/228)
on ten diverged Ptah worktrees. Median paired latency was **53.29%** of
retained shared gopls at p50 and **24.53%** at p95. The limit for
each percentile was 110%. The earlier `21df37f` result above remains a
failure at p50. Since the toolchain and other code also changed, use the
same-round ratios below to compare the candidate with shared gopls.

Each batch requests both the definition and the references for one symbol. The control
executes the two equivalent calls. Each cell has ten agents, one per worktree,
with two initial probes and eight warm query pairs each. All 1,000 pairs
matched the independent oracle. Times show indexed batch / shared gopls.

| Round | First arm | p50 (ms) | p50 ratio | p95 (ms) | p95 ratio |
| ---: | --- | ---: | ---: | ---: | ---: |
| 1 | indexed-batch | 70.86 / 119.21 | 59.44% | 97.71 / 328.07 | 29.78% |
| 2 | shared-gopls | 69.61 / 140.98 | 49.38% | 95.46 / 389.14 | 24.53% |
| 3 | indexed-batch | 71.81 / 156.96 | 45.75% | 98.24 / 386.16 | 25.44% |
| 4 | shared-gopls | 69.70 / 110.81 | 62.90% | 92.21 / 422.04 | 21.85% |
| 5 | indexed-batch | 70.61 / 132.51 | 53.29% | 97.94 / 406.12 | 24.12% |

The median steady physical footprint was 648.5 MiB for indexed batch and
12,013.3 MiB for shared gopls. The median whole-tree CPU time for the warm
phase was 2.64 s and 5.64 s respectively. The 18-core Apple M5 Pro had 48 GiB
of memory. Starting one-minute loads ranged from 2.13 to 4.39 with a 4.5 limit.
The highest sampled descriptor count was 214 per process against a 224 limit.
The system had at least 361,564 free file slots at every sample.

The [checkout verifier](../internal/watch/small_leaf_darwin.go) can check small APFS
directories during the parent enumeration. It verifies the live directory
binding and each file. Under concurrent load it keeps more children together
once other walks already occupy the available workers. All ten indexed clients
used saved files with the artifact store off, no editors and no native sessions.

- [Raw observations](../research/qualification/results/ptah-batch-bbf181ce-darwin-arm64.json.gz) and [paired calculation](../research/qualification/results/README.md#reproduce-the-idle-macos-batch-result)
- [Oracle](../research/qualification/results/ptah-batch-bbf181ce-darwin-arm64-oracle.json.gz) and [private gopls manifest](../research/qualification/results/ptah-batch-bbf181ce-darwin-arm64-backend.json)

### CPU for the eleventh worktree on macOS

Five alternating rounds measured a ten-worktree background control, one extra
identical worktree, and one extra worktree with a function-body edit. Each
cell started a fresh service. The ten initial agents stayed resident and each
made one verified background query pair while the eleventh agent attached and
made its two initial query pairs. The incremental CPU subtracts that arm's
same-round ten-only control from its measured total. The table shows medians
and ranges across five rounds in whole product-tree CPU seconds.

| Scenario | Indexed MCP, CPU-s | Retained shared gopls, CPU-s | Indexed share |
| --- | ---: | ---: | ---: |
| Ten-only background control | 2.98 (2.56–3.59) | 0.97 (0.89–2.54) | — |
| Increment for an identical worktree | 2.32 (1.85–2.49) | 37.40 (31.81–40.29) | **6.2%** |
| Increment for a worktree with a body edit | 5.46 (4.39–5.63) | 40.29 (38.51–45.37) | **13.6%** |

Both additions met the #44 limit of half of the shared daemon's incremental
CPU. The 30 cells matched all 940 query pairs against the oracle, including
300 background pairs and 40 initial probes from the added worktrees. The run
used the same broker, backend, corpus, and analysis profile as the two Mac
series above. Each process was capped at 224 descriptors. One-minute host load was
39.41 at the start and 40.09 at the end.

[Sanitized raw cells](../research/qualification/results/indexed-vendor-post-boundary-darwin-arm64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-boundary-darwin-arm64-summary.json).

### Individual operation latency on macOS

The driver sends one operation directly via indexed MCP or the corresponding
native LSP request. Ten agents each use a separate worktree. When a cell has
eight requests per agent, the driver issues them concurrently. The five
alternating pairs use the same frozen profile and binaries as the other Mac
series. The #44 threshold for the indexed p95 is 300 ms. The shared daemon
numbers show the comparison for each operation.

| Operation | Requests per agent | Samples per arm | Indexed p50 / p95, ms | Shared gopls p50 / p95, ms |
| --- | ---: | ---: | ---: | ---: |
| Definition | 1 | 50 | 147.70 / 161.37 | 51.77 / 114.33 |
| Definition | 8 | 400 | 141.48 / 161.22 | 374.97 / 713.95 |
| References | 1 | 50 | 145.55 / 155.98 | 228.28 / 320.32 |
| References | 8 | 400 | 143.13 / 163.52 | 1,113.36 / 1,952.21 |

All four cohorts met the indexed p95 limit. All 1,800 warm answers matched the
oracle. With one request per agent, each indexed cell performed ten proof
attempts and ten full inventory scans. With eight concurrent requests per
agent, each cell performed 80 proof attempts. The number of full scans was
10–11 for definition and 10–12 for references. Each concurrent definition
cell had 53–63 requests join an in-flight proof, and each concurrent
references cell had 50–66. Every waiter completed within budget.

One-minute host load began and ended at 37.01 and 14.55 for one-request
definitions, 14.55 and 9.07 for concurrent definitions, 9.07 and 15.58 for
one-request references, and 15.58 and 13.01 for concurrent references. See
[definition at one request](../research/qualification/results/indexed-vendor-post-definition-r1-darwin-arm64.json),
[definition at eight requests](../research/qualification/results/indexed-vendor-post-definition-r8-darwin-arm64.json),
[references at one request](../research/qualification/results/indexed-vendor-post-references-r1-darwin-arm64.json),
and [references at eight requests](../research/qualification/results/indexed-vendor-post-references-r8-darwin-arm64.json).
The [evidence index](../research/qualification/results/README.md#evidence-map)
links each validated summary.

The macOS cohorts cover the original workload's memory, initialization, batch
latency, individual latency, and 10-to-11 incremental CPU comparisons. Both
initialization medians were within the limit. The first run on newly diverged
paths exceeded the attach limit and remains visible in the per-round table.

## Original profile on Linux after vendor support

### Ten clean worktrees on tmpfs

Five alternating pairs compared the same qualified `v0.1.1-rc.3` broker source
and private backend release as the macOS series. They ran as Linux AMD64
binaries under Go 1.27.4. The container had 12 CPU equivalents, 44 GiB of
memory, no swap, and a per-process limit of 4,096 descriptors. It shared
prepared Go build and module caches across cells and used an empty gopls disk
cache for each cell. The operating-system cache was uncontrolled. The
one-minute host load after preparation was 14.46 on 16 logical CPUs.

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady tree PSS, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 13.61 | 109.37 / 207.34 | 552.19 | 7.45 |
| Retained shared gopls | 36.23 | 229.61 / 438.94 | 13,496.36 | 19.20 |

All ten cells completed without an out-of-memory kill. All 1,000 pairs
matched the oracle, including 400 warm pairs per arm. Every cell had a valid
steady PSS sample. For this clean cohort, indexed used 95.9% less steady PSS
and 61.2% less warm CPU. The initial probes completed in 38% of shared-gopls
median time, and warm p50 and p95 were both below half the shared baseline.

The snapshot journal was eligible on tmpfs and actually avoided full scans
for five out of ten contexts in every indexed cell. Each of those contexts
recorded eight proof attempts with zero full scans. The other five each
performed eight full scans. The table therefore reflects both proof paths
within each cell. [Raw Linux cells](../research/qualification/results/indexed-vendor-post-clean-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-clean-linux-amd64-summary.json).

### Ten diverged worktrees on tmpfs

Five alternating pairs repeated the comparison after editing four Go files in
separate packages and adding a new Go file per worktree. The ten worktrees
had distinct edits. Each cell opened a fresh daemon with the worktrees
already changed. The driver reused the same paths and prepared Go caches
across rounds. All ten cells completed and all 1,000 pairs matched the
oracle, including 400 warm pairs per arm. Every cell recorded steady PSS.

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady tree PSS, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 29.58 | 129.38 / 221.63 | 633.78 | 8.23 |
| Retained shared gopls | 38.94 | 210.44 / 474.86 | 12,841.52 | 19.30 |

| Round | First arm | Indexed initialization and probes, s | Shared gopls initialization and probes, s | Indexed / shared attach CPU, s |
| ---: | --- | ---: | ---: | ---: |
| 1 | Indexed batch | 150.91 | 40.85 | 1,357.10 / 297.56 |
| 2 | Shared gopls | 29.61 | 40.24 | 45.97 / 300.89 |
| 3 | Indexed batch | 29.31 | 38.86 | 45.84 / 295.59 |
| 4 | Shared gopls | 29.34 | 38.56 | 45.77 / 293.25 |
| 5 | Indexed batch | 29.58 | 38.94 | 46.14 / 295.39 |

The first indexed attach cohort on the new paths took 3.69 times as long as
shared gopls. Subsequent rounds reused the Go build cache for those paths
and indexed completed earlier in all four. The aggregate counts of metadata
jobs (10), compiler export loads (543), and type checks (951) stayed the same
in each indexed round. The first indexed cohort used 1,357.10 CPU-s and the
others used 45.77–46.14 CPU-s. This reproduces the first-use pattern observed
in the separate [Go export-path control](indexed-target-measurements.md#go-export-work-after-a-checkout-path-changes),
which counted compiler invocations on a new absolute checkout path.

As in the clean tmpfs run, every indexed cell recorded eight proof attempts
per context. Five contexts completed no full scans and five completed eight
scans each. [Raw Linux cells](../research/qualification/results/indexed-vendor-post-diverged-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-diverged-linux-amd64-summary.json).

### CPU for the eleventh worktree on Linux

Five alternating rounds on tmpfs used the same broker, backend, and workload
as the Linux batch comparisons. Each round measured ten background agents
alone, then with one additional identical worktree or one with a function-body
edit. The increment subtracts each arm's same-round ten-only control. The
table gives whole product-tree CPU medians and ranges in CPU seconds.

| Scenario | Indexed MCP, CPU-s | Retained shared gopls, CPU-s | Indexed share |
| --- | ---: | ---: | ---: |
| Ten-only background control | 1.83 (1.72–1.87) | 0.99 (0.98–1.01) | — |
| Increment for an identical worktree | 1.93 (1.80–1.95) | 27.95 (21.89–30.35) | **6.9%** |
| Increment for a worktree with a body edit | 4.79 (4.63–4.83) | 28.80 (22.23–29.36) | **16.6%** |

Both scenarios met the #44 limit of half of the shared daemon's incremental
CPU in every round. The per-round ratios were 6.2–8.6% for the identical
worktree and 16.2–20.8% with a body edit. All 30 cells completed and all 940
query pairs matched the oracle, including 300 background pairs and 40 initial
pairs from the added worktrees.

During the measured interval, the snapshot journal avoided both full scans
for five of the ten background contexts in each indexed cell. The other five
performed two full scans each. The added context performed four full scans
in each cell that included an eleventh worktree.
[Raw Linux cells](../research/qualification/results/indexed-vendor-post-boundary-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-boundary-linux-amd64-summary.json).

### Individual operation latency on Linux

Each of the ten agents uses a separate worktree. The driver sends the
operation directly via indexed MCP or the corresponding native LSP request.
The table gives pooled warm samples from five alternating pairs on tmpfs.
The frozen #44 threshold for indexed p95 is 300 ms.

| Operation | Requests per agent | Samples per arm | Indexed p50 / p95, ms | Shared gopls p50 / p95, ms |
| --- | ---: | ---: | ---: | ---: |
| Definition | 1 | 50 | 157.99 / 248.83 | 44.47 / 59.42 |
| Definition | 8 | 400 | 119.10 / 200.63 | 216.52 / 596.66 |
| References | 1 | 50 | 115.82 / 233.60 | 134.09 / 317.15 |
| References | 8 | 400 | 109.14 / 194.25 | 806.04 / 1,819.17 |

Definition at one request per agent met the absolute limit. All 100 answers
matched the oracle. Every indexed request attempted one checkout proof. In
each indexed cell, five contexts used the snapshot journal and completed no
full scan, and the other five each completed a full scan. No requests joined
an in-flight proof in this scenario.
[Raw Linux cells](../research/qualification/results/indexed-vendor-post-definition-r1-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-definition-r1-linux-amd64-summary.json).

Concurrent definition also met the limit, with all 800 answers matching the
oracle. Each indexed cell logged 80 proof attempts and 66–70 joins to an
in-flight proof. Every waiter completed within budget. The five contexts
using the snapshot journal performed no full scans. Each of the other five
scanned once for all eight calls.
[Raw concurrent cells](../research/qualification/results/indexed-vendor-post-definition-r8-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-definition-r8-linux-amd64-summary.json).

References at one request per agent met the limit, and all 100 answers
matched the oracle. Each indexed request attempted one checkout proof. In
each cell, five contexts used the snapshot journal and the other five each
completed one full scan.
[Raw references cells](../research/qualification/results/indexed-vendor-post-references-r1-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-references-r1-linux-amd64-summary.json).

Concurrent references met the limit, and all 800 answers matched the oracle.
Each indexed cell logged 80 proof attempts and 64–70 joins with zero timeouts.
Five contexts used the snapshot journal, and each of the other five scanned
once for eight calls.
[Raw concurrent references cells](../research/qualification/results/indexed-vendor-post-references-r8-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-references-r8-linux-amd64-summary.json).

All four cohorts met the indexed p95 limit on Linux and matched all 1,800
warm answers against the native oracle. Shared gopls had lower latency for
one definition per agent. Indexed had lower p50 and p95 in the other three
cohorts.

### Ten clean worktrees on overlayfs

The Linux control used the same package and container limits with a new
fixture on overlayfs. The snapshot journal was unavailable. The freshly
prepared fixture and native oracle selected the same corpus revision, probes,
and tools as on tmpfs. The one-minute host load after preparation was 7.48.
Compare arms within each filesystem. Cache paths and host load differed
between filesystem cohorts.

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady tree PSS, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 10.44 | 108.94 / 140.49 | 416.28 | 10.62 |
| Retained shared gopls | 39.63 | 119.28 / 366.80 | 11,309.99 | 12.31 |

All ten cells completed and all 1,000 pairs matched the oracle. Every indexed
cell recorded eight proof attempts and eight full scans per context. The
shared arm in round four was missing one steady PSS sample, so its steady PSS
median uses four cells. All five indexed cells had steady PSS. Across the four
rounds with both measurements, indexed used 96.2–96.7% less steady PSS.
[Raw Linux cells](../research/qualification/results/indexed-vendor-post-clean-overlay-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-clean-overlay-linux-amd64-summary.json).

### Ten diverged worktrees on overlayfs

Each worktree had four distinct Go source edits in separate packages and one
new Go file. The driver created a fresh daemon for each cell and reused the
same paths and prepared Go caches across rounds. All ten cells completed,
all 1,000 pairs matched the oracle, and every cell had steady PSS.

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady tree PSS, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 25.92 | 114.58 / 144.92 | 502.31 | 11.11 |
| Retained shared gopls | 40.77 | 134.17 / 399.73 | 12,156.98 | 14.65 |

The journal was unavailable. Each indexed cell recorded 80 proof attempts
and 80 full scans, eight per worktree. On the first use of the diverged paths,
indexed took 152.96 s and 1,413.16 CPU-s versus 42.58 s and 311.11 CPU-s for
shared gopls. Indexed took 25.30–27.01 s and 43.69–44.84 CPU-s in the next four
rounds, with shared gopls at 40.02–41.52 s and 294.90–305.29 CPU-s. The initial
outlier therefore also appears without the snapshot journal.
[Raw Linux cells](../research/qualification/results/indexed-vendor-post-diverged-overlay-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-vendor-post-diverged-overlay-linux-amd64-summary.json).

### First-use stage timings for diverged worktrees

The raw indexed cells record elapsed time around `go list -deps -export` in
`service.stageNanos["go-list-command"]`. The table compares the first round
with the median of rounds two through five, which reused the checkout paths
and Go build cache. Command times are summed across the ten metadata jobs.

| Platform and filesystem | Attach and probes, first / later | Go command, first / later |
| --- | ---: | ---: |
| macOS APFS | 219.10 / 50.50 s | 179.85 / 18.89 s |
| Linux tmpfs | 150.91 / 29.46 s | 133.65 / 12.13 s |
| Linux overlayfs | 152.96 / 25.66 s | 138.58 / 11.33 s |

Each indexed cell recorded 10 metadata jobs, 543 compiler export loads, and
951 type checks. Metadata decoding took under 0.16 s in every cell. The
increase in Go command time explains most of the additional attach time on
macOS and nearly all of it on both Linux filesystems.

The [pre-vendor Linux cold control](indexed-target-measurements.md#diverged-worktree-attachment-with-isolated-go-build-caches)
already recorded 169.40 s for indexed master and 39.05 s for retained shared
gopls. The [Linux path control](indexed-target-measurements.md#go-export-work-after-a-checkout-path-changes)
counted compiler processes when a checkout first appeared at a new path.
The macOS cells time the whole Go command. The compiler-process count
comes from the Linux path control. The [earlier macOS report](diverged-worktree-results.md#cold-restart)
records a prepared Go build cache, with export coverage at the ten timed paths
unverified. Attributing the macOS difference to vendor support would require
a pre/post comparison with the same cache coverage at new paths.

## Original-profile qualification after vendor support

| Frozen criterion | Observed result |
| --- | --- |
| At least 30% less steady product memory | Indexed used at least 95.1% less steady memory in every cohort's reported median, using physical footprint on macOS and PSS on Linux. The overlayfs clean control had four complete paired memory observations. |
| First correct answers within 110% of shared gopls | The five-round attach-and-probe median met the limit for every clean and diverged cohort. The first use of new diverged paths exceeded it on macOS, Linux tmpfs, and Linux overlayfs at `ffd3255`. On the idle macOS host, master `21df37f` met it with 86.1%. |
| At most half the incremental CPU for the eleventh worktree | Indexed used 6.2% and 13.6% of the shared median increment on macOS, and 6.9% and 16.6% on Linux tmpfs, for the identical and function-body edit cases respectively. |
| Batch p50 and p95 within 110% of shared gopls | Both percentiles met the limit for clean and diverged cohorts on the loaded macOS host and on both Linux filesystems. On the idle macOS reference host, `21df37f` missed p50 at 131.6%. The [retest of `bbf181ce`](#warm-batch-retest-on-the-idle-macos-host) passed at 53.29% for p50 and 24.53% for p95. |
| Individual definition and references p95 at most 300 ms | All one- and eight-request cohorts met the limit. The highest indexed p95 was 163.52 ms on macOS and 248.83 ms on Linux tmpfs. |
| Differential correctness and explicit refusals | The timed responses matched the independent native oracle. The [qualified native jobs](https://github.com/go-extras/goplsd/actions/runs/47646486367/attempts/2) cover indexed edit scenarios and vendor comparisons, including refusal of invalid settings. |

The five-round medians describe repeated daemon starts with prepared Go
caches. Plan for a slower first connection when a large diverged tree has a
new path. The Linux overlayfs control covers the main table. The Linux
individual-operation and 10-to-11 results above use tmpfs.

## Reproduction

Use Go 1.27.4 and the qualified native backend with its matching manifest.
Set the paths to owned fixture and output locations before running these commands.
The fixture records the executable digests used by its oracle. The replay
checks those digests.

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/vendor-workspace-corpus.json
python3 scripts/shared_index_oracle.py prepare vendor-workspace --prepared "$prepared" --go "$go"
python3 scripts/shared_index_oracle.py oracle vendor-workspace --prepared "$prepared" --go "$go" \
  --backend "$backend" --output "$oracle"
python3 scripts/scale_agent_worktrees_darwin.py vendor-workspace --prepared "$prepared" \
  --oracle "$oracle" --go "$go" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --arms indexed-batch shared-gopls --contexts "$count" \
  --repetitions 5 --rounds 8 --fd-limit 224 --maximum-fd-drop 1500 \
  --footprint-limit-gib 3 --output "$raw"
```

Run once with `count=1` and once with `count=5`. Use a separate output per run.

For the read-only control, unset `GOPLSD_QUALIFICATION_MANIFEST` and prepare
the `small` corpus using the same SDK. Pass `--smoke` when creating the native
oracle so it records the current backend's executable digest. The replay still
checks those digests. Both indexed arms run under the same descriptor limit.

```sh
unset GOPLSD_QUALIFICATION_MANIFEST
python3 scripts/shared_index_oracle.py prepare small --prepared "$prepared" --go "$go"
python3 scripts/shared_index_oracle.py oracle small --prepared "$prepared" --go "$go" \
  --backend "$backend" --output "$oracle" --smoke
(
  ulimit -n 224
  python3 scripts/scale_indexed_binary_ab.py small --prepared "$prepared" \
    --oracle "$oracle" --go "$go" --baseline "$baseline" --candidate "$candidate" \
    --backend "$backend" --manifest "$backend_manifest" --operation batch \
    --contexts 10 --requests-per-agent 8 --repeats 5 \
    --start-fd-floor 50000 --stop-fd-floor 40000 --timeout 120 --output "$raw"
)
```

Run the control with `candidate` set to the baseline binary to measure variation
between runs of identical code. Then use the candidate binary and a new output.

For the original clean and diverged cohorts, unset
`GOPLSD_QUALIFICATION_MANIFEST`, prepare the large fixture identified by `ptah`
in the frozen base manifest, and build a separate oracle against the qualified
backend. Use the same prepared fixture for both cohorts. Keep the Go caches
and worktrees on the benchmark filesystem and the private sockets under a
private runtime directory. The first cohort uses `state=identical`, the
second `state=diverged`. Each cohort needs its own output path.

```sh
unset GOPLSD_QUALIFICATION_MANIFEST
python3 scripts/shared_index_oracle.py prepare ptah --prepared "$prepared" --go "$go"
python3 scripts/shared_index_oracle.py oracle ptah --prepared "$prepared" --go "$go" \
  --backend "$backend" --output "$oracle" --smoke
python3 scripts/scale_agent_worktrees_darwin.py ptah --prepared "$prepared" \
  --oracle "$oracle" --go "$go" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --arms indexed-batch shared-gopls --contexts 10 \
  --repetitions 5 --rounds 8 --fd-limit 224 --worktree-state "$state" \
  --runtime-parent "$runtime_parent" --output "$raw"
python3 scripts/publish_qualification_evidence.py "$raw" --output "$public_raw"
python3 scripts/scale_agent_worktrees_report.py "$public_raw" --summary "$summary" --figure "$figure"
```

Use the same original-profile fixture and oracle for the 10-to-11 run:

```sh
(
  ulimit -n 224
  python3 scripts/scale_indexed_boundary.py ptah --prepared "$prepared" \
    --oracle "$oracle" --go "$go" --broker "$broker" --backend "$backend" \
    --manifest "$backend_manifest" --arms indexed-mcp shared-gopls \
    --scenarios ten-only identical body --repeats 5 \
    --runtime-parent "$runtime_parent" --output "$raw"
)
python3 scripts/publish_qualification_evidence.py "$raw" --output "$public_raw"
python3 scripts/scale_indexed_boundary_report.py "$public_raw" --output "$summary"
```

Use the same inputs for individual calls. Select `definition` or `references`
for `operation` and `1` or `8` for `requests_per_agent`.

```sh
(
  ulimit -n 224
  TMPDIR="$runtime_parent" python3 scripts/scale_indexed_mcp.py ptah \
    --prepared "$prepared" --oracle "$oracle" --go "$go" --broker "$broker" \
    --backend "$backend" --manifest "$backend_manifest" \
    --arms indexed-mcp shared-gopls --scenarios saved --contexts 10 \
    --operation "$operation" --rounds "$requests_per_agent" --repeats 5 \
    --extended --shared-prepared-go-caches --output "$raw"
)
python3 scripts/publish_qualification_evidence.py "$raw" --output "$public_raw"
python3 scripts/scale_indexed_report.py "$public_raw" --summary "$summary"
```

For Linux, use the same large corpus, the qualified Linux AMD64 package, and
the corresponding oracle. Verify that `/proc/<pid>/smaps_rollup` is readable
for the broker and backend before collecting PSS. Use a short socket path and
prepare the corpus and Go caches on the filesystem being measured. For the
filesystem fallback comparison, prepare a separate fixture on overlayfs.
For each filesystem, run once with `state=identical` and once with
`state=diverged`, reusing the prepared paths between those two cohorts.

```sh
(
  ulimit -n 4096
  TMPDIR="$runtime_parent" python3 scripts/scale_indexed_mcp.py ptah \
    --prepared "$prepared" --oracle "$oracle" --go "$go" --broker "$broker" \
    --backend "$backend" --manifest "$backend_manifest" \
    --arms indexed-batch shared-gopls --scenarios saved --contexts 10 \
    --worktree-state "$state" --rounds 8 --repeats 5 --extended \
    --shared-prepared-go-caches --pss-by-role --memory-settle-seconds 3 \
    --timeout 240 --output "$raw"
)
python3 scripts/publish_qualification_evidence.py "$raw" --output "$public_raw"
python3 scripts/scale_indexed_report.py "$public_raw" --summary "$summary"
```

For the Linux 10-to-11 run, use the boundary command above with a 4,096
descriptor limit. For Linux individual calls, use the Linux batch command
with `--arms indexed-mcp shared-gopls`, replace `--worktree-state "$state"`
with `--operation "$operation"`, and set `--rounds` to the request count.
