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
