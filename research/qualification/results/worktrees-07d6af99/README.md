# Worktree comparisons on Linux and macOS

In the ten-client Linux runs with a warm Go build cache, goplsd used
33–35% of the physical memory of a shared gopls on Ptah and 44–49% on
x/tools. The first correct definition and references for an edited
x/tools checkout could still take slightly longer with goplsd. Its worst
position across ten clients was 103.2% of the shared daemon's time. The
limit is 110%.

These are individual cells of [A11](https://github.com/go-extras/goplsd/issues/251).
They do not give a verdict on all of A11 or on a release build.
The [macOS Kubernetes series](#kubernetes-editor-startup-on-macos)
uses a separate build to address a failure during startup.

The [remaining macOS measurements](#unfinished-macos-measurements)
include one stopped reference series, two save comparisons and the
Ptah batch on this build. The ten-worktree comparisons below all have
their full five pairs.

On the Apple Silicon host, ten identical Ptah worktrees used 2,850 MiB
with goplsd and 11,252 MiB with shared gopls. Independent edits raised
the engine's share from 25.7% to 31.5%. On Linux, Kubernetes used about a quarter of
the shared daemon's memory in both states. Its eleventh checkout took
35–41% of the CPU time consumed by shared gopls across the three admission scenarios.

## What to compare

- **goplsd** ran its embedded engine with package sharing. **Shared** ran
  one private gopls daemon for all clients. Both served the same saved
  code. The comparison includes the clients, server and descendants.
- **Separate** ran one private gopls per checkout. This third column shows
  what a user running several independent editors might spend. It has no
  weight in the two-way comparison.
- A clean run used identical worktrees. A diverged run applied the
  prescribed independent edits. Each position measures time from joining
  a checkout through its first correct definition and references.
- Each ratio is the median of five paired ratios. The two servers took
  turns going first. Each absolute value is a median across the five
  runs, so dividing two displayed values can give a different answer.
  The independent control has five additional observations.
- Physical memory is the median of five process-tree samples per
  observation. Linux measures proportional set size (PSS). The first
  pair column gives times for position one in the same order as the
  memory columns. The slowest position is the largest median time ratio.
  Only ten-client rows have the 70% memory and 110% first-answer limits.

## Linux

The [six-CPU host](linux-amd64-small) ran the x/tools attachment, memory and
batch measurements and the smaller Ptah comparisons. Its maximum
starting load was 1.5. The [larger host](linux-amd64-large) ran the complete
ten-client Ptah comparison with a starting load limit of 3.0. The host
reports 16 logical CPUs. The container had a 12-CPU quota. The tables
use Linux 6 and Linux 12 to distinguish these two environments.
The change of machines prevents treating the three Ptah rows as a scaling
curve. The limits apply before each observation. Other workloads on the
hosts can affect timings.

On the smaller host, ten identical Ptah checkouts
[passed the paired comparison](linux-amd64-small/capacity/mem-ptah-identical-warm-10-summary.json).
The [independent run](linux-amd64-small/capacity/ind-ptah-identical-warm-10.json.gz)
reported a broken pipe and five OOM kills during the first observation.
The counter covers the whole cgroup and cannot identify the victims.
The driver began another repeat, which we interrupted. We repeated all
three arms on the larger host. The table uses that complete set.
[Issue #588](https://github.com/go-extras/goplsd/issues/588) describes the
stop condition that the driver now checks after saving each observation.

The warm runs copy the prepared Go build cache. Each observation starts
with an empty gopls disk cache and a copy of the offline module cache.
The cold runs start with an empty Go build cache. They still have the
module cache. The OS file cache is uncontrolled.

### Warm Go build cache

| Project | Trees | Clients | goplsd MiB | Shared MiB | Separate MiB | Memory ratio | First pair in ms | Slowest position |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| [Ptah](linux-amd64-small/full-ptah-identical-warm-1.json) | identical | 1 | 1894 | 3016 | 2862 | 63.0% | 6760 / 9650 / 8955 | 72.0% |
| [Ptah](linux-amd64-small/full-ptah-identical-warm-5.json) | identical | 5 | 2760 | 8203 | 10278 | 33.6% | 6922 / 8648 / 9341 | 74.2% |
| [Ptah](linux-amd64-large/full-ptah-identical-warm-10.json) | identical | 10 | 4148 | 12486 | 23373 | 32.7% | 4417 / 5862 / 5625 | 76.3% |
| [Ptah](linux-amd64-small/full-ptah-diverged-warm-1.json) | diverged | 1 | 1907 | 3029 | 3079 | 63.2% | 7051 / 9248 / 9515 | 71.4% |
| [Ptah](linux-amd64-small/full-ptah-diverged-warm-5.json) | diverged | 5 | 2794 | 8050 | 10979 | 34.6% | 6651 / 9069 / 9668 | 76.4% |
| [Ptah](linux-amd64-large/full-ptah-diverged-warm-10.json) | diverged | 10 | 4218 | 12474 | 22944 | 34.5% | 4323 / 5329 / 5588 | 79.4% |
| [x/tools](linux-amd64-small/full-x-tools-identical-warm-1.json) | identical | 1 | 471 | 519 | 518 | 89.9% | 1373 / 1226 / 1410 | 104.5% |
| [x/tools](linux-amd64-small/full-x-tools-identical-warm-5.json) | identical | 5 | 892 | 1435 | 2158 | 62.0% | 1295 / 1282 / 1266 | 95.7% |
| [x/tools](linux-amd64-small/full-x-tools-identical-warm-10.json) | identical | 10 | 1105 | 2387 | 4111 | 44.0% | 1315 / 1265 / 1266 | 96.4% |
| [x/tools](linux-amd64-small/full-x-tools-diverged-warm-1.json) | diverged | 1 | 474 | 595 | 529 | 81.7% | 1362 / 1314 / 1336 | 103.6% |
| [x/tools](linux-amd64-small/full-x-tools-diverged-warm-5.json) | diverged | 5 | 1020 | 1588 | 2187 | 64.2% | 1315 / 1312 / 1344 | 99.5% |
| [x/tools](linux-amd64-small/full-x-tools-diverged-warm-10.json) | diverged | 10 | 1214 | 2642 | 4358 | 48.9% | 1355 / 1312 / 1394 | 103.2% |

### Cold Go build cache

| Project | Trees | Clients | goplsd MiB | Shared MiB | Separate MiB | Memory ratio | First pair in ms | Slowest position |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| [Ptah](linux-amd64-large/full-ptah-identical-cold-10.json) | identical | 10 | 3899 | 12492 | 23203 | 32.1% | 4443 / 5606 / 5725 | 77.8% |
| [Ptah](linux-amd64-large/full-ptah-diverged-cold-10.json) | diverged | 10 | 4067 | 12594 | 22628 | 32.4% | 4364 / 5465 / 5607 | 80.1% |
| [x/tools](linux-amd64-small/full-x-tools-identical-cold-10.json) | identical | 10 | 1065 | 2326 | 4087 | 44.4% | 1374 / 1377 / 1375 | 92.2% |
| [x/tools](linux-amd64-small/full-x-tools-diverged-cold-10.json) | diverged | 10 | 1190 | 2581 | 4304 | 45.7% | 1346 / 1370 / 1410 | 96.3% |

## macOS

The 18-CPU Apple Silicon host used a 2.5 limit for the one-minute load
average at the start of each observation. The engine's memory share
fell as more clients joined. On clean x/tools with a warm Go build cache
it went from 83.8% with one checkout to 37.3% with ten. The 70% memory
limit applies at ten. The separate processes provide a third comparison
at the same positions and with the same cache setting.

### Warm cache on macOS

| Project | Trees | Clients | goplsd MiB | Shared MiB | Separate MiB | Memory ratio | First pair in ms | Slowest position |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| [Ptah](darwin-arm64/full-ptah-identical-warm-1.json) | identical | 1 | 1958 | 3004 | 3044 | 62.8% | 8904 / 12482 / 12425 | 71.3% |
| [Ptah](darwin-arm64/full-ptah-identical-warm-5.json) | identical | 5 | 2478 | 8787 | 12086 | 28.2% | 8899 / 12516 / 12458 | 71.9% |
| [Ptah](darwin-arm64/full-ptah-identical-warm-10.json) | identical | 10 | 2850 | 11252 | 23370 | 25.7% | 10072 / 14174 / 13186 | 72.0% |
| [Ptah](darwin-arm64/full-ptah-diverged-warm-1.json) | diverged | 1 | 1930 | 3093 | 2982 | 62.9% | 9065 / 12684 / 12713 | 71.5% |
| [Ptah](darwin-arm64/full-ptah-diverged-warm-5.json) | diverged | 5 | 2463 | 8751 | 12190 | 28.6% | 9046 / 12900 / 12748 | 70.6% |
| [Ptah](darwin-arm64/full-ptah-diverged-warm-10.json) | diverged | 10 | 3511 | 11128 | 22924 | 31.5% | 10108 / 14360 / 12804 | 69.7% |
| [x/tools](darwin-arm64/full-x-tools-identical-warm-1.json) | identical | 1 | 469 | 591 | 593 | 83.8% | 1473 / 1683 / 1694 | 87.8% |
| [x/tools](darwin-arm64/full-x-tools-identical-warm-5.json) | identical | 5 | 855 | 1620 | 2292 | 54.9% | 1491 / 1695 / 1698 | 87.1% |
| [x/tools](darwin-arm64/full-x-tools-identical-warm-10.json) | identical | 10 | 997 | 2637 | 4343 | 37.3% | 1665 / 1924 / 1706 | 85.0% |
| [x/tools](darwin-arm64/full-x-tools-diverged-warm-1.json) | diverged | 1 | 481 | 526 | 631 | 86.2% | 1505 / 1701 / 1720 | 88.1% |
| [x/tools](darwin-arm64/full-x-tools-diverged-warm-5.json) | diverged | 5 | 929 | 1563 | 2254 | 60.9% | 1499 / 1715 / 1715 | 87.2% |
| [x/tools](darwin-arm64/full-x-tools-diverged-warm-10.json) | diverged | 10 | 1112 | 2654 | 4444 | 41.5% | 1642 / 1920 / 1714 | 85.6% |

### Cold cache on macOS

| Project | Trees | Clients | goplsd MiB | Shared MiB | Separate MiB | Memory ratio | First pair in ms | Slowest position |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| [Ptah](darwin-arm64/full-ptah-identical-cold-10.json) | identical | 10 | 2761 | 12781 | 23177 | 21.1% | 9482 / 13263 / 13129 | 71.1% |
| [Ptah](darwin-arm64/full-ptah-diverged-cold-10.json) | diverged | 10 | 3564 | 13307 | 23281 | 26.8% | 9713 / 13454 / 13290 | 73.2% |
| [x/tools](darwin-arm64/full-x-tools-identical-cold-10.json) | identical | 10 | 1004 | 2699 | 4377 | 37.6% | 1980 / 2107 / 2129 | 91.6% |
| [x/tools](darwin-arm64/full-x-tools-diverged-cold-10.json) | diverged | 10 | 1111 | 2628 | 4435 | 40.8% | 1925 / 2122 / 2102 | 91.0% |

## Batches

Each observation times 80 warm requests from ten clients. goplsd handles
one definition and references pair in a single indexed MCP batch with
the artifact store off. The baseline uses two equivalent shared gopls
calls. This is a different path from editor attachment. Times below are
milliseconds. Take the nearest-rank p50 and p95 within each observation,
then the median across five pairs. The limit for each ratio is 110%.

| Host | Project | Trees | Batch p50 | Shared p50 | Ratio | Batch p95 | Shared p95 | Ratio |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS | [x/tools](darwin-arm64/batch-x-tools-diverged-summary.json) | diverged | 42.21 | 66.48 | 62.9% | 59.05 | 216.39 | 26.5% |
| Linux 12 | [Ptah](linux-amd64-large/batch-ptah-diverged-summary.json) | diverged | 10.33 | 148.54 | 6.4% | 42.89 | 387.45 | 11.4% |
| Linux 12 | [Ptah](linux-amd64-large/batch-ptah-identical-summary.json) | identical | 42.64 | 133.02 | 32.1% | 63.89 | 389.07 | 16.4% |
| Linux 6 | [x/tools](linux-amd64-small/batch-x-tools-diverged-summary.json) | diverged | 3.33 | 69.53 | 4.7% | 5.30 | 262.75 | 2.1% |
| Linux 6 | [x/tools](linux-amd64-small/batch-x-tools-identical-summary.json) | identical | 3.33 | 100.68 | 3.4% | 7.90 | 355.42 | 2.1% |

## Eleventh worktree

This comparison fixes the ten existing clients' background work. For
each server and round we subtract its ten-only control from the CPU
seconds spent admitting an eleventh worktree under that workload.
We measure time to the first correct pair separately. The table gives
the median CPU seconds and milliseconds for each server. Ratios use the
same five paired rounds. On macOS we used the 18-CPU Apple Silicon
reference host with a maximum starting load of 2.5.

| Host | Project | Change | Engine CPU s | Shared CPU s | Ratio / limit | Engine ms | Shared ms | Ratio / limit |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS | [Kubernetes](darwin-arm64/boundary-kubernetes-summary.json) | identical | 57.97 | 263.61 | 22.3% / 50.0% | 18715 | 37185 | 51.9% / 110.0% |
| macOS | [Kubernetes](darwin-arm64/boundary-kubernetes-summary.json) | body | 58.75 | 261.88 | 22.3% / 50.0% | 18675 | 36454 | 49.6% / 110.0% |
| macOS | [Kubernetes](darwin-arm64/boundary-kubernetes-summary.json) | api | 58.00 | 260.38 | 22.4% / 100.0% | 18435 | 35833 | 51.3% / 110.0% |
| macOS | [Ptah](darwin-arm64/boundary-ptah-summary.json) | identical | 8.19 | 50.76 | 16.6% / 50.0% | 3867 | 12118 | 32.7% / 110.0% |
| macOS | [Ptah](darwin-arm64/boundary-ptah-summary.json) | body | 9.32 | 49.68 | 19.6% / 50.0% | 3972 | 11806 | 35.0% / 110.0% |
| macOS | [Ptah](darwin-arm64/boundary-ptah-summary.json) | api | 8.59 | 49.30 | 17.6% / 100.0% | 3868 | 12049 | 32.7% / 110.0% |
| macOS | [Tailscale](darwin-arm64/boundary-tailscale-summary.json) | identical | 5.02 | 34.56 | 13.3% / 50.0% | 1773 | 7419 | 24.3% / 110.0% |
| macOS | [Tailscale](darwin-arm64/boundary-tailscale-summary.json) | body | 5.00 | 35.18 | 14.0% / 50.0% | 1790 | 7454 | 24.1% / 110.0% |
| macOS | [Tailscale](darwin-arm64/boundary-tailscale-summary.json) | api | 5.40 | 34.39 | 15.3% / 100.0% | 1806 | 7551 | 23.7% / 110.0% |
| macOS | [x/tools](darwin-arm64/boundary-x-tools-summary.json) | identical | 1.80 | 10.53 | 18.9% / 50.0% | 774 | 2163 | 35.8% / 110.0% |
| macOS | [x/tools](darwin-arm64/boundary-x-tools-summary.json) | body | 2.08 | 10.77 | 21.9% / 50.0% | 808 | 2129 | 37.4% / 110.0% |
| macOS | [x/tools](darwin-arm64/boundary-x-tools-summary.json) | api | 2.15 | 10.51 | 19.9% / 100.0% | 813 | 2115 | 38.7% / 110.0% |
| Linux 12 | [Tailscale](linux-amd64-large/boundary-tailscale-summary.json) | identical | 3.22 | 14.39 | 22.2% / 50.0% | 838 | 2398 | 34.1% / 110.0% |
| Linux 12 | [Tailscale](linux-amd64-large/boundary-tailscale-summary.json) | body | 3.74 | 14.33 | 26.5% / 50.0% | 894 | 2260 | 39.1% / 110.0% |
| Linux 12 | [Tailscale](linux-amd64-large/boundary-tailscale-summary.json) | api | 4.73 | 16.42 | 29.6% / 100.0% | 962 | 2435 | 41.9% / 110.0% |
| Linux 6 | [Ptah](linux-amd64-small/boundary-ptah-summary.json) | identical | 7.87 | 34.73 | 23.3% / 50.0% | 2469 | 10144 | 27.1% / 110.0% |
| Linux 6 | [Ptah](linux-amd64-small/boundary-ptah-summary.json) | body | 7.13 | 35.63 | 20.8% / 50.0% | 2241 | 12479 | 17.7% / 110.0% |
| Linux 6 | [Ptah](linux-amd64-small/boundary-ptah-summary.json) | api | 7.85 | 29.54 | 23.3% / 100.0% | 2265 | 9925 | 21.5% / 110.0% |
| Linux 6 | [x/tools](linux-amd64-small/boundary-x-tools-summary.json) | identical | 0.95 | 3.47 | 26.8% / 50.0% | 438 | 1087 | 40.6% / 110.0% |
| Linux 6 | [x/tools](linux-amd64-small/boundary-x-tools-summary.json) | body | 1.28 | 3.35 | 36.4% / 50.0% | 489 | 1157 | 42.3% / 110.0% |
| Linux 6 | [x/tools](linux-amd64-small/boundary-x-tools-summary.json) | api | 1.42 | 3.50 | 40.1% / 100.0% | 536 | 1066 | 48.9% / 110.0% |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/boundary-kubernetes-summary.json) | identical | 34.75 | 97.86 | 34.8% / 50.0% | 4413 | 14292 | 30.7% / 110.0% |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/boundary-kubernetes-summary.json) | body | 40.58 | 98.04 | 40.5% / 50.0% | 5010 | 14520 | 34.2% / 110.0% |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/boundary-kubernetes-summary.json) | api | 36.12 | 92.56 | 39.0% / 100.0% | 4474 | 14108 | 31.6% / 110.0% |


## Additional warm memory results

The Apple Silicon host samples the physical footprint of each process in
the measured tree. Linux uses PSS. Compare the two arms within each row.
These observations compare the embedded engine with a shared gopls.
The first pair columns show the first worktree. The last column uses
the largest of the ten paired time ratios, including worktrees 2–10.

| Host | Project | Trees | Engine MiB | Shared MiB | Ratio / limit | Engine ms | Shared ms | Slowest position |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS | [Kubernetes](darwin-arm64/mem-kubernetes-diverged-warm-10-summary.json) | diverged | 7288 | 19960 | 35.8% / 70.0% | 21357 | 22132 | 96.5% |
| macOS | [Kubernetes](darwin-arm64/mem-kubernetes-identical-warm-10-summary.json) | identical | 7242 | 20254 | 35.8% / 70.0% | 21492 | 22074 | 98.9% |
| macOS | [Ptah](darwin-arm64/mem-ptah-diverged-warm-10-summary.json) | diverged | 3511 | 11128 | 31.5% / 70.0% | 10108 | 14360 | 69.7% |
| macOS | [Ptah](darwin-arm64/mem-ptah-identical-warm-10-summary.json) | identical | 2850 | 11252 | 25.7% / 70.0% | 10072 | 14174 | 72.0% |
| macOS | [Tailscale](darwin-arm64/mem-tailscale-diverged-warm-10-summary.json) | diverged | 3114 | 7481 | 41.0% / 70.0% | 8479 | 13299 | 62.1% |
| macOS | [Tailscale](darwin-arm64/mem-tailscale-identical-warm-10-summary.json) | identical | 3297 | 7657 | 43.1% / 70.0% | 8417 | 14091 | 60.5% |
| macOS | [x/tools](darwin-arm64/mem-x-tools-diverged-warm-10-summary.json) | diverged | 1112 | 2654 | 41.5% / 70.0% | 1642 | 1920 | 85.6% |
| macOS | [x/tools](darwin-arm64/mem-x-tools-identical-warm-10-summary.json) | identical | 997 | 2637 | 37.3% / 70.0% | 1665 | 1924 | 85.0% |
| Linux 12 | [Tailscale](linux-amd64-large/mem-tailscale-diverged-warm-10-summary.json) | diverged | 3979 | 7206 | 54.9% / 70.0% | 2985 | 3938 | 75.8% |
| Linux 12 | [Tailscale](linux-amd64-large/mem-tailscale-identical-warm-10-summary.json) | identical | 3285 | 7042 | 46.9% / 70.0% | 2993 | 3975 | 74.8% |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/mem-kubernetes-diverged-warm-10-summary.json) | diverged | 6704 | 26270 | 25.5% / 70.0% | 12045 | 13023 | 96.0% |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/mem-kubernetes-identical-warm-10-summary.json) | identical | 7103 | 27729 | 25.7% / 70.0% | 12163 | 12421 | 95.2% |


## Did the baseline change?

The budget links lead to the calibration files frozen
before measuring the engine. Each column compares the shared gopls
median at calibration with the shared gopls median during the test.
These values help identify changes in the reference workload or host
conditions. The limits above always use the paired runs.

The navigation calibration uses ten clean trees. Here we show the
same state and the first worktree. The linked observations above
retain all ten positions, including on diverged trees.

| Host | Budget | Calibration date (UTC) | Memory MiB, frozen / measured | First pair ms, frozen / measured |
| --- | ---: | ---: | ---: | ---: |
| macOS | [Kubernetes](../../engine-budgets/kubernetes-darwin-arm64.json) | 2026-12-17 | 20679 / 20254 | 20684 / 22074 |
| macOS | [Tailscale](../../engine-budgets/tailscale-darwin-arm64.json) | 2026-12-17 | 7678 / 7657 | 9476 / 14091 |
| Linux 12 | [Tailscale](../../engine-budgets/tailscale-linux-amd64.json) | 2026-12-17 | 7179 / 7042 | 6963 / 3975 |
| Linux 12 | [Kubernetes](../../engine-budgets/kubernetes-linux-amd64.json) | 2026-12-17 | 27872 / 27729 | 14778 / 12421 |

Incremental CPU seconds for worktree 11 use the same subtraction
as the admission table. Each cell gives frozen / measured values.

| Host | Budget | Identical | Body | API |
| --- | ---: | ---: | ---: | ---: |
| macOS | [Kubernetes](../../engine-budgets/kubernetes-darwin-arm64.json) | 190.65 / 263.61 | 191.50 / 261.88 | 189.58 / 260.38 |
| macOS | [Tailscale](../../engine-budgets/tailscale-darwin-arm64.json) | 34.22 / 34.56 | 30.35 / 35.18 | 36.20 / 34.39 |
| Linux 12 | [Tailscale](../../engine-budgets/tailscale-linux-amd64.json) | 16.29 / 14.39 | 16.39 / 14.33 | 16.35 / 16.42 |
| Linux 12 | [Kubernetes](../../engine-budgets/kubernetes-linux-amd64.json) | 88.62 / 97.86 | 92.15 / 98.04 | 99.59 / 92.56 |


## Saving a change in worktree 11

Once the eleventh client has attached, we save either the body change or the API
change while ten other clients perform the fixed background work. The
first correct answer must reflect the edit. The record includes the frozen
probes and package counts. CPU seconds subtract the matching no-edit
control in each round. The table keeps signed medians, since small
differences can change sign under load. This is separate from the cost of
admitting a new worktree.

| Host | Project | Change | Packages | Engine CPU s | Shared CPU s | Engine ms | Shared ms | Checks |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Linux 12 | [Kubernetes](linux-amd64-large/saves-kubernetes-summary.json) | body | 1 | 9.97 | 8.19 | 1274 | 2873 | PASS |
| Linux 12 | [Kubernetes](linux-amd64-large/saves-kubernetes-summary.json) | api | 79 | 9.12 | 10.74 | 1021 | 2864 | PASS |
| Linux 12 | [Tailscale](linux-amd64-large/saves-tailscale-summary.json) | body | 1 | 0.56 | 4.66 | 155 | 545 | PASS |
| Linux 12 | [Tailscale](linux-amd64-large/saves-tailscale-summary.json) | api | 152 | 0.62 | 4.51 | 140 | 560 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/saves-ptah-summary.json) | body | 1 | 0.45 | 1.42 | 175 | 808 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/saves-ptah-summary.json) | api | 8 | 0.39 | 0.84 | 174 | 828 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/saves-x-tools-summary.json) | body | 1 | 0.48 | 0.48 | 390 | 414 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/saves-x-tools-summary.json) | api | 35 | 0.90 | 0.42 | 340 | 382 | PASS |
| macOS | [Ptah](darwin-arm64/saves-ptah-summary.json) | body | 1 | 0.31 | -0.91 | 71 | 189 | PASS |
| macOS | [Ptah](darwin-arm64/saves-ptah-summary.json) | api | 8 | 0.23 | -0.79 | 66 | 180 | PASS |
| macOS | [Tailscale](darwin-arm64/saves-tailscale-summary.json) | body | 1 | 0.38 | 2.46 | 86 | 279 | PASS |
| macOS | [Tailscale](darwin-arm64/saves-tailscale-summary.json) | api | 152 | 1.02 | 2.51 | 144 | 283 | PASS |


## Individual warm requests

Each row holds five rounds on ten worktrees. Each agent makes one
request or keeps eight in flight. The p95 is the nearest-rank value
across all validated calls for that arm, in milliseconds. A11 limits
the indexed engine to 300 ms. It keeps both the default artifact
store and a separate run with the store disabled.

| Host | Project | Trees | Store | Request | In flight | Per arm | Indexed p95 | Shared p95 | A11 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-definition-1-default-summary.json) | diverged | default | definition | 1 | 50 | 18.94 | 250.37 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-definition-1-off-summary.json) | diverged | off | definition | 1 | 50 | 15.97 | 242.44 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-definition-8-default-summary.json) | diverged | default | definition | 8 | 400 | 36.62 | 3906.82 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-definition-8-off-summary.json) | diverged | off | definition | 8 | 400 | 37.05 | 2162.68 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-references-1-default-summary.json) | diverged | default | references | 1 | 50 | 12.48 | 830.32 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-references-1-off-summary.json) | diverged | off | references | 1 | 50 | 14.74 | 1219.87 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-references-8-default-summary.json) | diverged | default | references | 8 | 400 | 30.71 | 7682.68 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-diverged-references-8-off-summary.json) | diverged | off | references | 8 | 400 | 34.46 | 2601.06 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-definition-1-default-summary.json) | identical | default | definition | 1 | 50 | 18.62 | 497.85 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-definition-1-off-summary.json) | identical | off | definition | 1 | 50 | 15.68 | 280.47 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-definition-8-default-summary.json) | identical | default | definition | 8 | 400 | 53.84 | 1439.34 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-definition-8-off-summary.json) | identical | off | definition | 8 | 400 | 40.49 | 3472.02 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-references-1-default-summary.json) | identical | default | references | 1 | 50 | 12.37 | 1396.25 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-references-1-off-summary.json) | identical | off | references | 1 | 50 | 20.44 | 919.23 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-references-8-default-summary.json) | identical | default | references | 8 | 400 | 57.50 | 10947.57 | PASS |
| Linux 6 | [Ptah](linux-amd64-small/single-ptah-identical-references-8-off-summary.json) | identical | off | references | 8 | 400 | 21.78 | 6006.42 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-definition-1-default-summary.json) | diverged | default | definition | 1 | 50 | 8.00 | 89.94 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-definition-1-off-summary.json) | diverged | off | definition | 1 | 50 | 5.68 | 110.55 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-definition-8-default-summary.json) | diverged | default | definition | 8 | 400 | 21.19 | 559.36 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-definition-8-off-summary.json) | diverged | off | definition | 8 | 400 | 19.10 | 601.18 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-references-1-default-summary.json) | diverged | default | references | 1 | 50 | 6.99 | 220.54 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-references-1-off-summary.json) | diverged | off | references | 1 | 50 | 6.67 | 191.90 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-references-8-default-summary.json) | diverged | default | references | 8 | 400 | 30.78 | 1078.29 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-diverged-references-8-off-summary.json) | diverged | off | references | 8 | 400 | 22.15 | 970.48 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-definition-1-default-summary.json) | identical | default | definition | 1 | 50 | 9.27 | 85.82 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-definition-1-off-summary.json) | identical | off | definition | 1 | 50 | 10.76 | 88.16 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-definition-8-default-summary.json) | identical | default | definition | 8 | 400 | 24.94 | 441.79 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-definition-8-off-summary.json) | identical | off | definition | 8 | 400 | 18.90 | 529.73 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-references-1-default-summary.json) | identical | default | references | 1 | 50 | 8.81 | 192.67 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-references-1-off-summary.json) | identical | off | references | 1 | 50 | 11.13 | 169.11 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-references-8-default-summary.json) | identical | default | references | 8 | 400 | 22.56 | 1036.66 | PASS |
| Linux 6 | [x/tools](linux-amd64-small/single-x-tools-identical-references-8-off-summary.json) | identical | off | references | 8 | 400 | 30.45 | 1029.18 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-definition-1-default-summary.json) | diverged | default | definition | 1 | 50 | 70.15 | 41.81 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-definition-1-off-summary.json) | diverged | off | definition | 1 | 50 | 69.46 | 57.30 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-definition-8-default-summary.json) | diverged | default | definition | 8 | 400 | 140.50 | 666.43 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-definition-8-off-summary.json) | diverged | off | definition | 8 | 400 | 147.02 | 660.43 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-references-1-default-summary.json) | diverged | default | references | 1 | 50 | 70.57 | 212.10 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-references-1-off-summary.json) | diverged | off | references | 1 | 50 | 69.78 | 226.63 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-references-8-default-summary.json) | diverged | default | references | 8 | 400 | 189.21 | 982.01 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-diverged-references-8-off-summary.json) | diverged | off | references | 8 | 400 | 165.69 | 1335.08 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-definition-1-default-summary.json) | identical | default | definition | 1 | 50 | 78.65 | 49.96 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-definition-1-off-summary.json) | identical | off | definition | 1 | 50 | 81.86 | 57.79 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-definition-8-default-summary.json) | identical | default | definition | 8 | 400 | 142.73 | 662.80 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-definition-8-off-summary.json) | identical | off | definition | 8 | 400 | 148.44 | 664.73 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-references-1-default-summary.json) | identical | default | references | 1 | 50 | 80.34 | 227.38 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-references-1-off-summary.json) | identical | off | references | 1 | 50 | 78.76 | 208.52 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-references-8-default-summary.json) | identical | default | references | 8 | 400 | 147.29 | 1377.56 | PASS |
| macOS | [Ptah](darwin-arm64/single-ptah-identical-references-8-off-summary.json) | identical | off | references | 8 | 400 | 173.98 | 1078.84 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-definition-1-default-summary.json) | diverged | default | definition | 1 | 50 | 55.45 | 62.03 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-definition-1-off-summary.json) | diverged | off | definition | 1 | 50 | 53.19 | 72.25 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-definition-8-default-summary.json) | diverged | default | definition | 8 | 400 | 140.32 | 310.24 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-definition-8-off-summary.json) | diverged | off | definition | 8 | 400 | 145.11 | 295.06 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-references-1-default-summary.json) | diverged | default | references | 1 | 50 | 57.61 | 154.88 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-references-1-off-summary.json) | diverged | off | references | 1 | 50 | 55.91 | 147.15 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-references-8-default-summary.json) | diverged | default | references | 8 | 400 | 144.10 | 619.50 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-diverged-references-8-off-summary.json) | diverged | off | references | 8 | 400 | 148.06 | 623.19 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-identical-definition-1-default-summary.json) | identical | default | definition | 1 | 50 | 51.11 | 61.49 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-identical-definition-1-off-summary.json) | identical | off | definition | 1 | 50 | 51.48 | 70.80 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-identical-definition-8-default-summary.json) | identical | default | definition | 8 | 400 | 138.96 | 299.77 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-identical-definition-8-off-summary.json) | identical | off | definition | 8 | 400 | 158.81 | 290.64 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-identical-references-1-default-summary.json) | identical | default | references | 1 | 50 | 50.93 | 142.86 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-identical-references-8-default-summary.json) | identical | default | references | 8 | 400 | 146.44 | 615.00 | PASS |
| macOS | [x/tools](darwin-arm64/single-x-tools-identical-references-8-off-summary.json) | identical | off | references | 8 | 400 | 155.93 | 616.85 | PASS |


## What the eleventh checkout reused

Each value is the median change in an engine counter over the five
rounds. These counters cover the whole service, including the ten
clients doing background work. The ten-only control shows what that
work costs without an admission. Binds count uses of shared packages.
A single load can read metadata for many packages. The parse and check
columns show the work that still ran. They do not identify individual
files or prove that every repeated parse could have been avoided.

The `attached-idle` rows measure background work in the save experiment.
The other `attached-` rows measure work after a save in the eleventh
checkout. **Affected packages** in the save table describe which
packages the edit can affect. **Syntax checks** here count actual
invocations across all clients. A check can repeat. For example, on
Linux an x/tools body edit targeted one package, but the service
performed a median of 107 syntax checks during that interval.

A [four-package test](../../../../internal/engine/sharing_test.go)
isolates the effect of changing one input. On macOS arm64, the first
checkout required four syntax checks. An identical copy added no
parses or checks. Editing a leaf package took one syntax check.
Editing a dependency took three, both for a change to the body and
for a change to its signature. An unchanged checkout after those
edits again added no parses or checks. The [package key](https://github.com/go-extras/golang-tools/blob/d4d1683e60e68c10205b18a4bd449578c2f0ae64/gopls/internal/cache/shared.go#L352)
includes dependency keys. A body change can therefore prevent reuse
by importers even if the public API stays the same. The small test
does not measure latency on any of the four repositories.

```sh
go test ./internal/engine -run '^TestSharingBoundsSyntaxChecksAcrossWorktrees$' -count=1 -v
```

| Host | Project | Change | Binds | Loads | Packages loaded | Parses | Syntax checks | Import checks |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS | [Kubernetes](darwin-arm64/boundary-kubernetes-summary.json) | ten-only | 40 | 0 | 0 | 0 | 0 | 0 |
| macOS | [Kubernetes](darwin-arm64/boundary-kubernetes-summary.json) | identical | 44 | 1 | 6573 | 3803 | 427 | 240 |
| macOS | [Kubernetes](darwin-arm64/boundary-kubernetes-summary.json) | body | 46 | 1 | 6573 | 4566 | 565 | 290 |
| macOS | [Kubernetes](darwin-arm64/boundary-kubernetes-summary.json) | api | 46 | 1 | 6573 | 4541 | 565 | 285 |
| macOS | [Ptah](darwin-arm64/boundary-ptah-summary.json) | ten-only | 40 | 0 | 0 | 0 | 0 | 0 |
| macOS | [Ptah](darwin-arm64/boundary-ptah-summary.json) | identical | 48 | 1 | 2220 | 2 | 0 | 0 |
| macOS | [Ptah](darwin-arm64/boundary-ptah-summary.json) | body | 48 | 1 | 2220 | 167 | 19 | 7 |
| macOS | [Ptah](darwin-arm64/boundary-ptah-summary.json) | api | 48 | 1 | 2220 | 166 | 19 | 6 |
| macOS | [Tailscale](darwin-arm64/boundary-tailscale-summary.json) | ten-only | 40 | 0 | 0 | 0 | 0 | 0 |
| macOS | [Tailscale](darwin-arm64/boundary-tailscale-summary.json) | identical | 48 | 1 | 1222 | 2 | 0 | 0 |
| macOS | [Tailscale](darwin-arm64/boundary-tailscale-summary.json) | body | 48 | 1 | 1222 | 323 | 30 | 7 |
| macOS | [Tailscale](darwin-arm64/boundary-tailscale-summary.json) | api | 48 | 1 | 1222 | 329 | 30 | 7 |
| macOS | [x/tools](darwin-arm64/boundary-x-tools-summary.json) | ten-only | 30 | 0 | 0 | 0 | 0 | 0 |
| macOS | [x/tools](darwin-arm64/boundary-x-tools-summary.json) | identical | 36 | 1 | 544 | 39 | 4 | 2 |
| macOS | [x/tools](darwin-arm64/boundary-x-tools-summary.json) | body | 36 | 1 | 544 | 246 | 109 | 10 |
| macOS | [x/tools](darwin-arm64/boundary-x-tools-summary.json) | api | 36 | 1 | 544 | 255 | 109 | 11 |
| Linux 12 | [Tailscale](linux-amd64-large/boundary-tailscale-summary.json) | ten-only | 40 | 0 | 0 | 0 | 0 | 0 |
| Linux 12 | [Tailscale](linux-amd64-large/boundary-tailscale-summary.json) | identical | 48 | 1 | 1222 | 2 | 0 | 0 |
| Linux 12 | [Tailscale](linux-amd64-large/boundary-tailscale-summary.json) | body | 49 | 1 | 1222 | 306 | 30 | 7 |
| Linux 12 | [Tailscale](linux-amd64-large/boundary-tailscale-summary.json) | api | 49 | 1 | 1222 | 295 | 30 | 7 |
| Linux 6 | [Ptah](linux-amd64-small/boundary-ptah-summary.json) | ten-only | 40 | 0 | 0 | 0 | 0 | 0 |
| Linux 6 | [Ptah](linux-amd64-small/boundary-ptah-summary.json) | identical | 48 | 1 | 2220 | 2 | 0 | 0 |
| Linux 6 | [Ptah](linux-amd64-small/boundary-ptah-summary.json) | body | 48 | 1 | 2220 | 163 | 19 | 6 |
| Linux 6 | [Ptah](linux-amd64-small/boundary-ptah-summary.json) | api | 48 | 1 | 2220 | 167 | 19 | 7 |
| Linux 6 | [x/tools](linux-amd64-small/boundary-x-tools-summary.json) | ten-only | 30 | 0 | 0 | 0 | 0 | 0 |
| Linux 6 | [x/tools](linux-amd64-small/boundary-x-tools-summary.json) | identical | 36 | 0 | 0 | 39 | 4 | 2 |
| Linux 6 | [x/tools](linux-amd64-small/boundary-x-tools-summary.json) | body | 36 | 0 | 0 | 263 | 109 | 12 |
| Linux 6 | [x/tools](linux-amd64-small/boundary-x-tools-summary.json) | api | 36 | 0 | 0 | 263 | 109 | 12 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/boundary-kubernetes-summary.json) | ten-only | 40 | 0 | 0 | 0 | 0 | 0 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/boundary-kubernetes-summary.json) | identical | 44 | 0 | 0 | 3816 | 427 | 246 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/boundary-kubernetes-summary.json) | body | 48 | 0 | 0 | 4538 | 563 | 293 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/boundary-kubernetes-summary.json) | api | 48 | 0 | 0 | 4527 | 563 | 293 |
| Linux 12 | [Kubernetes](linux-amd64-large/saves-kubernetes-summary.json) | attached-idle | 10 | 0 | 0 | 693 | 130 | 0 |
| Linux 12 | [Kubernetes](linux-amd64-large/saves-kubernetes-summary.json) | attached-body | 38 | 0 | 0 | 1733 | 256 | 43 |
| Linux 12 | [Kubernetes](linux-amd64-large/saves-kubernetes-summary.json) | attached-api | 15 | 0 | 0 | 1819 | 264 | 42 |
| Linux 12 | [Tailscale](linux-amd64-large/saves-tailscale-summary.json) | attached-idle | 40 | 0 | 0 | 0 | 0 | 0 |
| Linux 12 | [Tailscale](linux-amd64-large/saves-tailscale-summary.json) | attached-body | 51 | 0 | 0 | 290 | 30 | 6 |
| Linux 12 | [Tailscale](linux-amd64-large/saves-tailscale-summary.json) | attached-api | 51 | 0 | 0 | 295 | 30 | 6 |
| Linux 6 | [Ptah](linux-amd64-small/saves-ptah-summary.json) | attached-idle | 40 | 0 | 0 | 0 | 0 | 0 |
| Linux 6 | [Ptah](linux-amd64-small/saves-ptah-summary.json) | attached-body | 49 | 0 | 0 | 159 | 19 | 5 |
| Linux 6 | [Ptah](linux-amd64-small/saves-ptah-summary.json) | attached-api | 49 | 0 | 0 | 161 | 19 | 5 |
| Linux 6 | [x/tools](linux-amd64-small/saves-x-tools-summary.json) | attached-idle | 30 | 0 | 0 | 0 | 0 | 0 |
| Linux 6 | [x/tools](linux-amd64-small/saves-x-tools-summary.json) | attached-body | 58 | 0 | 0 | 232 | 107 | 10 |
| Linux 6 | [x/tools](linux-amd64-small/saves-x-tools-summary.json) | attached-api | 40 | 0 | 0 | 233 | 107 | 10 |


## Ten warm clients, process tree costs

For ten identical Ptah checkouts on Linux, goplsd used 125 CPU seconds
at attachment, compared with 297 for shared gopls. Peak descriptor use
was higher. The sample reached 199 descriptors for goplsd, 48 for
shared gopls and 193 for ten separate gopls processes. The engine used
one goplsd LSP client per checkout. The shared baseline connected to
gopls directly.

The CPU columns are the median CPU seconds for attachment and then
for the warm requests. Peak memory and open file descriptors use the
highest sample in any of the five observations. These peaks serve a
different purpose from the steady memory limit. They help size a host.

Read and written MiB are the largest disk counters across the five
observations. Linux reports the highest sampled sum of live process
counters, which can include waited-for children. macOS adds the last
reading from each distinct process it observed. Short-lived processes
can fall between samples on either system. A dash means a missing
reading. A positive value under one MiB is shown as one.

| Host | Project | Trees | Server | Attach CPU s | Warm CPU s | Peak MiB | Max FDs | Read MiB | Written MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS | [Kubernetes](darwin-arm64/mem-kubernetes-diverged-warm-10.json.gz) | diverged | goplsd | 445.04 | 2.99 | 7847 | 310 | 3743 | 881 |
| macOS | [Kubernetes](darwin-arm64/mem-kubernetes-diverged-warm-10.json.gz) | diverged | Shared | 645.19 | 33.97 | 20381 | 115 | 3806 | 2921 |
| macOS | [Kubernetes](darwin-arm64/mem-kubernetes-identical-warm-10.json.gz) | identical | goplsd | 441.46 | 2.10 | 7409 | 295 | 3720 | 845 |
| macOS | [Kubernetes](darwin-arm64/mem-kubernetes-identical-warm-10.json.gz) | identical | Shared | 657.09 | 33.32 | 21065 | 119 | 3735 | 2918 |
| macOS | [Ptah](darwin-arm64/mem-ptah-diverged-warm-10.json.gz) | diverged | goplsd | 102.94 | 1.25 | 3705 | 155 | 1574 | 376 |
| macOS | [Ptah](darwin-arm64/mem-ptah-diverged-warm-10.json.gz) | diverged | Shared | 202.08 | 8.68 | 11648 | 74 | 3822 | 923 |
| macOS | [Ptah](darwin-arm64/mem-ptah-identical-warm-10.json.gz) | identical | goplsd | 89.52 | 0.84 | 3033 | 158 | 1474 | 329 |
| macOS | [Ptah](darwin-arm64/mem-ptah-identical-warm-10.json.gz) | identical | Shared | 203.02 | 7.46 | 11735 | 133 | 3088 | 921 |
| macOS | [Tailscale](darwin-arm64/mem-tailscale-diverged-warm-10.json.gz) | diverged | goplsd | 84.26 | 0.44 | 4518 | 125 | 695 | 398 |
| macOS | [Tailscale](darwin-arm64/mem-tailscale-diverged-warm-10.json.gz) | diverged | Shared | 121.10 | 4.75 | 7745 | 113 | 885 | 546 |
| macOS | [Tailscale](darwin-arm64/mem-tailscale-identical-warm-10.json.gz) | identical | goplsd | 59.85 | 1.84 | 3514 | 120 | 740 | 246 |
| macOS | [Tailscale](darwin-arm64/mem-tailscale-identical-warm-10.json.gz) | identical | Shared | 110.77 | 5.57 | 8503 | 71 | 946 | 485 |
| macOS | [x/tools](darwin-arm64/mem-x-tools-diverged-warm-10.json.gz) | diverged | goplsd | 22.49 | 0.60 | 1120 | 145 | 301 | 100 |
| macOS | [x/tools](darwin-arm64/mem-x-tools-diverged-warm-10.json.gz) | diverged | Shared | 29.38 | 3.89 | 2741 | 63 | 110 | 187 |
| macOS | [x/tools](darwin-arm64/mem-x-tools-identical-warm-10.json.gz) | identical | goplsd | 17.26 | 0.39 | 1017 | 143 | 285 | 51 |
| macOS | [x/tools](darwin-arm64/mem-x-tools-identical-warm-10.json.gz) | identical | Shared | 29.62 | 4.01 | 2745 | 60 | 102 | 189 |
| Linux 12 | [Ptah](linux-amd64-large/mem-ptah-diverged-warm-10.json.gz) | diverged | goplsd | 163.70 | 5.48 | 4971 | 190 | 39 | 337 |
| Linux 12 | [Ptah](linux-amd64-large/mem-ptah-diverged-warm-10.json.gz) | diverged | Shared | 282.36 | 15.55 | 12868 | 48 | 7 | 868 |
| Linux 12 | [Ptah](linux-amd64-large/ind-ptah-diverged-warm-10.json.gz) | diverged | Separate | 291.13 | 9.79 | 23791 | 190 | 956 | 871 |
| Linux 12 | [Ptah](linux-amd64-large/mem-ptah-identical-warm-10.json.gz) | identical | goplsd | 125.26 | 7.55 | 4310 | 199 | 126 | 311 |
| Linux 12 | [Ptah](linux-amd64-large/mem-ptah-identical-warm-10.json.gz) | identical | Shared | 297.29 | 16.09 | 12964 | 48 | 787 | 871 |
| Linux 12 | [Ptah](linux-amd64-large/ind-ptah-identical-warm-10.json.gz) | identical | Separate | 290.29 | 9.59 | 23800 | 193 | 503 | 865 |
| Linux 12 | [Tailscale](linux-amd64-large/mem-tailscale-diverged-warm-10.json.gz) | diverged | goplsd | 135.49 | 1.63 | 4697 | 152 | 49 | 367 |
| Linux 12 | [Tailscale](linux-amd64-large/mem-tailscale-diverged-warm-10.json.gz) | diverged | Shared | 162.68 | 12.33 | 7957 | 50 | 242 | 515 |
| Linux 12 | [Tailscale](linux-amd64-large/mem-tailscale-identical-warm-10.json.gz) | identical | goplsd | 77.62 | 3.98 | 3546 | 144 | 92 | 291 |
| Linux 12 | [Tailscale](linux-amd64-large/mem-tailscale-identical-warm-10.json.gz) | identical | Shared | 161.52 | 11.99 | 7204 | 46 | 293 | 513 |
| Linux 6 | [x/tools](linux-amd64-small/mem-x-tools-diverged-warm-10.json.gz) | diverged | goplsd | 29.30 | 1.38 | 1383 | 176 | 73 | 101 |
| Linux 6 | [x/tools](linux-amd64-small/mem-x-tools-diverged-warm-10.json.gz) | diverged | Shared | 39.22 | 8.70 | 2778 | 40 | 50 | 178 |
| Linux 6 | [x/tools](linux-amd64-small/ind-x-tools-diverged-warm-10.json.gz) | diverged | Separate | 39.47 | 6.86 | 4919 | 189 | 1 | 178 |
| Linux 6 | [x/tools](linux-amd64-small/mem-x-tools-identical-warm-10.json.gz) | identical | goplsd | 19.53 | 1.72 | 1175 | 174 | 185 | 52 |
| Linux 6 | [x/tools](linux-amd64-small/mem-x-tools-identical-warm-10.json.gz) | identical | Shared | 38.14 | 8.38 | 2702 | 41 | 104 | 175 |
| Linux 6 | [x/tools](linux-amd64-small/ind-x-tools-identical-warm-10.json.gz) | identical | Separate | 38.45 | 6.50 | 4584 | 184 | 1 | 175 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/mem-kubernetes-diverged-warm-10.json.gz) | diverged | goplsd | 373.65 | 7.80 | 7722 | 348 | 3177 | 757 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/mem-kubernetes-diverged-warm-10.json.gz) | diverged | Shared | 881.28 | 79.30 | 27211 | 156 | 2566 | 2821 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/mem-kubernetes-identical-warm-10.json.gz) | identical | goplsd | 350.64 | 6.61 | 7324 | 390 | 1412 | 730 |
| Linux 12 | [Kubernetes](../worktrees-linux-kubernetes/07d6af99/mem-kubernetes-identical-warm-10.json.gz) | identical | Shared | 901.57 | 79.08 | 28012 | 157 | 427 | 2815 |


## How many answers matched?

Each row counts the same navigation work on **each** side of the
comparison. One pair contains a definition and its references. The
pairs include the initial queries, warm calls and background traffic.
A batch counts as one pair even when the baseline needs two calls.
The singles column counts the individually timed requests. The last
column counts extra pairs from the independent gopls controls.

We matched answer digests at each repeat, scenario, client and query
position, then checked the independent control at those positions
where it ran. The checks against the frozen oracle also run separately
for each server. Every scheduled request in these completed comparisons
was supported. A refusal, missing answer or partial result would fail
the comparison. The totals exclude incomplete and failed comparisons.

| OS | Project | Pairs per side | Warm batch pairs | Singles per side | Refusals | Independent pairs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Linux | Kubernetes | 4930 | 0 | 0 | 0 | — |
| Linux | Ptah | 9130 | 800 | 3600 | 0 | 2600 |
| Linux | Tailscale | 4930 | 0 | 0 | 0 | — |
| Linux | x/tools | 9130 | 800 | 3600 | 0 | 2600 |
| macOS | Kubernetes | 3230 | 0 | 0 | 0 | — |
| macOS | Ptah | 8130 | 0 | 3600 | 0 | 2600 |
| macOS | Tailscale | 4930 | 0 | 0 | 0 | — |
| macOS | x/tools | 6830 | 400 | 3550 | 0 | 2600 |


## When each measurement starts

The host can still be busy with the previous observation when the next
one enters setup. The drivers record that first reading as
`hostLoadBefore` or `loadBefore`. They prepare the caches, wait for
the one-minute load average to drop to the frozen limit and record
`referenceLoadBefore` for the timed run. On macOS they repeat the
check after a seed process exits if the scenario uses one.

The table includes each completed observation in the comparisons and
the independent controls once. The limit applies at the final check.
It does not guarantee exclusive use of the machine. Load averages are
unitless. Values below are rounded after the comparison.

| Host | Observations | Limit | Above limit on entry | Above limit at start | Median at start | Maximum at start |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Linux 6 | 660 | 1.5 | 411 | 0 | 1.4189 | 1.4995 |
| Linux 12 | 260 | 3.0 | 181 | 0 | 2.8455 | 2.9976 |
| macOS | 820 | 2.5 | 539 | 0 | 2.4167 | 2.5000 |


## Kubernetes editor startup on macOS

The first two pairs on clean Kubernetes checkouts
[failed](darwin-arm64/kube-early/mem-kubernetes-identical-warm-10-summary.json).
The [record](darwin-arm64/kube-early/mem-kubernetes-identical-warm-10.json.gz)
contains two complete shared gopls observations. The engine admitted
four and two editors respectively before the next editor's stream
closed during initialization. We stopped the series after those two
pairs and excluded all four observations from the tables.

The process limit was 224 descriptors. Sampled peaks in the broker were
217 and 178. The system had more than 362,000 descriptors free at
every sample. [Issue #598](https://github.com/go-extras/goplsd/issues/598)
tracks the failure. A diagnostic caught `EMFILE` while the scanner
opened a directory. Concurrent editors kept multiple sets of module
directories open. With the [root reservation](https://github.com/go-extras/goplsd/pull/599)
a separate diagnostic connected ten clients and verified 100 saved
answer pairs. The highest 10 ms broker sample was 138 descriptors.
The diagnostics do not count as timed pairs. The replacement series
starts at pair one with the same 224-descriptor limit.

## Interrupted macOS observation

The first five-round Tailscale run with independent edits
[failed](darwin-arm64/interrupted/mem-tailscale-diverged-warm-10-summary.json).
The [raw file](darwin-arm64/interrupted/mem-tailscale-diverged-warm-10.json.gz)
has nine completed observations and an error in the last engine observation.
The fixture in the system temporary directory lost its Git metadata
during the run. Removing the temporary worktrees failed, and the oracle
file was missing when the reducer started. There is no descriptor or
memory sample for the failed observation. The raw record cannot identify
the first failing operation.

The replay uses the original oracle from a separate copy. It returns
`FAIL` for the incomplete comparison. We kept these records separately
and excluded all nine completed observations from the tables. The new
run starts at the first pair with the same SDK, source revision,
manifest, oracle and budgets.

[Issue #595](https://github.com/go-extras/goplsd/issues/595) covers the
cleanup error that obscured the original exception. The [cleanup fix](https://github.com/go-extras/goplsd/pull/596)
landed after the measurement scripts were pinned. A locked worktree reproduces the
removal failure in a disposable repository.

The cleanup tests start an independent server process in the measurement
driver. A small shell script takes the place of gopls. It reads the first
line of the initialize request and either exits or withholds a response
until the driver closes the pipe. Both cases must leave a failed observation
on disk, with the original error, the child reaped and the runtime directory
gone. They do not contribute performance samples. To exercise both faults,
the memory stop and the locked worktree, run the following from the
repository root. Git reports a locked worktree in the last test.

```sh
(
  cd scripts
  python3 -B -m unittest test_worktree_cleanup test_scale_indexed_mcp.MemoryPressureTests \
    test_shared_index_oracle.OracleScopeTests.test_one_locked_worktree_does_not_prevent_other_removals
)
```
## Unfinished macOS measurements

All four projects have paired ten-worktree measurements on
both systems. These macOS cells still lack a completed comparison.

| Workload | Result | What happened |
| --- | --- | --- |
| x/tools, identical, references, one in flight, store off | [BLOCKED](darwin-arm64/load-x-tools/single-x-tools-identical-references-1-off-summary.json) | Two of ten observations completed. The next started preflight at load 6.81 against the limit of 2.5. |
| Kubernetes, save in the eleventh tree | [FAIL](darwin-arm64/interrupted-saves/saves-kubernetes-summary.json) | Two of 30 observations completed. The remaining 28 report `CalledProcessError`. The inputs were missing when the original report ran. Replaying the saved record with the reconstructed package gives a failure. |
| x/tools, save in the eleventh tree | No recording | The admission results do not measure a save on the attached editor. |
| Ptah, indexed batch on diverged worktrees | No recording for this build | The [earlier result](../README.md#reproduce-the-idle-macos-batch-result) used another build. |

The 31 completed macOS single-request comparisons stayed below 300 ms.
The highest indexed p95 was 189.21 ms for Ptah references with eight
requests in flight. There is no p95 verdict for the stopped comparison.

The [earlier attempts](darwin-arm64/attempts/) retain four series blocked
by the same load limit and two incomplete Ptah save series. The first
completed nine observations and the second one. Replacements start from
round one. No pair from an earlier attempt enters a completed series.

## Repeat the workload

Use the [frozen profiles and cache controls](../../../../docs/shared-engine-qualification.md#arms),
the selected host's independent oracle, the matching SDK and a clean
runtime directory. Keep five alternating pairs with the same worktree
state on both sides. Compare positions within a round before taking the
median. Do not mix hosts, stores or corpora.

| Recording prefix | Procedure | What one repeat includes |
| --- | --- | --- |
| `mem-` | [Saved worktrees](../../../../docs/shared-engine-qualification.md#comparing-saved-worktrees) | 1, 5 or 10 editors, with eight warm queries per client |
| `ind-` | [Independent control](../../../../docs/shared-engine-qualification.md#independent-gopls-control) | One private gopls process per editor on the same host |
| `boundary-` | [Eleventh editor](../../../../docs/shared-engine-qualification.md#arms) | Ten-only control, identical tree, body edit, API edit |
| `saves-` | [Save on the attached editor](../../../../docs/shared-engine-qualification.md#saving-a-change-after-the-eleventh-editor-attaches) | Idle control, then separate body and API scenarios using the frozen `edits-` plan |
| `batch-` | [Linux](../../../../docs/shared-engine-qualification.md#checking-the-linux-warm-batch) and [macOS](../../../../docs/shared-engine-qualification.md#checking-the-macos-warm-batch) | Eight atomic pairs per agent against two gopls calls per pair |
| `single-` | [Indexed singles](../../../../docs/shared-engine-qualification.md#checking-individual-indexed-operations) | One or eight simultaneous requests per agent, default store and store off in separate runs |

The [corpus overlays](../../../../docs/shared-engine-qualification.md#corpora)
restrict Kubernetes and Tailscale to ten saved worktrees and the
eleventh-editor scenarios. Only Ptah and x/tools use the indexed
workload. The macOS batch check uses independently edited worktrees.

The recording scripts on macOS and the first Linux runs on the smaller
host match [f20f9fd9](https://github.com/go-extras/goplsd/commit/f20f9fd96fc600c74ecaa6f0ea889932fd77b011).
The six files recorded with the original Linux Kubernetes comparison match
[f5a5827c](https://github.com/go-extras/goplsd/commit/f5a5827c230fa10833d93a8b562783c7584db07b).
Subsequent Linux runs use the [stop on OOM](https://github.com/go-extras/goplsd/pull/589)
change in `scale_indexed_mcp.py`. For replay use the
[combined reducers](https://github.com/go-extras/goplsd/commit/29c73d0f8815255abc28cc8e8ea55ad7486cc9aa)
or later. They can compare two published recordings even though each
names its own original file hash.

## Check the records

All runs used `07d6af9915f9ea39e2c76789429ae767e9670556` except the
[replacement Kubernetes series on macOS](darwin-arm64-kubernetes-manifest.json).
It used `e841fc106d5b2d281f154328c8da75d6e6b42d1f`, the same source with
the [macOS scan reservation](https://github.com/go-extras/goplsd/pull/599).
The original failed series is still pinned to the earlier package.
The [Linux](linux-amd64-manifest.json) and [macOS](darwin-arm64-manifest.json)
package inventories identify the broker and embedded modules. Each host
directory holds the exact private gopls manifest and the expected answers.
The public recordings name the original file hashes. Summary hashes
identify the decompressed public JSON.

The Linux Kubernetes rows use the same release archive. The
[original records](../worktrees-linux-kubernetes/07d6af99/) also
appear in the [comparison with earlier builds](../worktrees-linux-kubernetes/admission.md).
Run the offline checks from the repository root.

```sh
python3 -B -m unittest discover -s scripts -p 'test_worktree_results.py'
python3 -B -m unittest discover -s scripts -p 'test_worktree_cleanup.py'
python3 -B -m unittest discover -s scripts -p 'test_linux_attachments.py'
python3 -B -m unittest discover -s scripts -p 'test_linux_worktree_admission.py'
```

By default the comparison tests start from the retained package inventories and recheck
the inputs, answers, sample coverage, order, thresholds and reported
values. The worktree test also compares the replies at each position
across servers and checks the published answer counts. It requires the
original incomplete control to be rejected.
All three [reconstructed packages](rebuild.md) matched the original ZIPs
byte for byte. To check the archives directly, set
`GOPLSD_TEST_WORKTREE_ARCHIVES` to the directory with those three ZIPs
before running the comparison tests. The replay uses the recorded version
and source timestamp.

With the original Linux package at `$archive` and an empty directory at
`$work`, repeat the archive check and reproduce one full table row.

```sh
(
  set -eu
  src=research/qualification/results/worktrees-07d6af99/linux-amd64-small
  cell=x-tools-identical-warm-10
  for name in x-tools-oracle "mem-$cell" "ind-$cell"; do
    gzip -dc "$src/$name.json.gz" > "$work/$name.json"
  done
  python3 -B scripts/scale_engine_navigation_report.py "$work/mem-$cell.json" \
    --contexts 10 --independent-control "$work/ind-$cell.json" \
    --candidate 07d6af9915f9ea39e2c76789429ae767e9670556 \
    --archive "$archive" --sha256 4af531b1b8a9ba38d50879dbf35d6cc94dd8a8563d5bd49ac9af0a3d0a3d897f \
    --oracle "$work/x-tools-oracle.json" --backend-manifest "$src/backend.json" \
    --output "$work/summary.json"
  cmp "$work/summary.json" "$src/full-$cell.json"
)
```
