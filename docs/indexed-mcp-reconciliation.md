# Indexed source reconciliation

After a normal body edit, the indexed service can publish a new snapshot
inside the current index. It retains the predecessor while building from
unchanged package artifacts, verifies source reads against the workspace
observation, and fences prior deliveries before publishing. A failed
validation leaves the predecessor owned and the context degraded until its
inputs can be verified again.

## Save to first correct answer

Four paired single-worktree trials timed the first definition/reference pair
that matched the distinct post-edit answer. The trials alternated the order
of the indexed builds, using the frozen body edit and the same pinned Go SDK
and gopls. All twelve observations returned the same post-edit answer digest.

| Product | Trials | Median | Range | Saves preserving the index epoch |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 4 | 68.4 ms | 65.4–70.4 ms | — |
| Indexed MCP, `85cda6a` | 4 | 21.36 s | 21.11–21.52 s | 0/4 |
| Indexed MCP, `5feaba0` | 4 | 8.58 s | 7.94–8.91 s | 4/4 |

The same-session update reduced median save-to-correct time by 59.8%.
Its median remained about 126 times the independent gopls control. This
trial covers one ordinary body edit. The [raw runs](../research/performance-evidence/indexed-mcp-save-replays.json)
include executable hashes, timings, attempt outcomes, answer digests, and
the exact order.

Use the [indexed benchmark commands](development.md#implemented-scope) with
`--contexts 1 --scenarios saved --repeats 1 --rounds 2 --extended --save-body`
to reproduce one trial. Build the two broker revisions separately. Use the
same harness and oracle for both binaries. The worktree is cloned before
each trial and the mutation stays inside that clone.

## Filesystem observation control

The [Linux notification probe](../scripts/probe_linux_file_notifications.py)
recorded modify and attribute events for `pwrite` with the original size and
mtime restored. A second store to the same writable mapped page changed the
byte that `pread` returned while size, mtime, and ctime stayed equal and the
inotify queue remained empty. The kernel documents mmap writes, remote writes,
mount replacement, and queue overflow as gaps in inotify coverage.
[Linux inotify documentation](https://www.man7.org/linux/man-pages/man7/inotify.7.html#NOTES)

The shared verification worker uses only observations that begin after all
members of the batch have registered. The pinned physical roots and input
revision must match, and the worker drains unused observations on cancellation.
Full content verification still covers silently modified input. An observer
driven by filesystem events needs a separate coverage and recovery contract
before it can certify an unchanged generation on its own.

## Full verification cost

An inventory scan reuses a single scratch buffer for the files it hashes. In
five runs of a macOS arm64 microbenchmark with 512 files of 4 KiB, the median
fell from 19.18 to 14.68 ms per scan. Median allocation fell from 17.48 to
1.50 MiB per scan. This measures inventory work on the synthetic fixture.
[Raw buffer trials](../research/performance-evidence/indexed-mcp-scan-buffers.json)

Run `go test ./internal/watch -run '^$' -bench '^BenchmarkScanManySmallFiles$'
-benchtime=400ms -count=5`. To isolate the buffer change, use the same benchmark
with `internal/safefs/read.go` and `internal/watch/scan.go` from `fcaf55f` in a
Go build overlay for the baseline.

## Git worktree routing

The resolver used to prove Git membership for every registered worktree each
time it checked a binding. Both routing and resolution now canonicalize the
full Git list, then run membership commands for the applicable boundaries.
Routing considers all containing checkouts. Resolution keeps the deepest
containing checkout and its descendants, including unavailable descendants
that remain listed by Git. Listing still verifies the full worktree inventory.

Six alternating blocks on macOS arm64 and Go 1.27.4 measured direct workspace
resolution with eight operations per sample. The worktrees were real sibling
checkouts of a small module. A single resolution also ran the usual Go SDK
and module checks.

| Registered worktrees | Git commands per resolution | Baseline median (range) | Scoped median (range) |
| ---: | ---: | ---: | ---: |
| 1 | 5 → 5 | 71.7 ms (70.5–82.9) | 71.4 ms (70.1–74.3) |
| 5 | 17 → 5 | 176.7 ms (174.5–215.3) | 74.9 ms (71.4–79.0) |
| 10 | 32 → 5 | 306.0 ms (303.7–347.4) | 73.7 ms (72.6–79.3) |

![Git commands and median workspace resolution latency with observed ranges](scale-figures/indexed-mcp-worktree-routing.svg)

The 75.9% reduction at ten worktrees applies to workspace resolution. The
semantic request still verifies the input content before delivery. Native
editor and indexed MCP isolation passed together. Direct resolver tests also
covered a nested worktree, an unavailable listed root, and an alias that
resolves inside another checkout.

Run `go test ./internal/workspace -run '^$' -bench
'^BenchmarkResolveWithSiblingWorktrees$' -benchtime=8x` on `b35439f`.
For the baseline, use `4c84712` with the same `discovery_test.go` from
`b35439f`. The [raw samples](../research/performance-evidence/indexed-mcp-worktree-routing.json)
record all twelve measurements and both full revisions. Rebuild the figure
with `python3 scripts/plot_indexed_routing.py <samples.json> <figure.svg>`
using Matplotlib.

## Foreground requests during background checks

Previously, indexed maintenance acquired the same workspace lane as semantic
requests, then retained it while it scanned checkout and external files. It
now makes a read-only readiness observation without that lane. The manager
starts at most one such observation while there is no admitted demand. An
indexed request in the same shard cancels it, and the manager discards its
outcome even if that I/O returns after the request verified its result.

A regression test pauses that I/O and waits for an indexed query to finish
its independent content checks before releasing the original operation. A
second test changes a saved file while idle, observes a degraded generation,
and verifies the next query returns the changed content. These tests check
ordering and freshness. The process-tree comparison measures the runtime cost
separately.
