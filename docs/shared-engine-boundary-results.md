# Ptah eleven-worktree boundary results

The Linux amd64 run tested commit `d37dfdd85df550428b22fed78ca27b80105d1c92`
with Go 1.27.5 against private gopls `v0.24.0-goplsd.4`, also built with
Go 1.27.5. The fixture was Ptah at
`e4bfb85d0da1aa1ca4ab3090301e0517c48b6980` with the
[frozen eleven-worktree schedule](shared-engine-qualification.md).
The native arm used one retained shared gopls. The engine arm used one broker
with package sharing enabled and default retention.

The Linux run completed all 40 observations and matched the independent
oracle in every scheduled query. The five-pair medians exceeded each
incremental CPU and first-correct-answer budget.

| Eleventh worktree | Incremental CPU, engine / gopls | Paired CPU ratio / limit | First correct answer, engine / gopls | Paired latency ratio / limit |
| --- | ---: | ---: | ---: | ---: |
| Identical | 40.69 / 30.53 CPU-s | 121.9% / 50% **FAIL** | 5.278 / 4.368 s | 120.8% / 110% **FAIL** |
| Body edit | 44.83 / 32.75 CPU-s | 149.5% / 50% **FAIL** | 5.476 / 4.219 s | 125.9% / 110% **FAIL** |
| Exported API edit | 50.26 / 32.83 CPU-s | 146.0% / 100% **FAIL** | 6.130 / 4.332 s | 139.2% / 110% **FAIL** |

CPU increments subtract the same round's ten-only control for each arm.
Absolute columns give the median of each arm's values. Ratio columns give
the median of the five within-round ratios. The first correct answer includes
eleventh-worktree initialization and its first verified navigation pair.

The host recorded an AMD Ryzen 7 PRO 8840HS with 16 logical CPUs. The container
was limited to 12 CPUs and 44 GiB of RAM, with no swap. The first cell's
one-minute load average was 1.84. Across cells the median was 4.60 and the range
was 1.84–8.75, including work from the preceding cells. Arm order alternated.
Each cell received a private copy of the prepared Go caches and a fresh gopls
analysis cache.

In the first identical engine cell, the boundary added 1,506 syntax checks,
995 import checks and 18,712 parses despite 108 shared binds. The retained
source budget before admission was nearly full at 8,052,076 bytes. The counters
give a concrete lead for diagnosing worktree reuse. This run did not vary
retention or isolate how much CPU it accounts for.

The archived scope is Linux eleven-worktree navigation. macOS, physical
footprint, the specified one- and eight-in-flight latency lanes, and the full
mixed development schedule need separate evidence. The overall #341
qualification remains open.

## Evidence

- [Compressed Linux observations](../research/qualification/results/shared-engine-ptah-d37dfdd-linux-amd64.json.gz)
- [Compressed oracle](../research/qualification/results/shared-engine-ptah-d37dfdd-linux-amd64-oracle.json.gz)
- [Backend build manifest](../research/qualification/results/shared-engine-ptah-d37dfdd-linux-amd64-backend.json)
- [Paired verdict and absolute results](../research/qualification/results/shared-engine-ptah-d37dfdd-linux-amd64-summary.json)

Decompress the observations and oracle before running the
[qualification reducer](shared-engine-qualification.md#arms). The report's
digests refer to those uncompressed bytes.
