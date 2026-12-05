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
