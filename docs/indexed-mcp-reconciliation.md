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

A scan can pass its existing pathname observation to the safe file reader.
The reader still checks the opened descriptor against the original observation
and the pathname before hashing. The scanner checks the pathname once more
after hashing. The revision encoder uses the same scratch buffer and preserves
the previous byte representation of the sorted entries. Regression tests cover
an entry substituted between lookup and open, and a content change that keeps
the same size and modification time.

Six blocks on macOS arm64 with Go 1.27.4 ran all six orders of the three
variants. Each sample measured 16 scans of the same synthetic fixture shape.

| Scan variant | Median time (range) | Median MiB allocated | Median allocations |
| --- | ---: | ---: | ---: |
| Starting implementation, `7ef907e` | 14.38 ms (13.70–16.33) | 1.50 | 18,121 |
| Reuse the pathname observation | 13.30 ms (12.61–15.25) | 1.39 | 16,584 |
| Also encode revisions directly, `ffe85d1` | 13.09 ms (12.24–14.71) | 1.34 | 13,505 |

The combined changes reduced median scan time by 9.0% and allocation count
by 25.5% for this fixture. The timing ranges overlap. Use the benchmark above
with `-benchtime=16x -count=1` per sample. For the middle variant, build
`ffe85d1` with the revision-formatting loop and imports from `7ef907e`.
[Raw scan trials](../research/performance-evidence/indexed-mcp-scan-metadata.json)

Two paired Linux amd64 blocks compared the scan changes through five MCP
clients on one worktree. Each of the four trials checked 20 warm pairs
against the independent oracle. Every trial completed without an OOM kill.

| Five clients on one worktree | Existing scanner, `374995e` | Updated scanner, `ffe85d1` |
| --- | ---: | ---: |
| Median pair latency by trial | 2.70, 2.70 s | 2.48, 2.52 s |
| Warm burst elapsed | 10.83, 10.82 s | 9.95, 10.11 s |
| Warm burst CPU | 20.04, 20.04 s | 18.38, 18.64 s |
| Steady PSS | 365, 362 MiB | 369, 371 MiB |
| Peak PSS | 897, 869 MiB | 937, 895 MiB |

![Warm query latency, duration, and CPU for the two paired scanner trials](scale-figures/indexed-mcp-file-metadata.svg)

The per-trial latency median fell by 8.4% in the first block and 6.7% in the
second. Warm CPU fell by 8.3% and 7.0%. Steady PSS was 5–9 MiB higher in the
updated build. The experiment measures a reduction in the cost of exact
validation. Full-content validation remains on each observation.

Use `--contexts 1 --clients-per-worktree 5 --scenarios saved --repeats 1
--rounds 4 --extended --arms indexed-mcp` in the five-client workload. Run
the original, updated, updated, and original binaries in order. Supply the
four `observation-file-metadata-*.json` [raw files](../research/performance-evidence/indexed-observations)
as separate variants to `compare_indexed_observations.py` to plot the trials.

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

## Product comparison of content verification

One Linux amd64 process-tree trial per build and scenario used 1, 5, or 10
simultaneously active MCP worktrees. The mixed workload added one native
editor and verified its unsaved overlay. Each worktree issued four warm
definition/reference pairs against the same oracle as the [pilot](indexed-mcp-pilot.md).
The order was original and shared at five worktrees, shared and original at
one, then original and shared at ten. Both builds used the same pinned Go
toolchain, backend binary, offline caches, and extended limits.
The shared build includes the reusable scan buffer as well as batching.

| Worktrees | Workload | Original median warm pair | Shared median warm pair | Original warm CPU | Shared warm CPU |
| ---: | --- | ---: | ---: | ---: | ---: |
| 1 | Saved files | 4.43 s | 4.67 s | 21.8 s | 19.4 s |
| 1 | Editor and agents | 4.65 s | 4.23 s | 39.4 s | 34.9 s |
| 5 | Saved files | 5.19 s | 5.48 s | 123.3 s | 56.9 s |
| 5 | Editor and agents | 5.57 s | 5.78 s | 160.9 s | 83.1 s |
| 10 | Saved files | Request timed out | 5.95 s | — | 127.6 s |
| 10 | Editor and agents | 7.94 s | 6.18 s | 413.8 s | 175.0 s |

![Product process-tree memory, pair latency, and CPU usage from 1 to 10 active worktrees](scale-figures/indexed-mcp-shared-checks.svg)

At ten worktrees with an editor, warm CPU fell 57.7% and median latency
fell 22.1%. Steady product PSS was 3,143 MiB before and 3,160 MiB after.
At five worktrees, CPU fell about half while median latency rose 3.8–5.6%.
The ten-worktree saved-files baseline attempt hit its request timeout with
zero OOM kills and contributes no point to the graph. The trials quantify
CPU work and show that latency depends on load. More repetitions are needed to
estimate run-to-run variation.

The next build ran one full verification after each warm indexed lookup and
checked the published generation before delivering the result. Compared with
the shared external checks build, its median pair latency fell in every
matched cell. `4c84712` was measured before the Git routing and maintenance
priority changes.

| Worktrees | Workload | Shared checks median pair | Single check median pair | Shared checks warm CPU | Single check warm CPU |
| ---: | --- | ---: | ---: | ---: | ---: |
| 1 | Saved files | 4.67 s | 2.19 s | 19.4 s | 10.1 s |
| 1 | Editor and agents | 4.23 s | 2.33 s | 34.9 s | 22.7 s |
| 5 | Saved files | 5.48 s | 2.81 s | 56.9 s | 35.6 s |
| 5 | Editor and agents | 5.78 s | 3.13 s | 83.1 s | 53.5 s |
| 10 | Saved files | 5.95 s | 3.01 s | 127.6 s | 67.1 s |
| 10 | Editor and agents | 6.18 s | 3.10 s | 175.0 s | 87.6 s |

At ten saved-file worktrees, steady product PSS was 428 MiB with shared checks
and 431 MiB with one check. The earlier [matched pilot](indexed-mcp-pilot.md)
reported about 94 ms for the independent gopls pair on that workload. The
remaining indexed request latency is about 32 times that control.

The next two builds isolated scoped Git routing and foreground priority at
ten active worktrees. The table separates individual query latency from the
elapsed time and CPU work of the entire concurrent burst.

| Build | Saved median pair | Saved burst / CPU | Editor and agents median pair | Editor and agents burst / CPU |
| --- | ---: | ---: | ---: | ---: |
| Single content check, `4c84712` | 3.01 s | 17.58 s / 67.09 s | 3.10 s | 18.35 s / 87.62 s |
| Scoped Git routing, `b35439f` | 2.94 s | 17.89 s / 62.17 s | 3.22 s | 20.78 s / 87.51 s |
| Foreground priority, `f839643` | 3.28 s | 16.20 s / 54.08 s | 3.64 s | 17.41 s / 74.46 s |

Foreground priority used 13–15% less CPU and completed the bursts 9–16%
sooner than the previous build. Individual medians rose 11–13%. Each cell
was measured once. The controlled regression test establishes that blocked maintenance can
no longer own the request lane, while these product trials show the observed
throughput and latency tradeoff.

The [raw observations](../research/performance-evidence/indexed-observations)
preserve the failure, all warm pairs, memory snapshots, and executable and
oracle hashes. To reproduce, use the pilot benchmark with `--contexts 1`,
`--contexts 5`, or `--contexts 10`, and `--scenarios saved mixed-editor --repeats
1 --rounds 4 --extended --arms indexed-mcp`. Use the harness from `fcaf55f`
for all five binaries in this comparison. The scoped and foreground-priority
variants each ran at ten contexts. Generate the plot from the repository root
with Matplotlib installed.

```sh
raw=research/performance-evidence/indexed-observations
python3 scripts/compare_indexed_observations.py \
  --variant 'Original verification' "$raw"/observation-before-*.json \
  --variant 'Shared external checks' "$raw"/observation-batched-*.json \
  --variant 'Single content check' "$raw"/observation-one-scan.json \
  --variant 'Scoped Git routing' "$raw"/observation-scoped-git-10.json \
  --variant 'Foreground priority' "$raw"/observation-prioritized-10.json \
  --summary indexed-observations-summary.json \
  --figure docs/scale-figures/indexed-mcp-shared-checks.svg
```

## Multiple indexed agents in one worktree

An indexed semantic request takes the context lane to capture its generation
and client. Its lookup and content checks release the lane while retaining the
original global admission slot and deadline. Concurrent callers can share a
checkout scan that starts after every participant registered. Any arrival
during a scan waits for the next observation. A result can be delivered only
while the recorded generation, sequence, and freshness still agree. When
another caller publishes a newer generation, an old pure read can retry once.
Retirement cancels and joins indexed readers and their checkout observation.

A controlled test pauses a reader, writes a file, and lets a second reader
publish and verify the successor before the first reader resumes. Both readers
must return the new content from the same generation. A separate test holds a
canceled reader to check that retirement remains charged until it returns.

Use the pilot benchmark with `--arms indexed-mcp --contexts 1
--clients-per-worktree 5 --scenarios saved --repeats 1 --rounds 4 --extended`
to exercise shared checkout access. The harness verifies five distinct MCP
clients on one context, validates each answer against the same native oracle,
and includes all client launchers in process-tree memory sampling.

| Five clients on one worktree | Serialized reads, `f839643` | Shared observations, `e8f5edb` |
| --- | ---: | ---: |
| Median definition/reference pair | 9.82 s | 3.35 s |
| 95th percentile of 20 pairs | 9.92 s | 4.04 s |
| Elapsed time for all 20 pairs | 39.39 s | 14.76 s |
| CPU time for the burst | 41.77 s | 24.88 s |
| Steady product PSS | 364.92 MiB | 364.43 MiB |

![Latency, burst duration and CPU time with five clients sharing one worktree](scale-figures/indexed-mcp-five-clients.svg)

Both builds completed one Linux amd64 trial. Each trial had five independent
MCP launchers, one indexed context, and four pairs per client. The 20 pairs
are observations within one concurrent burst. Baseline ran first. The
[raw observations](../research/performance-evidence/indexed-observations)
record the exact workload and build identities. Generate the figure with
`compare_indexed_observations.py` using `observation-five-clients-baseline.json`
and `observation-five-clients-concurrent.json` as separate variants.

## Bound Go build facts

An explicit indexed single-module binding can retain validated resolution
evidence for a direct Go 1.26 or 1.27 SDK built with trimpath and cgo disabled.
The resolver checks the same physical checkout and exclusion boundaries,
registry configuration, Go executable and `go.env` bytes, `go.mod` bytes,
and automatic vendor selection before reusing the bound build facts. Cases
outside that scope use complete Go resolution. The tests exercise changing
bytes without changing size or mtime, a removed SDK tool directory, changes
to vendor selection, and a newly nested registered checkout.

Six alternating blocks on macOS arm64 with Go 1.27.4 measured eight
revalidations per sample. Both paths verified worktree membership and checked
the Go executable digest. The experiment used a single-module Git fixture and
measured the binding check independently of a semantic query.

| Binding check | Median and observed range | Go subprocesses per check |
| --- | ---: | ---: |
| Full resolution | 73.0 ms (70.1–79.1) | 3 |
| Retained evidence | 49.7 ms (49.1–56.7) | 0 |

The [raw samples](../research/performance-evidence/indexed-mcp-bound-resolution.json)
include the measured source revision. Run `go test ./internal/workspace
-run '^$' -bench '^BenchmarkRevalidateIndexedResolution$' -benchtime=8x`
with a qualifying SDK.

The process-tree A/B used five MCP clients on one worktree and the same workload
as the concurrency comparison. Both builds completed 20 verified warm pairs.
The retained variant ran first. The full-resolution and retained variants
measured median pair latency of 3.33 and 3.28 s, total warm elapsed time of
14.70 and 13.49 s, and warm CPU of 24.60 and 23.27 s. Steady PSS was 361 and
367 MiB. These two trials show a much smaller change than the resolver-only
benchmark. The [raw observations](../research/performance-evidence/indexed-observations)
are named `observation-sdk-fresh.json` and `observation-sdk-retained.json`.

## Package reuse after declaration edits

Package artifact keys use the selected modules and replacements, Go language
version, target and tags, source and resource bytes, and dependency keys.
The builder still verifies `go.mod` and `go.sum` against the input observation.
A declaration edit that keeps the selected graph equivalent can reuse verified
package artifacts. The broker still requires a new binding when the declaration
revision changes.

Regression tests cover comment edits, changes to an unused checksum entry,
rejection of declaration bytes that differ from the observation, a changed
dependency language version, and different definition positions after a
replacement. The MCP integration test also reconnects the edited worktree and
verifies that the neighboring worktree continues to answer against its own
sources in the same shared index epoch.

An indexed attach replacing a binding in the same profile can hold the prior
package facts across retirement, even when the prior binding was the only
resident context. The predecessor's routes and generation still retire. The
new build must prove the complete package keys before reusing those facts.
The handoff holds immutable package maps for the duration of the replacement
and uses a separate capacity equal to the initialization limit. If that
capacity is full, the ordinary reopen path proceeds. A native MCP test
performs four declaration replacements and checks that only the first
binding type-checks, while the superseded bindings reject tool requests and
the last retirement releases the shard.

During indexed startup and same-session reconciliation, the builder can form
package keys from SHA-256 digests in the checkout and external inventories.
It reads declaration bytes as before. Cache misses also read and verify the
Go source before analysis. Package inputs still count against the same byte
budget. Both publication paths still require complete checkout and external
validation. The startup regression changes a file after the first inventory
while preserving its size and modification time. The manager retires that
attempt and delivers a binding built from the new inventory.

Six alternating blocks used an isolated macOS arm64 fixture with 160 Go
packages and Go 1.27.4. Each sample covered eight reconciliations with a new
`go.mod` annotation. The timer covers package discovery, verification,
analysis, and publication after the driver records the edited inputs.

| Package key | Median reconciliation (range) | Parses per edit | Type checks per edit |
| --- | ---: | ---: | ---: |
| With declaration bytes, `2982d5d` | 134.6 ms (132.1–137.9) | 160 | 160 |
| With selected inputs, `b1167e4` | 69.1 ms (66.2–74.3) | 0 | 0 |

![Reconciliation time and type checks after adding a Go module annotation](scale-figures/indexed-mcp-module-reconciliation.svg)

The standalone benchmark retains a predecessor generation during each
reconciliation. In the MCP reconnect path, the observed reuse has a resident
sibling worktree.

Run `go test ./internal/semanticindex -run '^$' -bench
'^BenchmarkReconcileModuleAnnotation$' -benchtime=8x`. Use the same
`declarations_test.go` from `b1167e4` in the baseline checkout. The
[raw samples](../research/performance-evidence/indexed-mcp-module-reconciliation.json)
identify both revisions. Rebuild the figure with
`python3 scripts/plot_module_reconciliation.py <samples.json> <figure.svg>`.

The same candidate engines also replayed the comment edit in the frozen
2,045-package graph on Linux amd64. Each replay first changes source and
positions, then adds a `go.mod` annotation to the live survivor. A fresh
control and an independently launched gopls verify the final saved-file
answers. Both builds matched the same normalized oracle digests in both
blocks. The order was original, candidate, candidate, original.

| Package key | Edit-to-publication observations | Median | Package hits | Parses | Type checks |
| --- | ---: | ---: | ---: | ---: | ---: |
| With declaration bytes, `2982d5d` | 13.11, 13.06 s | 13.09 s | 0 | 9,222 | 2,044 |
| With selected inputs, `b1167e4` | 1.26, 1.19 s | 1.22 s | 2,045 | 0 | 0 |

![Measured publication time and analysis work for the Go module annotation replay](scale-figures/indexed-mcp-module-replay.svg)

The annotation stage was about 10.7 times faster in these two paired blocks.
This measures the index publication after an edit with its previous generation
retained. The [raw replays](../research/performance-evidence/indexed-declaration-replays)
include the full churn and fresh-control stages, both exact binary identities,
and the oracle digests. Build `./research/shared-index` from each measured
revision. Use `scripts/shared_index_retention.py` from `b1167e4` for both
builds, with the [frozen fixture and pinned tools](shared-index-experiment.md#reproduce-the-experiment)
and `--repetitions 1` per run. Reduce and plot the timed stage with Matplotlib
installed.

```sh
raw=research/performance-evidence/indexed-declaration-replays
python3 scripts/reduce_module_reconciliation.py \
  --before "$raw"/declaration-before-1.json "$raw"/declaration-before-2.json \
  --after "$raw"/declaration-after-1.json "$raw"/declaration-after-2.json \
  --summary declaration-replay-summary.json
python3 scripts/plot_module_reconciliation.py declaration-replay-summary.json \
  docs/scale-figures/indexed-mcp-module-replay.svg
```

### Reconnecting the last indexed context

Two paired Linux amd64 blocks used one checkout of the frozen 2,045-package
fixture. The harness added a comment to `go.mod` in an owned clone and
opened a new connection while the old client was still connected. For the
independent control, the new connection started its own gopls process. Each
cell measured from the completed write to the first verified definition and
reference pair. The native control and both indexed builds matched the same
answer digest in all six observations. The indexed harness required a new
context ID and recorded whether it kept the underlying index epoch.

| Mode | Median to verified answer (range) | Reconnect CPU (median) | Peak product PSS (range) | Same index epoch |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 1.80 s (1.77–1.83) | 6.56 s | 3,178–3,404 MiB | — |
| Indexed MCP, `ffe85d1` | 19.71 s (19.69–19.74) | 26.79 s | 862–885 MiB | 0/2 |
| Indexed MCP, `4a911b7` | 7.41 s (7.36–7.46) | 9.66 s | 823–843 MiB | 2/2 |

![Time to the verified answer and CPU for reconnects after a Go module comment edit](scale-figures/indexed-mcp-module-reconnect.svg)

Keeping the predecessor's artifacts cut median reconnect latency by 62%
and CPU by 64%. The indexed reconnect still took about 4.1 times as long as
the independent control in this scenario. Peak PSS covers the entire trial,
including the interval with both client processes present. All observations
completed without a failed attempt or an OOM kill.

Build `ffe85d1` and `4a911b7` separately. Use `scripts/scale_indexed_mcp.py`
from `4a911b7` for both, with `--contexts 1 --scenarios saved --rounds 2
--extended --reconnect-module`. Use `--arms indexed-mcp --repeats 1` for each
indexed cell and `--arms independent-gopls --repeats 2` for the native control.
Run before, after, independent, after, before. To rebuild the chart, supply
each `module-reconnect-*.json` [raw file](../research/performance-evidence/indexed-observations)
as one variant to `compare_indexed_observations.py`.

### Reusing the input digests during indexing

The same reconnect protocol compared the last-context handoff build with the
build that derives file keys from inventory digests. Two trials per mode ran
on Linux amd64 in the same before, after, independent, after, before order.
All six trials returned the oracle's answer and completed without a failed
attempt or OOM kill. Both indexed builds preserved the index epoch in both
blocks.

| Mode | Save to verified answer (median and range) | Reconnect CPU (median) | Initial connection (range) | Peak PSS (range) |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 1.75 s (1.75–1.76) | 6.45 s | 5.35–5.35 s | 3,214–3,369 MiB |
| Indexed, read and hash sources again, `4a911b7` | 7.43 s (7.42–7.44) | 9.70 s | 21.29–21.77 s | 823–833 MiB |
| Indexed, inventory digests, `30ed0aa` | 6.98 s (6.98–6.99) | 9.16 s | 21.76–21.79 s | 834–951 MiB |

![Reconnect and initial connection measurements for the inventory digest comparison](scale-figures/indexed-mcp-inventory-key-reconnect.svg)

The digest reuse saved about 0.44 s in both blocks, or 6.0% of the prior
reconnect latency. In this workload the indexed reconnect still took four
times as long as the independent control. The initial connection includes a
cold index build and the first verified answer pair. Its ranges overlap, and
peak PSS varied by 117 MiB between the two candidate trials.

Use the same reconnect commands and harness revision as above with `4a911b7`
and `30ed0aa`. Rebuild the chart with `compare_indexed_observations.py` using
each `inventory-digest-reconnect-*.json`
[raw file](../research/performance-evidence/indexed-observations) as a variant.

One separately instrumented run on `30ed0aa` recorded 6.92 s from save to the
first verified pair. The attach span lasted 3.85 s. The remaining client
initialization interval and both query spans are shown separately.

| Phase | Wall time in the trace |
| --- | ---: |
| Attach and workspace readiness | 3.85 s |
| Within attach, two `go list` calls | 1.85 s |
| Within attach, external inventory and readiness verification | 1.26 s |
| Within attach, checkout inventories before and after indexing | 598 ms |
| Within attach, package keys and analysis | 35 ms |
| Attach completion to first tool call | 1.82 s |
| Both verified tool calls | 1.24 s |

![Separate attach, initialization interval, and overlapping verification spans](scale-figures/indexed-mcp-reconnect-trace.svg)

The package phase reused all 2,045 artifacts and read 138,489 bytes. Each
tool call spent about 0.60 s verifying external inputs while its checkout
verification ran concurrently. The interval between attach and the first
tool call includes the independent MCP initialization handler, whose indexed
instructions are static. That handler previously refreshed and verified the
workspace despite returning capability text. The indexed handler now uses
the published binding for its instructions. The first semantic request still
verifies checkout and external content. A regression changes a same-size file
before `initialize`, then checks that the first tool request obtains the
updated semantic result.

To reproduce the trace, apply the `internal/perftrace/trace.go` path from the
[request trace patch](../research/goplsd-patches/request-trace.patch) and the
[reconnect trace patch](../research/goplsd-patches/indexed-reconnect-trace.patch)
to a scratch copy of `30ed0aa`. Build with `go build -trimpath -buildvcs=false
./cmd/goplsd`. Run the reconnect command above with `--arms indexed-mcp
--repeats 1 --trace-log "$trace"`. The
[recorded spans](../research/performance-evidence/indexed-reconnect-spans.tsv)
contain only normalized intervals and counts from the second attach through
the first definition/reference pair. Render them with `python3
scripts/plot_indexed_reconnect_trace.py <spans.tsv> <figure.svg>`. The
instrumented trial is separate from the latency A/B.

### Avoiding workspace scans during the indexed handshake

Two paired Linux amd64 blocks compared clean builds before and after the
indexed initialization change. The fresh independent gopls control ran twice between
the blocks. All six trials matched the independent oracle. Each indexed run
preserved the index epoch across the `go.mod` comment edit.

| Mode | Save to verified answer (median and range) | Reconnect CPU (median) | Initial connection and verified pair (median) | Steady PSS (median) |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 1.82 s (1.79–1.84) | 6.57 s | 5.15 s | 3,029 MiB |
| Indexed, workspace scans during initialize, `30ed0aa` | 7.06 s (7.02–7.10) | 9.22 s | 21.86 s | 351 MiB |
| Indexed, published capabilities, `18984ee` | 5.17 s (5.14–5.21) | 7.24 s | 19.88 s | 352 MiB |

![Reconnect, CPU, and first connection after reducing indexed handshake work](scale-figures/indexed-mcp-published-initialize.svg)

Removing redundant validation from `initialize` lowered the indexed
reconnect median by 27% and CPU by 21%. The `initialize` request, including
attach, fell from 5.79 to 3.91 s. Steady product PSS stayed near 351 MiB in
both indexed modes. The independent process still delivered its first pair
2.8 times faster after the edit.

Use the same reconnect harness and run order with `30ed0aa` and `18984ee`.
Pass each `initialize-published-reconnect-*.json`
[raw file](../research/performance-evidence/indexed-observations) as a
variant to `compare_indexed_observations.py` to render the chart.

### Confirming retained Go metadata

The index can confirm a replacement for the same checkout with one `go list`
when three things match the prior build. These are the full ordered Go
metadata, the current content revision of the pinned external scope, and
the checksum of the observed checkout. The checkout checksum normalizes
standalone ASCII comments and blank lines at the end of the root `go.mod`.
The actual declaration and source bytes still participate in the normal input
validation and package keys. The builder keeps the second Go command when
any of the evidence changes. Readiness still verifies the current checkout
and external scope before allowing a semantic response.

The regression covers reopening the last checkout after a comment edit,
editing an external dependency with the same size and mtime, editing only
the body of a checkout file, and adding a new Go file. It checks the number
of Go commands and verifies the resulting index and external witness.

Two paired Linux amd64 blocks measured the metadata check after appending a
comment to `go.mod`. The independent gopls control ran twice between the
blocks. All six trials returned the same oracle answer. The indexed builds
retained their index epochs across the edit.

| Mode | Save to verified answer (median and range) | Reconnect CPU (median) | Initial connection and verified pair (median) | Steady PSS (median) |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 1.96 s (1.79–2.13) | 6.82 s | 5.25 s | 3,077 MiB |
| Indexed, two Go commands, `18984ee` | 5.16 s (5.16–5.17) | 7.27 s | 19.75 s | 354 MiB |
| Indexed, verified metadata match, `4163b52` | 4.21 s (4.19–4.22) | 5.68 s | 20.05 s | 353 MiB |

![Reconnect performance after confirming retained Go metadata](scale-figures/indexed-mcp-metadata-proof.svg)

The indexed median fell by 19% and reconnect CPU fell by 22%. The indexed
reconnect still took 2.1 times as long as the independent control. The cold
connection has no matching previous graph and ran both Go commands. Its
median rose by 0.30 s in these trials.

Reproduce with the same harness and sequence as the handshake comparison,
using `18984ee` and `4163b52`. Supply each `metadata-proof-reconnect-*.json`
[raw file](../research/performance-evidence/indexed-observations) as a variant
to `compare_indexed_observations.py`.

An ordinary function-body edit exercised the fallback in one additional
trial per mode. The time to a verified pair was 5.39 s on `18984ee`,
5.40 s on `4163b52`, and 67 ms on independent gopls. Both indexed trials
preserved the epoch. All three trials matched the same post-save answer.
Reproduce these cells with `--save-body` in place of `--reconnect-module` and
one trial per mode. The `metadata-proof-body-*.json`
[raw files](../research/performance-evidence/indexed-observations) record the
timings and digest.

### External input coverage

A separate instrumented run on `4163b52` confirmed two Go commands on cold
attach and one on reconnect. Its cold external inventory hashed 255,494,379
bytes in 14,886 regular files. The classification uses the actual Go metadata
and keeps all files under an external package with an embed pattern together.

| External file group | Files | Bytes | Share of bytes |
| --- | ---: | ---: | ---: |
| Selected files and module declarations | 6,800 | 95,449,017 | 37.36% |
| Other files under an embedded package | 696 | 6,349,746 | 2.49% |
| Unselected `_test.go` files outside those scopes | 3,969 | 44,575,786 | 17.45% |
| Other Go files outside those scopes | 2,068 | 99,355,463 | 38.89% |
| Other non-Go files outside those scopes | 1,353 | 9,764,367 | 3.82% |

The last three groups account for 60% of the bytes. Scope reductions need
separate verification of effects on package loading, including changes to
build constraints, test package declarations, and non-Go inputs selected
after a filesystem change.

A two-module fixture tested the same selected `go list` fields against an
external local replacement. With Go 1.26.11 and 1.27.4 targeting Linux amd64,
changing a test body or its imports left those fields unchanged. An unrelated
test package name and malformed test imports both failed loading. Editing the
body of a build-excluded file left metadata unchanged, while enabling the file
by changing its build constraint changed the selected graph. These cases
identify which parts of such files a narrower check must still observe.
Run `python3 scripts/probe_go_metadata_coverage.py --go <sdk>/bin/go` with
each compiler to reproduce. [Probe results](../research/performance-evidence/indexed-go-metadata-probe.json)

Apply the tracer source from the [request trace patch](../research/goplsd-patches/request-trace.patch)
and the [coverage patch](../research/goplsd-patches/indexed-external-coverage.patch)
to `4163b52`. Build with `go build -trimpath -buildvcs=false ./cmd/goplsd` and
run the reconnect command with `--arms indexed-mcp --repeats 1 --trace-log
"$trace"`. The `metadata.jobs` events record the number of commands and
matches. The `external.coverage.*` events record file and byte totals.
[Aggregate diagnostic evidence](../research/performance-evidence/indexed-external-coverage.json)

### Checking only the Go header where it determines selection

With a verified direct Go 1.26.11 or 1.27.4 SDK, indexed verification can hash
only the package and import header of a Go file that the loader left outside
the selected inputs of every package. It establishes a boundary by parsing
the header and seeing the first declaration and its following delimiter.
Warm observations compare the same prefix. The next discovery calculates a
new boundary when the file set or prefix changes. Full hashes still cover
selected inputs, embed scopes, symlinks, and headers whose boundary or imports
require more evidence. The byte budget still counts complete file sizes.

The engine regression checks a changed test body, a changed test package,
and a build constraint that activates a file while preserving size and
mtime. The MCP fixture verifies that an unchanged semantic answer survives a
test-body edit and that changed selected dependency bytes still force a new
generation. These are Linux target fixtures. Other Go SDKs keep the full
hash policy.

An additional MCP regression changes the tag of a file in an extracted Go
module while preserving size and mtime. This brings a second declaration
into the package. Before the fix, the toolchain's cached module metadata
omitted the newly selected file and the MCP query succeeded. Indexed builds
bound to disk observations now set `goindex=0` for package discovery, so Go
reads the current selection and the index refuses the invalid package. The
test also restores the file and verifies recovery to the previous answer.

Two paired Linux amd64 blocks isolated the header proof with the original Go
metadata loader. Each trial measured six warm definition/reference pairs
and one function-body save. Two independent gopls trials used the same input
and ran between the blocks. All trials matched the appropriate oracle, and
both indexed builds retained their epoch after the save.

| Mode | Warm pair (median by block) | Warm burst CPU by block | Save to verified answer by block |
| --- | ---: | ---: | ---: |
| Independent gopls | 47.6, 45.4 ms | 0.47, 0.44 s | 66.1, 64.7 ms |
| Full hashes, `7b069c2` | 1.257, 1.263 s | 11.69, 11.79 s | 5.34, 5.37 s |
| Header proof, `e5f2a9b` | 1.145, 1.149 s | 11.09, 10.92 s | 5.03, 5.08 s |

![Warm queries, save response, and warm CPU after projecting Go headers](scale-figures/indexed-mcp-go-header-proof.svg)

The initial external inventory hashed 142,428,167 of 255,494,379 bytes in
the candidate, a 44% reduction. The median warm pair fell about 9% in both
blocks and time to the first verified answer after a function-body edit fell
5–6%. The independent gopls warm pair remained about 25 times faster.

Use `scripts/scale_indexed_mcp.py` from `e5f2a9b`, with the accompanying
`scale_shared_index.py`, and the same sequence as the reconnect comparison.
Set `--contexts 1 --scenarios saved --rounds 6 --extended --save-body`. The
`go-header-verify-*.json` [raw files](../research/performance-evidence/indexed-observations)
include all verified pairs and the candidate's actual hash counters. Rebuild
the chart with `compare_indexed_observations.py`.

The final build `cd33e72` also bypasses the Go toolchain's module index for
observed inputs. Two later trials used the identical harness and fixture.
The pooled median warm pair was **1.137 s**, the median to the verified
post-save pair was **5.144 s**, and median burst CPU was **10.92 s**. Median
steady PSS was **354 MiB** versus **2,929 MiB** in the independent control.
The median initial connection and checked pair took **18.81 s**. It took
19.74 s across the two earlier header-proof trials. The final build hashed
the same 142,428,167 bytes and retained the epoch in both saves. The two
later trials show the combined behavior under this workload.

![Current indexed build and independent gopls on the warm and save workload](scale-figures/indexed-mcp-go-header-current.svg)

The two sequential trials are in `go-header-verify-fresh-loader.json`.
Run `cd33e72` with `--repeats 2` and otherwise identical arguments. The chart
uses that file, both full-hash trials, and the independent control.

### Pinned directory path resolution

Every observation verifies that each bound logical root still resolves to its
original physical directory, before reading and again before publishing. For
an already physical path, the kernel can reject symlinks in every component
and open the directory in one operation. The returned descriptor supplies the
device and inode. The scanner also verifies the separate retained descriptor
used for traversal. Aliases and unavailable kernel operations use ordinary
path resolution and identity checks. The regression replaces a parent directory
with a symlink to its new location, preserving the leaf inode, and confirms
that the scanner rejects it. [Linux `openat2`](https://man7.org/linux/man-pages/man2/openat2.2.html)
and [macOS XNU `O_NOFOLLOW_ANY`](https://github.com/apple-oss-distributions/xnu/blob/xnu-8019.41.5/bsd/vfs/vfs_vnops.c)
provide the path resolution primitives.

On a synthetic fixture of 512 shallow package directories with one file each,
median time per scan fell from 58.00 to 35.21 ms on Linux amd64 and from 63.87
to 42.84 ms on macOS arm64. Median allocations fell from 59,451 to 22,073 per
scan on Linux and from 81,972 to 24,115 on macOS. Each result uses two blocks
of 12 scans per implementation, ordered portable, kernel, kernel, portable.
Go 1.27.4 compiled both variants. The portable variant uses `scan.go` from
`cd33e72` in a Go build overlay. Run `go test ./internal/watch -run '^$'
-bench '^BenchmarkScanManyShallowRoots$' -benchtime=12x` for one block.
[Synthetic scan samples](../research/performance-evidence/indexed-direct-root-scans.json)

Two paired Linux amd64 product trials per build used the same worktrees,
Go 1.27.4, qualified gopls binary, and frozen save oracle. The saved-only body
trial had one active worktree and six warm definition/reference pairs per
trial. The order was portable, kernel, two independent gopls trials, kernel,
portable. Every answer matched its oracle, there were zero failures or OOM
kills, and both indexed builds retained their epoch after each save.

| Mode | Warm pair by block | Warm burst CPU by block | Save to verified answer by block | Steady tree PSS by block | Peak tree PSS by block |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 52.9 ms pooled | 0.51 s pooled | 69.4 ms pooled | 2,950 MiB pooled | 2,950 MiB pooled |
| Portable, `cd33e72` | 1.148, 1.142 s | 11.03, 10.96 s | 5.162, 5.106 s | 350, 357 MiB | 810, 857 MiB |
| Kernel, `8394c56` | 1.056, 1.043 s | 10.53, 10.33 s | 4.831, 4.824 s | 359, 360 MiB | 925, 868 MiB |

![Warm MCP pairs, post-save answers, and CPU time with native root verification](scale-figures/indexed-mcp-direct-root.svg)

Warm pairs were 8–9% faster and the first correct pair after a save was 6%
faster. Kernel verification removed repeated userspace path walking, while
the scanner still hashes files and checks the complete scope. The direct
path retains the prior memory advantage over separate processes, with higher
sampled peak PSS than the portable checks in both blocks. The small sample
does not establish the source of the peak increase. The remaining latency gap
is about 20 times for a warm pair and 70 times after a save. macOS evidence
covers the synthetic scan and native MCP/editor regressions. Windows uses the
portable path, and the watch test binary cross-compiled for Windows amd64.

Run the same `--contexts 1 --scenarios saved --rounds 6 --extended --save-body`
sequence with the matching harness from the Go header trials. The
`direct-root-*.json` [product samples](../research/performance-evidence/indexed-observations)
preserve timings, process-tree measurements, and answer verification.
Render the figure with `compare_indexed_observations.py`.

### Reusing Go metadata after a body edit

The isolated prototype retains a compressed Go package graph and bounded
loader-header proofs alongside package artifacts. It tries the retained graph
after a save when the previous checkout inventory matches the published
generation. Paths and file modes must still match, and every changed file must
be a selected, regular Go file whose loader header is byte-identical. The
prototype verifies the whole changed file before analysis, observes the
previous external scope, and validates the successor before publication.
The positive MCP fixture moves a definition by editing an earlier function
body. The new location matches, with zero additional metadata commands.
Changing an import in the same fixture causes two metadata commands to run.

Two paired Linux amd64 trials used one active checkout, one MCP client, six
warm definition/reference pairs, and the frozen body edit. Both builds used
Go 1.27.4 and the same qualified gopls binary. The sequence was current
discovery, prototype, two independent gopls trials, prototype, current
discovery. All six trials matched the body-edit oracle. There were zero failed
queries, failed attempts, or OOM kills in this timing series.

| Mode | Warm pair by block | Save to verified answer by block | Metadata commands during the save | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 49.3 ms pooled | 68.7 ms pooled | — | 2,615 MiB pooled |
| Current discovery, `e89b92e` | 1.044, 1.040 s | 4.891, 4.891 s | 2, 2 | 361, 354 MiB |
| Experimental reuse, `db55914` | 1.042, 1.049 s | 2.934, 2.913 s | 0, 0 | 359, 360 MiB |

![Warm MCP pairs, post-save answers, and CPU time in the Go graph reuse experiment](scale-figures/indexed-mcp-retained-metadata.svg)

The prototype cut post-save latency by 40% in this workload. Warm latency
stayed near 1.04 seconds. Status recorded one graph reuse and a 256 KiB
retained graph buffer per trial. It took 42 times as long to return the first
correct pair after a save as the independent gopls control. The
`retained-metadata-*.json` [raw samples](../research/performance-evidence/indexed-observations)
include the service counters and all answer digests.

The production path still runs metadata discovery after a save. The baseline
inventory covered the package selected by Go and missed some directories where
Go looked for a competing provider. Go considers all build-list modules whose
paths are prefixes of the package path. For this check, a Go source file can
make a directory a provider even when build constraints exclude it later.
[Go module resolution reference](https://go.dev/ref/mod#resolve-pkg-mod)

The offline correctness fixture imports a package from a parent module. A
nested module with the same import-path prefix is already installed but has no
package at that path. Adding a Go file there leaves the original package and
both module declarations unchanged. The independent `go list` command reports
`ambiguous import` with `goindex=0`.

| Change before the next indexed query | Baseline `e89b92e` | Research `db55914` |
| --- | --- | --- |
| Add competing package, checkout unchanged | Accepted the stale result | Accepted the stale result |
| Add competing package and save a body edit | Rejected the ambiguous graph | Accepted the stale result |

The second row rules out promoting the prototype. The first row identifies a
freshness gap in the baseline warm path. A reusable graph needs a complete
record of relevant dependency resolution inputs, including absence of
competing package directories and source files, selected module versions and
replacements, module declarations, and SDK inputs. Observe those facts before
publishing metadata and when checking each response. If their authority is
unknown or changes, use fresh Go discovery or return an explicit freshness
failure. Verify the recovery with creation and removal of alternate packages,
including an existing empty directory and module graph changes.

The SDK has an internal filesystem trace. With `goindex=0,gofsystrace=1`,
Go 1.26.11 and 1.27.4 recorded an `IsGoDir` operation for the missing
competing directory in the fixture. The trace records operations and paths.
It does not attest to the outcome of each operation or complete module-cache
coverage. [Go filesystem tracer](https://go.dev/src/cmd/go/internal/fsys/fsys.go)

On the frozen large checkout, the Linux probe emitted 78,471 events across
all operations. Its package metadata matched the uninstrumented command
byte for byte. The trace showed 1,022 distinct `IsGoDir` paths inside the
module cache. Of those, 77 were outside the selected package graph, and all 77
were still absent after the run. This is a bounded set of additional candidate
directories for that checkout. The full trace was 7.1 MB and was discarded
after reducing it to counts. [Path-free trace evidence](../research/performance-evidence/indexed-go-import-trace.json)

Run `python3 scripts/probe_go_import_trace.py --go "$go" --prepared
"$fixture" --worktree "$worktree"` on the same prepared fixture to reproduce
the count. Keep this instrumented run separate from product timings.

Use `e89b92e` in two isolated checkouts. Apply the [fixture-only patch](../research/goplsd-patches/indexed-alternate-module-fixture.patch)
for the baseline or the [prototype patch](../research/goplsd-patches/indexed-retained-metadata.patch)
for the experiment. Run `go test ./internal/service -run
'^TestIndexedMCPRejectsNewAlternateModulePackage$' -count=1 -v`. The test
asserts correct behavior, so the stale-result cases fail at the MCP error
assertion. Run `TestIndexedMCPBodyMetadataReuse` on the prototype for the
positive body-save and changed-import cases. Fixture dependencies come from
local test proxies.

For the timed comparison, use `scale_indexed_mcp.py` from the prototype with
`scale_shared_index.py` from the same tree and
`--contexts 1 --scenarios saved --rounds 6 --extended --save-body`. Capture
the independent arm with the same SDK, qualified backend, and oracle. The
prototype harness records `status.index` before and after the save outside
the measured interval. Render the chart with `compare_indexed_observations.py`.

### Observing competing module providers

The indexed runtime now derives candidate package directories from the
selected import paths, the main module's verified `go.sum`, and its `replace`
directives. Offline read-only module resolution requires a full recorded
module checksum to fetch a downloadable provider. The planner considers
distinct module prefixes, encodes cache paths using Go's module escaping,
and retains possible versions from the observed checksums. A local
replacement also contributes intervening `go.mod` paths because those can
hide a directory from Go's package lookup. This may check historical versions
outside the current build list. [Go package and module resolution](https://go.dev/ref/mod#resolve-pkg-mod)

The scanner observes source-file presence through pinned directory handles.
Absent and empty directories mean no provider. A non-directory Go source
entry can establish a provider even with an inactive build tag. The scanner
records this fact in the existing external revision and reads no source bytes
from candidate directories. A changed revision triggers normal Go discovery.
The retained graph prototype still requires a complete proof of metadata
resolution before it can skip any Go commands.

The MCP regression covers a newly created directory, an existing empty
directory, an edit concurrent with a body save, and a versioned replacement.
For each case, the direct `go list` oracle reports ambiguity, the indexed
query refuses the result, and removing the competing source restores the
original answer. The fixture runs under Go 1.26.11 and Go 1.27.4. A separate
watch test verifies that a directory named `.go` has no effect and edits to
an existing provider's bytes do not change the presence record.

Two paired Linux amd64 blocks on one worktree compared `e89b92e` with
`b55f721` using the same qualified Go 1.27.4 SDK, backend, and answer oracle.
The sequence was prior, provider checks, two independent gopls trials,
provider checks, prior. Every trial matched the oracle with no failed
queries, failed saves, or OOM kills. Both indexed builds retained their epoch
after the save. The candidate reported 108 directory probes per snapshot in
both trials. The earlier trace observed 77 missing candidate paths for the
same workload. The checksum-based plan also includes historical versions
whose presence could be relevant to a later load.

| Mode | Warm pair by block | Warm burst CPU by block | Save to verified answer by block | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 47.0 ms pooled | 0.47 s pooled | 67.1 ms pooled | 2,801 MiB pooled |
| Prior indexed, `e89b92e` | 1.043, 1.051 s | 10.28, 10.47 s | 4.859, 4.862 s | 354, 359 MiB |
| Provider checks, `b55f721` | 1.045, 1.039 s | 10.48, 10.23 s | 4.847, 4.875 s | 361, 353 MiB |

![Warm MCP pairs, post-save answers, and CPU time with competing provider checks](scale-figures/indexed-mcp-alternate-modules.svg)

The timings stayed in the same range in these two blocks. The measurements
do not establish a throughput or memory improvement from this correctness
check. Steady PSS in the new build was about eight times lower than in
independent gopls, while a warm pair and a post-save answer remained about
22 and 72 times slower, respectively.

One follow-up cohort ran five distinct worktrees and five simultaneous
clients, with five warm pairs per client. The order was prior, independent,
provider checks. All 25 answers per arm matched the oracle. There were no
failed operations or OOM kills. Tree PSS includes the launchers and other
descendants. Each cell is one burst.

| Mode | Median warm pair and range | Warm burst CPU | Steady tree PSS | Peak tree PSS | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 64.1 ms (57.0–87.6 ms) | 2.41 s | 11,959 MiB | 11,959 MiB | 10 |
| Prior indexed, `e89b92e` | 2.047 s (1.574–2.080 s) | 27.87 s | 381 MiB | 841 MiB | 6 |
| Provider checks, `b55f721` | 2.063 s (1.581–2.087 s) | 28.07 s | 391 MiB | 825 MiB | 6 |

The service counted 540 candidate paths across the five snapshots. The
indexed build used 30.6 times less steady tree PSS than separate processes
and took 32.2 times as long for the median warm pair. The single burst shows
the tradeoff at this cohort size. Additional repetitions would be needed to
attribute the small before/after differences to the new probes.

The final implementation checks cancellation between directory pages and
stops reading when it finds a provider. One same-fixture Linux run of
`0a31e31` retained 108 probes, matched the save oracle, and preserved the
index epoch. It measured 1.038 s per warm pair, 4.850 s to the verified
post-save answer, 10.41 s of warm CPU, 359 MiB steady tree PSS, and 906 MiB
peak. This was a single follow-up run.

Use `scale_indexed_mcp.py` from `b55f721` with `--contexts 1 --scenarios
saved --rounds 6 --extended --save-body`. For the five-worktree cohort, use
`--contexts 5 --scenarios saved --rounds 5 --extended`, with one repetition
per arm. The `alternate-module-*.json`
[raw runs](../research/performance-evidence/indexed-observations) retain
query timings, corroborating service counters, and process-tree samples.
Render the chart with `compare_indexed_observations.py`.

### Verifying downloaded module cache state

An extracted module directory is not sufficient evidence that the Go loader
will accept the module. Go also rejects an extraction with its `.partial`
marker present, a missing `.ziphash`, or a `.ziphash` whose checksum disagrees
with the extracted content. The package source can remain byte-for-byte
unchanged in all three cases.

An isolated offline fixture removed the cached archive after a successful
load, then introduced each state change independently. Direct `go list`
rejected all three cases under Go 1.26.11 and Go 1.27.4. The prior indexed MCP
path accepted its published answer in every case. The production regression
now requires the indexed request to reject each state, then verifies recovery
after restoring the marker or checksum. It also retains the existing
alternate-provider and same-size dependency-content checks.

The external input scope now observes the extraction marker and checksum for
each selected downloaded module and for every downloadable competing provider
already derived from the verified module declarations. Module paths and
versions use Go's own escaping rules. Missing files remain part of the pinned
scope, so their later creation changes the external revision. An unknown or
changed state fails closed before an indexed answer is delivered.

Two alternating Linux amd64 blocks compared the preceding build with the
module-state checks on one active worktree. Each block issued eight verified
definition/reference pairs followed by a body save. Two independent `gopls`
trials used the same source, Go SDK, backend, and oracle. Every recorded warm
and post-save answer matched the oracle, every indexed save preserved the
index epoch, and no trial failed or exhausted memory.

| Mode | Warm pair by block | Save to verified answer by block | Warm CPU by block | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: |
| Preceding indexed, `8ef85cd` | 421.5, 422.1 ms | 1.862, 1.851 s | 5.76, 5.64 s | 348.6, 349.9 MiB |
| Module-state checks, `daf79fd` | 430.7, 419.5 ms | 1.866, 1.863 s | 5.66, 5.65 s | 353.0, 348.4 MiB |
| Independent `gopls` | 47.0 ms pooled | 69.2 ms pooled | 0.62 s pooled | 3,036 MiB pooled |

![Warm requests, post-save answers, and CPU with module cache state checks](scale-figures/indexed-module-cache-state.svg)

The indexed before/after ranges overlap. Across the two blocks, the median of
block medians changed by +0.8% for warm pairs, +0.5% for save-to-answer, -0.8%
for CPU, and +0.4% for steady PSS. This experiment establishes the new
correctness boundary without a measurable performance cost. It also preserves
the remaining problem: the indexed path was about 9 times slower for a warm
pair and 27 times slower after a save, while using about 8.7 times less steady
memory than separate `gopls` processes.

Reproduce each indexed block with `--contexts 1 --scenarios saved --rounds 8
--repeats 1 --extended --save-body`. Run the builds in before, after, after,
before order and place the two independent trials between the paired blocks.
The [raw runs](../research/performance-evidence/indexed-observations) and
[comparison](../research/performance-evidence/indexed-module-cache-state.json)
record executable hashes, exact ranges, process-tree samples, and the frozen
input identities.

### Consolidating scanned file metadata checks

An inventory now compares the opened descriptor with the scanner's initial
`Lstat` before reading any bytes. One final `Lstat`, while the descriptor
remains open, verifies pathname identity, regular-file type, size, mode, and
mtime. This reduces five explicit metadata observations to three per observed
regular file. The final check applies to complete hashes and projected Go
headers. A same-stat atomic replacement or a size change during a prefix read
rejects the observation. Ordinary non-inventory safe reads retain their
pre-read pathname checks. [Go file identity](https://pkg.go.dev/os#SameFile)
and [Go root-relative operations](https://pkg.go.dev/os#Root).

On macOS arm64, four alternating blocks of 16 scans yielded 10.07 → 9.55 ms
and approximately 13,505 → 11,456 allocations per scan on the 512-file
fixture. The 512-shallow-root fixture measured 38.06 → 37.58 ms. Run
`go test ./internal/watch -run '^$' -bench '^BenchmarkScanMany(SmallFiles|ShallowRoots)$'
-benchtime=16x`. For the prior variant, overlay `internal/safefs/read.go` and
`internal/watch/scan.go` from `19d532f`. [Raw scan data](../research/performance-evidence/indexed-file-fence-scans.json)

The paired Linux amd64 product comparison used one active worktree and six
warm pairs followed by one body save per trial. It ran prior, consolidated,
two independent gopls controls, consolidated, prior. All six trials returned
the expected answer digests with no failed attempts or OOM kills. Indexed
saves retained their epoch. Both builds used the same SDK, backend, fixture,
and oracle.

| Mode | Warm pair by block | Warm burst CPU by block | Save to correct pair by block | Save cycle CPU by block |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 48.8 ms pooled | 0.475 s pooled | 72.1 ms pooled | 0.60 s pooled |
| Prior, `0a31e31` | 1.043, 1.035 s | 10.46, 10.28 s | 4.859, 4.869 s | 9.56, 9.52 s |
| Consolidated, `63d22d4` | 0.908, 0.917 s | 8.93, 9.31 s | 4.528, 4.530 s | 9.13, 9.10 s |

![Warm MCP pairs, post-save answers, and CPU time after consolidating file checks](scale-figures/indexed-mcp-file-fence.svg)

Warm pairs fell 11–13% and warm burst CPU fell 9–15%. Save latency fell 7%.
Steady tree PSS ranged from 354 to 355 MiB in the revised build, 357 to 360
MiB in the preceding build, and had a pooled median of 2,965 MiB for the
independent controls. Use the same saved-file workload with the harness
from `63d22d4`. Its save CPU window starts before the fixture edit and ends
at the first correct pair. [Raw product samples](../research/performance-evidence/indexed-observations)
are named `scan-leaf-*.json`.

### Overlapping independent checks after a save

Reconciliation on a qualified profile can observe the previous pinned
external scope while Go loads the package graph. The build consumes that
early observation only if the whole graph, alternate-provider scope, and
prior external revision all match. On a mismatch, reconciliation discards
the early work and observes the new scope. It still runs the required Go
confirmation before analysis. After analysis, the final checkout and
external observations run concurrently. Both must complete successfully
before the successor becomes visible.

The deterministic tests make each checkout check wait for the external
check to start. They cover a successful publication gate, an external
revision mismatch, and cancellation of an external observer after a
checkout failure. Native MCP regressions cover dependency topology changes
and recovery, and the live editor test checks overlay isolation.

Two paired Linux amd64 blocks repeated the single-worktree body save with the
scanner change present in both builds. The order was sequential, overlapping,
two fresh independent gopls controls, overlapping, sequential. All checked
answers matched the oracle, both indexed builds retained the epoch, and
there were no failed attempts or OOM kills.

| Mode | Warm pair by block | Save to correct pair by block | Save cycle CPU by block | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 52.3 ms pooled | 75.8 ms pooled | 0.595 s pooled | 2,905 MiB pooled |
| Sequential, `63d22d4` | 0.908, 0.913 s | 4.478, 4.478 s | 9.00, 9.02 s | 358, 359 MiB |
| Overlapping, `441f322` | 0.907, 0.907 s | 3.790, 3.773 s | 9.04, 9.01 s | 358, 353 MiB |

![Warm MCP pairs, post-save answers, and CPU time after overlapping save checks](scale-figures/indexed-mcp-overlapping-save.svg)

Overlapping reduced elapsed save latency by 15–16%, with about 9 CPU
seconds per save in both builds. These trials isolate scheduling savings.
The final indexed build took about 50 times as long after a save as the
independent control. The `save-fences-*.json`
[raw product samples](../research/performance-evidence/indexed-observations)
retain the measurements and exact binary identities. Reuse the same harness
and sequence as for the scanned-file comparison and build `441f322` for the
overlapping variant.

One final Linux trial per arm ran five simultaneously active worktrees and
five clients with `--contexts 5 --scenarios saved --rounds 5 --extended`.
Each arm returned all 25 correct pairs without failures or OOM kills. The
indexed arm used `441f322` and the control started five independent gopls
processes. Steady PSS includes every descendant, including launchers.

| Mode | Median warm pair and range | Full warm burst | Warm burst CPU | Steady tree PSS | Peak tree PSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 61.8 ms (54.2–90.8 ms) | 0.346 s | 2.37 s | 11,934 MiB | 11,934 MiB |
| Current indexed build | 1.804 s (1.383–1.828 s) | 9.014 s | 24.64 s | 383 MiB | 846 MiB |

The indexed arm used 31 times less steady tree PSS and took 29 times as
long per pair in this cohort. The result represents one burst per mode.
See `save-fences-five-*.json` in the raw runs linked above.

### Reusing the successor checks for the replayed query

Previously, the query that rebuilt its snapshot opened a new indexed client
after publication, looked up the answer again, and ran another checkout and
external verification. The broker now runs the replay against the analyzed
candidate before either final check starts. It releases the result after both
input checks pass and the broker confirms the generation, session, result
size, and delivery pin. A query that uses a successor published by a different
request still runs its own verification after lookup.

The index regression performs a second write after the private lookup while
preserving the file's size and modification time. That write rejects the
candidate, and the old generation remains owned. Reversing the order so that
the final checks run before the lookup makes the same regression fail at the
publication assertion. Native MCP worktree and external dependency tests
exercise the request path. The native editor test compares definition and
reference locations and covers overlay isolation.

Two paired Linux amd64 blocks used one active worktree and one client. Each
trial ran six warm definition/reference pairs and one function-body save. The
order was prior, private replay, two independent gopls trials, private replay,
prior. All six post-save answers matched the oracle. There were zero failed
attempts and OOM kills, and the four indexed trials retained their epoch.
Each arm had two steady product processes, including its launcher. The
12-CPU, 44-GiB cgroup used the same Go 1.27.4 executable, backend, and offline
fixture caches in all trials. The gopls disk cache began empty per trial.
The OS file cache was uncontrolled.

| Mode | Warm pair by block | Save to correct pair by block | Save cycle CPU by block | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 47.7 ms pooled | 73.4 ms pooled (68.9–78.0 ms) | 0.60, 0.62 s | 2,952, 3,087 MiB |
| Prior replay, `441f322` | 0.906, 0.913 s | 3.839, 3.835 s | 9.11, 9.14 s | 353, 361 MiB |
| Private replay, `8824b9a` | 0.914, 0.920 s | 3.349, 3.432 s | 8.36, 8.43 s | 358, 361 MiB |

![Warm MCP pairs, post-save answers, and warm CPU with private replay](scale-figures/indexed-mcp-replay.svg)

The triggering request reached a correct answer 10–13% sooner. Its save
cycle used about 8% less CPU. Routine warm requests still verified both
input scopes after each lookup. On this workload, the candidate took
about 19 times as long for a warm pair and 46 times as long after a save
as independent gopls. The candidate used about one-eighth of the steady
process-tree PSS.

Reproduce with the [indexed benchmark commands](development.md#implemented-scope)
and `--contexts 1 --scenarios saved --rounds 6 --extended --save-body`. Build
`441f322` and `8824b9a` separately. For the two native control trials, use
`--arms independent-gopls --repeats 2`. Use one repetition for each indexed
block. The five `replay-fence-*.json`
[raw runs](../research/performance-evidence/indexed-observations) contain the
samples and exact binary identities. Give each file its own variant when
rendering the chart with `compare_indexed_observations.py`.

### Directory enumeration without duplicate metadata reads

A separate Linux amd64 instrumentation run of `36d2ce8` verified 24 warm
definition/reference pairs on one active worktree. The measurement uses
only scan spans contained in the warm burst. It excluded one no-content
observation from the checkout distribution.

| Input scope | Full scans | Median and range per scan | Bytes hashed per scan | Inventory entries per scan |
| --- | ---: | ---: | ---: | ---: |
| Checkout | 48 | 272.0 ms (265.2–282.2) | 72,572,151 | 10,611 |
| External | 48 | 440.1 ms (430.9–455.0) | 142,428,167 | 14,910 |

In the whole-process CPU profile, including startup, these two scanner
subtrees accounted for 43.20 of 62.60 sampled CPU seconds. Within them,
Linux syscalls took 29.25 sampled seconds and hardware SHA-256 took 5.22.
The directory listing's own `os.(*File).lstatat` accounted for 5.53 CPU
seconds across both subtrees. Go's Unix `ReadDir` loads metadata eagerly
for a file opened through `os.Root`. The scanner was discarding that
metadata and calling `Lstat` again. [Go directory entry construction](https://go.dev/src/os/file_unix.go#L469)

The scanner now uses `Readdirnames` on the same anchored handle and checks
each selected name once before opening it. The opened descriptor still has
to match that observation. All selected bytes, or the existing qualified
Go header prefix, still contribute to the proof. The final pathname and
metadata checks and the root incarnation checks still run. An observed
candidate that disappears before its metadata check can fail closed. Shallow
roots still skip direct subdirectories, hidden names, and underscore names.
Tests cover same-size, same-mtime content changes, rooted symlink traversal,
and divergent worktrees with an unsaved native editor overlay.

The same separate profile on `7004c05` recorded 48 full scans per scope
again, with identical entry and hashed-byte counts. The checkout median
fell to 243.6 ms (238.4–257.5), and the external median fell to 401.3 ms
(396.4–422.6). The directory listing's `os.(*File).lstatat` received no
CPU samples in either scanner subtree. The scanner's own descriptor-relative
metadata checks still ran.

To reproduce the separate profile, apply the `cmd/goplsd/main.go` and
`internal/perftrace/trace.go` paths from the
[request trace patch](../research/goplsd-patches/request-trace.patch) and
the [scan profile patch](../research/goplsd-patches/indexed-warm-scan-profile.patch)
to scratch copies of `36d2ce8` and `7004c05`. Build with
`go build -trimpath -buildvcs=false ./cmd/goplsd`. Run the harness with
`--arms indexed-mcp --contexts 1 --scenarios saved --rounds 24 --repeats 1
--extended --trace-log "$trace" --profiles "$profiles"`. Restrict trace
spans to the harness's warm interval and use `go tool pprof -top -cum
-tagfocus=scan=checkout` and `-tagfocus=scan=external` on the CPU profile.
The [normalized scan spans and profile samples](../research/performance-evidence/indexed-warm-scan-profile.json)
contain timings and byte counts without checkout paths.

Two paired Linux amd64 blocks ran one active worktree, one client, six warm
definition/reference pairs, and one body save per trial. The order was prior,
names first, two independent gopls trials, names first, prior. Each of the
six trials matched the independent oracle and completed without failed
operations or OOM kills. Every indexed save retained its epoch.

| Mode | Warm pair by block | Warm burst CPU by block | Save to correct pair by block | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 46.8 ms pooled | 0.455 s pooled | 73.4 ms pooled | 2,992 MiB pooled |
| Prior scanner, `8824b9a` | 0.920, 0.914 s | 9.22, 8.98 s | 3.344, 3.431 s | 358, 358 MiB |
| Names first, `7004c05` | 0.835, 0.840 s | 8.23, 8.22 s | 3.269, 3.252 s | 347, 361 MiB |

![Warm MCP pairs, post-save answers, and CPU time by scanner revision](scale-figures/indexed-mcp-directory-names.svg)

Warm latency fell 8–9%, and warm CPU fell 8–11%. The revised build took
about 18 times as long for a warm pair and 44 times as long after a save
as the independent control. On macOS arm64, three 24-scan blocks per build
reduced median allocations on the 512-file fixture from 11,456 to 9,920
per scan. Median scan time fell from 11.52 to 10.39 ms on that fixture.
The 512-shallow-root fixture fell from 42.47 to 41.06 ms, with overlapping
ranges. [Raw macOS samples](../research/performance-evidence/indexed-directory-names-microbench.json)

The five-worktree check ran one simultaneous five-client burst per mode.
Each client made five warm pairs in its own worktree. The order was prior,
independent gopls, names first. All 25 pairs per mode matched the oracle.
There were no failed operations or OOM kills. No save ran in this cohort.

| Mode | Median warm pair and range | Warm burst wall | Warm burst CPU | Steady tree PSS | Peak tree PSS | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 65.8 ms (57.3–109.0) | 0.386 s | 3.49 s | 11,508 MiB | 11,912 MiB | 10 |
| Prior scanner, `8824b9a` | 1.791 s (1.384–1.822) | 8.982 s | 24.57 s | 396 MiB | 898 MiB | 6 |
| Names first, `7004c05` | 1.646 s (1.267–1.675) | 8.288 s | 22.51 s | 390 MiB | 947 MiB | 6 |

In this cohort the updated build used about one-thirtieth of the steady
tree PSS of independent gopls, while the median pair took 25 times as long.
Relative to the prior scanner, median latency and warm CPU both fell about
8%. Peak PSS rose by 49 MiB across the two indexed cells. The single burst
per mode cannot establish a peak memory effect.

Use the [indexed benchmark commands](development.md#implemented-scope) with
`--contexts 1 --scenarios saved --rounds 6 --extended --save-body` to reproduce
the paired Linux trials. Use `--repeats 2 --arms independent-gopls` for the
independent arm. Use one repetition for each indexed block. Build
`8824b9a` and `7004c05` separately. The five `directory-names-*.json`
single-worktree [raw runs](../research/performance-evidence/indexed-observations)
can each be passed as a variant to `compare_indexed_observations.py` for the
chart. For the five-worktree cohort, use `--contexts 5 --scenarios saved
--rounds 5 --extended --repeats 1` and select one arm per run. Its raw files
use the `directory-names-five-*.json` prefix. For macOS, run `go test
./internal/watch -run '^$'
-bench '^BenchmarkScanMany(SmallFiles|ShallowRoots)$' -benchtime=24x`. The
prior variant can use a Go overlay for `internal/watch/scan.go` and
`internal/watch/path.go` from `36d2ce8`.

## Batch queries and published snapshots

The one-worktree profile above measured 401 ms per external observation and
244 ms per checkout observation after directory enumeration was optimized.
The broker can overlap those scopes for one call. Separate definition and
reference calls still pay for two observation windows. The batch tool runs
all of its lookups against one generation before checking both input scopes.
If a save requires reconciliation, the broker reruns the full batch against
the successor before the final checks. A malformed, unsupported, oversized,
or invalidated batch returns an error without partial locations.

### One verification for a batch

Both indexed modes used the exact `aa62fc4` Linux amd64 broker. The native
controls used the same qualified gopls and Go 1.27.4 SDK. In two single-worktree
blocks, every client made eight warm definition/reference pairs and queried one
saved body edit. At five worktrees, five agents each made five warm pairs
concurrently. Each five-worktree mode ran one burst. All measured answers
matched the native oracle and there were zero failures or OOM kills. Indexed
saves retained the epoch.

| Worktrees | Mode | Median warm pair and range | Warm burst CPU | Steady tree PSS |
| ---: | --- | ---: | ---: | ---: |
| 1 | Independent gopls | 47.3 ms (44.0–64.0) | 0.64 s | 2,794 MiB |
| 1 | Two indexed calls | 842.6 ms (825.5–946.8) | 11.25 s | 356 MiB |
| 1 | One indexed batch | 420.4 ms (412.7–430.9) | 5.63 s | 351 MiB |
| 5 | Independent gopls | 62.5 ms (57.2–73.7) | 2.43 s | 11,667 MiB |
| 5 | Retained shared gopls | 123.2 ms (56.9–172.5) | 5.55 s | 7,542 MiB |
| 5 | Two indexed calls | 1,633.0 ms (1,251.0–1,653.0) | 22.23 s | 384 MiB |
| 5 | One indexed batch | 815.8 ms (445.5–850.5) | 11.13 s | 385 MiB |

![Steady PSS, warm query latency, and warm burst CPU for two requests and one batch](scale-figures/indexed-mcp-batch.svg)

One batch halved warm elapsed time and CPU in these workloads. After the body
save, the median to the verified pair fell from 3.264 to 2.842 s and median
save CPU fell from 8.13 to 7.43 s. Independent gopls took 64.4 ms and 0.55 CPU s
for that save. One indexed batch still took thirteen times as long as separate
gopls at five active worktrees.

Use the [indexed benchmark commands](development.md#implemented-scope) with the
`aa62fc4` harness and binary. Run `--contexts 1 --rounds 8 --repeats 2
--scenarios saved --extended --save-body --arms indexed-mcp indexed-batch
independent-gopls` for the single-worktree comparison. For five worktrees, use
`--contexts 5 --rounds 5 --repeats 1 --scenarios saved --extended --arms
indexed-mcp independent-gopls indexed-batch shared-gopls`. The
`indexed-batch-one.json` and `indexed-batch-five.json`
[raw runs](../research/performance-evidence/indexed-observations) contain counts,
answers, and process-tree samples. Render either file with
`scale_indexed_report.py` or combine the two summaries with its `plot` function
for the chart above.

### Reads of an explicitly published version

The verified result carries a token for the published snapshot. A batch
that supplies this token asks for the exact immutable version. It checks the
registration, indexed session, generation, limits, and transport delivery
pin. It uses the stored source positions and performs no checkout or
dependency inventory. An explicit-version answer reports `fresh: false`
because it makes no claim about later disk writes. If the version is
replaced or invalidated, the broker rejects the token. Tokens do not retain
generations.

The manager regression makes both input observations fail. A versioned read
and its delivery pin succeed without calling either observer. A latest-disk
read reports the injected failure, and the now-unavailable version is
rejected without another observation. The real MCP tests exercise rejection
of a sibling worktree token and the sequence from a verified result to a
write, a read of the old version, a verified successor, and refusal of the
old token. A native editor retains its separate unsaved view throughout.

Two paired Linux amd64 blocks on one worktree used the same `e307c4f`
binary for both indexed arms, with twelve warm pairs in each block. The
published-version arm acquired its token through the ordinary verified batch
as part of initial connection and first answer. The save trial discarded
that token before requesting a current answer. All six trials matched the
native oracle and there were no failed attempts or OOM kills. All four
indexed saves retained the epoch.

| Mode | Median warm pair and range | CPU for twelve warm pairs | Median connection and first verified pair | Median save to correct pair |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 47.24 ms (44.70–52.38) | 0.93 s | 5.25 s | 64.1 ms |
| Verified indexed batch | 421.25 ms (410.13–523.89) | 8.48 s | 17.13 s | 2.911 s |
| Published indexed snapshot | 0.621 ms (0.507–1.643) | 0.02 s | 17.02 s | 2.832 s |

The median versioned read was 76 times as fast as the native query pair.
The two modes establish different freshness facts. Token acquisition still
includes indexed attachment and an ordinary verified call. A subsequent
save still requires a verified successor and took about 44 times as long as
the native control. The warm snapshot CPU measurement is near the sampler's
resolution. One-worktree post-burst PSS was 365 and 921 MiB for the snapshot
arm, 354 and 364 MiB for the verified batch, and 2,970 and 2,981 MiB for
independent gopls. Sampling started after the warm burst, which finishes
in milliseconds for snapshots and leaves a different interval for startup
memory to settle.

The five-worktree cohort ran five clients at once with eight warm pairs
each. There was one burst per mode. All 40 pairs per mode matched the
verified oracle. There were zero failed operations or OOM kills.

| Mode | Median warm pair and range | Warm burst wall | Warm burst CPU | Steady tree PSS | Peak tree PSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 62.22 ms (56.98–69.33) | 0.519 s | 3.94 s | 11,637 MiB | 11,637 MiB |
| Retained shared gopls | 64.24 ms (58.76–74.92) | 0.535 s | 4.20 s | 6,937 MiB | 6,937 MiB |
| Verified indexed batch | 816.19 ms (447.22–852.57) | 6.563 s | 17.81 s | 390 MiB | 921 MiB |
| Published indexed snapshot | 0.735 ms (0.590–11.752) | 0.024 s | 0.03 s | 387 MiB | 984 MiB |

![Process-tree memory and warm query results by verification mode](scale-figures/indexed-mcp-published-snapshot.svg)

The published-snapshot median was 85 times as fast as independent gopls
and 87 times as fast as retained shared gopls. It used one-thirtieth of the
steady product PSS of independent gopls and one-eighteenth of retained
shared gopls. The one-burst result shows the tradeoff at this cohort size.
The verified latest-input batch still took 13 times as long as independent
gopls. Token reuse addresses repeated reads of one version. Reducing
verification work for new versions requires evidence that governs the
shared baseline and all intervening writes.

Reproduce with the `e307c4f` harness and binary using `--contexts 1
--scenarios saved --rounds 12 --repeats 2 --extended --save-body --arms
indexed-snapshot independent-gopls indexed-batch`. For five worktrees,
use `--contexts 5 --scenarios saved --rounds 8 --repeats 1 --extended
--arms indexed-batch indexed-snapshot independent-gopls shared-gopls`.
The `published-snapshot-one.json` and `published-snapshot-five.json`
[raw runs](../research/performance-evidence/indexed-observations) contain
the measurements. Use the same summary and figure functions as for the
batch comparison.

## Reusing the observations that detect a save

A latest-input query verifies checkout and external files after lookup.
An ordinary save can change the checkout while the external revision still
matches. The same request may now carry that immutable external inventory
into reconciliation. Its proof identifies the predecessor checkout,
generation, pinned witness, and revision. A matching fresh Go graph and
alternate-provider plan are required to consume it. The successor still
observes both scopes after the replayed lookup.

The engine regression changes dependency content with the same size and
mtime after candidate analysis. It rejects the candidate. After restoring
the dependency, it verifies one reuse on an ordinary source save. A proof
from the predecessor and a changed package graph both take the fallback.
Native IPC checks keep rejecting newly competing imports and preserve
the separate unsaved editor view.

### Isolating the external inventory reuse

Two paired Linux amd64 blocks compared `e307c4f` and `1dbdedd` with the same
qualified gopls, Go 1.27.4, frozen fixture, and independent oracle. Each
trial used one client, eight warm definition/reference pairs through the
batch API, and one body save. The order was prior, reuse, two independent
gopls trials, reuse, prior. All six trials matched the oracle with zero
failed operations or OOM kills. Every indexed save preserved its epoch.

| Mode | Warm pair by block | Save to correct pair by block | Save CPU by block | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 55.8 ms pooled | 71.7 ms pooled | 0.56 s pooled | 3,036 MiB pooled |
| Prior, `e307c4f` | 0.417, 0.422 s | 2.860, 2.922 s | 7.47, 7.55 s | 348, 348 MiB |
| Reused inventory, `1dbdedd` | 0.426, 0.424 s | 2.876, 2.866 s | 7.06, 7.01 s | 360, 355 MiB |

![Warm pairs, post-save answers, and warm CPU with external inventory reuse](scale-figures/indexed-mcp-reuse-input-scan.svg)

Each updated save recorded one reuse and used 0.41–0.54 fewer CPU seconds.
Elapsed save times overlapped. The excised scan had overlapped the first
Go loader call. Measured peak PSS was 940–970 MiB with reuse and 833–864 MiB
before it. Two runs per build give limited evidence about the peak.

The five-worktree control ran five simultaneous agents making five warm
pairs each and no saves. Each mode ran one burst. All 25 pairs matched
the oracle per mode. All trials completed without failures or OOM kills.

| Mode | Median warm pair and range | Warm burst CPU | Steady tree PSS | Peak tree PSS |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 62.4 ms (59.6–75.2) | 2.42 s | 11,886 MiB | 11,886 MiB |
| Prior, `e307c4f` | 0.820 s (0.442–0.843) | 11.20 s | 386 MiB | 909 MiB |
| Reused inventory, `1dbdedd` | 0.824 s (0.442–0.857) | 11.25 s | 386 MiB | 899 MiB |

Use the `1dbdedd` harness and the [indexed benchmark commands](development.md#implemented-scope)
with `--contexts 1 --scenarios saved --rounds 8 --extended --save-body`.
Select `--arms indexed-batch --repeats 1` for each indexed block and
`--arms independent-gopls --repeats 2` for the native control. For the
five-worktree cohort, use `--contexts 5 --rounds 5 --repeats 1 --extended`
and select one arm at a time. The `reused-inputs-*.json`
[raw runs](../research/performance-evidence/indexed-observations) can reproduce
the single-worktree chart with `compare_indexed_observations.py`.

### Confirming the graph with one Go load

With a qualified direct Go SDK, the input observations that rejected a
query precede the first metadata load of the successor. If that load confirms
the entire predecessor graph and alternate-provider scope, another Go process
would repeat it within the same input checks. The builder uses the completed
load, then observes both input scopes again after analysis and replay. If the
external witness cannot be reused, the graph changes, or the profile cannot
prove a direct SDK, the earlier confirmation rules apply. The regression
asserts one Go command for an ordinary body edit and two when the package
graph changes. Disabling final external verification makes the equal-stat
dependency substitution test fail because the candidate is then published.

Two more paired Linux amd64 blocks isolated the loader change. The workload,
qualified backend, Go executable, oracle, and arm order were the same as the
first comparison. Both indexed builds reused the earlier external inventory
once per save. All six trials matched the oracle with zero failed operations
or OOM kills, and the indexed saves preserved their epoch.

| Mode | Warm pair by block | Save to correct pair by block | Save CPU by block | Go metadata loads per save | Steady tree PSS by block |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 47.0 ms pooled | 66.5 ms pooled | 0.55 s pooled | — | 2,961 MiB pooled |
| Two Go loads, `1dbdedd` | 0.426, 0.429 s | 2.883, 2.821 s | 7.02, 6.98 s | 2, 2 | 363, 370 MiB |
| One Go load, `8ef85cd` | 0.426, 0.419 s | 1.855, 1.868 s | 4.19, 4.17 s | 1, 1 | 366, 361 MiB |

![Warm pairs, post-save answers, and warm CPU for one and two Go loads](scale-figures/indexed-mcp-single-go-load.svg)

One load reduced elapsed save latency by 34–36% and save-cycle CPU by 40%.
The candidate still took about 28 times as long as independent gopls to
return the first verified pair after a save. Warm latency was in the same
range across the two indexed builds. Reproduce with the `8ef85cd` harness
and the same saved-file arguments and arm order. The `confirmed-inputs-*.json`
[raw runs](../research/performance-evidence/indexed-observations) include the
post-save counter deltas, sampled separately from the measured interval.

A separate trace of `8ef85cd` measured one verified save. The full cycle took
1.861 s. Checkout and external observations ran concurrently in each of
the two windows.

| Stage | Elapsed |
| --- | ---: |
| Initial observations | 395 ms external, 245 ms checkout |
| The remaining Go metadata load | 970 ms |
| Package analysis and artifact reuse | 47 ms |
| Final observations | 403 ms external, 238 ms checkout |
| Full indexed call, excluding outer dispatch | 1,842 ms |

The remaining Go metadata call accounted for about 53% of the indexed call.
The two external observation windows accounted for about 43% combined.
Package analysis accounted for about 3%. A faster package checker alone
would have little effect on this measured save.

Reproduce the trace by applying the `cmd/goplsd/main.go` and
`internal/perftrace/trace.go` paths from the
[request trace patch](../research/goplsd-patches/request-trace.patch), the
[scan profile patch](../research/goplsd-patches/indexed-warm-scan-profile.patch),
and the [save-stage trace patch](../research/goplsd-patches/indexed-save-stage-trace.patch)
to a scratch copy of `8ef85cd`. Build with
`go build -trimpath -buildvcs=false ./cmd/goplsd`. Use the one-worktree
arguments with `--arms indexed-batch --repeats 1 --rounds 2 --trace-log "$trace"`.
The [normalized spans](../research/performance-evidence/indexed-save-stage-trace.json)
are relative to the start of the saved-file call and contain no source paths.

## Retaining the qualified package graph

The remaining loader call reconstructs package membership even when a save
changes only a selected Go function body. The indexed snapshot now retains a
bounded compressed form of the qualified package graph. A successor may decode
it only when the checkout inventory names the exact predecessor, all changes
are existing regular Go files selected by that graph, and each changed file's
package, import, and build-constraint prefix matches the analyzed predecessor.
The build profile, tags, external witness, module extraction state, alternate
providers, path aliases, and final checkout and external observations remain
part of the proof. A changed import or build constraint falls back to the Go
loader. The candidate lookup remains private until the final observations
succeed.

Two alternating Linux amd64 blocks compared `9c0f94b` and `b0c8455` with the
same clean qualified backend, Go 1.27.4, frozen fixture, oracle, cache state,
and eight warm definition/reference pairs. Two independent gopls processes
formed the native control. All six trials matched the oracle, preserved the
indexed epoch where applicable, and recorded no failed operation or OOM kill.

| Mode | Warm pair | Save to correct | Save CPU | Metadata loads/reuses per save | Steady tree PSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 47.3 ms pooled | 65.0 ms pooled | 0.55 s pooled | — | 2,939 MiB pooled |
| Loader, `9c0f94b` | 0.421, 0.426 s | 1.867, 1.893 s | 4.22, 4.27 s | 1 / 0 | 347, 354 MiB |
| Retained graph, `b0c8455` | 0.431, 0.427 s | 0.918, 0.906 s | 1.47, 1.45 s | 0 / 1 | 357, 375 MiB |

![Warm pairs, post-save answers, and warm CPU with retained package graphs](scale-figures/indexed-retained-graph.svg)

The retained graph reduced median save-to-correct latency from 1.880 to
0.912 seconds, or 51.5%, and median save-cycle CPU from 4.245 to 1.460
seconds, or 65.6%. Warm latency did not improve. The optimized save remained
about 14 times slower than independent gopls. Its retained graph occupied a
256 KiB buffer in this fixture. The two steady PSS observations were 4.4%
higher at their median; that difference is much larger than the retained
buffer, is based on only two samples per build, and is not attributed.

A second alternating cohort kept five worktrees active without edits so that
all five snapshots retained their graphs. Every arm completed 20 verified
pairs without failures or OOM kills.

| Five active worktrees | Warm pair | Warm burst CPU | Steady tree PSS | Retained graph buffers |
| --- | ---: | ---: | ---: | ---: |
| Loader, `9c0f94b` | 0.829, 0.826 s | 9.09, 9.00 s | 387.0, 387.9 MiB | 0 |
| Retained graph, `b0c8455` | 0.831, 0.826 s | 9.04, 9.04 s | 403.9, 402.9 MiB | 1.25 MiB |
| Five independent gopls | 64.0 ms | 1.99 s | 11,429 MiB | — |

![Resource comparison with five active retained package graphs](scale-figures/indexed-retained-graph-scale.svg)

The retained build used 15–17 MiB more steady PSS in these samples, while the
five graph buffers account for 1.25 MiB. This identifies a memory cost that is
not yet attributed to live graph bytes. The indexed service still used about
28 times less steady PSS than five independent gopls processes. Warm latency
and CPU remained effectively unchanged by retention and substantially above
the native control.

Reproduce the single-worktree comparison with the `b0c8455` harness and the
same `--contexts 1 --scenarios saved --rounds 8 --extended --save-body`
arguments. Run the indexed arms in prior, retained, retained, prior order and
the independent arm for two repeats. The `retained-graph-*.json`
[raw runs](../research/performance-evidence/indexed-observations) include the
clean executable identities, exact counters, answer hashes, and process-tree
samples. Pass the five variants to `compare_indexed_observations.py` to rebuild
the chart. The `retained-graph-scale-*.json` files and
`indexed-retained-graph-scale.json` summary reproduce the five-worktree cohort.
The comparison helper accepts a separately recorded independent-gopls arm for
ordinary, save, and role-attribution workloads.

The measured remainder agrees with the earlier stage trace: after removing
metadata discovery, full checkout and external input observations dominate the
save path. Reducing that cost without weakening equal-stat mutation detection
requires a separately qualified observation contract; filesystem notification
support alone is not such a proof.

## Speculating after a verified local edit

The request normally starts checkout and external observations together. When
the checkout observation proves a local edit first, waiting for the unfinished
external observation delays a result that cannot use the predecessor anyway.
The manager can now cancel only that request's participation and invoke an
explicit speculative reconciliation authority. The candidate uses the retained
qualified graph and predecessor external fingerprints privately. A fresh full
external observation and checkout validation still run after analysis and
before publication. Ordinary reconciliation cannot opt into this authority.

The regressions distinguish a canceled observation from a completed negative
observation, verify that an unchanged request still waits for both scopes, and
reject a simultaneous local body edit plus an equal-stat incompatible
dependency edit. Failed candidates do not increment the published speculative
reuse counter. External fingerprints are retained only with a successfully
retained graph and are shared by equivalent witnesses.

Two alternating Linux amd64 blocks compared retained-graph revision `b0c8455`
with speculative revision `3c12182`. The backend, Go 1.27.4 SDK, fixture,
oracle, caches, and eight warm pairs were fixed. Two independent gopls trials
formed the native control. Every operation matched the oracle, every indexed
save preserved its epoch, and there were no failed operations or OOM kills.

| Mode | Warm pair | Save to correct | Save CPU | Metadata loads/reuses/speculative reuses | Steady tree PSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 46.6 ms pooled | 71.8 ms pooled | 0.59 s pooled | — | 3,004 MiB pooled |
| Retained graph, `b0c8455` | 0.428, 0.423 s | 0.914, 0.917 s | 1.44, 1.50 s | 0 / 1 / 0 | 353, 372 MiB |
| Speculative, `3c12182` | 0.452, 0.426 s | 0.742, 0.744 s | 1.28, 1.28 s | 0 / 1 / 1 | 370, 367 MiB |

![Warm pairs, post-save answers, and warm CPU with speculative local reconciliation](scale-figures/indexed-speculative-local-reconcile.svg)

Median save-to-correct latency fell from 0.915 to 0.743 seconds, or 18.8%,
and median save-cycle CPU fell from 1.470 to 1.280 seconds, or 12.9%.
Warm latency did not improve; one speculative block included a 533 ms warm
pair. The optimized save remained about 10 times slower than independent
gopls. The two-build median steady PSS increased 1.6%, within the wider
between-block variation. The fixture retained one shared external inventory
with 15,072 fingerprints and one 256 KiB graph buffer.

The matching five-worktree ABBA series did not edit files, so it isolates the
cost of carrying the retained external inventory while serving 20 warm pairs.

| Five active worktrees, median of two blocks | Retained graph | Speculative inventory | Independent gopls |
| --- | ---: | ---: | ---: |
| Warm definition/reference pair | 0.834 s | 0.831 s | 0.061 s |
| CPU for 20 warm pairs | 9.09 s | 9.08 s | 1.92 s |
| Steady process-tree PSS | 399.3 MiB | 410.5 MiB | 11,306.1 MiB |

![Five-worktree cost of retaining the speculative inventory](scale-figures/indexed-speculative-local-reconcile-scale.svg)

Warm time and CPU were unchanged. The resident fingerprint map added 11.2 MiB,
or 2.8%, to median steady PSS. The independent processes again used far more
memory but answered the same pairs about 13.6 times faster. This overhead
motivated the compact representation measured below.

Reproduce with the `3c12182` harness using `--contexts 1 --scenarios saved
--rounds 8 --extended --save-body`. Run retained, speculative, two independent
gopls trials, speculative, and retained. The `speculative-*.json`
[raw runs](../research/performance-evidence/indexed-observations) preserve
answer hashes, exact reuse counters, executable identities, CPU, and PSS. Pass
the five variants to `compare_indexed_observations.py` to rebuild the chart.
Use `--contexts 5 --rounds 4 --extended` for the retained-inventory cohort;
`indexed-speculative-local-reconcile-scale.json` records its reduced rows.

### Compressing the retained external inventory

The first speculative implementation retained a Go map containing every
external package-key fingerprint. That made the fast path possible but kept
path strings and map buckets resident even though they are read only while
building a private successor. Revision `010dd90` replaces the map with a
sorted gzip stream containing only path, digest, size, mode, and selected
header length. The stream is independently capped at 4 MiB and decoded into a
transient map only on the speculative path. A corrupt or oversized stream
fails closed to ordinary discovery. Final external and checkout observations
remain unchanged.

Two exact-head ABBA series compared resident-map revision `3c12182` and compact
revision `010dd90` on the same frozen fixture, backend, Go 1.27.4 SDK, caches,
and oracle. Both builds were clean. A fresh independent-gopls trial used the
same harness. Every semantic answer matched the oracle; there were no failed
attempts or OOM kills. The compact build retained 15,072 fingerprints in
704,512 bytes, or 688 KiB, shared across five equivalent contexts.

| One active worktree, median of two blocks | Resident map | Compact | Independent gopls |
| --- | ---: | ---: | ---: |
| Warm definition/reference pair | 0.429 s | 0.427 s | 0.048 s |
| Save to first correct answer | 0.749 s | 0.750 s | 0.106 s |
| Save-cycle CPU | 1.280 s | 1.285 s | 0.730 s |
| Steady process-tree PSS | 372.3 MiB | 365.0 MiB | 2,666.1 MiB |

![Warm requests and a saved edit with compact external fingerprints](scale-figures/indexed-compact-external-inventory.svg)

The 7.3 MiB median PSS reduction is 2.0%. Median save latency changed by
+1.2 ms, or +0.16%, and save CPU by +0.005 seconds. Those latency differences
are below run-to-run variation, so the result supports no material critical-path
regression rather than a speed improvement. The optimized save is still 7.1
times slower than the fresh independent-gopls control.

| Five active worktrees, median of two blocks | Resident map | Compact | Independent gopls |
| --- | ---: | ---: | ---: |
| Warm definition/reference pair | 0.841 s | 0.825 s | 0.064 s |
| CPU for 20 warm pairs | 9.13 s | 9.01 s | 2.03 s |
| Steady process-tree PSS | 405.4 MiB | 399.1 MiB | 12,154.0 MiB |

![Five-worktree resources with compact external fingerprints](scale-figures/indexed-compact-external-inventory-scale.svg)

Five-worktree median PSS fell 6.3 MiB, or 1.6%. Warm latency and CPU moved by
-1.9% and -1.4%, respectively, but this isolated representation change does
not explain those noisy improvements. The important result is removal of the
resident duplicate without a measured latency penalty. It is not the sought
fundamental win: the compact build still answers warm latest-input queries 12.9
times slower than independent gopls, while independent gopls consumes 30.5
times the steady PSS in this five-worktree trial.

Reproduce the saved-edit series with `--contexts 1 --scenarios saved --rounds
8 --extended --save-body`; use `--contexts 5 --rounds 4 --extended` for the
scale series. The `compact-clean-*.json`
[raw runs](../research/performance-evidence/indexed-observations) and
`indexed-compact-external-inventory*.json` summaries record executable
identities, answer hashes, counters, CPU, and PSS. The comparison script renders
the SVG charts with Matplotlib when available and a dependency-free SVG fallback
otherwise.

The remaining verified latest-input path still performs one complete external
and checkout observation after the private candidate. Explicit reads of an
immutable published snapshot avoid both observations and remain sub-millisecond
in the existing trials. Closing the latest-input gap further therefore requires
a trustworthy change journal or a managed base-plus-delta workspace authority,
not another semantic-cache lookup.

## Overlapping checkout and dependency checks

Immutable indexed queries can start the checkout and dependency observations
together under one request slot and deadline. Delivery requires both proofs
and the original generation and sequence. A failed check cancels the
request's participation in the other observation. A shared observation can
continue for its other callers.

A regression test holds the external check open while the checkout check
finishes. The query returns only after the external proof completes. A
second test verifies that external I/O failure cancels an unshared checkout
observation and prevents delivery.

One paired Linux amd64 run compared the scheduling change with five MCP
clients on one worktree. Each build completed 20 warm pairs verified against
the same oracle. The serial build ran first.

| Five clients on one worktree | Serial checks, `427de0d` | Parallel checks, `374995e` |
| --- | ---: | ---: |
| Median definition/reference pair | 3.25 s | 2.63 s |
| Elapsed time for all 20 pairs | 13.32 s | 10.57 s |
| CPU time for the burst | 22.88 s | 19.48 s |
| Steady product PSS | 361.0 MiB | 362.8 MiB |
| Peak product PSS | 809.5 MiB | 839.9 MiB |

![Latency, burst duration and CPU time with serial and parallel observations](scale-figures/indexed-mcp-parallel-proof.svg)

The median pair fell 19% and the burst finished 21% sooner in this run.
The [raw observations](../research/performance-evidence/indexed-observations)
are `observation-parallel-proof-serial-1-5.json` and
`observation-parallel-proof-parallel-1-5.json`. Use the same five-client
benchmark command above and pass those files as separate variants to
`compare_indexed_observations.py`.

The order was reversed in the ten-worktree runs. Each build completed one
trial per workload, with one client per worktree and 40 oracle-verified warm
pairs. The mixed workload added one native editor and verified four unsaved
overlay queries per build. There were no timeouts or OOM kills.

| Ten worktrees | Median warm pair | Warm burst elapsed | Warm CPU | Steady PSS | Peak PSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| Saved files, serial checks | 3.18 s | 15.86 s | 51.26 s | 436 MiB | 870 MiB |
| Saved files, parallel checks | 2.79 s | 15.14 s | 48.16 s | 430 MiB | 808 MiB |
| Editor and agents, serial checks | 3.60 s | 17.49 s | 74.29 s | 3,131 MiB | 6,931 MiB |
| Editor and agents, parallel checks | 3.32 s | 15.92 s | 66.16 s | 4,151 MiB | 5,938 MiB |

![Memory, pair latency, and CPU on ten active worktrees with and without a native editor](scale-figures/indexed-mcp-parallel-proof-10.svg)

Median latency fell 12% for saved files and 8% with an editor. With an
editor, the parallel build used 11% less warm CPU and had a 14% lower peak
PSS, while steady PSS increased by about 1,020 MiB. The five steady samples
within each trial agreed. Their process-tree totals leave the source of the
increase unresolved. A repeat with memory attributed to the broker, backend,
and launchers is needed to explain it. The `--pss-by-role` option records root
and descendant groups in each steady sample. The reducer rejects a breakdown
whose sum differs from the process-tree total.

The repeat used the same ten-worktree editor workload. Serial verification
ran first, followed by parallel verification and ten independent agent
backends plus the editor's backend. Each trial completed 40 verified warm
pairs and four editor overlay requests. The five PSS samples in each trial
are summarized below in MiB.

| Mode | Broker | Broker descendants | MCP and editor launchers | Independent gopls and descendants | Whole tree | Peak |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Serial verification | 405 | 4,867 | 39 | — | 5,311 | 6,669 |
| Parallel verification | 400 | 4,877 | 39 | — | 5,316 | 6,835 |
| Independent gopls | — | — | — | 26,283 | 26,283 | 26,288 |

![Steady process-tree PSS by role with ten worktrees and a native editor](scale-figures/indexed-mcp-memory-roles.svg)

The 1,020 MiB steady difference in the first pair was 4 MiB in this repeat.
Broker descendants, which include the native editor backend, contributed
about 92% of indexed product PSS. The broker itself stayed near 400 MiB in
both arms. Median MCP pair latency still fell from 3.37 to 3.09 s, while warm
CPU rose from 62.66 to 68.05 s. The independent control answered in 153 ms
and used 7.77 CPU seconds for its warm burst. These single trials show where
most of the mixed-workload memory resides and leave the source of the first
pair's difference unresolved.

Reproduce with the ten-worktree command below, selecting only
`--scenarios mixed-editor --pss-by-role`. Run the indexed and
`--arms independent-gopls` controls separately with the harness and sampler
from `df25a76`. Pass the three `memory-role-10-*.json`
[raw files](../research/performance-evidence/indexed-observations) as variants
to `compare_indexed_observations.py` to reproduce the stacked chart.

For context, the earlier [independent gopls control](indexed-mcp-pilot.md)
on the same frozen ten-worktree workloads recorded 94 ms for saved files and
197 ms with a native editor, with steady PSS of 23,778 and 25,837 MiB,
respectively. It used an earlier harness revision. The indexed service still
has a large warm latency gap in both workloads.

Use `--contexts 10 --clients-per-worktree 1 --scenarios saved mixed-editor`
with the same four rounds and extended limits to reproduce this comparison.
The two [raw files](../research/performance-evidence/indexed-observations)
end in `serial-10-1.json` and `parallel-10-1.json`. Pass each to
`compare_indexed_observations.py` as a separate variant to rebuild the figure.

## Reusing qualified content identities

The retained package graph removed repeated loader work after ordinary body
edits, but each request still read and hashed every external input before it
could trust that graph. This was the dominant remaining request-local cost in
the saved-file path. A previous digest cannot be reused from size and
modification time alone: an in-place write can preserve both values, and an
atomic replacement can give the pathname a different inode.

The scanner now retains a private 128-bit digest of a platform-qualified file
identity next to the complete SHA-256 content digest. A later scan may reuse
the content digest only when all of the following remain true:

- the current pathname, descriptor, size, mode, and modification time match;
- the platform identity matches the retained identity;
- a second pathname and identity fence still matches after the decision; and
- the reused size fits the same byte budget as a file that was read.

The identity is not a content checksum and is never accepted by itself. It
only proves that the kernel has not observed a write or replacement since the
previous complete read. The 128-bit value is a deliberately non-restorable
digest of platform metadata so the retained inventory does not expose device,
inode, generation, or timestamp values.

### Platform boundary

On macOS the identity binds device, inode, birth time, and the
`ATTR_CMN_GEN_COUNT` generation returned by `getattrlist(2)`. A missing or zero
generation disables reuse. A writable shared mapping test confirms that a
filesystem which does not advance the generation on mapped writes falls back
to full hashing.

On Linux the identity binds device, inode, and a multigrain change timestamp.
It is enabled only on Linux 6.13 or newer and only for ext4, XFS, Btrfs, and
tmpfs mounts. The scanner reads bounded `/proc/self/mountinfo` once per scan,
selects the longest matching mount point, and caches qualification by mount
ID. This matters because an overlay mount and a directly mounted filesystem
can report the same device number. Overlay, network, unknown, old-kernel, and
malformed-mountinfo cases fail closed to complete reads. The kernel
[multigrain timestamp documentation](https://docs.kernel.org/filesystems/multigrain-ts.html)
and [`proc_pid_mountinfo(5)`](https://man7.org/linux/man-pages/man5/proc_pid_mountinfo.5.html)
define the two Linux inputs.

Windows and other platforms always read and hash the file. A full scan also
does not resolve reuse domains, so cold paths do not pay for mount discovery.

The correctness suite covers equal-size/equal-mtime writes, atomic
replacement, the byte limit, macOS generation behavior and mapped writes,
Linux kernel-version parsing, mountinfo escaping and longest-prefix selection,
and malformed input. The full repository gate and race tests for `watch`,
`semanticindex`, and `manager` passed at `7230837`. An ext4 runtime stress test
completed 100 repetitions of both same-stat mutation and atomic replacement;
an overlay runtime test selected the full-hash path.

### Exact-head measurement

The product comparison used clean Linux amd64 builds at baseline `3c12182` and
candidate `7230837`, Go 1.27.4, 12 CPUs, a 44 GiB memory limit with swap
disabled, the same frozen corpus revision, qualified backend, manifest, and
answer oracle. Prepared module and build caches were reused; the gopls cache
was empty for every cell and the OS file cache was uncontrolled. Five
independent blocks per arm were interleaved AB/BA/AB/BA/AB. All 20 product
runs completed without failed attempts or OOM kills, and every result matched
the oracle.

The workload intentionally mixed qualified and fallback inputs: the owned
workspace, runtime, and module cache were on a qualified filesystem, while the
Go SDK was on an overlay mount. Per successful external observation, the
candidate reused 120,624,981 bytes and read and hashed 21,810,800 bytes, an
84.7% reuse ratio. The retained compressed external inventory was 901,120
bytes and was shared by equivalent contexts.

| One active context | Baseline | Content identity | Change |
| --- | ---: | ---: | ---: |
| Initial attach | 20.785 s | 19.367 s | -6.8% |
| Warm definition/reference pair, p50 | 487.7 ms | 304.6 ms | -37.5% |
| Warm definition/reference pair, p95 | 507.5 ms | 339.5 ms | -33.1% |
| Four-pair burst elapsed | 1.950 s | 1.198 s | -38.6% |
| Warm CPU | 3.18 s | 1.87 s | -41.2% |
| Save to first correct answer | 807.9 ms | 557.7 ms | -31.0% |
| Steady process-tree PSS | 384.4 MiB | 379.0 MiB | -1.4% |
| Peak process-tree PSS | 901.2 MiB | 904.6 MiB | +0.4% |

![One-context latency and CPU after qualified content reuse](scale-figures/indexed-content-identity-one.svg)

| Five active contexts | Baseline | Content identity | Change |
| --- | ---: | ---: | ---: |
| Initial attach per context | 5.298 s | 4.982 s | -6.0% |
| Warm definition/reference pair, p50 | 979.1 ms | 717.1 ms | -26.8% |
| Warm definition/reference pair, p95 | 1,093.0 ms | 803.5 ms | -26.5% |
| Two-pair burst elapsed | 1.914 s | 1.481 s | -22.7% |
| Warm CPU | 5.26 s | 3.62 s | -31.2% |
| Steady process-tree PSS | 406.0 MiB | 406.5 MiB | +0.1% |
| Peak process-tree PSS | 940.6 MiB | 879.3 MiB | -6.5% |

![Five-context latency, CPU, and memory after qualified content reuse](scale-figures/indexed-content-identity-five.svg)

The steady-memory result is neutral: this change removes repeated I/O and CPU,
not retained semantic state. The positive result is the 27--38% warm-latency
reduction, 31--41% warm-CPU reduction, and 31% faster verified answer after a
body save. Cold attach improves only 6--7%, so workspace discovery remains a
separate target.

The two machine-readable summaries are
[`indexed-content-identity-one.json`](../research/performance-evidence/indexed-content-identity-one.json)
and
[`indexed-content-identity-five.json`](../research/performance-evidence/indexed-content-identity-five.json).
Their `inputs` arrays bind every row to the SHA-256 of its raw file. The 20 raw
observations are the `content-id-final-*.json` files in
[`indexed-observations`](../research/performance-evidence/indexed-observations).
Rebuild either summary and chart by supplying the five files for each arm:

```sh
python3 scripts/compare_indexed_observations.py \
  --variant Baseline research/performance-evidence/indexed-observations/content-id-final-one-baseline-r{1,2,3,4,5}.json \
  --variant Content-identity research/performance-evidence/indexed-observations/content-id-final-one-candidate-r{1,2,3,4,5}.json \
  --summary research/performance-evidence/indexed-content-identity-one.json \
  --figure docs/scale-figures/indexed-content-identity-one.svg
```

The five-context report uses the same command with `one` replaced by `five`.

## Parallel validation of the retained inventory

The standalone
[interactive performance and optimization report](performance-optimization-map.html)
connects these measurements to the profiled hot path, rejected experiments,
base-plus-delta architecture, and the next platform-specific opportunities.

Qualified content identities removed most repeated file reads, but they did
not remove the serial walk over the retained external inventory. The measured
inventory contains 15,072 entries. Every semantic request still opened and
checked that tree in one goroutine and synchronously hashed the unsupported
portion before it could trust the retained package graph. Per successful
observation, 120,624,981 bytes were identity-qualified while 21,810,800 bytes
still required hashing. That serialized proof remained on the request's
critical path.

The Linux and macOS scanners now build a compact immutable validation manifest
from the complete snapshot. It records directory membership and tree links
while the canonical fingerprints remain in `Snapshot.Entries`. A later
unchanged scan:

- validates root prefixes, shallow roots, explicit files, and Go-provider
  presence before accepting the result;
- partitions path-contiguous subtrees by entry count across at most four
  workers so each worker can reuse checked root descriptors;
- checks qualified change identities and hashes unsupported inputs through the
  same descriptor-checked readers used by a full scan;
- repeats the structural fences and recomputes the inventory revision; and
- returns the prior immutable fingerprint map and manifest without cloning
  either one.

The retained external format now includes directory identities and rebuilds
the in-memory plan after decoding. Alias-bearing trees, filters, exclusions,
unsupported kernels and filesystems, inconsistent plans, and every mismatch
or I/O error fail closed to the ordinary scanner. Linux inherits the qualified
multigrain-timestamp boundary from content-identity reuse. macOS requires the
per-file generation and incarnation checks described above; a missing
generation hashes the file instead. No watcher event or timestamp-only claim
is treated as freshness authority.

The correctness suite covers identity-qualified and hash-only files,
equal-size writes with restored modification time, atomic replacement,
creation, deletion, rename, mode changes, hard-link writes, writable mappings,
cancellation, aliases, filters, multiple deep and shallow roots, explicit
files, Go candidates, and a retained external inventory round trip. The full
Linux repository suite and race tests for `watch`, `semanticindex`, and
`manager` passed at measured implementation revision `3e1fc6a`. The same
mutation suite and focused race tests passed natively on macOS at `175a331`.

### Exact product comparison

The product comparison used clean Linux amd64 builds at baseline `7230837`
and candidate `3e1fc6a`, with the measurement harness at `279ccb5`. Both arms
used Go 1.27.4, 12 CPUs, a 44 GiB memory limit with swap disabled, the same
frozen corpus revision, qualified backend, manifest, and answer oracle.
Prepared module and build caches were reused; the gopls cache was empty for
every cell and the OS file cache was uncontrolled.

The one-context series contains ten independent blocks per arm with order
alternated between arms. Each of the 20 product runs completed four warm
semantic operations and an oracle-verified body save. There were no failed
attempts or OOM kills, all saves retained the index epoch, and all answers
matched the oracle.

| One active context, ten blocks per arm | Baseline | Parallel manifest | Change |
| --- | ---: | ---: | ---: |
| Initial attach | 20.076 s | 19.367 s | -3.5% |
| Warm definition/reference operation, p50 | 324.8 ms | 231.5 ms | -28.7% |
| Warm definition/reference operation, p95 | 373.4 ms | 257.3 ms | -31.1% |
| Four-operation burst elapsed | 1.311 s | 0.941 s | -28.2% |
| Warm CPU | 2.000 s | 2.020 s | +1.0% |
| Save to first correct answer | 569.8 ms | 529.1 ms | -7.1% |
| Steady process-tree PSS after 3 s | 378.4 MiB | 378.3 MiB | -0.0% |
| Peak process-tree PSS | 881.0 MiB | 875.7 MiB | -0.6% |

![One-context latency, CPU, and memory after parallel inventory validation](scale-figures/parallel-manifest-dirid-final-one.svg)

The five-context series contains five independent blocks per arm. All ten
product runs completed, covering 50 active-context attaches and 100 warm
semantic operations across both arms without failed attempts or OOM kills.
Every answer matched the same oracle.

| Five active contexts, five blocks per arm | Baseline | Parallel manifest | Change |
| --- | ---: | ---: | ---: |
| Initial attach per context | 4.478 s | 3.999 s | -10.7% |
| Warm definition/reference operation, p50 | 649.0 ms | 463.6 ms | -28.6% |
| Warm definition/reference operation, p95 | 678.8 ms | 503.8 ms | -25.8% |
| Concurrent burst elapsed | 1.306 s | 0.947 s | -27.4% |
| Warm CPU | 3.160 s | 3.400 s | +7.6% |
| Steady process-tree PSS | 416.8 MiB | 406.7 MiB | -2.4% |
| Peak process-tree PSS | 934.6 MiB | 889.0 MiB | -4.9% |

![Five-context latency, CPU, and memory after parallel inventory validation](scale-figures/parallel-manifest-dirid-final-five.svg)

The result is a repeatable 26--31% reduction in warm latency with neutral or
lower memory. Cold attach changes by 3--11%: the manifest can help only after a
complete inventory has been retained, so workspace discovery remains a
separate target. Warm CPU is neutral at one context and 7.6% higher at five
contexts. The four-worker setting is therefore a measured latency/CPU
trade-off, not a CPU optimization. A three-worker product pilot was worse on
both latency and CPU, so it was rejected. The next optimization target is the
metadata syscall and allocation path, not a different worker count.

### Memory phase control

One candidate run in the three-second series sampled before Go had reclaimed
pages after startup. Its steady-PSS maximum was 992.0 MiB even though the
candidate median was 378.3 MiB. Earlier GC diagnostics showed both arms
dropping from roughly 0.8 GiB of startup heap to roughly 0.12 GiB of live heap;
the OS-visible pages were reclaimed later. The transient high RSS is real, so
the primary three-second series alone is not sufficient evidence about
retained memory.

The harness therefore records an explicit memory-settle interval in every raw
workload header. A separate five-block-per-arm cohort used ten seconds before
PSS sampling. It is not mixed into the timing series above.

| One active context after 10 s settling | Baseline | Parallel manifest | Change |
| --- | ---: | ---: | ---: |
| Warm definition/reference operation, p50 | 374.9 ms | 244.5 ms | -34.8% |
| Warm CPU | 2.360 s | 2.100 s | -11.0% |
| Save to first correct answer | 686.9 ms | 547.3 ms | -20.3% |
| Steady process-tree PSS | 374.6 MiB | 365.7 MiB | -2.4% |
| Steady PSS range | 367.5--376.7 MiB | 358.7--377.9 MiB | overlapping |
| Peak process-tree PSS | 876.7 MiB | 889.9 MiB | +1.5% |

![Settled one-context memory and latency after parallel inventory validation](scale-figures/parallel-manifest-dirid-settled-one.svg)

### Native macOS scanner control

The macOS fast path was exercised separately on Apple Silicon and APFS. This
is a scanner microbenchmark, not a product-scale claim. Both arms scanned the
same 772-entry archive of revision `175a331`; the serial baseline used
production revision `34436d2`, and the parallel candidate used `175a331`.
Each result below is the median of five independent benchmark processes with
five iterations per process. The filesystem cache was uncontrolled.

| macOS arm64 scanner | Serial content identity | Parallel manifest | Change |
| --- | ---: | ---: | ---: |
| Unchanged scan | 9.755 ms | 4.217 ms | -56.8% |
| Allocated bytes per scan | 1,292,574 | 1,011,675 | -21.7% |
| Allocations per scan | 10,792 | 9,453 | -12.4% |
| Cold scan | 22.098 ms | 22.611 ms | +2.3% |

All 772 selected entries had qualified generation identities. The native
macOS mutation suite covers restored-mtime writes, atomic replacement,
creation, deletion, rename, mode changes, hard-link writes, writable mappings,
cancellation, aliases, and filters. The result shows that the platform support
is active and materially faster on APFS, while leaving full product-scale
macOS latency, CPU, and PSS as a separate measurement requirement.

The machine-readable summaries are
[`parallel-manifest-dirid-final-one-summary.json`](../research/performance-evidence/parallel-manifest-dirid-final-one-summary.json),
[`parallel-manifest-dirid-final-five-summary.json`](../research/performance-evidence/parallel-manifest-dirid-final-five-summary.json),
and
[`parallel-manifest-dirid-settled-one-summary.json`](../research/performance-evidence/parallel-manifest-dirid-settled-one-summary.json).
Their `inputs` arrays bind each row to the SHA-256 of its raw file. The raw
samples are the `parallel-manifest-dirid-*.json` files in
[`indexed-observations`](../research/performance-evidence/indexed-observations).
The normalized native scanner and hot-path profiles are
[`parallel-manifest-macos.json`](../research/performance-evidence/parallel-manifest-macos.json)
and
[`parallel-manifest-hotpath-profile.json`](../research/performance-evidence/parallel-manifest-hotpath-profile.json).

Rebuild the primary one-context summary and chart with:

```sh
python3 scripts/compare_indexed_observations.py \
  --variant Baseline research/performance-evidence/indexed-observations/parallel-manifest-dirid-final-one-baseline-r{1,2,3,4,5,6,7,8,9,10}.json \
  --variant Parallel-manifest research/performance-evidence/indexed-observations/parallel-manifest-dirid-final-one-candidate-r{1,2,3,4,5,6,7,8,9,10}.json \
  --summary research/performance-evidence/parallel-manifest-dirid-final-one-summary.json \
  --figure docs/scale-figures/parallel-manifest-dirid-final-one.svg
```

Use the same command with the five `final-five` files or five `settled-one`
files per arm to rebuild the other summaries and figures. The reducer rejects
mixed harnesses, binaries, workload headers, or incomplete result cells.

## Retained Linux journals and the watch quota

An initial product-scale journal build demonstrated two distinct outcomes.
It cut steady process-tree PSS by 97.3% with ten worktrees, from 22.74 GiB
for independent gopls to 626.4 MiB for indexed MCP. At that count the fresh
MCP p50 was 623.8 ms, 4.7 times the 132.9 ms native control. With one worktree,
the same MCP path had a p50 of 41.5 ms versus 56.1 ms for independent gopls.

All 60 cells completed. Each arm ran with one client per worktree and five
rotated blocks. Clients ran concurrently, with eight warm
definition/reference pairs per client. The harness compared every answer to the frozen oracle and recorded
zero OOM kills. Linux amd64 used a 12-CPU quota, a 44 GiB memory limit with
swap disabled, and ext4 for the fixture and runtime cache. Go 1.27.4 and the
private backend matched the [frozen manifest](../research/shared-index/experiment.json).
The module and Go build caches were seeded for every cell. Each cell started
with an empty gopls cache. The OS page cache was uncontrolled. The broker was
a screening build without VCS metadata. Its SHA-256 is recorded in the raw
header. The table applies to that binary.

| Worktrees | Mode | Warm pair p50 / p95 | Concurrent burst | Burst CPU | Steady tree PSS |
| ---: | --- | ---: | ---: | ---: | ---: |
| 1 | Independent gopls | 56.1 / 84.5 ms | 463 ms | 0.73 s | 2,954 MiB |
| 1 | Fresh indexed MCP | 41.5 / 43.6 ms | 339 ms | 0.35 s | 847 MiB |
| 1 | Fresh indexed batch | 20.7 / 23.4 ms | 174 ms | 0.18 s | 833 MiB |
| 1 | Published snapshot | 0.94 / 2.98 ms | 11 ms | 0.01 s | 834 MiB |
| 5 | Independent gopls | 78.1 / 111.5 ms | 673 ms | 4.83 s | 11,646 MiB |
| 5 | Fresh indexed MCP | 41.6 / 662.8 ms | 5,132 ms | 6.65 s | 516 MiB |
| 5 | Fresh indexed batch | 21.7 / 318.0 ms | 2,515 ms | 3.29 s | 509 MiB |
| 5 | Published snapshot | 1.02 / 2.38 ms | 33 ms | 0.04 s | 486 MiB |
| 10 | Independent gopls | 132.9 / 203.9 ms | 1,202 ms | 12.41 s | 23,289 MiB |
| 10 | Fresh indexed MCP | 623.8 / 864.5 ms | 6,450 ms | 38.46 s | 626 MiB |
| 10 | Fresh indexed batch | 314.7 / 457.3 ms | 3,196 ms | 19.13 s | 629 MiB |
| 10 | Published snapshot | 1.03 / 2.44 ms | 50 ms | 0.06 s | 567 MiB |

Warm pair percentiles pool the observed queries per workload. The table gives
the median of the five per-run burst, CPU, and steady PSS measurements. PSS
was sampled after a three-second settle period and covers the product process
tree. Kernel watch allocations are outside that metric. Published snapshot
queries explicitly request a previously verified version and omit disk
freshness checks during the burst.

The inotify quota for this test was 65,536 watches per user. The live broker
held 58,900 watches for the external inputs and four checkout journals. Each
additional checkout required 10,611 watches. The next complete journal could
not fit. Contexts without a retained journal repeated ordinary inventory
scans. This accounts for the slowest requests at five worktrees and the
throughput and CPU regression at ten.

[Raw observations](../research/performance-evidence/indexed-observations/retained-journal-scale.json.gz)
and [validated summary](../research/performance-evidence/retained-journal-scale-summary.json)
include attach timings, peak PSS, the complete samples, and the executable
and input digests. The measured harness is at revision `279ccb5`. Use the
pinned fixture and oracle with this workload configuration.

```sh
python3 scripts/scale_indexed_mcp.py ptah \
  --prepared "$fixture" --oracle "$oracle" --output "$output" \
  --go "$go" --backend "$backend" --manifest "$backend_manifest" --broker "$broker" \
  --arms independent-gopls indexed-mcp indexed-batch indexed-snapshot \
  --scenarios saved --contexts 1 5 10 --repeats 5 --rounds 8 --extended
```

Decompress the raw artifact and pass it to `scripts/scale_indexed_report.py`
with `--summary` to reproduce the aggregates. Qualification of the revised
Linux journal uses source-stamped builds and includes a shared gopls control.

### Keeping journals active at ten worktrees

The Linux journal can use inotify for directory topology and fanotify inode
marks for file changes. File marks target the same leased inode that supplied
the input proof. A rename or an outside hard link cannot silently redirect
the mark. Both event queues must still establish freshness. The journal keeps
the same bounded read leases, content proof, and invalidation on uncertain
events. Systems without fanotify file identifiers can use the existing
inotify journal. If the journal cannot establish coverage, the observer scans
the inventory.

The comparison ran eight cells with the same frozen workload in the order
inotify, fanotify, separate gopls, shared gopls, shared gopls, separate gopls,
fanotify, inotify. Each cell ran ten active worktrees and eight warm pairs per
client. All 640 warm pairs matched the oracle. Both product binaries were
clean Go 1.27.4 builds on Linux amd64 with cgo disabled. The control was
`0ad1d89` and the measured candidate was `c7e01c8`. The raw headers and summary
record both executable hashes. The native modes used the same pinned
backend as the independent oracle. The host permitted fanotify without extra
capabilities. The workload and caches followed the previous experiment.

| Mode | First attach and correct pair | Warm pair p50 / p95 | Concurrent burst | Burst CPU | Steady tree PSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| Separate gopls | 6.05 s | 116.1 / 190.9 ms | 1,103 ms | 12.48 s | 22,957 MiB |
| Shared gopls | 5.86 s | 256.0 / 512.9 ms | 2,306 ms | 21.20 s | 13,017 MiB |
| goplsd with inotify | 16.82 s | 359.9 / 436.4 ms | 3,055 ms | 20.70 s | 622 MiB |
| goplsd with fanotify | 16.65 s | 66.8 / 86.4 ms | 600 ms | 3.73 s | 641 MiB |

![Warm latency, CPU, and steady memory for the indexed journal and two native controls](scale-figures/fanotify-scale.svg)

Each inotify run recorded 124 complete checkout scans. Each fanotify run
recorded 10, one per checkout. Compared with separate gopls, fanotify reduced
warm p50 by 42%, concurrent burst time by 46%, burst CPU by 70%, and steady
PSS by 97%. Compared with shared gopls, it reduced warm p50 by 74%, concurrent
burst time by 74%, burst CPU by 82%, and steady PSS by 95%.

Steady PSS rose by 19 MiB compared with the inotify broker. Median sampled peak
PSS rose from 905 to 961 MiB. These process-tree measurements exclude kernel
allocations for the marks. All contexts reached the first verified answer in
50.6 seconds of serial attaches with fanotify versus 43.2 seconds with
separate gopls and 43.0 seconds with shared gopls. The first cold context
remains the largest measured product gap. This trial covers the frozen
saved-file workload. Mixed editor sessions, edits, and churn require separate
qualification.

The [machine-readable comparison](../research/performance-evidence/fanotify-scale-summary.json)
binds each row to the eight raw `fanotify-*.json` files in
[`indexed-observations`](../research/performance-evidence/indexed-observations).
Rebuild the figure and summary from those files.

```sh
inputs=research/performance-evidence/indexed-observations
python3 scripts/compare_indexed_observations.py \
  --variant fanotify "$inputs/fanotify-candidate-1.json" "$inputs/fanotify-candidate-2.json" \
  --variant inotify "$inputs/fanotify-control-1.json" "$inputs/fanotify-control-2.json" \
  --variant 'Separate gopls' "$inputs/fanotify-independent-1.json" "$inputs/fanotify-independent-2.json" \
  --variant 'Shared gopls' "$inputs/fanotify-shared-1.json" "$inputs/fanotify-shared-2.json" \
  --summary research/performance-evidence/fanotify-scale-summary.json \
  --figure docs/scale-figures/fanotify-scale.svg
```

## Warm verification on macOS

The Darwin arm64 experiments ran on APFS with Go 1.27.4 and the same pinned
backend and public corpus as the [qualification workload](shared-index-experiment.md).
Each trial used one active worktree and one saved-file client. It verified each
definition/reference pair against the direct gopls oracle. The Go build and
module caches came from the prepared fixture, each trial started with an empty
gopls disk cache, and the OS file cache was uncontrolled. The analysis target
was `linux/amd64` with cgo disabled. The host ran macOS 27.2.1. The Linux
process-tree sampler provides no aggregate CPU or memory measurements here.

The first matched block compared two ordinary gopls modes with the indexed
MCP control and a prototype that batches APFS file change identities in leaf
directories. The shallow-directory pilot also applied the same checks to
external packages without embedded resources. Neither prototype produced a
material end-to-end gain for separate indexed tool calls.

| Mode | Trials | Verified warm pairs | Warm median | Observed range |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls | 2 | 16 | 37.2 ms | 31.8–152.9 ms |
| Shared gopls | 2 | 16 | 35.5 ms | 32.7–44.4 ms |
| Indexed MCP control | 2 | 16 | 511.6 ms | 498.3–527.1 ms |
| APFS bulk leaf proof | 2 | 16 | 507.0 ms | 499.7–596.6 ms |
| APFS bulk shallow proof | 1 | 8 | 508.6 ms | 488.1–591.3 ms |
| APFS batch with serial shallow proof | 2 | 16 | 248.9 ms | 243.3–339.6 ms |
| APFS batch with parallel shallow proof | 2 | 16 | 192.7 ms | 166.5–290.8 ms |

![Warm query and burst medians for the macOS controls and APFS experiments](scale-figures/darwin-indexed-latency.svg)

### Where the 509 ms goes

A separate profiled trial used the shallow proof and verified 16 pairs as 32
individual tool calls. The median pair took 509.0 ms. Each individual call
observed 10,611 checkout entries in 46.9 ms and 15,072 external entries in
173.3 ms, with a median for each stage. The two observations overlapped and
reused all content digests. The gap between observations motivated a second
trace using the existing batch API, which shares one routing and input proof
across the two operations. Its median pair took 256.0 ms.

| Batch stage | Observations | Median | Observed range |
| --- | ---: | ---: | ---: |
| Binding revalidation | 16 | 79.4 ms | 77.4–127.1 ms |
| Git discovery within revalidation | 16 | 71.5 ms | 68.8–107.2 ms |
| Go executable digest within revalidation | 16 | 7.3 ms | 7.1–19.3 ms |
| Indexed lookup and response preparation | 16 | 1.0 ms | 0.8–1.2 ms |
| Checkout proof | 16 | 45.9 ms | 42.5–144.5 ms |
| External proof | 16 | 171.9 ms | 166.1–287.8 ms |

Binding revalidation executes `Resolver.Revalidate` and checks Git worktree
membership before the indexed lease runs. The external proof then checks
packaged source input identities in `watch.reuseUnchangedSnapshot`. These
figures account for the critical path. Checkout and external proof times
should be compared as concurrent stages. In the first trace, the whole
broker CPU profile, including startup, sampled 27.74 CPU seconds. Darwin raw
syscalls accounted for 11.50 seconds. `validateReuseShallow` accounted for
4.59 cumulative sampled CPU seconds.

### Parallel package proof

The third prototype splits the shallow external roots across at most four
workers. Each worker owns a bounded descriptor cache. The first pass collects
private selections and the second pass verifies the same selections against
the published identities. A worker failure cancels the group and falls back
to the full proof. The two matched blocks used the batch API, with the serial
version first in one block and last in the other. The pooled warm median
improved by 22.6%, from 248.9 to 192.7 ms. Median full burst time fell from
2.062 to 1.587 seconds. All 32 warm pairs matched the oracle. An APFS fixture
with 65 shallow package roots also verified that a new file in another
partition invalidates the proof. The focused race tests passed three times,
including coverage for an external hard link and writable mapping.

The package prototype still has a roughly fivefold warm latency gap against
both native controls. The measurements cover one saved-file client with a
warm session and a small sample. The next comparison needs equivalent CPU
and descriptor sampling, additional active worktrees, and edits under active
editor and agent sessions. These changes remain experimental.

### Reproduce the macOS trials

Use the [recorded samples and relative trace spans](../research/performance-evidence/darwin-indexed-observations.json.gz)
for the exact binary and fixture fingerprints and trial order. Build the
control from `962340c`. To reproduce the experimental builds, start from
`0ad1d89` and apply the [bulk leaves patch](../research/goplsd-patches/darwin-apfs-bulk-leaves.patch),
then the [bulk shallow patch](../research/goplsd-patches/darwin-apfs-bulk-shallow.patch).
For the parallel variant, apply the [parallel shallow patch](../research/goplsd-patches/darwin-apfs-parallel-shallow.patch)
on top. Use `scripts/scale_indexed_mcp.py` with the prepared offline corpus,
the matching oracle, the exact Go SDK and backend, `--scenarios saved
--contexts 1 --rounds 8 --repeats 1 --extended --smoke`, and the appropriate
arm. The smoke flag allows explicit Darwin binary hashes in place of the
frozen Linux hashes. The `indexed-mcp` arm calls each tool separately. The
`indexed-batch` arm uses one freshness proof for the same pair.

Reproduce the two trace trials from the bulk shallow build with the
[stage trace patch](../research/goplsd-patches/darwin-indexed-stage-trace.patch).
Run with 16 rounds and `--trace-log` to record the warm spans. Add
`--profiles` on a separate trial when measuring process profiles. Retain the
format and timing of standalone controls when interpreting a trace.

### Grouping Git membership checks

The resolver normally starts three `rev-parse` processes to verify the
checkout root, shared administrative directory, and per-checkout Git
administrative directory. The [Git membership patch](../research/goplsd-patches/darwin-git-membership-batch.patch)
uses one `rev-parse` invocation when Git returns three unambiguous canonical
paths. It retains the separate checks for aliases, embedded newlines, and
unsupported output. The worktree listing and configuration checks remain in
place. The workspace tests passed on macOS, including a linked worktree
with a newline in its path and a listed nested checkout that disappeared.

Two more matched local blocks compared the same parallel APFS build with
and without this change. Each block used one saved-file client and eight
verified warm pairs per build. The two control runs had medians of 200.1
and 166.7 ms. The two candidate runs had medians of 144.3 and 145.2 ms.
The cold interval starts at client attach, after service startup and project
registration, and ends with the first verified pair.

| Parallel APFS batch mode | Warm pairs | Pooled median | Observed range | Median warm burst | Median first cold answer |
| --- | ---: | ---: | ---: | ---: | ---: |
| Separate Git membership commands | 16 | 180.5 ms | 164.4–280.4 ms | 1.517 s | 16.30 s |
| Grouped Git membership command | 16 | 145.0 ms | 141.3–184.1 ms | 1.184 s | 17.78 s |

Grouped membership reduced warm p50 by 19.7% in this small comparison.
The cold observations showed no improvement. Warm latency remains about
four times the native reference from the first macOS block. The
[raw Git membership trials](../research/performance-evidence/darwin-git-membership-observations.json.gz)
record the four runs in execution order. To repeat the comparison, use the
parallel APFS patch for both builds, apply the Git membership patch to the
candidate, and use the `indexed-batch` arm and the unchanged saved workload.

### Reusing the Go object-path encoder during indexing

The process profile attributed 3.48 sampled CPU seconds to `objectpath.For`.
Indexing called it for every supported occurrence. The
[encoder reuse patch](../research/goplsd-patches/darwin-index-encoder-reuse.patch)
uses one `objectpath.Encoder` per completed package and reuses the same
symbol key for occurrences of the same Go object. The temporary cache
expires when that package's facts are built. It retains no type objects in
the published index. The semantic index race suite passed locally.

Two separate matched blocks added this change on top of grouped Git
membership and the parallel package proof. Each build verified eight warm
pairs per trial against the same oracle. The cold endpoint includes the
client attach and first verified `indexed-batch` pair.

| Encoder strategy | First cold answer by trial | Median first cold answer | Warm pairs | Warm median and range |
| --- | ---: | ---: | ---: | ---: |
| Fresh encoder per occurrence | 16.02 s, 18.35 s | 17.18 s | 16 | 153.6 ms (140.5–177.6 ms) |
| Reuse within each package | 12.06 s, 15.41 s | 13.74 s | 16 | 155.8 ms (140.9–216.3 ms) |

Cold latency fell 20% in this small comparison. The warm medians differed
by 2.3 ms and the prototype had a wider range. The earlier macOS block
recorded cold medians of 9.70 s for independent gopls and 10.34 s for
shared gopls. The
[raw encoder trials](../research/performance-evidence/darwin-index-encoder-observations.json.gz)
retain the four runs and their order. Repeat the grouped Git build with and
without the encoder patch on the same saved-file batch workload. CPU and
peak allocation changes for the new build still need a separate profile.

## Isolated object-path reuse in the product

The product change reuses the encoder and symbol keys inside one call to
`plainFacts.index`. It retains the existing symbol formats and releases the
cache when it finishes that package. A lookup regression checks generic type
parameters and argument references across the plain, dense, and postings
layouts. The fixture uses identical parameter names in two different
functions to check that reference groups remain separate.

Two alternating A/B blocks compared `03de349` with only the encoder change
applied. They ran the same saved-file batch workload on one active worktree
with eight warm pairs per trial. Each arm used the same Go 1.27.4 SDK,
prepared APFS fixture, gopls backend binary, and independent oracle as the
previous Darwin experiments. Both broker binaries used `go build -trimpath
-buildvcs=false ./cmd/goplsd`. The candidate excludes the experimental APFS
and Git patches from the preceding combined comparison.

| Encoder strategy | First cold answer by trial | Median first cold answer | Warm pairs | Median warm pair and range |
| --- | ---: | ---: | ---: | ---: |
| Fresh encoder per occurrence | 18.90 s, 18.18 s | 18.54 s | 16 | 251.9 ms (223.8–379.3 ms) |
| Reuse within each package | 12.29 s, 18.27 s | 15.28 s | 16 | 270.0 ms (233.7–385.5 ms) |

All 32 warm pairs matched the oracle. The pooled cold median fell 17.6%.
The candidate won the first block and was 0.09 s slower in the reverse
block. Neither parser nor type checker changed. The warm ranges overlap and
the patch targets index construction.

A [synthetic benchmark](../research/goplsd-patches/index-fact-encoder-benchmark.patch)
indexes the same already type-checked package of 160 generic functions. It
isolates fact construction. Six samples per arm used five benchmark
iterations per sample under Go 1.27.4. The median fell from 35.43 ms to
2.26 ms, or about 16× faster. Allocated bytes per operation fell from
7.67 MB to 0.94 MB. The synthetic figure describes one package designed to
repeat object-path resolution. The end-to-end trials above include the
remaining workspace costs.

### macOS process-tree resource pilot

A separate saved-file pilot ran each mode once under the same corpus and
build profile. The sampler follows the broker, launchers, backends, and any
Go children from owned roots. It adds own and waited CPU time. It discards
unstable samples if a child spawn, exit, or reap changes the tree during the
walk. A controlled local process test verified that CPU already consumed by
a child remains visible after reap. [Apple XNU resource interface](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/resource.h)

Physical footprint is the sum of macOS per-process ledger charges. Linux PSS
uses proportional attribution for shared pages. Sampled peaks use a 500 ms
interval. Each steady sample was taken two seconds after the warm burst.
Attach CPU includes initialization and the two initial verified query pairs.
Warm CPU covers the subsequent eight pairs. The four modes returned the
same answers. All 147 periodic snapshots of live product trees succeeded.

| Mode | First cold answer | Warm p50 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 11.65 s | 32.5 ms | 39.55 s | 0.49 s | 3,314 MiB | 3,315 MiB |
| Shared gopls | 10.56 s | 57.6 ms | 43.05 s | 0.69 s | 3,524 MiB | 3,524 MiB |
| Indexed goplsd control | 19.70 s | 226.0 ms | 24.24 s | 3.73 s | 779 MiB | 882 MiB |
| Indexed goplsd with encoder reuse | 16.35 s | 361.6 ms | 23.06 s | 5.27 s | 582 MiB | 838 MiB |

Both indexed modes used much less memory and less attach CPU in this pilot.
Both spent more CPU serving the warm burst and returned slower warm answers.
One resource run per mode cannot establish a memory or warm CPU effect of
the encoder itself. Editor overlays and multicheckout scaling require their
own resource comparison.

The [Darwin measurements](../research/performance-evidence/darwin-production-index-encoder.json.gz)
retain the warm and cold latency series and the independent resource pilot
in execution order. Run the existing indexed MCP harness from the repository
root via `python3 research/performance-evidence/darwin-process-tree/measure_resources.py`
to repeat the resource pilot. Pass the same explicit Go SDK, backend manifest,
prepared corpus and oracle, and `--scenarios saved --contexts 1 --rounds 8
--repeats 1 --extended --smoke --memory-settle-seconds 2`. The companion
[`probe_darwin_tree.py`](../research/performance-evidence/darwin-process-tree/probe_darwin_tree.py)
checks the live-to-waited transition with a known local CPU and memory load.

## Isolated Git membership grouping in the product

Worktree listing remains NUL-delimited. After listing, the resolver asks
Git for the top-level checkout, common directory, and per-checkout Git
metadata directory in one call. It accepts a grouped answer only when the
three output paths have unambiguous boundaries and the first two match the
canonical roots. Newline paths and unexpected output use the independent
path checks. Checkout incarnation checks still apply to every selected
record. The real-worktree resolver regression checks five Git calls down to
three when the request selects a worktree with no nested checkout. It also
covers explicit selection and unresolved nested records.

The local APFS experiment uses `3501c35` as its control. The candidate adds
only grouped Git membership. Both use the same Go 1.27.4 SDK, pinned gopls
backend, frozen source, and independent oracle. The one-worktree arms ran
in two alternating blocks. The five-worktree arms completed one concurrent
warm burst each. Each active client issued eight definition/reference pairs.
Darwin resource sampling used the companion process-tree sampler and a
two-second steady settle interval.

| Active worktrees | Git membership | Verified warm pairs | Warm p50 | Observed p95 | Full warm burst | Warm CPU | Sampled steady footprint |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | Separate calls | 16 | 226.6 ms | — | 1.821 s | 3.63 s | 602 MiB |
| 1 | Grouped call | 16 | 213.7 ms | — | 1.762 s | 3.85 s | 540 MiB |
| 5 | Separate calls | 40 | 520.7 ms | 594.3 ms | 4.239 s | 21.24 s | 456 MiB |
| 5 | Grouped call | 40 | 521.0 ms | 541.7 ms | 4.192 s | 19.92 s | 523 MiB |

The one-worktree warm median fell 5.7%. Its first cold median moved from
12.24 s to 14.88 s. The warm ranges overlap at 221.9–240.0 ms for the
control and 199.7–273.3 ms for the candidate. At five worktrees, both arms
kept five MCP clients active with zero native sessions, completed all 40
pairs, and reported the same 31 external observations and 50 checkout
scans. Grouping left the five-worktree median essentially unchanged. The
observed tail and CPU fell in the single block. Additional blocks are
needed to establish the repeatability of tail, CPU, and footprint changes.

### Mixed editor and indexed agent pilot

Four additional trials held one native editor and one saved-file agent active
against the same worktree. The editor queried an unsaved overlay while the
agent queried the disk version. Every trial verified both answers eight
times during the warm burst. The two indexed modes each retained exactly
one native session for the editor. The independent gopls mode used two
process roots. Shared gopls retained both sessions in one process root.

| Mode | Agent pair p50 | Editor overlay p50 | Warm burst CPU | Sampled steady footprint | Sampled peak |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 58.1 ms | 2.26 ms | 2.83 s | 6,949 MiB | 6,949 MiB |
| Shared gopls | 64.5 ms | 0.24 ms | 2.32 s | 5,987 MiB | 5,990 MiB |
| Indexed goplsd, separate Git calls | 236.9 ms | 1.16 ms | 4.47 s | 7,029 MiB | 7,170 MiB |
| Indexed goplsd, grouped Git call | 224.7 ms | 1.02 ms | 6.71 s | 6,695 MiB | 7,048 MiB |

Grouped goplsd used more memory and warm CPU than shared gopls in this
pilot. The memory savings from the saved-file-only cohort did not carry over
at one worktree with a native editor. The editor and agent resource numbers
describe the full process tree, including background work during the warm
burst. One trial per mode cannot isolate a change in editor or background
CPU caused by grouping. The resource figures use the macOS physical
footprint metric and sampled peaks defined above.

### Reproduce the Git membership comparison

Use the existing
`BenchmarkRevalidateIndexedResolution/retained-evidence` on Go 1.27.4 to
isolate the routing change. Six samples per build at five iterations each
reduced the median from 59.76 ms (58.33–63.50 ms) to 38.86 ms
(38.49–40.47 ms). Both builds ran zero Go subprocesses in this benchmark.
The end-to-end trials above include input verification and query delivery.

The [machine-readable runs](../research/performance-evidence/darwin-production-git-membership.json.gz)
retain every recorded trial and the routing samples. Rebuild the control
and candidate with `go build -trimpath -buildvcs=false ./cmd/goplsd`. Run the
[Darwin sampler](../research/performance-evidence/darwin-process-tree/measure_resources.py)
from the repository root with the same prepared corpus, oracle, and pinned
backend as the earlier macOS comparison. Use `--repeats 1 --rounds 8
--extended --smoke --memory-settle-seconds 2`. The saved-file trials select
`--scenarios saved --arms indexed-batch` and `--contexts 1` or `--contexts 5`.
The editor trials select `--scenarios mixed-editor --contexts 1` and the
reported backend mode. All trials use the same fixed Go profile.

## Darwin shallow directory membership prototypes

Shallow package scopes check directory membership before and after the
per-file proof. The first prototype runs each membership pass with up to
four workers, joining them before it enters the next phase. The second
also uses one no-follow Darwin directory descriptor per check. It checks
the pinned directory identity with that descriptor, enumerates names, and
classifies unknown entries relative to the same descriptor. An unknown
symlink still invalidates reuse. The per-file proof, provider checks, and
root incarnation checks remain in place. Local race tests included
rejection of a new directory alias and new package inputs.

The synthetic benchmark repeatedly verifies 512 shallow directories with
one unchanged Go file each. Every iteration reuses the same published
manifest. Four samples per arm used eight iterations each.

| Membership implementation | Median scan reuse | Range |
| --- | ---: | ---: |
| Existing serial directory checks | 44.05 ms | 43.61–44.42 ms |
| Parallel directory checks | 23.13 ms | 23.04–23.67 ms |
| Parallel checks with one descriptor per directory | 17.64 ms | 17.28–18.08 ms |

The product experiment adds the parallel single-descriptor prototype on top
of the grouped Git build. It uses two alternating blocks with one active
worktree and eight warm query pairs per trial. All 32 pairs verified.

| Mode | Warm p50 | Median full burst | Median warm CPU |
| --- | ---: | ---: | ---: |
| Grouped Git control | 212.0 ms | 1.785 s | 3.67 s |
| Parallel single-descriptor proof | 166.5 ms | 1.353 s | 4.92 s |

Wall latency improved in both blocks and pooled warm p50 fell 21.5%.
Warm CPU rose 34% by the median. This prototype remains experimental.

A separate pair of trials removed parallel directory membership while
retaining the single-descriptor path. Relative to its own grouped Git
control, its warm p50 rose from 200.8 ms to 284.9 ms and warm CPU from
3.55 s to 4.93 s. Both trials verified all eight pairs and recorded ten
checkout scans, eleven external observations, and zero fresh external bytes
hashed. That single block did not demonstrate a lower-CPU alternative.

The [machine-readable prototype data](../research/performance-evidence/darwin-shallow-membership-pilot.json.gz)
retain the synthetic samples, both alternating product blocks, and the
serial pilot. To reproduce the synthetic comparison, apply only the
`scan_bench_test.go` portion of the
[single-descriptor patch](../research/goplsd-patches/darwin-shallow-root-proof.patch)
for the control, the [parallel membership patch](../research/goplsd-patches/darwin-parallel-membership-only.patch)
for the parallel-only build, and the complete single-descriptor patch for
the combined build. Run `BenchmarkScanReuseManyShallowRoots` with
`-benchtime=8x -benchmem`. The product comparison uses the grouped Git build
with and without the full single-descriptor patch. For the serial pilot,
apply the [serial membership patch](../research/goplsd-patches/darwin-serial-shallow-root-proof.patch)
on top of the combined prototype. All prototype changes are research patches.

## Sharing an external input observation across callers

A separate profiled trial used the grouped Git build at `4c6b988` with five
active saved-file worktrees. It verified 40 warm definition/reference
pairs. The five clients shared one external witness. Seventeen filesystem
observations served those 40 requests. Nine served one request each, seven
served four each, and one served three. The first five requests reached
external verification over a 25.7 ms interval.

| Traced warm operation | Observations | Median | Range |
| --- | ---: | ---: | ---: |
| Wait before the external scan starts | 40 | 278.0 ms | 0.04–538.8 ms |
| External scan | 17 | 311.0 ms | 201.0–558.4 ms |
| Full external proof including the wait | 40 | 516.4 ms | 444.8–849.8 ms |
| Checkout scan | 40 | 179.4 ms | 80.5–299.1 ms |

The Go daemon CPU profile covers startup and the warm run. Of 36.78 s
sampled, 12.14 s was labeled checkout verification and 9.18 s was labeled
external verification. The external portion included 6.83 s in the raw
syscall function and 3.47 s of cumulative CPU in shallow directory checks.
These are inclusive profile entries with overlapping stacks.

### Bounded collection before filesystem reads

The prototype holds an observation briefly before scanning. Only callers
present before the first read share its result. Later arrivals join the next
observation. Cancellation detaches a caller and stops unused work. Closing
joins both a pending collection window and active I/O. Tests exercise the
cutoff and cancellation using a virtual clock.

The first variant collects for 32 ms when a scan would otherwise start with
one requester. Two alternating blocks used the same instrument-free binary,
Go SDK, pinned backend, APFS inputs, and five-worktree oracle. Each arm
verified 80 warm pairs in total.

| Mode | Warm p50 | Observed p95 | Median full warm burst | Median warm CPU | External observations by trial |
| --- | ---: | ---: | ---: | ---: | ---: |
| Existing queue | 494.27 ms | 535.70 ms | 3.966 s | 20.09 s | 31, 31 |
| 32 ms collection for singleton batches | 493.97 ms | 515.05 ms | 3.889 s | 19.31 s | 30, 30 |

Observation counts include initialization. Median warm latency was flat in
this comparison. A second variant gives an already queued group the same
collection opportunity before it opens any input files.

With a 64 ms window before every batch, a separate pair of alternating
blocks produced the following results. Each arm verified 80 warm pairs.

| Mode | Warm p50 | Observed p95 | Median full warm burst | Median warm CPU | External observations by trial |
| --- | ---: | ---: | ---: | ---: | ---: |
| Existing queue | 495.40 ms | 541.48 ms | 3.979 s | 20.14 s | 31, 31 |
| 64 ms collection for every batch | 358.72 ms | 636.68 ms | 3.255 s | 17.18 s | 25, 25 |

Median warm latency fell 27.6%, median burst CPU fell 14.7%, and observed
p95 rose 17.6%. A single additional trial used 32 ms before every batch.
It recorded 765.7 ms p50, 1,104.8 ms p95, 20.29 CPU seconds, and 31
external observations. The shorter window remains unqualified. The variants
remain experimental. A production policy also needs a separate single-client
evaluation of the fixed delay.

The [machine-readable study](../research/performance-evidence/darwin-external-observation-study.json.gz)
contains the raw timing cells and normalized trace spans. The
[trace patch](../research/goplsd-patches/darwin-external-coalescing-trace.patch)
captures the external and checkout scopes and their CPU attribution.
Apply the [collection patch](../research/goplsd-patches/darwin-external-coalescing.patch)
to `4c6b988` for the first variant. Add the
[every-batch patch](../research/goplsd-patches/darwin-external-coalescing-every-batch.patch)
for the second. Run the same Darwin sampler and saved-file `indexed-batch`
arm at five contexts, with eight rounds and two seconds of memory settle.
Set `GOPLSD_EXPERIMENT_EXTERNAL_WINDOW` to `0ms`, `32ms`, or `64ms`, according
to the recorded row. The real local MCP/LSP tests exercised external
module mutation, divergent worktrees, and unsaved buffers with the larger
window enabled.

## Process ownership in a mixed macOS session

The Darwin sampler now charges each live process to an explicitly tracked
role or its nearest tracked ancestor. Sampled peak and steady values retain
this breakdown. The owned process fixture checks that child footprint
appears under its parent before reap, the totals add up, and the child CPU
remains accounted for after reap.

Two separate trials each held an unsaved LSP editor and a saved-file agent
on one active worktree. Both verified eight editor queries and eight agent
definition/reference pairs. The indexed run used the grouped Git build with
external batching disabled, and reported one native backend with one native
editor session.

| Mode | Main process | Its descendants | Separate launchers | Sampled steady total |
| --- | ---: | ---: | ---: | ---: |
| Shared gopls | 6,235.3 MiB | 109.8 MiB | 0 MiB | 6,345.1 MiB |
| Indexed goplsd and native editor | 610.4 MiB | 6,403.1 MiB | 14.1 MiB | 7,027.6 MiB |

The indexed total includes five processes. The broker owns the two
unregistered descendants at the snapshot. Its descendants account for
91% of the indexed footprint. Native editor memory stays material even
though the indexed agent itself requires no additional native session.
One sample per arm establishes role attribution for these snapshots.

## Descriptor-relative file attributes on APFS

A separate local [API fixture](../research/performance-evidence/darwin-process-tree/attribute-at-probe.c)
checked whether Darwin `getattrlistat` can return the same device, inode,
birth time, modification time, permissions, size, and content generation
through a pinned directory descriptor. It detected a write through an
external hard link with size and mtime restored, refused to provide a
valid generation while a writable mapping was live, and reported the new
inode after name replacement. The fixture operates in a caller-supplied
empty APFS directory. [Apple XNU ABI and attribute semantics](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlist.2)

The [Go proof prototype](../research/goplsd-patches/darwin-descriptor-relative-file-proof.patch)
uses two composite attribute reads in place of two separate stat and content
generation read pairs for eligible files. Both reads use the same parent
descriptor and compare against the remembered fingerprint. The existing proof
handles unsupported attributes. A mismatch triggers revalidation. Focused race
tests exercised a same-size, same-mtime hard-link write, a live writable mapping,
aliases, input filters, and external roots.

Two alternating blocks per arm used the same Go SDK on macOS arm64, with
four samples of five iterations per arm. The public checkout had 10,611
tracked scan entries and the synthetic input had 512 files. The benchmarks
verified zero bytes hashed on reuse.

| Workload and mode | Median scan | Range | Median allocated bytes per scan | Median allocations per scan |
| --- | ---: | ---: | ---: | ---: |
| Public checkout, existing proof | 49.75 ms | 49.35–50.54 ms | 11,958,892 | 133,120 |
| Public checkout, composite proof | 49.08 ms | 44.71–109.05 ms | 6,141,687 | 73,718 |
| Synthetic files, existing proof | 5.26 ms | 5.07–5.49 ms | 892,081 | 6,341 |
| Synthetic files, composite proof | 5.16 ms | 5.07–5.41 ms | 893,112 | 6,342 |

Composite reads cut allocated bytes by 48.6% and allocation count by 44.6%
on the public checkout. Scan latency overlapped in both workloads. The
reduction applies to per-operation allocation and measures heap traffic.

The saved-file MCP test compared those builds in alternating order on one
active worktree. It kept the pinned backend, Go SDK, and oracle fixed. Each
arm verified 16 warm definition/reference pairs across two eight-pair bursts.

| Metric | Existing proof | Composite proof |
| --- | ---: | ---: |
| Warm pair median and range | 224.1 ms, 212.4–461.3 | 194.9 ms, 191.7–225.8 |
| Median warm burst wall time | 1.943 s | 1.600 s |
| Median warm burst CPU | 4.025 s | 3.194 s |
| Steady process-tree footprint, range of trial medians | 534–949 MiB | 853–875 MiB |
| Peak process-tree footprint, range of trial peaks | 850–951 MiB | 853–875 MiB |

Warm pair p50 fell 13.0% and warm CPU fell 20.7%. Both alternating blocks
improved on both metrics. Footprint changed direction between blocks. The
observed ranges leave steady memory open for qualification. The direct
shared and independent gopls controls in the earlier sections are separate
trials.

The [raw comparison](../research/performance-evidence/darwin-descriptor-relative-file-proof-study.json.gz)
contains the scan measurements and all four oracle-verified MCP trials.
Build both versions with `go build -trimpath -buildvcs=false ./cmd/goplsd`.
Run the Darwin sampler using the saved-file `indexed-batch` arm at one
context with `--repeats 1 --rounds 8 --extended --smoke --memory-settle-seconds 2`.

To reproduce the scan comparison, build `internal/watch` test binaries
at `4c6b988` with and without the proof patch. Point
`GOPLSD_WATCH_BENCH_ROOT` at the prepared public checkout and run each
binary with `-test.run='^$'`,
`-test.bench='BenchmarkScan(ManySmallFilesReuse|ExistingTreeReuse)$'`,
`-test.benchtime=5x`, `-test.count=2`, and `-test.benchmem` in alternating
order. The targeted regression is `TestDirectFileProofUsesAnchoredAPFSAttributes`.
Compile the independent ABI fixture with `xcrun clang -Wall -Wextra -Werror`
and run it against an owned empty APFS directory.

### Five active worktrees

The same binaries then ran two alternating blocks at five active saved-file
worktrees. All 80 warm pairs per arm verified. The memory reading followed
20 seconds of settle time. Both arms recorded 31 external observations per
trial including startup.

| Metric | Existing proof | Composite proof |
| --- | ---: | ---: |
| Warm pair p50 | 516.0 ms | 511.8 ms |
| Observed warm pair p95 | 556.8 ms | 798.1 ms |
| Warm pair range | 361.4–562.8 ms | 372.5–801.4 ms |
| Median warm burst wall time | 4.119 s | 4.474 s |
| Median warm burst CPU | 20.12 s | 19.23 s |
| Steady process-tree footprint, range of trial medians | 564–793 MiB | 461–645 MiB |
| Peak process-tree footprint, range of trial peaks | 873–896 MiB | 939–956 MiB |

The 13.0% one-worktree median gain fell to 0.8% at five worktrees. Observed
p95 was 43.3% higher, with the largest delays concentrated in one candidate
trial. Warm burst CPU fell 4.4% by the median. Peak footprint rose in both
trial comparisons. The composite proof remains experimental.

The [five-worktree samples](../research/performance-evidence/darwin-descriptor-relative-file-proof-five-worktrees.json.gz)
retain the four trials in execution order. Use the same command with
`--contexts 5 --memory-settle-seconds 20` to reproduce them.

### Bulk directory attribute feasibility

A local [bulk ABI fixture](../research/performance-evidence/darwin-process-tree/attribute-bulk-probe.c)
obtained the required file attributes and generation from `getattrlistbulk`
in one directory stream. It detected a hard-link write with size and mtime
restored, returned an unusable generation for a live writable mapping, and
reported a replacement inode. This verifies the API behavior on the tested
APFS volume. The next comparison needs two complete directory passes,
strict handling of missing attributes and mount boundaries, and a
five-worktree latency and CPU measurement. [Apple XNU bulk attribute interface](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlistbulk.2)

## Bulk directory verification on APFS

The [Go prototype](../research/goplsd-patches/darwin-bulk-directory-proof.patch)
uses two independent `getattrlistbulk` passes on eligible pinned directories.
Each pass compares the exact child set and checks regular-file mode, size,
mtime, device, inode, birth time, and content generation against the retained
fingerprints. Subdirectories retain their ordinary descriptor and pathname
checks. The second pass is followed by one more directory pathname check.
The prototype qualifies APFS through the directory descriptor, bounds the
record count and per-worker buffer, and falls back on missing attributes,
unknown identities, or unsupported layouts. Flat eligible directories stay
together when the scanner partitions work across workers.

On the public checkout, four samples per arm used eight scan iterations
each. Both arms reused the same 10,611-entry inventory without hashing
file contents.

| Mode | Median scan | Range | Median allocated bytes per scan | Median allocations per scan |
| --- | ---: | ---: | ---: | ---: |
| Existing proof | 48.52 ms | 48.37–49.01 ms | 11,958,790 | 133,122 |
| Bulk directory proof | 37.55 ms | 37.42–37.80 ms | 6,598,722 | 71,867 |

Scan latency fell 22.6% and allocated bytes fell 44.8%. The separate
512-file benchmark returned 4.99 ms and 5.04 ms in the two arms. That
fixture uses the default temporary path and exercises the alias fallback.
The focused Go regression uses a canonical APFS directory and exercises
the bulk path, equal-metadata hard-link writes, writable mappings, exact
membership, and atomic replacement. The `watch` package passed with the
race detector.

Two alternating blocks compared the prototype against `4c6b988` with
five separate indexed MCP clients on five worktrees. Both builds used the
same Go 1.27.4 SDK, backend, fixture, and oracle. Each arm verified 80 warm
definition/reference pairs. Both retained the same indexed service topology
with zero native sessions and ran 31 external observations per trial,
including startup. The physical-footprint sample followed 20 seconds of
settle time.

| Metric | Existing proof | Bulk directory proof |
| --- | ---: | ---: |
| Warm pair p50 | 554.1 ms | 454.6 ms |
| Observed warm pair p95 | 602.0 ms | 500.7 ms |
| Warm pair range | 382.6–682.4 ms | 316.9–530.7 ms |
| Median warm burst wall time | 4.496 s | 3.707 s |
| Median warm burst CPU | 21.10 s | 16.82 s |
| Steady process-tree footprint, range of trial medians | 586–809 MiB | 481–660 MiB |
| Peak process-tree footprint, range of trial peaks | 880–933 MiB | 868–932 MiB |

Warm p50 fell 18.0%, observed p95 fell 16.8%, and median warm CPU fell
20.3%. Both blocks improved on all three measures. The footprint ranges
overlap. These measurements qualify the prototype for broader lifecycle
and platform verification.

The [raw samples](../research/performance-evidence/darwin-bulk-directory-proof-study.json.gz)
retain the four MCP trials and the scan samples. Build `4c6b988` with and
without the prototype patch using `go build -trimpath -buildvcs=false
./cmd/goplsd`. Apply the preceding scan reproduction with eight iterations
per sample. For the product trials, use the Darwin sampler with
`--contexts 5 --scenarios saved --arms indexed-batch --repeats 1 --rounds 8
--extended --smoke --memory-settle-seconds 20`, keeping the SDK and oracle
fixed and reversing the execution order in the second block.

### Direct gopls controls on five worktrees

A separate local pilot ran independent gopls, the bulk prototype, and
shared gopls in that order. Each mode kept five clients and worktrees
active through the warm burst. All 120 definition/reference pairs matched
the same oracle. The direct modes used the same pinned gopls binary as the
prototype configuration. The indexed workload itself opened zero native
sessions. All modes ran within the 18 GiB local process-tree guard.

| Mode | Warm p50 | Observed p95 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Five independent gopls processes | 169.9 ms | 477.3 ms | 122.18 s | 9.05 s | 12,642 MiB | 12,642 MiB | 10 |
| Indexed goplsd with bulk proof | 483.1 ms | 533.0 ms | 60.45 s | 16.89 s | 461 MiB | 915 MiB | 6 |
| One shared gopls daemon | 106.6 ms | 217.0 ms | 148.72 s | 5.06 s | 7,658 MiB | 7,658 MiB | 2 |

Steady footprint was 96.4% below independent gopls and 94.0% below shared
gopls. The indexed warm p50 was 2.84× and 4.53× higher, respectively. The
process totals include launchers and descendants. Attach CPU includes the
first verified queries. These are single-trial physical-footprint and
latency samples for saved files on macOS.

The [direct comparison data](../research/performance-evidence/darwin-bulk-proof-direct-pilot.json.gz)
record the three cells. Use the same Darwin sampler and arguments, selecting
`independent-gopls`, `indexed-batch`, and `shared-gopls` in that order.
Apply the [local footprint guard](../research/goplsd-patches/darwin-local-footprint-guard.patch)
to interrupt the isolated run if an owned process-tree snapshot reaches
18 GiB.

Local service regressions also verified distinct worktree answers, edits in
an external module, and a native editor with an unsaved overlay while the
indexed MCP client read saved files.

## Remaining request costs after the APFS bulk proof

A separate instrumented run of the bulk-proof source at `f8d0d6a` verified
40 warm definition/reference pairs across five active worktrees. It performed
16 external observations. Eight observations served one request each and
eight served four each.

| Traced warm operation | Observations | Median | Range |
| --- | ---: | ---: | ---: |
| External observation queue before scan | 40 | 212.17 ms | 0.06–273.26 ms |
| External scan | 16 | 227.50 ms | 148.93–285.08 ms |
| Full external proof including queue | 40 | 393.67 ms | 273.82–450.37 ms |
| First shallow membership pass | 16 | 95.39 ms | 45.16–168.98 ms |
| Second shallow membership pass | 16 | 44.64 ms | 43.58–45.79 ms |
| External worker phase | 16 | 49.69 ms | 31.57–67.62 ms |
| External final root checks | 16 | 14.56 ms | 14.40–15.38 ms |
| External revision hash | 16 | 2.51 ms | 2.46–2.70 ms |
| Checkout scan | 40 | 123.83 ms | 48.35–159.53 ms |
| Worktree binding | 40 | 55.62 ms | 48.45–79.68 ms |
| Indexed lookup | 40 | 0.84 ms | 0.39–11.04 ms |

The separately collected CPU profile includes startup and the warm run.
It sampled 32.93 CPU seconds, including 7.81 seconds labeled external
verification and 9.90 seconds labeled checkout verification. Shallow
membership accumulated 3.22 seconds within the external scope. The stage
durations overlap across concurrent scopes. The instrumentation runs
separately from the A/B timing trials.

To reproduce the attribution, apply the
[external observation probes](../research/goplsd-patches/darwin-external-coalescing-trace.patch)
and the [additional stage probes](../research/goplsd-patches/darwin-post-bulk-stage-trace.patch)
to `f8d0d6a`. Use one five-worktree saved-file trial with `--trace-log` and
`--profiles`.

## APFS shallow directory generations

The [shallow-generation prototype](../research/goplsd-patches/darwin-shallow-directory-generation.patch)
learns an in-memory membership observation from the ordinary complete name
walk. Before and after the walk, the anchored scope must return identical
directory attributes, including a nonzero generation, an unchanged
incarnation, and permission to list and search. Qualification checks the
filesystem on the open directory descriptor. Later attempts compare the
new result against this observation and otherwise enumerate the directory
again. Both shallow fences still run. The ordinary checks of known files,
Go-provider presence, and the final pinned roots still run. [Darwin attribute semantics](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlist.2)

The local APFS regression exercises immutable evidence across attempts,
an atomic exchange that replaces a child directory with a same-named file
while restoring the parent's mtime, a loss of list permission, and rejection
of a replaced or symlinked root. The full `watch` package passed with the
race detector.

| 512 seeded shallow roots | Median scan | Range | Median allocated bytes per scan |
| --- | ---: | ---: | ---: |
| Existing proof | 41.14 ms | 40.69–41.68 ms | 4,782,361 |
| Directory generation proof | 25.84 ms | 25.75–26.01 ms | 1,484,430 |

Each arm used four eight-iteration samples. Apply only the benchmark file
from the prototype patch to the control, and the full patch to the candidate.
Run `BenchmarkScanReuseSeededShallowRoots` with `-benchtime=8x -count=2
-benchmem` in alternating order.

Two alternating product blocks compared the prototype against `f8d0d6a`
with five active saved-file MCP clients. Each arm verified 80 pairs and
reported 31 external observations per trial, including startup. Both arms
used the same SDK, backend, corpus, and oracle, and settled for 20 seconds
before the physical-footprint sample.

| Metric | Bulk proof control | Shallow generation proof |
| --- | ---: | ---: |
| Warm pair p50 | 486.1 ms | 315.0 ms |
| Observed warm pair p95 | 539.9 ms | 375.9 ms |
| Warm pair range | 352.6–560.8 ms | 278.7–405.4 ms |
| Median warm burst wall time | 3.968 s | 2.617 s |
| Median warm burst CPU | 18.59 s | 15.76 s |
| Steady process-tree footprint, range of trial snapshots | 464–535 MiB | 718–873 MiB |
| Peak process-tree footprint, range of trial peaks | 852–1,003 MiB | 927–958 MiB |

The candidate reduced warm p50 by 35.2%, observed p95 by 30.4%, and median
warm CPU by 15.2%. Steady footprint rose in both blocks. Peak ranges
overlap. The cause of the steady-footprint increase remains unverified.

The [raw study](../research/performance-evidence/darwin-shallow-generation-study.json.gz)
contains the normalized post-bulk trace, eight microbenchmark samples, and
four oracle-verified timing trials. Reproduce the product comparison with
the previous five-worktree sampler and arguments, building the control at
`f8d0d6a` and applying the shallow-generation patch for the candidate.

### Direct gopls controls with shallow generations

A separate local pilot ran independent gopls, the generation candidate, and
shared gopls in that order. Five clients and worktrees remained active
in every mode. All 120 warm pairs matched the independent oracle. The
candidate had zero native sessions, and both direct modes used the same
pinned gopls binary. All measurements fit the 18 GiB process-tree guard.

| Mode | Warm p50 | Observed p95 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Five independent gopls processes | 222.0 ms | 540.0 ms | 119.62 s | 9.77 s | 12,514 MiB | 12,514 MiB | 10 |
| Indexed goplsd with shallow generations | 286.4 ms | 359.0 ms | 60.01 s | 15.39 s | 466 MiB | 857 MiB | 6 |
| One shared gopls daemon | 101.4 ms | 216.1 ms | 132.88 s | 6.00 s | 8,803 MiB | 8,803 MiB | 2 |

The indexed steady footprint was 96.3% below independent gopls and 94.7%
below shared gopls. Its observed p95 was 33.5% below the independent mode.
Its warm median was 1.29× the independent mode and 2.82× the shared mode.
The pilot used one trial per mode and measured the full process tree.

The [direct pilot samples](../research/performance-evidence/darwin-shallow-generation-direct-pilot.json.gz)
record the three cells. Use the same command and guarded Darwin sampler as
the previous direct pilot, selecting the generation candidate binary and
the same three arms in order. Separate local service tests exercised
worktree isolation, external module edits, and native unsaved-editor isolation.

## Git revalidation for a bound worktree

An instrumented run of `ced11fe` verified 40 warm definition/reference
pairs across five active indexed MCP clients. Discovery ran three Git
commands per pair. Its three subprocesses have separate spans in the trace.

| Traced operation | Observations | Median | Range |
| --- | ---: | ---: | ---: |
| Full worktree binding | 40 | 70.30 ms | 50.99–101.92 ms |
| Worktree discovery | 40 | 60.72 ms | 43.42–86.31 ms |
| Resolve the registered common directory | 40 | 15.61 ms | 11.63–22.64 ms |
| List worktrees | 40 | 21.99 ms | 14.46–31.84 ms |
| Verify selected checkout membership | 40 | 20.23 ms | 11.58–47.70 ms |
| External proof including queue | 40 | 216.08 ms | 177.55–308.10 ms |
| Checkout scan | 40 | 114.97 ms | 34.73–166.81 ms |

The separate trace run uses the ordinary instrumentation patches and the
[Git command probes](../research/goplsd-patches/darwin-git-command-trace.patch).
The trace measures stages and includes instrumentation overhead. The
timing trials use uninstrumented builds.

### Qualification and an in-flight metadata change

For a bound ordinary APFS registration, the candidate checks the registered
main `.git` incarnation and the absence of a common-directory override. It
then runs the live NUL-delimited listing and grouped selected-checkout
membership command concurrently. A successful result still requires the
ordinary scope selection and physical checkout identity. Nested results,
moved paths, overrides, and unsupported layouts use ordinary discovery.
Both child operations inherit the request context, and the request joins
them before checking the result. [Git worktree layout and listing](https://git-scm.com/docs/git-worktree)

The [first prototype](../research/goplsd-patches/darwin-git-overlap-pilot.patch)
reduced five-worktree warm p50 from 327.6 to 297.9 ms, p95 from 395.6 to
345.0 ms, and median warm CPU from 17.14 to 15.43 s. Each arm verified 80
pairs. The [pilot data](../research/performance-evidence/darwin-git-overlap-pilot.json.gz)
retain those runs and their trace.

A deterministic regression rewrites and restores the linked `.git` marker
after the membership command, then performs the listing. Restoring mtime
leaves the marker's change time altered. The initial prototype accepted
the overlapping observations without a fresh ordinary discovery. The
[strengthened candidate](../research/goplsd-patches/darwin-git-anchor-proof.patch)
compares the linked `.git`, `gitdir`, and `commondir` metadata across both
commands. The regression verifies the fallback on a changed marker. The
candidate restricts this path to qualified APFS metadata on one device.
The workspace race suite also exercises linked and nested checkouts, moves,
and cancellation that joins both Git reads.

Four five-iteration samples per arm used the existing retained-binding
benchmark on a single main checkout. The guarded version took 20.12 ms
median (20.05–20.74 ms), compared with 43.93 ms (42.49–46.90 ms) for the
control. Both arms ran zero Go commands during revalidation. The synthetic
workload exercises main-checkout routing. The five-worktree product trial
also exercises linked metadata fences.

Two alternating product blocks compared the guarded version against
`ced11fe` with five active indexed MCP clients on the same corpus and oracle.
Each arm verified 80 pairs and reported 31 external observations per trial,
including startup. The physical-footprint sample followed 20 seconds of
settle time.

| Metric | Existing binding | Guarded overlapping Git reads |
| --- | ---: | ---: |
| Warm pair p50 | 326.4 ms | 302.7 ms |
| Observed warm pair p95 | 394.5 ms | 355.0 ms |
| Warm pair range | 293.6–398.5 ms | 249.8–363.4 ms |
| Median warm burst wall time | 2.718 s | 2.463 s |
| Median warm burst CPU | 17.42 s | 15.45 s |
| Steady process-tree footprint, range of trial snapshots | 659–726 MiB | 511–755 MiB |
| Peak process-tree footprint, range of trial peaks | 874–916 MiB | 855–963 MiB |

Warm p50 fell 7.3%, observed p95 fell 10.0%, and median warm CPU fell 11.3%.
Both blocks improved on all three measures. The footprint ranges overlap.

A separate instrumented run of the guarded candidate verified 40 pairs.
It recorded 40 worktree listings, 40 selected-checkout membership commands,
and zero separate common-directory commands. The baseline trace recorded
120 commands across the same three categories. Full binding p50 moved
from 70.30 to 40.22 ms, and discovery p50 moved from 60.72 to 30.24 ms.
The guarded trace recorded 252.00 ms median for the full external proof
and 126.40 ms for the checkout scan. These are isolated stage observations
from one trace per build.

The [raw study](../research/performance-evidence/darwin-git-anchor-study.json.gz)
retains the guarded trials and the main-checkout benchmark samples. Build
`ced11fe` with and without the candidate patch using `go build -trimpath
-buildvcs=false ./cmd/goplsd`. Repeat the saved-file `indexed-batch` workload
with `--contexts 5 --repeats 1 --rounds 8 --extended --smoke
--memory-settle-seconds 20`, reversing order in the second block. The
microbenchmark uses `BenchmarkRevalidateIndexedResolution/retained-evidence`
with `-benchtime=5x -count=2 -benchmem` in alternating order.

For the guarded trace, apply the ordinary instrumentation excluding
`internal/workspace/revalidate.go`, then apply the Git command probes and
the [guarded binding probes](../research/goplsd-patches/darwin-guarded-git-routing-trace.patch).
Use the same five clients and saved-file arm with `--trace-log`.

### Direct gopls controls with guarded Git reads

A local pilot ran independent gopls, the guarded candidate, and shared
gopls in that order. Five clients and worktrees remained active in each
mode, and all 120 warm pairs matched the independent oracle. The indexed
arm opened zero native sessions. The direct modes used its pinned backend
binary and ran inside the same 18 GiB process-tree guard.

| Mode | Warm p50 | Observed p95 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Five independent gopls processes | 144.3 ms | 244.7 ms | 121.02 s | 7.03 s | 12,037 MiB | 12,172 MiB | 10 |
| Indexed goplsd with guarded Git reads | 299.2 ms | 352.0 ms | 60.30 s | 15.44 s | 762 MiB | 898 MiB | 6 |
| One shared gopls daemon | 144.2 ms | 588.6 ms | 122.80 s | 10.56 s | 8,777 MiB | 8,786 MiB | 2 |

The indexed steady footprint was 93.7% below independent gopls and 91.3%
below shared gopls. Both direct modes returned faster medians. The indexed
p95 was between the two native p95 samples. The previous direct pilot on
the same fixture recorded 540.0 ms for independent gopls and 216.1 ms for
shared gopls. The one-trial native tail measurements vary across pilots.

The [direct pilot samples](../research/performance-evidence/darwin-git-anchor-direct-pilot.json.gz)
record the three cells. Rerun the previous direct pilot with the guarded
candidate binary. Separate local service tests exercised linked-worktree
isolation, changes in external modules, and native unsaved-editor isolation.

## APFS bulk verification of shallow files

### Where the remaining scan time goes

A separate profiled trial used the guarded Git build at `946166e`. Five
saved-file clients verified 40 pairs with 16 fresh external observations.
Eight observations served one request each and eight served four each.
The median request waited 146.22 ms for its external observation to start.
The observation itself took 158.48 ms median, including 82.12 ms inside the
external file workers. Full external proof took 266.77 ms median. Checkout
proof took 127.87 ms and index lookup took 0.99 ms. Individual medians have
different denominators and phases overlap.

The CPU profile covered startup and the warm burst. Of 30.26 sampled CPU
seconds, 8.92 s were tagged as checkout work and 6.52 s as external work.
Within the external work, `(*reuseParentCache).validateFile` accounted for
2.32 cumulative CPU seconds and the existing bulk directory matcher for
0.12 s. The existing matcher covered leaves in deep trees, while selected
files under shallow directories were scheduled as standalone roots.

| Minimum eligible files per shallow directory | Eligible files covered | Directories |
| --- | ---: | ---: |
| 1 | 13,646 | 1,213 |
| 3 | 12,947 | 764 |
| 5 | 12,219 | 551 |
| 8 | 11,358 | 403 |
| 12 | 10,203 | 279 |

These counts come from each observed manifest. Eligibility requires a
standalone regular file with a usable reuse identity whose parent is a
bound shallow root. Files can still fall back to scalar verification.

### Grouped verification experiment

The two-stream prototype groups between 5 and 2,048 eligible files in a shallow directory. A worker
proves selected files with two APFS `getattrlistbulk` passes. It compares
file type, mode, device, inode, birth time, size, mtime, and a nonzero file
generation. A missing, changed, or duplicate target record or an unsupported
filesystem sends the work back through the scalar path. The shallow name
and directory identity checks still establish membership. The explicit-file,
Go-provider, and pinned-root fences still run. [Two-stream patch](../research/goplsd-patches/darwin-shallow-bulk.patch) [Darwin bulk attribute ABI](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlistbulk.2)

The APFS regression exercises group dispatch, zero hashing on unchanged
files, a new source discovered by the membership fence, an unqualified
counter while a writable shared mapping is open, and an external hard-link
write that preserves size and mtime. The full `watch` package passed with
the race detector.

| Scan of 128 shallow directories with 16 retained files each | Median | Range | Bytes allocated per scan | Allocations per scan |
| --- | ---: | ---: | ---: | ---: |
| Scalar control | 9.14 ms | 8.98–9.75 ms | 1,970,854 | 17,908 |
| Two-stream bulk | 8.83 ms | 8.40–9.33 ms | 825,886 | 7,567 |

Each arm used four eight-iteration samples. Timing ranges overlap, while
median allocated bytes dropped 58.1% and median allocations dropped 57.7%.

Two alternating product blocks exercised five active indexed MCP clients
and verified 80 warm pairs per build. Both builds reported 31 external
observations per trial, including startup, and zero native sessions. The
full process tree was sampled after 20 seconds of settle time.

| Metric | Guarded Git control | Two-stream bulk |
| --- | ---: | ---: |
| Warm pair p50 | 348.1 ms | 288.6 ms |
| Observed warm pair p95 | 497.0 ms | 339.4 ms |
| Warm pair range | 277.2–534.1 ms | 242.6–345.5 ms |
| Median warm burst wall time | 2.919 s | 2.366 s |
| Median warm burst CPU | 16.24 s | 14.41 s |
| Steady process-tree footprint, range of trial snapshots | 473–786 MiB | 484–541 MiB |
| Peak process-tree footprint, range of trial peaks | 916–1,043 MiB | 931–988 MiB |

Warm p50 fell 17.1%, observed p95 fell 31.7%, and median warm CPU fell
11.3%. Both blocks improved on all three measures. Steady and peak
footprint ranges overlap.

The study data contains the normalized trace, scan benchmarks, and
oracle-verified trial samples with executable hashes. [Raw study](../research/performance-evidence/darwin-shallow-bulk-study.json.gz)

Build the control at `946166e` and the
prototype with `go build -trimpath -buildvcs=false ./cmd/goplsd`. Apply the
benchmark file to both trees and run `BenchmarkScanReuseGroupedShallowFiles`
with `-benchtime=8x -count=2 -benchmem`, reversing the order in the second
block. Repeat the product run with the pinned Darwin sampler, using the
saved `indexed-batch` workload with `--contexts 5 --repeats 1 --rounds 8
--extended --smoke --memory-settle-seconds 20`. For the attribution trial,
apply the guarded Git trace stack followed by the coverage probe. Then
rerun with `--trace-log` and `--profiles`. [Coverage probe](../research/goplsd-patches/darwin-shallow-bulk-coverage.patch)

### Rewinding one directory stream

The second prototype opens a single stream, checks its filesystem once, and
seeks back to offset zero between independent bulk passes. It also reuses
the known basename when recording matched entries. A native test reads to
EOF, changes a selected file through a hard link with the same mtime, and
confirms that a rewound pass rejects the old proof. The full `watch` race
suite passed on this variant. [Rewind patch](../research/goplsd-patches/darwin-shallow-bulk-rewind.patch)

| Metric | Open twice | Rewind once |
| --- | ---: | ---: |
| Median synthetic scan | 8.72 ms | 8.32 ms |
| Synthetic scan range | 8.63–8.97 ms | 8.15–8.61 ms |
| Median synthetic bytes allocated per scan | 826,479 | 728,628 |
| Median synthetic allocations per scan | 7,568 | 2,704 |
| Warm pair p50 across both product blocks | 279.6 ms | 340.7 ms |
| Observed warm pair p95 | 341.8 ms | 429.4 ms |
| Warm pair p50, block 1 | 279.1 ms | 395.8 ms |
| Warm pair p50, block 2 | 287.7 ms | 292.7 ms |
| Median warm burst CPU | 14.66 s | 14.48 s |

Both product arms verified 80 pairs and reported 31 external observations
per trial. The planned promotion gate required at least 3% lower warm p50
and at most 3% higher warm CPU in each block. The rewind variant saved
allocations in the microbenchmark and missed the latency gate in both
product blocks. The first block accounts for most of the latency gap, and
its cause remains unverified. Carry forward the two-stream implementation.
The raw study contains both alternating comparisons. Reproduce the second
comparison with the same arguments, using the two-stream build as control.

### Direct gopls controls with shallow file groups

One local arm64 macOS pilot ran five independent gopls processes, the
indexed two-stream build, and one shared gopls daemon in that order. Five
clients and worktrees remained active in each mode. All 120 saved-file
pairs matched the independent oracle. The direct modes used the same
pinned backend binary. The indexed workload opened zero native sessions.
All three modes completed within the 18 GiB process-tree guard.

| Mode | Warm p50 | Observed p95 | Attach p50 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Five independent gopls processes | 191.9 ms | 410.6 ms | 5.512 s | 122.11 s | 9.01 s | 13,055 MiB | 13,209 MiB | 10 |
| Indexed goplsd with shallow file groups | 301.5 ms | 349.4 ms | 4.891 s | 58.85 s | 14.86 s | 824 MiB | 973 MiB | 6 |
| One shared gopls daemon | 142.0 ms | 231.4 ms | 6.145 s | 129.75 s | 7.55 s | 9,261 MiB | 9,262 MiB | 2 |

Indexed goplsd used 93.7% less steady footprint than separate processes
and 91.1% less than shared gopls. Attach CPU fell 51.8% and 54.6%,
respectively. Its warm median remained 1.57× and 2.12× higher. Its
observed p95 was 14.9% below independent gopls and 51.0% above shared gopls.
Warm CPU exceeded both direct modes. Each result comes from one trial of
40 pairs per mode. Attach includes the first verified pairs. The process
counts and Darwin physical-footprint samples cover the product tree.
The memory result applies to this saved-file indexed MCP workload.

Repeat the same five-worktree command with the two-stream binary and the
18 GiB sampler guard. Run `independent-gopls`, `indexed-batch`, and
`shared-gopls` in that order. The pinned SDK is Go 1.27.4. The raw samples
include the SDK, backend, broker, harness, and oracle provenance. [Direct pilot samples](../research/performance-evidence/darwin-shallow-bulk-direct-pilot.json.gz) [Sampler guard](../research/goplsd-patches/darwin-local-footprint-guard.patch)
### Candidate verification

The two-stream review commit reproduced the measured Darwin executable
byte for byte. The `watch` race tests and service checks for divergent
worktrees, external module edits, and native editor overlays passed locally.
The watch tests cross-compiled for Linux arm64 and Windows amd64. The pinned
lint pass reported the same six pre-existing findings against the control
and candidate. Formatting, policy, quicktest lint, and lint justification
checks passed. [Review commit](https://github.com/go-extras/goplsd/commit/9445a0541e7c65e51ff47768b40df3c5cc4d7dff)

### Next attribution check

In the guarded control trace, the last of the four requests assigned to the
second observation reached the external proof a median of 80.53 ms after
the first observation started across eight warm bursts (23.52–119.86 ms).
The first observation had already started collecting evidence when those
requests arrived. Inviting them into that observation would change the
freshness contract. The next experiment will test whether an already-bound
request can register intent earlier while routing and checkout work overlap.
It must validate the exact context and index epoch before consuming evidence
and fall back after any binding change or cancellation. Compare external
observations per burst, queue time, CPU, and end-to-end p50 for both one and
five active clients. Include a dependency write between request arrivals
and compare with independent gopls.

## Sharing a live dependency scan after routing

The guarded Git trace in the preceding study found that a first caller used
one scan and four peers used a second scan in every five-client burst. The
peers entered dependency verification after doing their individual routing
work. A caller can register earlier, before Git and SDK checks, while its
published generation and dependency scope are known.

The prototype records time, lease, identity, and sequence before routing.
Once binding and request admission succeed, the indexed tool reads the
published generation. Its external proof can join an active scan that began
after the registration if the lease, generation, and sequence still match.
The checkout still gets its own fresh observation, and the manager checks
the published generation before delivery. A retry or a changed binding uses
ordinary observation. Registration stores a request-local value. The scan
worker owns the batch and shares it only while it is active. [Source patch](../research/goplsd-patches/darwin-early-external.patch)

The scheduling regression records one caller before a scan and another
after a dependency changes during the scan. The early caller shares the
live scan even when its original caller cancels. The later caller sees the
new evidence. A subsequent call using an old registration still requests
fresh evidence. A separate manager regression binds the registration to one
lease, generation, and sequence.

### Five active worktrees

Two alternating local macOS arm64 blocks compared the routing prototype with
the two-stream APFS build at `9445a05`. Each verified 80 warm definition and
reference pairs from five active saved-file MCP clients. Both used the same
pinned Go 1.27.4 SDK, backend, fixture, and oracle. The sampler took steady
physical-footprint readings after 20 seconds of settle time.

| Metric | Two-stream APFS control | Earlier registration |
| --- | ---: | ---: |
| Warm pair p50 | 315.4 ms | 253.5 ms |
| Observed warm pair p95 | 367.7 ms | 306.8 ms |
| Warm pair range | 265.5–377.8 ms | 235.8–307.4 ms |
| Median warm burst wall time | 2.560 s | 2.052 s |
| Median warm burst CPU | 17.05 s | 13.79 s |
| External observations per trial, including attach | 31 | 23 |
| Median attach CPU | 59.58 s | 61.04 s |
| Steady process-tree footprint, range of trial snapshots | 450–538 MiB | 506–511 MiB |
| Peak process-tree footprint, range of trial peaks | 885–972 MiB | 911–996 MiB |

Warm p50 fell 19.6%, observed p95 fell 16.6%, and median warm CPU fell
19.2%. Both blocks improved on all three measures. The candidate removed
eight external observations per trial. Steady and peak footprint ranges
overlap. The median startup CPU rose 2.4% across these two trials per arm.

Build `9445a05` as the control, apply the prototype patch for the candidate,
and use `go build -trimpath -buildvcs=false ./cmd/goplsd` for both. Rerun the
Darwin sampler over the saved `indexed-batch` workload with `--contexts 5
--repeats 1 --rounds 8 --extended --smoke --memory-settle-seconds 20` in each
cell. Reverse execution order in the second block.

### What the live scan covered

A separate instrumented candidate trial verified 40 warm pairs. It ran eight
external scans. Eight requests started work and 32 joined the active scan
after routing. Registration-to-join time for the 32 peers was 48.49 ms median
(34.01–94.65 ms).

| Traced warm operation | Observations | Median | Range |
| --- | ---: | ---: | ---: |
| External scan | 8 | 206.45 ms | 199.96–212.60 ms |
| Time spent in external proof per request | 40 | 196.44 ms | 141.31–213.03 ms |
| Checkout proof | 40 | 157.28 ms | 110.94–177.70 ms |
| Binding check | 40 | 38.65 ms | 27.68–87.45 ms |
| Index lookup | 40 | 1.10 ms | 0.45–4.69 ms |

A joining request enters the proof while its shared scan is already running.
The stage distributions have different sample counts and can overlap. This
trace has its own trial and binary, separate from the timing comparisons.

To reproduce, start with the prototype, apply the external observation
probes excluding `internal/workspace/revalidate.go` and
`internal/manager/lease.go`, then apply the Git command and guarded binding
probes. Apply the registration trace probe last and run one five-worktree
trial with `--trace-log`. [External observation probes](../research/goplsd-patches/darwin-external-coalescing-trace.patch) [Git command probes](../research/goplsd-patches/darwin-git-command-trace.patch) [Guarded binding probes](../research/goplsd-patches/darwin-guarded-git-routing-trace.patch) [Registration probe](../research/goplsd-patches/darwin-early-external-trace.patch)

### One active worktree

With one client issuing serial queries, each build made 23 external
observations across attach and 20 warm pairs. All answers matched the same
oracle. A single trial per build gives the scale of ordinary request cost
when there are no peers to join.

| Metric | Two-stream APFS control | Earlier registration |
| --- | ---: | ---: |
| Warm pair p50 | 117.1 ms | 111.3 ms |
| Observed warm pair p95 | 123.5 ms | 118.9 ms |
| Warm pair range | 113.2–123.9 ms | 107.9–171.7 ms |
| Warm burst CPU | 7.12 s | 6.68 s |
| External observations per trial, including attach | 23 | 23 |

The single-client pair keeps the scan count constant and has one candidate
sample above the control's range. Repeat the previous uninstrumented
comparison with `--contexts 1 --rounds 20`. [Raw timing and trace samples](../research/performance-evidence/darwin-early-external-study.json.gz)

### Direct gopls controls with earlier registration

A separate local macOS arm64 pilot ran the five independent processes, the
indexed candidate, and the shared daemon in that order. Five clients and
worktrees remained active in each mode. All 120 saved-file definition and
reference pairs matched the same oracle. The direct modes used the same
pinned backend binary as the candidate's configured backend. The indexed
test opened zero native sessions. All three modes completed within the
18 GiB process-tree guard.

| Mode | Warm p50 | Observed p95 | Attach p50 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Five independent gopls processes | 116.7 ms | 266.3 ms | 5.928 s | 128.74 s | 6.67 s | 12,543 MiB | 12,543 MiB | 10 |
| Indexed goplsd with earlier registration | 240.8 ms | 244.8 ms | 4.810 s | 58.98 s | 14.26 s | 904 MiB | 989 MiB | 6 |
| One shared gopls daemon | 177.6 ms | 243.7 ms | 5.124 s | 124.39 s | 8.92 s | 8,942 MiB | 8,942 MiB | 2 |

Indexed goplsd used 92.8% less steady footprint than the separate processes
and 89.9% less than shared gopls. Attach CPU fell 54.2% and 52.6%,
respectively. Its warm median was 2.06× and 1.36× higher and its warm CPU
was higher in both comparisons. Observed p95 was 8.1% lower than independent
gopls and within 1.1 ms of shared gopls. Each mode contributed one trial
of 40 warm pairs. Attach includes the first verified pairs. Darwin physical
footprint covers the process tree for the saved-file MCP workload.

Use the same five-worktree sampler and arguments, selecting `independent-gopls`,
`indexed-batch`, and `shared-gopls` in that order under the 18 GiB guard.
The raw samples retain executable, harness, backend, and oracle provenance.
[Direct pilot samples](../research/performance-evidence/darwin-early-external-direct-pilot.json.gz) [Sampler guard](../research/goplsd-patches/darwin-local-footprint-guard.patch)

### Candidate verification

The review commit reproduced the measured Darwin executable byte for byte.
The `watch`, manager, and semantic-index race suites passed on macOS, along
with service checks for divergent worktrees, external module edits, and
native editor overlays. The command built for Linux arm64 and Windows
amd64. The pinned full lint pass reported the same six pre-existing findings
against the control and candidate. Formatting, policy, quicktest lint, and
lint justification checks passed. [Review commit](https://github.com/go-extras/goplsd/commit/535fc23362193454de1e720114ab5d92e6f1026b)

### Remaining cost inside the scan

A subsequent local tracing trial instrumented each validation phase on the
same candidate. All 40 warm pairs matched the oracle. The eight external
scans took 206.50 ms median and the 40 checkout scans took 159.65 ms median.

| Traced operation | Observations | Median | Range |
| --- | ---: | ---: | ---: |
| Checkout file workers | 40 | 155.59 ms | 107.78–171.80 ms |
| External file workers | 8 | 102.70 ms | 67.67–110.77 ms |
| External first shallow membership pass | 8 | 52.31 ms | 31.21–80.74 ms |
| External second shallow membership pass | 8 | 13.05 ms | 12.60–16.24 ms |
| External first explicit path check | 8 | 17.30 ms | 7.44–25.22 ms |
| External final root checks | 8 | 14.73 ms | 14.55–15.38 ms |
| External alternate Go-provider presence | 8 | 0.28 ms | 0.26–0.31 ms |

Across the eight external scans, the combined membership passes took
66.29 ms median (44.65–93.33 ms). The file-worker phase contributes most of
the checkout scan and is also the largest external phase. Prioritize syscall
and allocation attribution inside those workers. For the first external
membership pass, test whether groups of sibling directories can share
metadata syscalls while retaining both membership passes and the pinned
path and access checks. The provider-presence check contributes less than
one millisecond in this trial.

Apply the phase probe on top of the preceding trace stack and run the same
five-worktree workload. The diagnostic uses an instrumented executable;
read timing comparisons from the uninstrumented trials above. [Phase probe](../research/goplsd-patches/darwin-early-external-phase-trace.patch) [Raw phase trace](../research/performance-evidence/darwin-early-external-phases.json.gz)

## Opening APFS leaf streams directly

### Checkout worker profile

An instrumented build of `535fc23` verified 40 pairs over five active
worktrees. Across 40 checkout scans, workers proved a mean of 6,882 files
through bulk reads in 249 directories per scan. Another 2,488 files per scan
used the individual generation proof. Those worker counters reported zero
hash-only files. Actual bulk acceptance was slightly below eligible coverage.
The external scope also used the separately retained shallow-file groups.

The CPU profile includes startup and the warm burst. It sampled 30.39 CPU
seconds in total. The checkout label accounted for 10.65 s, including 10.44 s
at syscall entry points. `OpenDirectory` accounted for 3.67 cumulative CPU
seconds in the checkout scope. The existing bulk matcher accounted for
2.28 s and `validateDirectory` for 2.61 s. Cumulative categories can overlap.
The worker probe records counts once per worker. Apply it after the earlier
registration and phase probes. Use both `--trace-log` and `--profiles`,
then inspect `go tool pprof -top -tagfocus='proof_scope=checkout'` for
attribution. [Worker probe](../research/goplsd-patches/darwin-bulk-leaf-worker-trace.patch)

### Threshold and stream diagnostics

The first screen varied the minimum number of files per directory for bulk
verification. It ran the existing single-checkout benchmark and a new
benchmark that observes five prepared worktrees concurrently on the same
Mac. Each benchmark had four five-iteration samples per arm. The fixture
with a single checkout selected 10,611 entries. The five-worktree benchmark
checked the retained revision for each tree and required zero hashed bytes.

| Minimum files for bulk verification | Eligible checkout files | Single checkout median | Five-worktree median | Five-worktree median bytes allocated per operation |
| --- | ---: | ---: | ---: | ---: |
| 8 | 6,910 | 39.81 ms | 169.23 ms | 32,982,156 |
| 5 | 7,657 | 37.20 ms | 163.52 ms | 29,008,225 |
| 3 | 8,521 | 40.00 ms | 169.05 ms | 23,494,675 |
| 2 | 9,169 | 36.87 ms | 171.57 ms | 18,251,543 |

Bulk reads for two and three files lowered heap traffic. The five-worktree
latency data favored setting the threshold to five for the next screen.
The following screen also tested using two directory-only streams opened
within the already anchored parent for an eligible directory with a flat
set of files. Each stream must refer to the observed directory and supply
qualified APFS records. Pathname checks bracket the two reads. The existing
recursive and scalar paths handle unsupported scopes. A filesystem mismatch
after the first proof rejects the attempt.

| Variant | Single checkout median | Five-worktree median | Five-worktree range | Median allocations per five-worktree operation |
| --- | ---: | ---: | ---: | ---: |
| Original streams, threshold 8 | 37.79 ms | 160.75 ms | 160.47–161.67 ms | 359,221 |
| Direct leaf streams, threshold 8 | 36.74 ms | 151.57 ms | 150.98–152.01 ms | 349,494 |
| Original streams, threshold 5 | 36.99 ms | 160.30 ms | 159.73–162.01 ms | 328,631 |
| Direct leaf streams, threshold 5 | 35.07 ms | 144.56 ms | 141.80–146.07 ms | 313,692 |

The combined variant lowered the concurrent median 10.1%. The direct
stream change contributed most of the difference when measured at the
original threshold. The threshold alone had a smaller effect in this
second screen. The native regression verifies the direct path at the new
cutoff and rejects a same-size hard-link write with restored mtime,
replacement with a FIFO, and a symlink outside the authority. The `watch`
race suite and focused native MCP and editor tests passed. [Candidate patch](../research/goplsd-patches/darwin-bulk-leaf-streams.patch)

To repeat the screen, apply the benchmark file from the patch to each
build and set `GOPLSD_WATCH_BENCH_ROOT` to one prepared worktree and
`GOPLSD_WATCH_BENCH_WORKTREES` to the path list of five prepared worktrees.
Vary `bulkMinFiles` for each stated arm. Run
`BenchmarkScanExistingTreeReuse` and `BenchmarkScanExistingWorktreesReuse`
with `-benchtime=5x -count=2 -benchmem`, reversing the order in the second
block. The existing-tree benchmark and the concurrent benchmark used the
same hardware and filesystem conditions throughout both screens.

### Five active MCP worktrees

Two alternating uninstrumented blocks compared the combined direct-stream
candidate with `535fc23`. Each build verified 80 warm saved-file pairs
against the same oracle and pinned Go SDK and backend. Both retained five
active clients, each on a separate worktree. The sampler took steady
physical-footprint readings after 20 seconds of settle time.

| Metric | Baseline | Direct leaf streams and threshold 5 |
| --- | ---: | ---: |
| Warm pair p50 | 276.1 ms | 226.7 ms |
| Observed warm pair p95 | 282.5 ms | 366.1 ms |
| Warm pair range | 265.2–282.9 ms | 219.6–367.0 ms |
| Median warm burst wall time | 2.222 s | 1.929 s |
| Median warm burst CPU | 16.37 s | 13.15 s |
| External observations per trial, including attach | 23 | 23 |
| Steady process-tree footprint, range of trial snapshots | 449–481 MiB | 626–849 MiB |
| Peak process-tree footprint, range of trial peaks | 940–1,026 MiB | 871–938 MiB |

Warm p50 fell 17.9% and median warm CPU fell 19.7%. Both blocks improved on
those two metrics. The short-series pooled p95 increased 29.6%. All five
clients in the third round of the first candidate trial took 366–367 ms.
The reverse block reported an observed p95 of 240.7 ms for the candidate and
282.6 ms for the control. Retain the slow round in the summary and raw
samples. The cause of the delay is unverified. The candidate's broker had
higher steady footprint in both short blocks, while the peak was smaller.
Each arm reported the same external counts, reused external bytes, and
checkout inventory scan counts. This trace-free timing run gives no causal
attribution for the steady footprint difference.

Build both binaries with `go build -trimpath -buildvcs=false ./cmd/goplsd`.
Use the saved `indexed-batch` workload with `--contexts 5 --rounds 8
--repeats 1 --extended --smoke --memory-settle-seconds 20`. Reverse the
order in the second block.

### Forty warm rounds per build

A separate longer pair used one trial per build with 40 warm rounds and
five clients. Each build verified 200 pairs. The candidate ran first. The
observed p95 summarizes 200 query pairs, with five correlated observations
per round. The p95 across 40 round maxima rounded to the same values.

| Metric | Baseline | Direct leaf streams and threshold 5 |
| --- | ---: | ---: |
| Warm pair p50 | 281.4 ms | 227.4 ms |
| Observed warm pair p95 | 313.7 ms | 255.7 ms |
| Warm pair range | 263.6–400.8 ms | 218.5–282.2 ms |
| Warm burst wall time | 11.602 s | 9.275 s |
| Warm burst CPU | 78.57 s | 65.22 s |
| External observations including attach | 55 | 55 |
| Steady process-tree footprint | 609 MiB | 825 MiB |
| Sampled peak | 977 MiB | 895 MiB |

The 40-round repeat gave 19.2% lower p50, 18.5% lower observed p95, and
17.0% lower warm CPU. Its slowest candidate round stayed below the 367 ms
observed in the short series. Each build contributed one independent run
to the longer comparison. The steady sample again favored the baseline
while the sampled peak favored the candidate. Keep both memory phases in
the assessment. Repeat with `--rounds 40` and the same sampler, fixture,
and tools. [Raw timing, profile counts, and benchmark samples](../research/performance-evidence/darwin-bulk-leaf-streams-study.json.gz)

### Direct gopls controls with leaf streams

One local arm64 macOS pilot ran five independent gopls processes, the
indexed candidate, and one shared daemon in that order. Five clients and
worktrees remained active in each arm. All 120 saved-file definition and
reference pairs matched the same oracle. The direct modes used its pinned
backend binary. The indexed workload opened zero native sessions. All
three arms completed within the 18 GiB process-tree guard.

| Mode | Warm p50 | Observed p95 | Attach p50 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Five independent gopls processes | 205.3 ms | 423.7 ms | 6.668 s | 125.54 s | 9.87 s | 12,501 MiB | 12,755 MiB | 10 |
| Indexed goplsd with direct leaf streams | 229.6 ms | 239.5 ms | 5.123 s | 59.38 s | 12.80 s | 471 MiB | 907 MiB | 6 |
| One shared gopls daemon | 111.0 ms | 204.4 ms | 5.559 s | 131.32 s | 4.52 s | 9,157 MiB | 9,158 MiB | 2 |

Indexed goplsd used 96.2% less steady footprint than the separate processes
and 94.9% less than shared gopls in this pilot. Its median was 1.12× and
2.07× higher. Observed p95 was 43.5% lower than independent gopls and 17.2%
higher than shared gopls. Warm CPU exceeded both native modes. The indexed
footprint sampled 471 MiB in this run and varied across the separate A/B
runs. Each mode contributed one trial of 40 warm pairs. The process count
and footprint include launchers and other descendants. Attach includes
the first verified pairs. The memory result covers saved-file indexed MCP.

Run the same five-worktree sampler and arguments under the 18 GiB guard,
selecting `independent-gopls`, `indexed-batch`, and `shared-gopls` in that
order. The raw samples retain executable, harness, backend, and oracle
provenance. [Direct pilot samples](../research/performance-evidence/darwin-bulk-leaf-streams-direct-pilot.json.gz) [Sampler guard](../research/goplsd-patches/darwin-local-footprint-guard.patch)

### First correct answer after saving

One separate single-worktree trial per build saved the prepared function-body
edit after eight warm pairs. The baseline returned the first oracle-matching
answer in 377.7 ms and the candidate took 406.3 ms. Both answered on the first
attempt, retained their index epoch, ran two external observations, and
reported zero metadata jobs for the edit. The pair measures a 28.6 ms
increase for this candidate sample. A repeated edit series is needed to
attribute that difference. Reproduce with `--contexts 1 --rounds 8
--save-body`, keeping the remaining sampler arguments the same.

### Candidate verification

The review commit reproduced the measured Darwin executable byte for byte.
The `watch`, manager, and semantic-index race suites passed on macOS, along
with service checks for divergent worktrees, external module edits, and
native editor overlays. The command built for Linux arm64 and Windows
amd64. The pinned full lint pass reported the same six pre-existing findings
against the control and candidate. Formatting, policy, quicktest lint, and
lint justification checks passed. [Review commit](https://github.com/go-extras/goplsd/commit/173bc199d51bd3dc429df4c9ed675e02615b35f6)

This commit predates the subsequent Linux journal fixes. The later study
covers descendant mounts and an initial scan invalidated by a concurrent
event. [Linux qualification](#closing-linux-journal-coverage-gaps) [Descendant mount review](https://github.com/go-extras/goplsd/pull/69#discussion_r4747364721) [Invalidated first-scan review](https://github.com/go-extras/goplsd/pull/69#discussion_r4747364758)

### Go heap and physical footprint

A separate instrumented pair collected broker runtime counters after eight
warm rounds and after 20 and 40 seconds of idle time. Both trials verified
40 pairs. The probe reads counters from the ordinary status request outside
the timed workload. It takes no forced collection or release action.

| Broker measurement | Baseline after 20 s | Candidate after 20 s | Baseline after 40 s | Candidate after 40 s |
| --- | ---: | ---: | ---: | ---: |
| Darwin physical footprint | 768.0 MiB | 719.2 MiB | 774.4 MiB | 738.5 MiB |
| Go heap allocated | 199.4 MiB | 168.5 MiB | 200.4 MiB | 169.5 MiB |
| Go live heap at last GC | 151.9 MiB | 151.3 MiB | 151.9 MiB | 151.3 MiB |
| Idle Go heap pages minus released pages | 135.7 MiB | 153.2 MiB | 135.7 MiB | 153.2 MiB |
| Go runtime `Sys` minus `HeapReleased` | 449.5 MiB | 441.6 MiB | 450.5 MiB | 442.6 MiB |

The candidate had lower physical footprint than the control in this
pair. The control broker itself sampled 414–446 MiB in the short timing
blocks. The two builds retained about 152 MiB of live Go heap at their last
collection in the diagnostic pair. There were 66 GC cycles in each process
and no new cycle during the idle samples. Go runtime counters and Darwin's
physical footprint use different accounting. The pair leaves the cause of
the physical-footprint variation open and supports no consistent increase
in retained live Go heap from this change. Apply the memory probe to each
build and use its harness changes with the standard five-worktree sampler.
[Memory probe](../research/goplsd-patches/darwin-bulk-leaf-memory-probe.patch) [Diagnostic samples](../research/performance-evidence/darwin-bulk-leaf-memory-diagnostics.json.gz)

## Closing Linux journal coverage gaps

The candidate at `6287787` retains the saved-file fast path and closes the
Linux freshness and editor polling gaps raised during review. It checks the mount namespace
before reusing a covered journal. A bind mount can hide watched paths without
an inotify notification. The candidate uses one nonblocking poll of a dedicated
proc descriptor. The descriptor stays outside Go's runtime poller so an
unrelated poll cannot consume the mount notification. A mount and unmount
between requests still invalidate reuse. The watcher checks the filesystem of
traversed directories and opened files and keeps temporary read leases until
it verifies that the drain observed only its own opens. [Review commit](https://github.com/go-extras/goplsd/commit/628778745c57ff0c0f37547829c7127f21bb61cc) [Kernel mount notification implementation](https://raw.githubusercontent.com/gregkh/linux/v6.12.115/fs/proc_namespace.c) [Reviewed mount case](https://github.com/go-extras/goplsd/pull/69#discussion_r4747364721)

An event that invalidates a fully covered initial scan causes a new portable
scan from the preceding generation. The journal includes the parents of
explicit files, including filtered paths and missing files. Go-provider
entries that follow a symlink use a portable scan. The editor bounds initial
inotify traversal and rearming by total entries read. A failed rearm requests
reconciliation and retires the advisory source. `NotReady` on the first scan
also leaves the editor connected and the unsaved overlay intact. [Reviewed first-scan case](https://github.com/go-extras/goplsd/pull/69#discussion_r4747364758) [Reviewed traversal case](https://github.com/go-extras/goplsd/pull/69#discussion_r4747434369)

### Linux freshness proof cost

Linux arm64 ran in a local Apple Virtualization guest with two vCPUs, 1 GiB
RAM, no network, an Alpine 3.22.8 initramfs, and kernel `6.12.115-0-virt`.
The watch suite and the editor polling and refresh tests passed. The focused
watch suite also passed as an unprivileged guest user. Its four mount cases
require mount permission and passed as guest root. The remaining coverage
includes lost read leases, missing and existing explicit paths, Go-provider
aliases, an invalidated initial scan, and partial advisory rearming. The
qualified kernel path was exercised on tmpfs with regular-file bind mounts.

The microbenchmark retained one inventory under a 512-file fixture with
32 directories. The `read` workload resolves and reads one selected Go file
before each observation. Both variants performed one full scan during setup
and reused it throughout all measured iterations. Each row summarizes four
5,000-iteration samples per build in control, candidate, candidate, control
order. The numbers cover only the observer in this Linux guest.

| Workload | Control median and range | Candidate median and range | Added median time | Allocations per operation |
| --- | ---: | ---: | ---: | ---: |
| Unchanged inventory | 8.62 µs (8.38–8.67) | 9.76 µs (9.37–9.95) | 1.15 µs | 8 in both |
| After reading one file | 50.51 µs (50.02–51.14) | 53.00 µs (52.02–53.61) | 2.50 µs | 43 in both |

Use Go 1.27.4 on Linux and make the fixture accessible to and owned by the
benchmark user. Set `GOPLSD_WATCH_BENCH_ROOT` to the fixture and, for the
second row, `GOPLSD_WATCH_BENCH_QUERY` to one file inside it. Run `go test
./internal/watch -run '^$' -bench '^BenchmarkSnapshotObservationExistingTree$'
-benchtime 5000x -count 2` for each step in the alternating sequence. Repeat
the test suite on a disposable Linux host with mount privileges to exercise
namespace changes. [Raw Linux benchmark samples](../research/performance-evidence/local-linux-freshness-review.json.gz)

### Five active worktrees after the review changes

The Darwin sampler used a pinned Go 1.27.4 SDK and one backend binary. The
separate-process and shared-daemon modes used that binary directly. Each
arm retained five clients on five worktrees of the same prepared Go corpus.
The saved-file MCP arms ran with zero native sessions and backends. All six
trials completed within the 18 GiB process-tree guard and every warm definition
and reference pair matched the independent oracle. The direct modes contributed
one trial each and each goplsd build contributed two alternating trials. The
rows include 40 and 80 warm pairs per mode, respectively. A round contains
five correlated query pairs. The observed p95 describes this short sample.

| Mode | Verified warm pairs | Warm p50 | Observed p95 | Attach p50 | Attach CPU | Warm burst CPU | Steady footprint | Sampled peak | Steady processes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Five independent gopls processes | 40 | 140.9 ms | 324.3 ms | 5.323 s | 125.12 s | 7.33 s | 12,630 MiB | 12,808 MiB | 10 |
| One shared gopls daemon | 40 | 104.0 ms | 230.4 ms | 5.857 s | 127.51 s | 5.32 s | 8,512 MiB | 8,512 MiB | 2 |
| goplsd before Linux review changes | 80 | 256.7 ms | 270.6 ms | 4.960 s | 59.14 s | 15.46 s | 765 MiB | 930 MiB | 6 |
| goplsd after Linux review changes | 80 | 228.4 ms | 245.1 ms | 5.109 s | 59.06 s | 12.72 s | 479 MiB | 943 MiB | 6 |

Compared with the independent and shared gopls arms, the reviewed indexed
build used 96.2% and 94.4% less steady physical footprint. Its warm median
was 1.62× the independent mode and 2.20× the shared mode. Warm burst CPU was
1.73× and 2.39× higher, respectively. Attach includes the first verified pairs.
Attach CPU and warm burst CPU are process-tree totals. The memory sampler uses
physical footprint on macOS after 20 seconds of settling and records periodic
peaks. Across repeated modes, the CPU and footprint entries in the table are
medians of trial aggregates.

The Darwin file-proof implementation carried forward from the control. The
control trial medians were 254.8 and 264.5 ms. The candidate medians were
227.4 and 232.7 ms. The comparison does not isolate a cause for the Darwin
latency and steady-footprint differences between these two builds. It checks
that the reviewed build preserves saved-file behavior and the memory
advantage over direct gopls on this workload. The indexed workload
has a narrower scope than a full editor-backed LSP session. Reproduce with
`--contexts 5 --rounds 8 --extended --smoke --repeats 1 --memory-settle-seconds 20`
and the 18 GiB Darwin sampler. Use the independent, indexed control, indexed
candidate, shared, indexed candidate, indexed control order. [Raw Darwin samples](../research/performance-evidence/darwin-linux-freshness-review.json.gz) [Sampler guard](../research/goplsd-patches/darwin-local-footprint-guard.patch)

### Local qualification of the reviewed source

The source at `83b3ac7` rebuilt the measured macOS executable byte
for byte. The watch, editor, manager, and semantic-index race suites passed
on macOS, along with private-backend checks for divergent worktrees, external
module edits, and native editor overlays. The Linux guest passed its native
watch and editor checks. The command built for Linux arm64 and Windows amd64.
The pinned lint pass found the same six pre-existing findings in the control
and candidate for both Darwin and Linux. Repository policy, formatting,
quicktest, and lint justification checks passed.

One earlier manager race run failed a scan counter assertion. A canceled
checkout observer could finish after the test sampled the counter. The test
now joins the earlier observer before measuring the stale request and joins
any newly submitted observer before checking the result. The initial failure
did not recur in 35 full manager race runs on the control. The final candidate
passed the local gate after the test-only change. [Verified source](https://github.com/go-extras/goplsd/commit/83b3ac7d9d0bb2c848d6e578992ffd8ff104c277)

## Screening the APFS worker budget

A separate diagnostic changed only the maximum number of workers per
retained-snapshot observation. Filesystem authority, fingerprint comparisons,
and full-scan fallback stayed in the production path. The five-worktree
microbenchmark required identical revisions and zero hashed bytes. The
single-worktree probe selected 10,611 entries. The fixed cap influences the
subtree partitions and the number of workers handling them. Each cell has
four five-iteration samples. The cap sequence was 4, 2, 1, 8 and its reverse.

| Worker cap per observation | One checkout median (range) | Five concurrent checkout median (range) | Median bytes allocated per five-checkout pass |
| ---: | ---: | ---: | ---: |
| 1 | 76.19 ms (76.11–76.98) | 111.01 ms (106.19–115.97) | 26,948,574 |
| 2 | 44.93 ms (44.84–47.61) | 128.59 ms (127.00–130.68) | 27,789,240 |
| 4 | 30.29 ms (30.10–30.41) | 130.17 ms (129.81–130.72) | 29,004,982 |
| 8 | 28.74 ms (28.40–29.09) | 134.08 ms (133.37–134.76) | 33,138,584 |

A one-worker cap lowered the five-checkout median 14.7% and allocated 7.1%
fewer bytes. The same change made the single-checkout median 2.52× higher.
An eight-worker cap improved the single-checkout median 5.1% and raised the
five-checkout median 3.0%. The result identifies a tradeoff between latency
for one active observation and throughput under concurrency. It leaves the
relative effects of scheduler contention, directory partitioning, and I/O
unresolved. Treat the results as an isolated diagnostic before changing the
service's worker budget.

To reproduce, use the same `parallel_bench_test.go` from the directory stream
patch. Set `maximumParallelReuseWorkers` in `internal/watch/fast_reuse.go` for
each arm and run the existing-tree and existing-worktrees benchmarks with
`-benchtime=5x -count=2 -benchmem`, keeping the earlier fixture and reversing
arm order in the second block. [Raw worker-cap samples](../research/performance-evidence/darwin-apfs-worker-cap-screen.json.gz) [Concurrent benchmark](../research/goplsd-patches/darwin-bulk-leaf-streams.patch)

The preceding worker CPU profile attributed 0.06 of 30.39 CPU seconds to
`reuseRevision`, including its callees. That profile covers attach and the
warm burst on the earlier APFS build. Recomputing the revision is a visible
linear pass in source, but this sample gives it about 0.2% of process CPU.
It does not justify changing the revision proof ahead of the filesystem
worker budget and descriptor path. [Raw profile summary](../research/performance-evidence/darwin-bulk-leaf-streams-study.json.gz)

### Five-worktree product pilot with a fixed worker cap

One local trial per cap used the real saved-file MCP entry point, five active
clients and worktrees, eight warm rounds, the same backend and oracle, and
the 18 GiB guard. Each trial verified 40 pairs with zero native sessions.
The four-worker trial ran first. The change applied to both the checkout and
external dependency observations.

| Metric | Four workers | One worker |
| --- | ---: | ---: |
| Warm p50 | 236.4 ms | 271.7 ms |
| Observed warm p95 | 358.7 ms | 363.8 ms |
| Warm CPU | 13.03 s | 9.64 s |
| Five-client warm burst wall time | 2.049 s | 2.215 s |
| Attach p50 | 4.827 s | 5.510 s |
| Attach CPU | 60.77 s | 58.85 s |
| Settled physical footprint | 542 MiB | 486 MiB |
| Sampled peak physical footprint | 860 MiB | 1,040 MiB |

The fixed cap cut warm CPU by 26.0% while raising warm p50 by 14.9% and
burst wall time by 8.1% in this pair. Keep the four-worker default. The
isolated five-checkout improvement did not carry over to request latency.
The product pilot varied the checkout and shared dependency worker counts
together, so it leaves their individual effects open. Next vary the two
budgets independently and trace the filesystem proof on the critical path.
A production candidate needs lower CPU at five active worktrees without a
warm or post-save latency regression at either one or five worktrees. The
test must retain the current oracle and editor-overlay checks. [Raw product pilot](../research/performance-evidence/darwin-apfs-worker-cap-product-pilot.json.gz)

### Separating checkout and dependency worker caps

A follow-up changed the worker cap at one input source at a time. It ran the
checkout-only variant, the four-worker control, and the dependency-only variant
in that order. Each arm used five active worktrees, eight warm rounds, the
same 18 GiB guard, and the same pinned backend and oracle. All 120 warm pairs
matched and every arm reported zero native sessions. The raw samples include
the patch for each variant and the corresponding executable checksum.

| Checkout workers | Dependency workers | Warm p50 | Observed p95 | Warm CPU | Five-client burst wall time | Steady / peak footprint | Dependency observations including attach |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 4 | 4 | 242.2 ms | 321.5 ms | 12.75 s | 2.029 s | 831 / 935 MiB | 23 |
| 1 | 4 | 232.4 ms | 242.8 ms | 11.08 s | 1.861 s | 687 / 1,004 MiB | 30 |
| 4 | 1 | 274.1 ms | 281.2 ms | 12.31 s | 2.213 s | 469 / 950 MiB | 23 |

The checkout-only variant cut warm CPU by 13.1%, warm median latency by
4.0%, and burst wall time by 8.3%. It completed seven more shared dependency
observations. The dependency-only variant raised warm median by 13.2% while
cutting CPU by 3.5%. The observed p95 for the control reflects its slowest
round. One trial per arm leaves the tail and footprint differences provisional.
These results favor repeating the checkout-only candidate and holding the
dependency budget at four. Keep the four-worker default while testing an
adaptive checkout budget at one and five active worktrees, with an ordinary
save and an active editor overlay. Reapply the two saved source patches to the
pinned base and run the same saved-file sampler, reversing order in the next
block. [Raw scope pilot and patches](../research/performance-evidence/darwin-apfs-worker-cap-scope-pilot.json.gz)

## Repeating the checkout worker experiment

### Reverse-order repeat with saved files

The scope pilot ran the one-checkout-worker variant first. The repeat ran the
four-worker control first and used the same two executable checksums, pinned
backend, fixture, and oracle. Each arm ran eight warm rounds across five active
worktrees. All 80 pairs matched. The warm p95 describes 40 correlated samples
per arm. The lookup sent one batch containing a definition and an exact
reference query. Neither MCP arm started a native session.

| Checkout workers | Dependency workers | Warm p50 | Warm p95 | Warm CPU | Five-client burst wall time | Steady / peak footprint | Dependency observations including attach |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 4 | 4 | 237.6 ms | 244.5 ms | 12.53 s | 1.899 s | 474 / 1,009 MiB | 23 |
| 1 | 4 | 436.8 ms | 551.5 ms | 12.04 s | 3.893 s | 519 / 998 MiB | 30 |

The fixed checkout cap reversed its small warm median gain from the first
pilot. In the repeat it lowered total CPU 3.9% and raised warm median by
83.8%. Client medians ranged from 425 to 451 ms under the cap, compared with
237–238 ms for the control. The cap raised latency across clients. Both
variants performed 50 checkout observations. The same 23-to-30 dependency
observation difference appeared in the earlier pilot, so the count alone
cannot explain the changed timing. Reject the fixed cap for the default.

### Saving a function-body edit with one checkout

Both variants ran eight warm pairs and then saved the prepared edit. The
first result matched the independently computed edited answer in each case.
Both advanced their generation while retaining the same index epoch, and both
recorded zero additional metadata jobs. The cap ran first. Each row represents
one edit, with no transient failed attempts.

| Checkout workers | Dependency workers | Warm median | Save to first correct answer | CPU from before write to correct answer |
| ---: | ---: | ---: | ---: | ---: |
| 4 | 4 | 109.9 ms | 379.7 ms | 0.89 s |
| 1 | 4 | 125.0 ms | 413.0 ms | 0.73 s |

The single-worker cap lowered measured save CPU in the pair and increased
save-to-answer latency by 8.8%. At one worktree, preserving single-observation
parallelism matters for this workload.

### Five active worktrees with an editor overlay

Five clients issued the saved-file queries while a sixth client left an
unsaved buffer open and queried a declaration present only in that buffer.
The indexed arms held five indexed contexts and one native editor session.
The ordinary gopls arms answered equivalent saved-file queries through LSP and
used the same pinned backend and oracle. The cases ran in the order control,
one checkout worker, shared gopls, and independent gopls. Each complete arm
contributed 40 verified saved-file pairs and eight verified overlay queries.
The table reports sampled Darwin process-tree physical footprint after a
20-second settle interval. The 18 GiB guard applied to each trial.

| Mode | Saved-file p50 | Saved-file p95 | Overlay p50 | Warm CPU | Five-client burst wall time | Steady / peak footprint |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Six independent gopls processes | 204.8 ms | 592.5 ms | 6.72 ms | 11.18 s | 2.297 s | 15,704 / 15,929 MiB |
| One shared gopls daemon | 413.4 ms | 723.1 ms | 2.53 ms | 11.01 s | 3.829 s | 11,587 / 11,587 MiB |
| goplsd with four checkout workers | 353.0 ms | 643.8 ms | 0.86 ms | 18.77 s | 3.358 s | 5,932 / 6,908 MiB |
| goplsd with one checkout worker | 266.6 ms | 421.7 ms | 0.72 ms | 14.40 s | 2.429 s | 6,447 / 6,892 MiB |

The four-worker goplsd used 62.2% less settled physical footprint than the
independent processes and 48.8% less than the shared daemon. It answered
saved-file queries 14.6% faster at the median than the shared daemon and
1.72× slower than the independent processes. Its warm CPU exceeded both.
The goplsd descendants accounted for 5,361 of the 5,932 settled MiB with one
live native backend. The sampler groups the backend and other broker
children in that role. These results describe the mixed workload with one
native editor. The saved-file-only result remains a separate comparison.

One checkout worker in the mixed pair reduced median saved-file latency by
24.5% and warm CPU by 23.2%. The same cap regressed in the reversed
saved-file run and the one-checkout edit. The opposite results justify
retaining multiple workloads in any checkout scheduling gate. Each mixed
variant contributed one trial and eight synchronized rounds. The settled
memory figures come from one sample per trial after the 20-second interval.

### Borrowing extra workers across checkout observations

The experimental Darwin build gives every active indexed checkout observation
one worker and lets it borrow from three additional slots shared by the
manager. An isolated observation can still use four workers. Concurrent
observations never wait for an extra slot. The budget stays reserved through
validation and is released on return, including cancellation and fallback.
The indexed dependency path and the native editor path use their own existing
settings. The patch changes scheduling and partition sizes. It keeps both
file-proof passes and the same publication and delivery checks.

The `watch` and `manager` race suites passed on the experimental source. Three
real-backend checks covered divergent worktrees, external module edits, and
native editor versus indexed MCP isolation. The saved-file trial and the
function-body edit trial used the same fixture as the preceding control.
Both edit trials answered correctly on their first request, retained the
index epoch, and started zero additional metadata jobs.

| Workload and metric | Four checkout workers | Shared additional slots |
| --- | ---: | ---: |
| Five saved-file worktrees, warm p50 | 237.6 ms | 243.9 ms |
| Five saved-file worktrees, warm CPU | 12.53 s | 11.90 s |
| Five saved-file worktrees, dependency observations including attach | 23 | 30 |
| One worktree, warm p50 | 109.9 ms | 105.2 ms |
| One worktree, save to first correct answer | 379.7 ms | 360.9 ms |

For saved-file-only traffic the budget limited the latency regression of the
fixed cap and lowered CPU by about 5%. Median and p95 were still higher than
the four-worker control at five worktrees. The small difference after one
edit does not establish a save-path improvement.

The mixed workload used two independent trials per build and reversed order
in the second block. All 160 saved-file pairs and 32 warm overlay queries in
these four trials passed. The first control is the same trial reported in the
ordinary gopls comparison. The first adaptive trial ran after that comparison.
The reverse block ran the adaptive trial immediately before its control.

| Block | Mode | Saved-file p50 | Saved-file p95 | Warm CPU | Steady / peak footprint | Dependency observations including attach |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| First | Four checkout workers | 353.0 ms | 643.8 ms | 18.77 s | 5,932 / 6,908 MiB | 23 |
| First | Shared additional slots | 350.5 ms | 681.2 ms | 13.00 s | 6,790 / 6,956 MiB | 29 |
| Reverse | Four checkout workers | 237.0 ms | 253.5 ms | 13.49 s | 6,330 / 6,795 MiB | 23 |
| Reverse | Shared additional slots | 247.7 ms | 283.1 ms | 12.61 s | 6,653 / 6,805 MiB | 30 |

Mixed-workload CPU savings persisted at 30.7% in the first block and 6.5% in
the reverse block. The effect size varied with the control trial. Median
changed by −0.7% and +4.5%. Both blocks recorded a higher observed p95 and
settled footprint for the adaptive build. The current policy does not earn
promotion. The full tree's aggregate CPU alone leaves the contribution from
native editor work unresolved. Separate the broker's own CPU from the
continuously observed native process tree in the next measurement before
attributing the first block's savings to scheduling. The mixed footprint
also warrants profiling the retained native backend heap independently of the
indexed service.

All 13 cells completed within the 18 GiB guard on the local macOS arm64 host.
The complete series verified 424 warm definition/reference pairs, 56 warm
editor queries, and three first answers following saves. The raw attachment
contains the adaptive patch, the binary digests, the individual outcomes, and
the executable, backend, and workload provenance. To repeat, apply the
patch to `83b3ac7`, use the same local resource sampler, set `--contexts 5` and
`--rounds 8`, and select `mixed-editor` for the two paired blocks. For the
single-worktree edit use `--scenarios saved --contexts 1 --save-body`. Keep
`--memory-settle-seconds 20` and a new process tree per trial. [Raw samples and adaptive patch](../research/performance-evidence/darwin-checkout-worker-replication.json.gz) [Previous fixed-cap patch and scope pilot](../research/performance-evidence/darwin-apfs-worker-cap-scope-pilot.json.gz)

## Attributing CPU and memory in the mixed workload

### CPU by process role

A third mixed block ran the adaptive checkout budget first and the default
four-worker build second. Both trials used five saved-file clients and one
native editor. The saved-file pairs and unsaved overlay answers matched the
same checks as the original series. The sampler took process-tree CPU
checkpoints before attach, before the warm burst, and at its end. It
compared the own user and system counters of processes with matching IDs
and start times at both checkpoints. The difference between the total and
the attributed counters includes transient and reaped child processes. It
remained unassigned to a role.

| Mode | Saved-file p50 | Total warm CPU | Broker own CPU | Stable broker descendant CPU | Unassigned warm CPU |
| --- | ---: | ---: | ---: | ---: | ---: |
| Four checkout workers | 255.6 ms | 13.00 s | 11.89 s | 0.01 s | 1.09 s |
| Shared additional slots | 270.8 ms | 13.60 s | 11.62 s | 0.75 s | 1.22 s |

Editor and MCP launchers together used about 0.01 s of attributable warm CPU
in each trial. The adaptive build lowered broker-own CPU by 2.3% and raised
total warm CPU by 4.6%. The stable descendants contributed the largest
increase. More than 85% of warm CPU in each trial accrued in the broker.
The memory-heavy editor subtree remains a separate optimization target.
During attach the stable broker descendants used 29.33 and 30.06 s, and
about 40 s per arm remained unassigned. The warm split does not describe the
attach phase. The earlier CPU blocks lacked this attribution, so this
block cannot assign their differences to the broker or the editor.

### Native backend garbage collection

A separate executable set `GOGC=50` in the qualified native backend launch
environment. The broker and indexed worktree settings used the existing
profile. Go's runtime uses the lower value to start collection at a lower
heap target. The test recorded the full product process tree, so any child
process effects also remained in scope. The native backend used the pinned
executable in each cell. The three real-backend checks for worktree isolation,
external module edits, and native editor overlays passed on the experimental
build. [Go garbage collection guide](https://go.dev/doc/gc-guide#GOGC) [Process environment semantics](https://pkg.go.dev/os/exec@go1.27.4#Cmd)

The sampler matched the loaded native executable to the manifest-qualified
path on the Mac. It then assigned that process its own memory and CPU role.
The two blocks used opposite order. Each arm answered 40 saved-file pairs
and eight warm overlay queries with five indexed worktrees and one native
editor. The tree settled for 20 seconds before the memory sample. Warm CPU
covers the burst immediately after all clients returned their first answer.
The reported p95 describes 40 correlated samples per arm.

| Block | Native launch | Saved-file p50 | Saved-file p95 | Overlay p50 | Whole-tree warm CPU | Native own warm CPU | Native settled footprint | Whole-tree settled / peak |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| First | Default GC | 266.8 ms | 390.6 ms | 0.23 ms | 14.39 s | 1.54 s | 5,039 MiB | 6,023 / 6,734 MiB |
| First | `GOGC=50` | 268.0 ms | 526.4 ms | 1.24 ms | 17.55 s | 4.75 s | 4,451 MiB | 5,305 / 5,328 MiB |
| Reverse | Default GC | 272.9 ms | 432.7 ms | 1.69 ms | 15.24 s | 2.10 s | 5,773 MiB | 6,434 / 6,783 MiB |
| Reverse | `GOGC=50` | 274.4 ms | 483.7 ms | 4.12 ms | 18.64 s | 5.51 s | 4,167 MiB | 4,818 / 5,474 MiB |

The treatment reduced settled tree footprint by 11.9% and 25.1%. Sampled
peak footprint fell by 20.9% and 19.3%. Total warm CPU rose by 22.0% and 22.4%,
with approximately 3.2 and 3.4 additional CPU seconds accruing in the native
backend itself. Saved-file p50 changed by less than 1% in each block. Saved-file
p95 and editor median increased in both. The result establishes a local
memory versus CPU and latency tradeoff. The treatment does not qualify as
the product default.

### Direct gopls controls in the fresh mixed series

The shared and independent gopls variants ran the equivalent saved-file
queries over LSP, with one additional editor and the same pinned backend and
oracle. They followed the GC blocks. The table pools request times within
mode, takes medians of per-trial CPU and settled footprint, and shows the
largest sampled peak for each mode. The direct modes contributed one trial
each. Their order was shared then independent.

| Mode | Trials | Saved-file p50 | Saved-file p95 | Overlay p50 | Warm CPU | Settled footprint | Largest peak |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls processes | 1 | 198.0 ms | 438.2 ms | 1.66 ms | 11.22 s | 15,371 MiB | 16,081 MiB |
| Shared gopls daemon | 1 | 263.0 ms | 843.7 ms | 1.80 ms | 13.76 s | 11,609 MiB | 11,609 MiB |
| goplsd, default native GC | 2 | 266.8 ms | 431.7 ms | 0.89 ms | 14.81 s | 6,228 MiB | 6,783 MiB |
| goplsd, native `GOGC=50` | 2 | 268.0 ms | 517.4 ms | 1.89 ms | 18.10 s | 5,061 MiB | 5,474 MiB |

Default goplsd used 59.5% less settled footprint than independent gopls and
46.4% less than the shared daemon. It had a higher saved-file median and warm
CPU than both controls. In the previous mixed series it had a lower median
than shared gopls. That advantage did not repeat here. Retain the independent
and shared controls when judging a performance change.

### Checkout verification profile

The existing-tree benchmark profiled the same source revision with five
concurrent APFS worktree observations. It completed 120 passes at 135.2 ms
per five-worktree pass. Every pass required the same revision and zero bytes
read for content hashing on the retained validation path. This is a scanner
profile, separate from the product latency measurement. The profile includes
setup. The 131.97 CPU seconds are sampled time across all threads.

`Openat` was on the stack for 64.81 CPU seconds, or 49.1% of the profile.
The nearest caller within the filesystem proof accounts for each of those
samples once. `OpenDirectory` and `readDirectory` together explain 49.46 CPU
seconds. By comparison, `Fstatfs` was on the stack for 1.28 CPU seconds.

| Nearest caller of `Openat` | Sampled CPU |
| --- | ---: |
| Safe directory descent | 33.68 s |
| Directory name stream | 15.78 s |
| Direct bulk leaf validation | 12.45 s |
| Bulk directory match | 1.94 s |
| Regular-file open and parent binding | 0.96 s |

Prioritize the extra directory opens shared by safe descent and membership
verification. Test whether a descriptor can serve both roles while keeping
relative-path containment, directory identity checks, independent observations
of membership, and ordinary fallback. The profile gives each caller's CPU
contribution. The achievable savings require a separate benchmark and the
rename, symlink, permission, and mutation checks against the same oracle.

All eight product cells completed within the local 18 GiB guard. They verified
320 saved-file pairs and 64 editor overlay queries. The raw attachment contains
both sampler versions, the exact GC launch patch, the profile summary and
its benchmark, the executable digests, and the per-cell outcomes. To rerun
the product comparison, apply the GC patch to `83b3ac7` and use the native-role
sampler with `--contexts 5 --rounds 8 --scenarios mixed-editor` and
`--memory-settle-seconds 20`. For the isolated CPU profile, add the archived
benchmark source to `internal/watch`, set `GOPLSD_WATCH_BENCH_WORKTREES` to the
five pinned worktrees, and run `BenchmarkScanExistingWorktreesReuse` at
`-benchtime=120x` with `-cpuprofile`. [Raw samples, patch, and profiler](../research/performance-evidence/darwin-mixed-cpu-and-native-gc.json.gz)

## Extending APFS bulk verification to small flat directories

The checkout profile put 49.46 sampled CPU seconds in directory descent and
name-stream opens alone. The first screen combined direct name streams for
non-recursive directory checks with the existing two-pass bulk proof for flat
leaves containing one to four files. The direct streams matched pathname and
descriptor identity before reading and rechecked the pathname afterward.
The ordinary path remained available when the proof did not qualify. Their
separate screen showed little improvement and more allocations. The next
screen retained the existing naming path and changed only the minimum file
count for the already checked flat-leaf bulk proof. General directory bulk
eligibility and the partitioning rule still used five files.

| Initial variant | One checkout median (range) | Five concurrent checkout median (range) | Median bytes allocated per five-checkout pass |
| --- | ---: | ---: | ---: |
| Control | 30.73 ms (30.47–31.10) | 131.22 ms (129.53–133.98) | 29,005,923 |
| Direct name streams | 30.66 ms (30.61–30.69) | 130.96 ms (130.41–139.34) | 29,244,962 |
| Direct name streams and smaller bulk leaves | 27.26 ms (27.12–27.44) | 118.41 ms (117.41–118.80) | 16,867,649 |

| Minimum files for direct bulk leaves | One checkout median (range) | Five concurrent checkout median (range) | Median bytes allocated per five-checkout pass |
| ---: | ---: | ---: | ---: |
| 5 | 37.36 ms (31.22–39.11) | 147.85 ms (134.86–167.24) | 29,005,846 |
| 1 | 30.11 ms (27.67–33.34) | 130.22 ms (125.24–133.19) | 16,832,128 |
| 2 | 31.13 ms (28.39–34.47) | 126.23 ms (123.19–143.73) | 19,169,582 |
| 3 | 30.32 ms (29.43–32.17) | 128.88 ms (126.19–149.31) | 23,746,992 |

Each cell contains four five-iteration samples. Order reversed in the
second block of each screen. Every pass required the same revision and zero
bytes read for content hashing on the validation path. Control timing differed
between the two screens, and the five-worktree ranges of the three reduced
thresholds overlap. The second screen selected one and two files for live
MCP tests. The one-file variant allocated 42.0% fewer bytes than its control.
The two-file variant allocated 33.9% fewer.

Both candidates exercised the qualified two-file fast path and rejected a
same-size write with restored mtime through a hard link, a FIFO replacement,
and a symlink outside the authorized tree. The same test failed to select the
small leaf on the control. Both `watch` race suites and real-backend checks
for divergent worktrees, external edits, and native editor overlays passed.

### Live saved-file MCP thresholds

Six indexed product trials kept five saved-file clients active and used
counterbalanced order. Each arm ran eight warm rounds, with 40 verified
pairs per trial. All indexed trials recorded zero native sessions, the same
50 checkout observations, and 23 shared dependency observations. The change
reuses the existing descriptor-bound bulk record parser and both stream
observations. The indexed workload and checkout partitioning were identical.

| Block | Minimum direct files | Saved-file p50 | Saved-file p95 | Warm CPU | Settled / peak footprint |
| --- | ---: | ---: | ---: | ---: | ---: |
| First | 5 | 226.8 ms | 236.6 ms | 12.68 s | 474 / 915 MiB |
| First | 1 | 214.7 ms | 222.3 ms | 11.94 s | 483 / 872 MiB |
| First | 2 | 218.8 ms | 230.8 ms | 11.84 s | 592 / 955 MiB |
| Reverse | 5 | 229.6 ms | 235.4 ms | 12.94 s | 468 / 854 MiB |
| Reverse | 1 | 215.2 ms | 239.1 ms | 12.18 s | 453 / 845 MiB |
| Reverse | 2 | 216.4 ms | 222.0 ms | 12.13 s | 453 / 901 MiB |

Two files reduced warm CPU by 6.6% and 6.3%. It also reduced observed p95
by 2.4% and 5.7%. One file gave a lower median in this workload and allocated
less in the scanner benchmark. Its observed p95 regressed in the reverse
product block. The experiment selected two files for the mixed product check.
The memory observations are variable. The two-file candidate had a higher
settled footprint in the first block and a lower footprint in the reverse
block. Do not infer a product memory reduction from scanner allocation volume.

### New direct gopls controls on five saved-file worktrees

The shared and independent gopls modes used the same pinned backend and
answered the equivalent read-only queries through LSP. Both direct modes ran
after the counterbalanced indexed blocks. The table pools request times within
mode, reports median CPU and settled footprint over trials, and uses the
largest sampled peak for each mode.

| Mode | Trials | Saved-file p50 | Saved-file p95 | Warm CPU | Settled footprint | Largest peak |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls processes | 1 | 149.2 ms | 370.5 ms | 7.17 s | 13,170 MiB | 13,170 MiB |
| Shared gopls daemon | 1 | 393.7 ms | 867.2 ms | 10.05 s | 8,864 MiB | 8,864 MiB |
| goplsd, five-file threshold | 2 | 229.1 ms | 236.3 ms | 12.81 s | 471 MiB | 915 MiB |
| goplsd, one-file threshold | 2 | 215.2 ms | 238.6 ms | 12.06 s | 468 MiB | 872 MiB |
| goplsd, two-file threshold | 2 | 217.1 ms | 230.6 ms | 11.98 s | 523 MiB | 955 MiB |

The selected candidate used 96.0% less settled footprint than independent
gopls and 94.1% less than shared gopls. Its median was higher than the
independent mode. Its warm CPU exceeded both direct modes. The shared daemon
was faster in earlier saved-file series. This trial extends the observed
range and cannot establish a lasting candidate latency advantage.

### Two-file bulk proof with a live editor

The candidate ran first in this single mixed pair. Each trial kept five
indexed worktrees and one native editor active. Both trials matched 40
saved-file pairs and eight queries into the unsaved editor overlay.

| Mode | Saved-file p50 | Saved-file p95 | Overlay p50 | Broker own warm CPU | Native own warm CPU | Whole-tree warm CPU | Settled / peak footprint |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Control | 240.2 ms | 265.4 ms | 0.24 ms | 12.26 s | 0.00 s | 13.31 s | 6,565 / 6,821 MiB |
| Two files | 229.0 ms | 363.6 ms | 0.28 ms | 11.25 s | 1.51 s | 13.81 s | 5,488 / 6,613 MiB |

Broker CPU fell by 8.3%. Whole-tree CPU rose by 3.8% with more native CPU
in the candidate trial. The higher observed p95 and the differences in
footprint need a repeated mixed comparison. The exact two-file source is
a review candidate, with a worktree-scoped change and independent tests.
[Two-file review commit](https://github.com/go-extras/goplsd/commit/8887b2c5ea358e553c937e289d6118470828ea5b)

### Using the directory descriptor for each file attribute check

A separate prototype uses the first name stream for two `getattrlistat`
observations of each qualified regular file in a one- to four-file leaf.
It checks file identity, mode, size, generation, and mtime against the same
retained fingerprints. The single-component lookup uses the checked
stream descriptor and rejects symlinks. The final pathname and directory
identity must still match. If the directory has no qualified generation,
the verifier opens an independent second membership stream. An unsupported
call falls back to the existing scanner. [Darwin attribute ABI](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlist.2)

| Variant | One checkout median (range) | Five concurrent checkout median (range) | Median bytes allocated per five-checkout pass |
| --- | ---: | ---: | ---: |
| Control | 30.37 ms (30.32–31.12) | 131.43 ms (129.57–134.55) | 29,004,664 |
| Two-file bulk threshold | 27.60 ms (27.54–27.81) | 119.71 ms (118.91–120.36) | 19,169,024 |
| Descriptor-relative file attributes | 23.32 ms (22.94–24.13) | 97.46 ms (96.17–98.42) | 23,714,968 |

Four five-iteration samples per cell used the same five frozen worktrees.
The descriptor-relative variant cut five-checkout wall time by 25.8%
relative to the control and by 18.6% relative to the two-file variant. It
allocated fewer bytes than the original control and more than the two-file
variant. The watch race suite and the small-leaf mutation test passed.

### Live MCP with descriptor-relative file attributes

The descriptor-relative variant ran first in a single paired comparison on
five saved-file worktrees. Both arms kept five indexed clients active without
native sessions. They matched 40 query pairs against the independent oracle
and recorded 50 checkout and 23 shared dependency observations each.

| Mode | Saved-file p50 (range) | Observed p95 | Broker own warm CPU | Whole-tree warm CPU | Settled / peak footprint |
| --- | ---: | ---: | ---: | ---: | ---: |
| Two-file bulk threshold | 228.3 ms (220.5–242.2) | 241.9 ms | 11.48 s | 12.50 s | 469 / 932 MiB |
| Descriptor-relative file attributes | 191.6 ms (185.8–200.9) | 200.3 ms | 9.40 s | 10.37 s | 472 / 1,021 MiB |

Median latency fell 16.1%, whole-tree warm CPU fell 17.0%, and peak
footprint rose 9.5%. Steady footprint differed by less than 1%. The three
real-backend checks for divergent worktrees, external edits, and native
editor overlays passed on this source. Repeat in reverse order and with an
active editor to check the timing, peak footprint, and mixed-workload tail
before considering a default change. The independent gopls trial in this
study still has the lowest recorded saved-file median and warm CPU.

### Reproduce the small-leaf trials

The [raw attachment](../research/performance-evidence/darwin-sparse-directory-proof.json.gz)
contains 12 product trials covering 480 warm saved-file pairs and 16 warm
editor overlay queries, executable digests, the variant patches, the
microbenchmark source, and individual benchmark samples. Every cell completed
within an 18 GiB local guard. Use its recorded Go SDK, backend, and frozen
fixture. Use physical footprint for process-tree memory on macOS, with a
20-second settled sampling window. The fixture and dependency preparation are
outside the measured phases.

Rebuild `83b3ac7` and each chosen variant with `go build -trimpath
-buildvcs=false ./cmd/goplsd`. Apply the `patches` entries to independent copies
of that revision. Run the native-role resource sampler from the
[preceding mixed study](../research/performance-evidence/darwin-mixed-cpu-and-native-gc.json.gz)
with `--contexts 5 --repeats 1 --rounds 8 --extended --smoke --timeout 120
--memory-settle-seconds 20`. Select `--arms indexed-batch` for the broker, or
`--arms shared-gopls` or `--arms independent-gopls` for the direct backend. Use
`--scenarios saved` for five saved-file contexts and `--scenarios mixed-editor`
for the editor and saved-file contexts. To reproduce the isolated scans,
place the attached `benchmarkSource` at `internal/watch/parallel_bench_test.go`,
set `GOPLSD_WATCH_BENCH_WORKTREES` to the prepared fixture worktrees, and run
`BenchmarkScanExistingTreeReuse` and `BenchmarkScanExistingWorktreesReuse`
at `-benchtime=5x`, reversing the arm order in the second block.

## Repeating the descriptor-relative APFS proof

The saved-file repeat reversed the original order while keeping the five
clients, eight rounds, executable digests, and oracle fixed. Both blocks used
50 checkout observations and 23 shared dependency observations per arm.

| Block | Mode | Saved-file p50 | Observed p95 | Broker own warm CPU | Whole-tree warm CPU | Settled / peak footprint |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| First | Two-file bulk threshold | 228.3 ms | 241.9 ms | 11.48 s | 12.50 s | 469 / 932 MiB |
| First | Relative file attributes | 191.6 ms | 200.3 ms | 9.40 s | 10.37 s | 472 / 1,021 MiB |
| Reverse | Two-file bulk threshold | 219.5 ms | 224.3 ms | 11.13 s | 12.17 s | 452 / 899 MiB |
| Reverse | Relative file attributes | 195.4 ms | 211.3 ms | 9.29 s | 10.35 s | 790 / 876 MiB |

Both blocks reduced median latency by 11.0–16.1% and whole-tree warm CPU
by 14.9–17.0%. The largest additional settled footprint was 338 MiB in the
reverse block. The broker accounted for that increase, from 416 to 754 MiB.
Each settled result is one whole-tree sample following the 20-second settle
window. These samples do not isolate Go live heap, unreleased pages, or
other private memory.

### Repeated comparison with an active editor

Each block kept five indexed MCP worktrees and one native editor active. The
same executor, backend, source revision, and oracle verified 40 saved-file
pairs and eight overlay queries per trial. The order was control, candidate,
candidate, control. Each arm still performed 50 checkout observations and
23 shared dependency observations.

| Block | Mode | Saved-file p50 | Observed p95 | Overlay p50 | Broker own warm CPU | Tree warm CPU | Settled / peak footprint |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| First | Two-file bulk threshold | 237.7 ms | 457.2 ms | 1.81 ms | 11.32 s | 14.85 s | 5,132 / 6,923 MiB |
| First | Relative file attributes | 203.7 ms | 299.2 ms | 0.72 ms | 9.14 s | 11.90 s | 5,646 / 6,726 MiB |
| Reverse | Two-file bulk threshold | 260.8 ms | 527.7 ms | 0.62 ms | 11.52 s | 14.95 s | 6,912 / 6,991 MiB |
| Reverse | Relative file attributes | 231.6 ms | 451.0 ms | 0.98 ms | 9.60 s | 12.93 s | 6,608 / 7,092 MiB |

Whole-tree warm CPU fell by 13.5–19.9%, broker CPU by 16.7–19.2%, and
saved-file median latency by 11.2–14.3%. Observed p95 fell by 14.5–34.6%.
Settled footprint rose 10.0% in the first block and fell 4.4% in the
reverse block. The eight overlay samples per trial show timing variation.
The focused APFS regression also confirmed that relative attributes reject a
previously qualified file while a writable mapping exposes changed bytes.

### Direct gopls controls with an active editor

The independent and retained shared gopls modes each ran one trial after
the indexed blocks, with five saved-file LSP sessions and one editor
session. Both used the same pinned backend and oracle as the indexed
comparisons. Request and overlay times are pooled within mode. The table
reports median CPU and settled footprint, and the highest sampled peak.

| Mode | Trials | Saved-file p50 | Observed p95 | Overlay p50 | Warm CPU | Settled / peak footprint |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Six independent gopls processes | 1 | 303.1 ms | 663.5 ms | 1.58 ms | 16.76 s | 15,565 / 15,974 MiB |
| One shared gopls daemon | 1 | 106.8 ms | 170.5 ms | 1.66 ms | 5.93 s | 11,020 / 11,021 MiB |
| goplsd, two-file bulk threshold | 2 | 248.8 ms | 527.7 ms | 0.94 ms | 14.90 s | 6,022 / 6,991 MiB |
| goplsd, relative file attributes | 2 | 224.4 ms | 450.9 ms | 0.96 ms | 12.41 s | 6,127 / 7,092 MiB |

The relative prototype used 60.6% less settled footprint than independent
gopls and 44.4% less than shared gopls. Its median and warm CPU were lower
than the independent trial and about 2.1 times the shared trial. Both direct
modes showed different timing in previous blocks, including the independent
trial at 198.0 ms and 11.22 s of CPU. The counterbalanced results establish
an improvement over the two-file variant. The direct trials give comparison
points with one observation per mode.

### Rewinding the bulk directory stream

For eligible leaves with at least five files, a second prototype kept the
checked directory descriptor and rewound it to offset zero between complete
`getattrlistbulk` passes. It retained the path checks between and after the
reads. The focused race run verified a second unchanged read on the same
descriptor, then rejected a same-size write with restored mtime after
rewinding again. The existing hard-link and pathname replacement tests also
passed. [Darwin bulk attribute ABI](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlistbulk.2)

| Variant | One checkout median (range) | Five concurrent checkout median (range) | Median bytes per five-checkout pass |
| --- | ---: | ---: | ---: |
| Relative file attributes | 23.09 ms (23.00–23.28) | 95.86 ms (95.20–97.09) | 23,715,036 |
| Relative attributes and rewind | 26.66 ms (22.34–31.30) | 92.59 ms (88.27–95.54) | 23,371,774 |

Each arm used four five-iteration samples. Rewind improved the five-worktree
median by 3.4%, with overlapping ranges and a higher one-worktree median.
That signal does not justify a product promotion.

### Can FSEvents replace a request-time directory scan?

A local C probe used live file-level events on a scoped APFS tree. It waited
for a readiness event before testing and received a final marker on the same
stream. Each mutation was visible to a fresh read before calling
`FSEventStreamFlushSync`. The mapped case changed a previously dirtied page
while the shared writable mapping was still open. The final observation
followed `msync`, unmap, and close for that case. The hard link was outside
the watched subtree and was created before the probe started. Both live
runs reported no stream-gap flags. [Apple FSEvents programming guide](https://developer.apple.com/library/archive/documentation/Darwin/Conceptual/FSEvents_ProgGuide/UsingtheFSEventsFramework/UsingtheFSEventsFramework.html)

| Mutation | Observations | Matching event when synchronous flush returned | Matching event by final observation | Median flush time |
| --- | ---: | ---: | ---: | ---: |
| Same-size, same-mtime write followed by close | 40 | 0 | 40 | 62.1 µs |
| Same-size, same-mtime write with descriptor open | 40 | 0 | 40 | 62.4 µs |
| Same-size, same-mtime write through external hard link | 40 | 0 | 40 | 56.7 µs |
| Atomic replacement | 40 | 0 | 40 | 63.1 µs |
| Second write to a mapped page | 40 | 0 | 40 | 29.4 µs |

In this environment, new bytes were visible to the first read even though
the callback had received no matching event when flush returned. Matching
events reached the probe later. A plain synchronous flush therefore cannot
certify request freshness.
An advisory stream remains useful for scheduling checks. Any stronger design
must prove the ordering of filesystem writes against observable events and
handle writable mappings, stream gaps, and root replacement.


### Can vnode events or read leases certify freshness?

The local Darwin arm64 probe registered `EVFILT_VNODE` on an owned file
and its parent directory. It polled both descriptors only after an
independent read saw the replacement bytes. Each mutation ran 48 times on
the same local macOS release. The follow-up poll waited up to 25 ms.
[Darwin vnode event ABI](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/man/man2/kqueue.2)

| Mutation | File event at first poll | Parent event at first poll | Event in follow-up poll |
| --- | ---: | ---: | ---: |
| Ordinary write | 48 / 48 | 0 / 48 | 48 / 48 |
| Write through a hard link | 48 / 48 | 0 / 48 | 48 / 48 |
| Atomic replacement | 48 / 48 | 48 / 48 | 0 / 48 |
| Second store to an mmap page | 0 / 48 | 0 / 48 | 0 / 48 |

The ordinary and hard-link writes restored mtime after the first poll.
Their subsequent event was `NOTE_ATTRIB`. Atomic replacement delivered a file
delete and a parent write at the first poll. In the mapping case the first
store dirtied the page, the probe drained preceding events, and the second
store changed bytes with the same size and mtime. The mapping stayed
writable throughout both observations. The file and parent queues stayed
empty in every such run. A vnode queue can prioritize rescans. An empty
queue cannot certify unchanged content here.

Darwin publishes a file-lease command, and XNU checks a private entitlement
before granting it. An ordinary local process received `EPERM` when
requesting a read lease on its own temporary file and directory. This
rules out the tested lease path for ordinary macOS deployment.
[Darwin fcntl ABI](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/sys/fcntl.h)
[XNU lease authorization](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/vfs/vfs_subr.c)

The archive includes both probe sources and every sample.
[Raw vnode and read-lease observations](../research/performance-evidence/darwin-vnode-freshness.json.gz)

### Repeat evidence and limits

The [attachment](../research/performance-evidence/darwin-sparse-directory-repeat.json.gz)
records ten completed cells, including the original saved-file pair, with
400 verified saved-file pairs and 48 warm overlay queries. It preserves six
failed local launches that occurred before timing because IPC was restricted.
The working runs used ordinary local UNIX sockets. The attachment includes
the focused tests, source patches, raw scanner runs, and the FSEvents source
and samples. The FSEvents and scanner checks ran on macOS 27.2.1, Darwin
27.2.0 arm64, on Apple M3 Pro. Build the FSEvents probe with `clang -std=gnu17
-O2 -Wall -Wextra -Werror -framework CoreServices flush_probe.c -o
flush_probe` and run it with one new empty APFS fixture directory per sample
set. Use the same `saved` and `mixed-editor` product commands as the first
comparison. The two-file and relative variants stay in review while the
settled-footprint variation is investigated.

### Broker heap and physical footprint during idle

One separate diagnostic pair added Go memory counters to the status call
for both builds. Five MCP clients and no native sessions remained active
during the idle window. Each trial verified 40 query pairs. The probe did
not request a collection or page release. Use the uninstrumented blocks
above for timing comparisons.

| Phase | Mode | Broker physical footprint | Go live heap at last GC | Go heap allocated | Idle heap pages held | Go `Sys` minus released heap pages |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| After the warm burst | Two-file bulk threshold | 565.6 MiB | 147.0 MiB | 173.3 MiB | 144.1 MiB | 435.2 MiB |
| After the warm burst | Relative file attributes | 713.7 MiB | 150.7 MiB | 276.2 MiB | 88.5 MiB | 459.6 MiB |
| After 20 s idle | Two-file bulk threshold | 566.6 MiB | 147.0 MiB | 174.5 MiB | 144.1 MiB | 436.3 MiB |
| After 20 s idle | Relative file attributes | 713.7 MiB | 150.7 MiB | 277.3 MiB | 88.5 MiB | 460.6 MiB |
| After 40 s idle | Two-file bulk threshold | 569.0 MiB | 147.0 MiB | 175.5 MiB | 144.1 MiB | 437.3 MiB |
| After 40 s idle | Relative file attributes | 714.7 MiB | 150.7 MiB | 278.3 MiB | 88.5 MiB | 461.6 MiB |

The candidate held about 147 MiB more physical footprint at 20 seconds.
Its last-GC live heap was 3.7 MiB higher and allocated heap was 102.8 MiB
higher. It held fewer idle heap pages. The difference in `Sys` minus released
pages was approximately 24 MiB. Darwin physical footprint and Go runtime
counters cannot be subtracted as if they were a common ledger. Neither build
ran another garbage collection during the idle window. This pair points to
allocation and collection timing as a variable and does not establish where
all of the additional footprint came from. A separate controlled collection
and allocation profile can distinguish the currently reachable heap from
transient allocations and outside-runtime footprint. [Raw role samples and diagnostic patches](../research/performance-evidence/darwin-sparse-directory-heap.json.gz)

### Controlled collection and scanner allocation profile

Two counterbalanced local blocks repeated the five-worktree saved-file
workload with a test-only collection hook. All four cells matched 40 pairs
against the oracle. After 20 seconds of idle time, the sampler asked the
owned broker to collect once, waited two seconds, then asked it to collect
and release available pages and waited another two seconds. Each action
advanced the forced collection counter by exactly one. The primary timings
remain the uninstrumented trial results.

| Block | Mode | Broker footprint before GC | After GC | After collection and page release | Go live heap after GC |
| --- | --- | ---: | ---: | ---: | ---: |
| First | Two-file bulk threshold | 742.5 MiB | 677.0 MiB | 676.8 MiB | 146.0 MiB |
| First | Relative file attributes | 429.2 MiB | 421.9 MiB | 374.0 MiB | 146.1 MiB |
| Reverse | Two-file bulk threshold | 426.9 MiB | 412.3 MiB | 370.2 MiB | 146.1 MiB |
| Reverse | Relative file attributes | 620.1 MiB | 571.2 MiB | 543.3 MiB | 146.1 MiB |

The live Go heap converged to 146.0–146.1 MiB across all four cells. The
physical-footprint difference flipped between blocks and remained after both
operations. Go `Sys` minus released heap pages ended between 345.5 and 358.2
MiB across all cells. The retained Go heap and runtime page totals do not
explain the full difference in Darwin's footprint. The result weakens the
hypothesis that the faster path grew the live index. It does establish a
scanner allocation cost that can be investigated independently of residency.

Two isolated profiles ran 80 iterations of the same five-checkout scanner
benchmark. The reported byte totals are cumulative allocation volume.

| Scanner | Bytes per pass | Allocations per pass | Sampled bytes in `os.(*File).readdir` over 80 iterations |
| --- | ---: | ---: | ---: |
| Two-file bulk threshold | 19,159,398 | 246,023 | 352.58 MB |
| Relative file attributes | 23,705,020 | 263,405 | 849.95 MB |

The relative variant called `Readdirnames` to prove membership of a small
leaf before its per-file checks. `readDirectoryStream` under that first
relative pass accounted for 658.88 MB in the sampled allocation profile.
Combining the first file checks with an existing bulk membership observation
targets that call path while preserving a second relative observation. The
profile is isolated from timing comparisons. [Raw product trials, diagnostic patches, and allocation profiles](../research/performance-evidence/darwin-sparse-directory-forced-gc.json.gz)

## Paced admission from ten indexed worktrees to eleven

The local pilot exercised the indexed service through its regular MCP
entry point at review revision `83b3ac7` plus the descriptor-relative APFS
patch. The retained shared comparison used the same pinned native backend
directly through LSP. Both arms used the frozen large-corpus revision,
prepared offline Go caches, 11-second scheduled admission spacing, eight
warm pairs per context, and six warm-query workers. The admission boundary
issued one fixed background pair for each of the ten existing worktrees and
the eleventh worktree's two probes. The separate ten-only controls issued
the same ten background pairs. The median of five process-tree footprint
samples follows 20 seconds of settling. One of the shared daemon's five
ten-worktree samples was rejected, so its reported median covers four
valid samples.

| Metric | Indexed goplsd | Retained shared gopls |
| --- | ---: | ---: |
| Steady process-tree footprint at ten | 748.2 MiB | 11,245.8 MiB |
| Steady process-tree footprint at eleven | 765.6 MiB | 10,635.5 MiB |
| Largest sampled footprint | 958.3 MiB | 12,130.3 MiB |
| Initial ten admissions, total CPU | 109.67 s | 307.04 s |
| Initial admission median | 5.35 s | 7.86 s |
| Largest initial admission start lag | 3.44 s | 0.01 s |
| Warm pair p50 / p95 | 216.5 / 247.1 ms | 108.4 / 219.5 ms |
| Warm burst CPU | 20.91 s | 12.49 s |
| Whole admission boundary CPU | 12.79 s | 43.37 s |
| First correct pair for the eleventh checkout | 5.74 s | 10.45 s |

In this pair of trials, indexed goplsd used 93.3% less steady footprint at
ten and 29.5% of the shared daemon's whole-boundary CPU. It delivered the
first correct answer for the added checkout 45.1% sooner. Its warm median was 2.00 times
the shared daemon's and observed p95 was 12.6% higher. The warm latency
budget remains unmet. Individual changes in settled physical footprint are
reported directly because process-tree footprint can move during the two
idle windows.

All eleven indexed contexts remained live with no native sessions. The
transition added two metadata jobs, no metadata reuses, and 142,435,781
bytes hashed in the external-input build path. The retained external
inventory count stayed at one and its encoded size stayed at 1,032,192
bytes. The retained graph grew by 262,144 bytes. `Engine.discover` builds
an external inventory for a fresh checkout. `Engine.shareWitness` merges
equivalent inventories after the build. Sharing retained storage therefore
leaves repeat startup work on this path. An earlier reuse experiment needs
to prove the exact selected external scope, filesystem root incarnation,
and fresh file identities before reusing the compact witness. The existing
publication and request freshness checks still apply.

| Ten-only control | Indexed goplsd | Retained shared gopls |
| --- | ---: | ---: |
| Settled footprint | 789.1 MiB | 11,324.1 MiB |
| Warm pair p50 / p95 | 216.3 / 227.7 ms | 163.9 / 262.6 ms |
| Warm burst CPU | 20.52 s | 11.61 s |
| Ten fixed background pairs, CPU | 2.67 s | 4.55 s |
| Admission boundary CPU less ten-only control | 10.12 s | 38.83 s |

The separate background controls preserve the same operation count and
give a 3.84-fold estimated difference after subtraction. Admitting the
extra worktree can change scheduling and background request costs, so the
subtraction is an estimate. Use the complete boundary CPU for the primary
comparison. Shared gopls warmed faster at p50 in both comparisons. Its p95
varied between runs.

Four product cells completed and verified 320 warm pairs, 40 fixed
background pairs, and four queries on the added checkout. The indexed runs
kept ten retained contexts and the append run kept eleven. The corresponding
direct runs kept one shared daemon and ten or eleven LSP sessions. The pilot
covers the identical append scenario. Local body and API mutations, a second
corpus, and the full qualification sequence remain open. The raw attachment
contains both harness patches, the measurement adapter patch, and per-context
target and actual starts. To reproduce, apply the patches to `83b3ac7`, use the
relative file-attribute source from the repeat attachment, and pass
`--contexts 10 --scenarios saved --rounds 8 --repeats 1 --extended --smoke
--timeout 120 --memory-settle-seconds 20`. Select `--paced-append identical`
or `--paced-append ten-only` and the corresponding `indexed-batch` or
`shared-gopls` arm. [Paced trials and harness patches](../research/performance-evidence/darwin-paced-indexed-admission.json.gz)

## Combining the first APFS membership and attribute read

The next candidate replaces `Readdirnames` and the first relative file
check with the existing complete `getattrlistbulk` pass. The pass reads
membership and initial attributes together into the worker's existing
buffer. A second `getattrlistat` still verifies each file relative to the
same descriptor. The directory identity and pathname checks are unchanged.
When the directory lacks a usable generation, the fallback opens a separate
stream for the final membership check.

| Isolated scanner | One checkout median (range) | Five concurrent checkout median (range) | Bytes per five-checkout pass | Allocations per five-checkout pass |
| --- | ---: | ---: | ---: | ---: |
| Relative file attributes | 23.13 ms (23.08–23.18) | 97.49 ms (96.32–98.14) | 23,714,792 | 263,424 |
| Combined first bulk read | 22.35 ms (22.10–22.52) | 92.67 ms (92.43–93.83) | 14,640,933 | 211,830 |

Four five-iteration samples per arm used counterbalanced order. The
combined path reduced allocated bytes by 38.3%, allocations by 19.6%,
and five-checkout median time by 4.9%. Each scan matched the frozen revision
and reported zero bytes read for content hashing. The `watch` race suite
passed, including a same-size hard-link mutation, mapped files, and pathname
replacement. Three real-backend checks verified editor-overlay isolation,
divergent worktrees, and external module changes. These scanner allocations
are distinct from the naturally settled product footprint.

### Live MCP and editor pilot

Each pair kept five saved-file MCP clients active. The mixed pair also kept
one native editor and its unsaved buffer active. The saved-file pair ran
control first. The mixed pair ran the combined variant first. Each trial
verified 40 saved-file pairs, and each mixed trial verified eight overlay
queries. All cells recorded 50 checkout and 23 shared dependency observations.

| Workload | Mode | Saved-file p50 / p95 | Overlay p50 | Broker own warm CPU | Native own warm CPU | Tree warm CPU | Settled / peak footprint |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Saved | Relative file attributes | 196.8 / 212.0 ms | — | 9.39 s | — | 10.46 s | 499 / 904 MiB |
| Saved | Combined first bulk read | 207.4 / 339.3 ms | — | 8.83 s | — | 9.94 s | 493 / 859 MiB |
| Mixed | Relative file attributes | 450.3 / 904.5 ms | 10.80 ms | 10.25 s | 10.58 s | 22.34 s | 6,728 / 6,735 MiB |
| Mixed | Combined first bulk read | 214.2 / 351.8 ms | 0.32 ms | 9.20 s | 0.85 s | 11.18 s | 5,412 / 6,309 MiB |

Broker CPU fell by approximately 6% and 10% in the saved and mixed pairs.
All five saved-file clients saw a late-burst delay in the candidate run.
The saved p50 and observed p95 were higher. In the mixed pair the native
backend accounted for 9.73 s of the 11.16 s whole-tree CPU difference. The
mixed timings therefore cannot establish a latency improvement caused by
the scanner alone. Keep the candidate in the experiment while the tail
behavior is unresolved. [Raw product samples, source patch, and scanner runs](../research/performance-evidence/darwin-combined-directory-proof.json.gz)

## Reusing an external inventory during cross-checkout admission

The candidate reruns Go discovery for the new checkout and computes its
external input plan. It can borrow a published witness in the same index
engine only when the exact selected names, Go header policy, module files,
and pinned physical roots agree. The validation requires a newly completed
observation with the same revision and no aliases. The serialized build
holds the witness through publication or cancellation. A mismatch falls
back to the complete external scan. Both Go metadata loads and the normal
checkout and external readiness proofs still run.

The two-checkout regression showed that a second checkout can borrow a
current witness, that releasing the original checkout leaves the second
one usable, and that a change to an external Go signature with the same
size and mtime invalidates the old witness. The new checkout then uses a
complete scan and analyzes both affected packages. The regression detects
the missing reuse on the control. A separate scope test varies the selected
file set and replaces a root directory while keeping its logical pathname.
The full watch and semantic-index race suites passed. Three real-backend
checks covered worktree isolation, editor overlays, and external module
changes.

Four paced product cells kept ten saved-file worktrees active and admitted
one more while issuing the same ten background pairs. The identical pair
ran control first. The body-change pair ran the candidate first. The body
change was already present when the eleventh checkout joined. The pinned
backend, Go SDK, exact runtime client counts, and independent oracle were
the same as in the original paced pilot.

| Eleventh checkout | Mode | First correct pair | Whole-boundary CPU | External bytes hashed during boundary | Go metadata jobs | Type checks | Footprint at ten / eleven |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Identical | Control | 7.53 s | 14.33 s | 142,435,781 | 2 | 0 | 551 / 579 MiB |
| Identical | Reuse after discovery | 5.34 s | 13.59 s | 0 | 2 | 0 | 827 / 848 MiB |
| Body change | Control | 7.19 s | 14.03 s | 142,435,781 | 2 | 8 | 960 / 947 MiB |
| Body change | Reuse after discovery | 6.80 s | 13.37 s | 0 | 2 | 8 | 585 / 589 MiB |

External hashing during the first ten admissions fell from 1,424,357,810
to 142,435,781 bytes in both pairs, and the added checkout hashed zero
external bytes. On this filesystem the observation counters also reported
zero additional bytes hashed by the witness. The unchanged admission hit
2,045 existing artifacts in both modes. The body change hit 2,037 and type
checked the other eight. Whole-boundary CPU fell 5.1% and 4.7%,
respectively. First-correct wall time fell 29.0% and 5.5% in these pairs.
The order and timing of individual admissions varied, and the settled
footprint difference changed direction. The wide wall-time difference in
the identical pair exceeds the comparative CPU signal. Both paths still
run two Go metadata jobs for the added checkout.

### Checking the same external scope before and after Go discovery

A second candidate selects one possible donor using the new checkout's
observed `go.mod` digest and build tags. It records a fresh observation
before Go discovery. After the Go command, the exact selected external
scope must match the donor. An independent observation must confirm the
same external revision again before the build can drop the second Go
command. The ordinary readiness fences still apply. The test that mutates
the dependency between the preflight and the Go command preserves size and
mtime, forces full external discovery, and verifies that two Go commands
run. The full watch and semantic-index race suites and the three native
backend checks also passed on this candidate.

| Eleventh checkout | Mode | Go jobs for first ten / eleventh | Initial ten admissions CPU | Whole-boundary CPU | First correct pair |
| --- | --- | ---: | ---: | ---: | ---: |
| Identical | Control | 20 / 2 | 115.14 s | 14.33 s | 7.53 s |
| Identical | Reuse after discovery | 20 / 2 | 111.27 s | 13.59 s | 5.34 s |
| Identical | Reuse with before-and-after checks | 11 / 1 | 82.06 s | 11.64 s | 6.76 s |
| Body change | Control | 20 / 2 | 128.64 s | 14.03 s | 7.19 s |
| Body change | Reuse after discovery | 20 / 2 | 109.85 s | 13.37 s | 6.80 s |
| Body change | Reuse with before-and-after checks | 11 / 1 | 80.44 s | 9.77 s | 4.82 s |

With before-and-after checks, whole-boundary CPU fell 18.8% for an
identical checkout and 30.3% for the body change versus control. CPU for
the first ten admissions fell 28.7% and 37.5%. The second candidate had
steady footprint of 578 / 585 MiB across ten / eleven worktrees in the
identical cell and 706 / 721 MiB in the body-change cell. External hashing
was zero for the appended checkout. The extra verification added one
external observation per append compared with the first candidate. The
body-edit run still analyzed the same eight packages. The first-response
time in the identical run was lower than the original control and higher
than the first candidate. These are single-cell observations, including
natural scheduler and process-tree variation.

| Warm workload before append | Control p50 / p95 | Reuse after discovery p50 / p95 | Before-and-after checks p50 / p95 |
| --- | ---: | ---: | ---: |
| Identical cell | 241.9 / 303.8 ms | 249.6 / 274.7 ms | 296.3 / 386.7 ms |
| Body-change cell | 252.0 / 317.5 ms | 213.5 / 237.8 ms | 241.1 / 280.0 ms |

Warm times vary even though these requests use the same ten identical
worktrees. The before-and-after candidate remains experimental. Its
qualifications are local Darwin runtime checks and Linux arm64 and Windows
amd64 cross-builds. A counterbalanced repeat should isolate warm and first
response latency before promoting the candidate.

### Direct retained gopls control with the same body change

One retained shared-daemon cell used the same Go SDK, backend, source
revision, and exact body-change probes. It ran after the indexed cells.
Both modes ran ten fixed background pairs during admission. The whole
boundary includes those requests and the eleventh checkout's two probes.

| Body change at checkout eleven | Retained shared gopls | Indexed goplsd with before-and-after checks |
| --- | ---: | ---: |
| Settled footprint at ten | 10,296.5 MiB | 705.6 MiB |
| Settled footprint at eleven | 8,605.8 MiB | 720.9 MiB |
| Warm pair p50 / p95 | 234.0 / 358.0 ms | 241.1 / 280.0 ms |
| First correct pair at eleven | 20.87 s | 4.82 s |
| Whole admission boundary CPU | 37.41 s | 9.77 s |
| Maximum start lag among the initial ten admissions | 32.31 s | 6.60 s |

The indexed route used 93.1% less settled footprint at ten, 26.1% of the
boundary CPU, and returned its first correct pair 76.9% sooner. The first
ten admission targets matched. The actual starts differed by up to the
reported lag, so the two processes entered the append with different load
histories. This body-change comparison has one observation per mode.
The original identical shared pilot had substantially lower warm median
latency than the indexed route. A balanced qualification series should
measure both scenarios before drawing a general warm-latency conclusion.

All seven cells completed. Together they verified 560 warm pairs, 70 fixed
background pairs, and 14 queries on added worktrees. To reproduce, start
with the [original paced protocol](#paced-admission-from-ten-indexed-worktrees-to-eleven).
Apply the implementation patch over the relative APFS variant. Apply the
additional preflight patch for the before-and-after candidate. The same
driver and resource sampler collect `--paced-append identical` and
`--paced-append body` with `--arms indexed-batch` or `--arms shared-gopls`.
Native runtime checks outside Darwin remain open. [Raw samples, source patches, and runtime checks](../research/performance-evidence/darwin-cross-checkout-external.json.gz)

## Admitting a worktree with an exported API change

The eleventh worktree carried the frozen exported API change before
admission. The first ten worktrees kept the original source. Three local
Darwin arm64 cells ran in this order: retained shared gopls directly through
LSP, indexed goplsd with before-and-after checks through MCP, and the
indexed control that rebuilds the external inventory. The cells used the
same Go SDK, backend binary, and independent oracle. The two indexed cells kept all
eleven contexts live and used no native fallback sessions.

| API change at checkout eleven | Retained shared gopls | Indexed goplsd control | Indexed goplsd candidate |
| --- | ---: | ---: | ---: |
| First correct pair on worktree eleven | 11.41 s | 7.07 s | 4.00 s |
| Whole admission boundary CPU | 36.33 s | 14.10 s | 9.36 s |
| Warm pair p50 | 174.1 ms | 270.1 ms | 240.3 ms |
| Observed warm pair p95 | 418.3 ms | 701.6 ms | 341.9 ms |
| Warm burst CPU | 14.45 s | 22.19 s | 20.93 s |
| Settled footprint at ten | 10,342.7 MiB | 696.9 MiB | 800.8 MiB |
| Settled footprint at eleven | 10,069.7 MiB | 724.0 MiB | 787.5 MiB |
| Maximum initial admission start lag | 26.93 s | 8.11 s | 3.64 s |
| Go metadata jobs at append | — | 2 | 1 |
| External input hashed at append | — | 142,435,781 bytes | 0 bytes |
| New package type checks at append | — | 8 | 8 |
| Package artifact hits at append | — | 2,037 | 2,037 |

The index candidate reduced settled footprint at ten by 92.3%
and whole-boundary CPU by 74.2% against retained shared gopls.
Its first correct pair arrived 65.0% sooner in this run. It
had a 38.0% higher warm median. Both modes used 11-second
scheduled admission spacing. The largest initial start lag was
26.93 seconds for shared gopls and 3.64 seconds for the
candidate. One trial per mode and the different actual start histories
limit the latency comparison.

Against the indexed control, the candidate cut boundary CPU from 14.10
to 9.36 seconds, eliminated 142,435,781 bytes of repeat external hashing,
and reduced append discovery jobs from two to one. Both indexed arms ran
eight new package type checks and recorded 2,037 package artifact hits.
The three cells matched 240 warm pairs, 30 fixed background pairs, and
six queries on the added checkout. The appended answer digests differed
from the identical oracle and matched across modes. Each of the six steady
windows had five valid footprint samples.

Use the same [paced protocol](#paced-admission-from-ten-indexed-worktrees-to-eleven),
backend, and patches from the [previous archive](../research/performance-evidence/darwin-cross-checkout-external.json.gz).
Select `--paced-append api` and either `--arms shared-gopls` or
`--arms indexed-batch`. The archive binds the exact binary and harness
identities to that parent run. [Raw API-change trials](../research/performance-evidence/darwin-cross-checkout-api.json.gz)

## Repeating the API-change admission on x/net

The second corpus is the root module of `golang.org/x/net` at
`v0.59.0`. Its Go module archive maps to upstream commit
`540d04cfe5028e2655754591a4d3e08c586809f2` and the Go content checksum
`h1:5zfYln+w5XCxwrnMMJPufRgNoXEaGxl0wo5GqPXyues=`. The fixture script verifies the archive bytes and creates the
deterministic local Git commit `88d385c99a78826b3b1c65abafca3e52234d7952`. The same
Linux/amd64, CGO-disabled Go profile selected 260 non-test source files on
the local Darwin arm64 host. Dependency inputs came from an existing Go
module cache. Each measured cell copied the same prepared Go caches and
started with a fresh gopls disk cache.

The eleventh worktree changed the signature of
`internal/socket.NewConn`. The two probes covered its use from `ipv4`
and references to the socket `Conn` type. The independent oracle produced
distinct normalized answers for the identical, body-change, and API-change
variants. The paced cells ran candidate, retained shared, indexed
control, then independent. All retained the first ten clients while the
eleventh joined under the same ten-query background load. The independent
mode used ten separate gopls processes then eleven. The shared mode held
one daemon and eleven LSP sessions by the end. Both indexed arms used real
MCP clients and kept eleven indexed contexts with zero native sessions.

| x/net API change at checkout eleven | Independent gopls | Retained shared gopls | Indexed goplsd control | Indexed goplsd candidate |
| --- | ---: | ---: | ---: | ---: |
| First correct pair on worktree eleven | 1.24 s | 1.24 s | 1.58 s | 0.94 s |
| Whole admission boundary CPU | 4.37 s | 5.99 s | 2.91 s | 2.13 s |
| Warm pair p50 | 94.6 ms | 64.0 ms | 65.0 ms | 63.3 ms |
| Observed warm pair p95 | 232.7 ms | 132.2 ms | 78.2 ms | 69.8 ms |
| Warm burst CPU | 10.05 s | 8.81 s | 5.35 s | 5.23 s |
| Settled footprint at ten | 3,812.2 MiB | 1,586.1 MiB | 194.1 MiB | 152.6 MiB |
| Largest sampled footprint | 5,003.2 MiB | 1,688.0 MiB | 221.1 MiB | 184.9 MiB |
| Maximum initial admission start lag | 10.1 ms | 5.1 ms | 5.1 ms | 5.1 ms |
| Go metadata jobs at append | — | — | 2 | 1 |
| External input hashed at append | — | — | 24,258,294 bytes | 0 bytes |
| New package type checks at append | — | — | 4 | 4 |
| Package artifact hits at append | — | — | 285 | 285 |

The candidate used 96.0% less settled footprint than independent
gopls and 90.4% less than shared gopls. Its warm median was 33.1%
lower than independent and within 1.0% of shared. Its warm CPU was
48% below independent and 41% below shared. Admission boundary CPU fell
51% and 64%, respectively. Maximum start lag was at most 10.1 ms
across all four cells. Each mode ran once, with 80 warm samples. The
observed p95 describes this run.

The four full cells matched 320 warm pairs, 40 fixed background pairs,
and eight queries on the newly added checkout. The one-worktree smoke
verified eight more warm pairs. Both indexed arms rechecked four
packages at append and recorded 285 artifact hits. External inventory
reuse eliminated 24,258,294 bytes of hashing and reduced discovery
from two metadata jobs to one.

To reproduce, extract the fixture script, manifest, and fixture harness
from the archive. Run the script against a cache containing the pinned
`golang.org/x/net` module archive and its dependencies. Use the resulting
`repository` as `--source` and `seed` as `--module-cache-seed` with
`shared_index_oracle.py prepare x-net --offline-prepare`. Recompute the
oracle with the same Go SDK and backend, then run the paced API-change
protocol with the archived identities and each listed arm. [Raw x/net trials and fixture sources](../research/performance-evidence/darwin-cross-checkout-x-net.json.gz)

## What the current warm request spends time on

Separate instrumented runs of the before-and-after candidate kept five
worktrees active on each corpus. Each run verified 60 warm definition and
reference pairs. Instrumentation recorded two index lookups per pair and
wall-clock spans across the binding and both proofs. The checkout and
external checks overlap. The combined freshness proof is the request-level
duration. Fingerprint revision hashing ran 75 times on x/net and 72 times
on the large corpus. The timings above remain the uninstrumented comparison.

| Traced stage | x/net median (range), ms | Large corpus median (range), ms |
| --- | ---: | ---: |
| Binding through semantic result | 62.2 (34.1–100.0) | 241.5 (231.3–264.0) |
| Binding revalidation | 39.1 (25.7–72.9) | 48.8 (37.1–97.5) |
| Combined freshness proof | 23.5 (2.9–41.5) | 192.0 (136.6–222.4) |
| Checkout proof | 6.2 (2.9–18.6) | 128.9 (90.9–160.7) |
| External dependency proof | 23.3 (2.4–41.5) | 190.8 (134.3–222.4) |
| Index lookup per operation | 0.037 (0.011–1.308) | 0.715 (0.142–9.006) |
| Fingerprint revision hashing per scan | 0.193 (0.156–1.198) | 2.929 (1.954–11.348) |

Binding revalidation accounts for 39.1 ms of the measured path on x/net.
On the large corpus the largest stage is external freshness at 190.8 ms,
followed by checkout proof at 128.9 ms. Sixty x/net requests used 15
actual external scans. The large corpus used 12. This confirms that
sharing an observation removes duplicate work between concurrent requests
while the underlying scan still dominates the large-workspace latency.

The cumulative broker CPU profiles include startup and the warm burst.
File digest verification under the workspace resolver took 0.89 of
5.61 sampled CPU seconds on x/net and 0.87 of 34.93 on the large corpus.
Recomputing the fingerprint revision took 0.02 and 0.31 seconds. These
are overlapping profile totals. Caching the fingerprint revision alone
targets a small part of the end-to-end delay. A direct content-proof
comparison should measure coalescing for requests sharing one SDK on
x/net, and the per-file and directory verification on the large corpus.
The instrumentation and sanitized stage samples can be replayed independently
of the timing trials. [Warm proof trace and profile summaries](../research/performance-evidence/darwin-current-warm-proof-attribution.json.gz)

## Sharing live Go executable digest reads

The candidate shares an active full read of the same resolved Go SDK path
across callers in one resolver. A caller can use the result only when its
revalidation started before the read started. Later callers wait for a new
read. Each caller still checks its own path, expected digest, SDK defaults,
worktree, and module file. Cancellation leaves a peer's read live, and the
last caller releases the group. A subsequent call starts a fresh read.

Two counterbalanced blocks on each corpus used five worktrees on the
larger module and ten on x/net. The blocks reversed the order of the
unchanged indexed control and the candidate. Each x/net cell checked 240
warm pairs. Each large-corpus cell checked 60. All eight real MCP cells
matched independent native answers and kept every context in the index.

| Workload | Mode | Warm p50 / p95 | Warm CPU | Warm burst wall time | Settled footprint |
| --- | --- | ---: | ---: | ---: | ---: |
| x/net, block A | Control | 83.4 / 110.4 ms | 17.06 s | 2.575 s | 150.6 MiB |
| x/net, block A | Candidate | 80.7 / 126.9 ms | 15.95 s | 2.710 s | 182.3 MiB |
| x/net, block B | Control | 79.8 / 112.6 ms | 16.86 s | 2.670 s | 168.9 MiB |
| x/net, block B | Candidate | 80.3 / 120.6 ms | 15.78 s | 2.645 s | 187.7 MiB |
| Large corpus, block A | Control | 236.8 / 335.3 ms | 16.11 s | 2.981 s | 653.4 MiB |
| Large corpus, block A | Candidate | 251.7 / 295.2 ms | 15.63 s | 3.102 s | 493.9 MiB |
| Large corpus, block B | Control | 245.6 / 277.1 ms | 16.27 s | 2.990 s | 647.8 MiB |
| Large corpus, block B | Candidate | 239.8 / 337.9 ms | 15.29 s | 3.024 s | 762.8 MiB |

On x/net, warm CPU fell by 6.6% and 6.4%. Median latency moved in
opposite directions in the two blocks, while p95 rose from 110.4 to
126.9 ms and from 112.6 to 120.6 ms. On the large corpus both p50 and
p95 moved in opposite directions between blocks. Sharing full reads
serializes some requests that arrive after a read starts. The tail
regression outweighs the CPU reduction for the runtime hot path.

The `workspace` and `watch` race suites passed. A deterministic test
covered caller cancellation, a same-size/same-mtime write between
registrations, independent paths, and an atomic replacement after a
completed flight. It passed 30 additional race runs. Three local
real-backend checks verified worktree isolation, editor overlays, and
external module changes. The archive includes the exact patch and all
raw observations. Reuse the same pinned fixture, backend, and indexed
control as in the earlier trials. Use the saved `indexed-batch` arm,
one repeat per cell, a ten-second settle, and 24 rounds on x/net or
12 rounds on the large corpus. [Raw SDK digest study and patch](../research/performance-evidence/darwin-sdk-digest-flight.json.gz)

## Verifying the Go executable with a bounded file proof

The candidate captures a complete hash of the resolved Go executable in
its pinned directory. On subsequent requests it uses the existing file
proof to reuse the digest only if both observations still identify the same
content generation. A missing or ambiguous generation uses the full
content hash. Worktree identity, SDK defaults, and module files still
receive their existing checks. The qualified APFS fixture avoided reading
any SDK bytes across an unchanged check and rejected a replacement with
the same size, mode, and mtime.

The work exposed a race in the original file capture. A write after the
content read could pair the old digest with the new generation. A
controlled Darwin reproduction performed that write with the original
mtime restored, then showed that the next scan still returned the old
digest. The small fix samples the generation before and after the content
read and retains it only if both observations match. The exact PR source
at `03de349` reproduced the failure. With just the fix applied, the
regression, watch race suite, and three local real-backend isolation checks
passed. Linux arm64 and Windows amd64 watch tests cross-compiled. [Tested standalone commit](https://github.com/go-extras/goplsd/commit/c717caf274d4f34f284582015c92c080e35dbb1c) [Standalone patch](../research/goplsd-patches/guard-content-generation-capture.patch)

| Workload | Mode | Warm p50 / p95 | Warm CPU | Attach CPU | Settled footprint |
| --- | --- | ---: | ---: | ---: | ---: |
| x/net, block A | Control | 112.4 / 182.4 ms | 18.19 s | 16.53 s | 186.6 MiB |
| x/net, block A | Candidate | 138.3 / 273.0 ms | 16.06 s | 16.33 s | 161.6 MiB |
| x/net, block B | Control | 122.1 / 191.5 ms | 18.42 s | 17.09 s | 166.3 MiB |
| x/net, block B | Candidate | 93.5 / 158.4 ms | 14.72 s | 15.81 s | 162.9 MiB |
| Large corpus, block A | Control | 254.5 / 710.3 ms | 15.31 s | 56.06 s | 901.7 MiB |
| Large corpus, block A | Candidate | 229.7 / 309.4 ms | 15.09 s | 46.91 s | 480.4 MiB |
| Large corpus, block B | Control | 287.7 / 427.0 ms | 13.98 s | 48.48 s | 593.9 MiB |
| Large corpus, block B | Candidate | 216.4 / 244.7 ms | 14.53 s | 43.81 s | 686.1 MiB |

The saved-file MCP comparison used the same two independent corpora and
counterbalanced order as the digest-flight experiment. It verified 1,200
warm pairs across eight completed cells. One initial large-corpus control
returned an RPC error before its first answer. The same block ran again
with the original bounds, and the archive keeps the failed sample. On
x/net the candidate used 11.7% and 20.1% less warm CPU. Warm p95 moved from 182.4 to 273.0 ms in the first
block and from 191.5 to 158.4 ms in the second. The split in latency
prevents a sustained end-to-end speed claim. The combined patch also
includes the generation safety fix, so any attach difference includes
that change. On the large corpus the two samples have lower observed p50
and p95, with warm CPU changing by −1.4% and +3.9%. The failed control
and its variable tail motivate a repeated latency comparison.

A separate local benchmark called the production binding revalidation
with a retained single-worktree binding on the same direct SDK. Six
50-iteration samples per variant gave a median of 21.25 ms
for the control and 14.02 ms for the candidate. The raw samples
include per-block medians and the exact code. Use the same input paths
and SDK to rerun the previous MCP command with the combined patch or run
`BenchmarkRevalidateIndexedResolution/retained-evidence` separately.
[Raw SDK file-proof trials and source patch](../research/performance-evidence/darwin-sdk-file-proof.json.gz)

## Ending selected-file APFS reads after the last match

Shallow directory membership already has its own check against the
published generation. The candidate can finish a bulk attribute pass
after the last expected selected file matches. It still performs two
independent bulk passes. The later membership fence must agree with the
exact earlier generation before the observation is published. Unsupported
membership observations still read to the end of each directory stream.
A changed qualifying generation requires the complete inventory fallback.

In a separately instrumented 256-file fixture, both strategies matched every
selected file. Each pair made 4 bulk calls with complete
reads and 2 with the qualifying prefix. The race suite used
an actual directory rename and restoration with the original mtime to
show that the final fence rejects the changed generation. It also
exercised same-stat hard-link writes and a writable mapping. Three local
real-backend checks verified worktree isolation, editor overlays, and
external module changes. Linux arm64 and Windows amd64 watch tests
cross-compiled locally.

The separate scanner benchmark covered 128 shallow roots, each with
16 regular files. Four 12-iteration samples per arm validated the original
revision with zero content bytes rehashed.

| Scanner | Median | Sample range |
| --- | ---: | ---: |
| Complete bulk reads | 12.92 ms | 11.86–13.56 ms |
| Qualified prefix reads | 15.41 ms | 14.76–28.78 ms |

| Fresh saved-file mode | Warm p50 / p95 | Warm CPU | Settled footprint | Attach CPU |
| --- | ---: | ---: | ---: | ---: |
| Indexed control, block A | 256.0 / 335.7 ms | 16.29 s | 528.3 MiB | 50.15 s |
| Selected-only prefix, block A | 307.9 / 328.1 ms | 16.49 s | 468.8 MiB | 49.12 s |
| Indexed control, block B | 324.5 / 374.3 ms | 17.42 s | 639.8 MiB | 50.15 s |
| Selected-only prefix, block B | 262.3 / 383.5 ms | 16.70 s | 747.0 MiB | 49.59 s |
| Retained shared gopls | 369.4 / 1293.3 ms | 16.25 s | 9,416.3 MiB | 178.80 s |
| Five independent gopls processes | 470.5 / 1572.8 ms | 23.60 s | 13,743.6 MiB | 151.85 s |

The SDK, backend, and workload stayed fixed across all completed cells.
Each cell compared 60 independently verified pairs from five active
worktrees. The two indexed variants ran in opposite order in their second
block. The direct shared and independent gopls cells ran afterward. The
raw archive preserves all 6 attempts, with 6 completed.
Each direct arm is one trial. Prior direct-gopls samples show substantial
tail variation at the same cohort size. In this series, per-client request
ordinals 1–4, 5–8, and 9–12 produced pooled medians of 121, 566, and
400 ms for shared gopls, and 806, 454, and 394 ms for independent gopls.
The ordinal groups overlap in wall time. The process sampler attributed
16.12 of 16.25 warm CPU seconds to the shared daemon and 23.49 of 23.60
to the independent backend processes. The samples establish where CPU
was charged. They leave the backend's internal cause unresolved.

The prefix candidate's fresh warm median increased in block A and fell in
block B. Warm CPU varied by about one second across the four indexed
samples, and both variants recorded 35 total external observations per
trial. Removing two terminal calls in the small fixture left no repeatable
product latency gain.

Reproduce from the previous paced source with the standalone generation
guard applied to both builds. Apply the prefix patch to the candidate.
Run the archived shallow benchmark with `-benchtime=12x -count=2`, and
repeat the saved-file comparison with five worktrees, twelve rounds, a
ten-second settle, and fresh product processes. [Raw prefix-read study and source](../research/performance-evidence/darwin-bulk-selected-early-stop.json.gz)

### Explicit snapshot diagnostic on the same Mac

The guarded control also served 60 pairs against an explicitly selected
published version. Warm p50/p95 were 0.645/12.181 ms.
Obtaining the token used the ordinary current-input validation. The sample
answers for the selected version agree with the fresh oracle for the stable
workload. An explicit-version request has different freshness semantics
from a normal latest-input request.

A separate one-worktree control saved a prepared function-body edit, then
requested the current result. The first independently verified correct
answer arrived after 432.0 ms. The raw sample retains
the reconnect and retry fields. This is one save observation.


## Starting the dependency check during request routing

The candidate starts a live external-input observation once the request is
registered on the exact indexed context and published generation. It starts
while route validation runs. Rejected routes cancel and join their observation.
The ordinary observer adopts live work at the existing boundary. If the early
scan has already finished, the observer starts a fresh scan. The delivery
checks and generation fences remain in place.

Both five-worktree blocks produced 35 external observations for the control
and 47 for the candidate, including setup. The checkout count stayed at 70.
The 12 extra external observations match the 12 warm rounds. Starting a scan
with the leading request can start the scan before peers register. Requests
registered after it starts need another scan. Observed bytes covered by retained evidence
increased from 4.99 GB to 6.69 GB. The live observations rehashed zero external bytes across all four cells. This extra metadata work is enough to reject
this scheduling change. Broker CPU increased from 14.47 to 16.67 s in block A
and from 14.59 to 18.20 s in block B. The larger wall-time increase in block B
also reflects variation beyond the measured CPU increase.

The manager and watch race suites passed. Three local private-backend checks
passed for editor overlay isolation, worktree isolation, and external module
changes. Each saved-file cell serves 60 verified warm pairs using five
concurrent clients, and runs with a fresh process tree. The indexed order is
control, candidate, candidate, control. The direct shared and independent
gopls runs on five worktrees follow the indexed blocks. A separate pair is
assigned to five MCP clients in one checkout. All arms wait 20 seconds after
the first verified results and sample the physical footprint of the process
tree after a ten-second post-warm settle. The pre-warm pause is measured
separately from initialization and warm CPU. The observed p95 describes 60
pairs in one cell. The 12 rounds within each client are sequential, and client
rounds overlap.

| Fresh saved-file mode | Warm p50 / p95 | Warm CPU | Pre-warm idle CPU | Settled footprint | Attach CPU | Checkout / external scans |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Indexed control, block A | 241.1 / 353.3 ms | 16.37 s | 0.002 s | 913.1 MiB | 46.97 s | 70 / 35 |
| Early external scan, block A | 282.6 / 313.0 ms | 18.34 s | 0.003 s | 861.7 MiB | 46.92 s | 70 / 47 |
| Indexed control, block B | 268.5 / 319.1 ms | 16.52 s | 0.002 s | 711.1 MiB | 46.75 s | 70 / 35 |
| Early external scan, block B | 794.1 / 1263.6 ms | 20.29 s | 0.002 s | 482.1 MiB | 48.38 s | 70 / 47 |
| Retained shared gopls | 242.4 / 809.9 ms | 18.14 s | 1.280 s | 9,106.1 MiB | 160.91 s | — |
| Five independent gopls processes | 272.8 / 676.6 ms | 18.51 s | 6.081 s | 13,297.3 MiB | 139.91 s | — |

### Five clients in one checkout

| Fresh saved-file mode | Warm p50 / p95 | Warm CPU | Pre-warm idle CPU | Settled footprint | Attach CPU | Checkout / external scans |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Five MCP clients, indexed control | 158.9 / 184.1 ms | 8.64 s | 0.003 s | 682.2 MiB | 24.64 s | 34 / 23 |
| Five MCP clients, early external scan | 437.9 / 1128.1 ms | 15.58 s | 0.003 s | 694.8 MiB | 25.47 s | 46 / 35 |

The single-checkout pair showed the same cost direction. Checkout scans
increased from 34 to 46, and external scans from 23 to 35. Warm CPU rose
from 8.64 to 15.58 seconds, with a warm median of 158.9 versus 437.9 ms.
This one-block comparison shows the regression under a shared checkout.

### Five-worktree controls

With the pause, direct shared and independent gopls had warm medians of
242.4 and 272.8 ms. The two indexed controls were 241.1 and 268.5 ms. The
observed indexed p95 was 319–353 ms, compared with 809.9 ms for the shared
and 676.6 ms for the independent trial. The controls retained 711–913 MiB
of total physical footprint, compared with 9,106 MiB for one shared daemon
and 13,297 MiB for five independent processes. At the settled sample the
sampler counted six indexed processes, two shared-mode processes including
a descendant, and ten independent-mode processes including descendants.
The measurements cover the saved-file definition/references pair and one
native trial per mode. Previous trials used a different warm-phase boundary.

During the 20-second pause, the shared tree used 1.28 CPU seconds and the
independent tree used 6.08. The indexed controls used 0.002 seconds each.
The direct gopls trees still recorded 18.14 and 18.51 CPU seconds during the
subsequent burst. The sampler attributed 18.01 and 18.38 seconds of that CPU
to the backend processes themselves. The pause reduces overlap with startup
work. The process-level samples do not identify which internal backend
operations contributed to the latency of individual requests.

Run the saved-file harness on the guarded source of the preceding APFS study.
Apply the archived driver and sampler patches to each arm and the broker
patch to the candidate. Use `--contexts 5 --rounds 12 --pre-warm-settle-seconds
20 --memory-settle-seconds 10 --extended --smoke`. The one-checkout run uses
`--contexts 1 --clients-per-worktree 5`. All cells use macOS arm64, the same
pinned Go SDK and backend, and a Linux amd64 Go build profile with cgo and
workspace mode disabled. Each cell starts with an empty gopls disk cache,
copies prepared Go build and module caches, and leaves the OS cache
uncontrolled. The sampler caps the product process-tree footprint at 18 GiB
and excludes the measurement harness. The raw archive contains the per-cell
cache state, hashes, process samples, and full result digests.

[Early dependency scheduling, samples, and source patches](../research/performance-evidence/darwin-early-route-settled.json.gz)


## Sharing an active checkout proof

Five MCP clients share one checkout, profile, and published index. The
candidate extends the checkout observer to use the request registration that
already governs external-input sharing. A request can reuse an active scan
only when its registration precedes the scan start and refers to the same
lease and generation. A completed scan cannot serve a new request. The
observer keeps a scan alive for its remaining callers after cancellation.

The manager regression stages a same-size write with the original mtime
restored. An already registered peer can finish the original scan after the
leader cancels. A request registered after the write sees the new bytes. A
later request starts a new scan after the previous observation completes.
The real-backend isolation checks cover diverging worktrees, an editor
overlay, and an external module change.

The control and candidate reverse order across two blocks. The comparison
also opens five LSP sessions with one retained daemon and five more using
independent backend processes. Clients connect serially and run their warm
requests concurrently. Each completed row checks 60 definition/references
pairs against the same oracle. The warm phase starts after a 20-second
pause. The reported footprint covers the product process tree at the end
of a ten-second settle. Each native mode ran once.

| Fresh saved-file mode | Warm p50 / p95 | Warm CPU | Pre-warm idle CPU | Settled footprint | Attach CPU | Checkout / external scans |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Indexed control, block A | 166.8 / 210.4 ms | 8.81 s | 0.002 s | 639.9 MiB | 24.95 s | 34 / 23 |
| Shared checkout proof, block A | 159.5 / 189.9 ms | 7.02 s | 0.003 s | 955.0 MiB | 28.47 s | 23 / 23 |
| Indexed control, block B | 247.4 / 477.5 ms | 10.91 s | 0.002 s | 528.0 MiB | 25.56 s | 34 / 23 |
| Shared checkout proof, block B | 483.1 / 780.6 ms | 8.82 s | 0.003 s | 910.3 MiB | 24.21 s | 22 / 23 |
| Retained shared gopls | 118.9 / 212.7 ms | 8.59 s | 3.649 s | 3,279.3 MiB | 77.28 s | — |
| Five independent gopls processes | 123.6 / 274.4 ms | 8.95 s | 1.913 s | 5,837.0 MiB | 73.54 s | — |

The candidate reduced the total checkout scans from 34 to 23 in the first
block and from 34 to 22 in the second. Both candidate cells retained the
23 external scans of their control. Whole-tree warm CPU fell from 8.81 to
7.02 seconds and from 10.91 to 8.82 seconds, a reduction of 20% and 19%.
Broker own CPU fell from 7.16 to 5.27 seconds and from 8.87 to 6.92 seconds.

Latency moved in opposite directions. Warm p50 fell from 166.8 to 159.5 ms
in the first block and rose from 247.4 to 483.1 ms in the second. The second
candidate took 6.28 seconds of wall time for the warm burst and used 8.82 CPU
seconds. Its control used 10.91 CPU seconds over 3.50 seconds of wall time.
The counts and CPU support sharing in this topology. The measurements leave
the wall-time regression unresolved, so this patch remains experimental.

Retained shared and independent gopls had single-trial medians of 118.9 and
123.6 ms. Their settled process-tree footprints were 3,279 and 5,837 MiB,
compared with 528–640 MiB for the indexed controls and 910–955 MiB for the
candidate. The candidate had a larger settled sample in both blocks.
Sampled peak footprint stayed within 66 MiB of the paired control in all
four indexed cells. These snapshots capture Go heap and runtime retention at
one point in each fresh process. The results establish a footprint advantage
for indexed saved-file requests and a latency advantage for direct gopls
with all five sessions in one checkout.

Use the SDK, prepared caches, and sampler of the five-worktree series. Apply
the archived harness patch and use `--contexts 1 --clients-per-worktree 5
--rounds 12 --pre-warm-settle-seconds 20 --memory-settle-seconds 10 --extended
--smoke`. The broker patch applies to the same guarded control used in the
preceding section. The process count and oracle checks verify five active
MCP clients in one indexed context, five LSP sessions with one gopls daemon,
and five separate LSP backend processes.

[Live checkout proof, samples, and source patches](../research/performance-evidence/darwin-same-checkout-join.json.gz)


## Sharing a live Git worktree listing

Git revalidation launches `git worktree list` and selected-checkout
membership checks in parallel. The candidate lets requests reuse a
still-running listing for the same repository root, Git executable,
and common-directory incarnation. A request must have entered Git
validation before the listing started. It still validates its own
checkout membership and fences its Git pointers and root identity.
The last waiter cancels and joins the listing, and completed results
leave no cache entry.

The controlled scheduler test covers matching and replaced common
directories, requests admitted after a scan starts, leader cancellation,
and cleanup. The workspace and watch race suites passed on macOS, as did
the three real-backend checks for worktree and editor isolation and external
module changes. The workspace tests cross-compiled for Linux arm64.

All four trials matched the saved-file oracle for 60 warm pairs across five
concurrently active worktrees. Both blocks used fresh processes and opposite
arm orders. The SDK, backend, source corpus, and pre-warm pause match the
[direct shared and independent gopls controls](#five-worktree-controls).
Those separate direct runs measured warm p50 of 242.4 and 272.8 ms and a
settled process-tree footprint of 9,106 and 13,297 MiB.

| Fresh saved-file mode | Warm p50 / p95 | Warm CPU | Pre-warm idle CPU | Settled footprint | Attach CPU | Checkout / external scans |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Indexed control, block A | 253.5 / 289.0 ms | 16.37 s | 0.002 s | 765.8 MiB | 51.14 s | 70 / 35 |
| Share Git listing, block A | 264.1 / 413.6 ms | 17.18 s | 0.002 s | 743.4 MiB | 47.41 s | 70 / 35 |
| Indexed control, block B | 220.0 / 275.0 ms | 15.68 s | 0.002 s | 808.1 MiB | 50.98 s | 70 / 35 |
| Share Git listing, block B | 226.4 / 364.5 ms | 14.79 s | 0.003 s | 473.7 MiB | 45.51 s | 70 / 35 |

Warm p50 rose from 253.5 to 264.1 ms in the first block and from 220.0
to 226.4 ms in the second. Observed p95 rose from 289.0 to 413.6 ms and
from 275.0 to 364.5 ms. Whole-tree CPU rose from 16.37 to 17.18 seconds
in the first block and fell to 14.79 seconds from 15.68 in the second.
Checkout and external scan counts stayed at 70 and 35. The deterministic
test proves that concurrent callers can share a listing. The four product
trials show a p95 regression in both blocks, so the candidate remains a
research patch.

The raw archive contains the full samples, executable and oracle digests,
and source patch. Apply it to the guarded control used for the previous
five-worktree comparison and run the same saved-file arguments.

[Live Git listing, samples, and source patch](../research/performance-evidence/darwin-git-listing-join.json.gz)

## Paced admission with a live editor and unsaved buffer

The pilot tests ten warm worktrees while a native editor holds an unsaved
buffer. The editor adds a leading newline to a file containing an oracle
reference. This shifts its unsaved positions while every agent answer
must still match the saved-file oracle. The editor also resolves a marker
present only in its buffer before the agents connect, during warm queries,
during admission, and afterward. The eleventh worktree carries the frozen
exported API change. Admission includes ten fixed queries on the existing
worktrees plus the editor's overlay query.

| Mode | Agents ready | Warm p50 / observed p95 | Warm CPU | Settled footprint at 10 / 11 | First correct pair at 11 | Boundary CPU |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Admission candidate | 10 + 1 | 831.5 / 1504.2 ms | 56.49 s | 4,577.6 / 4,592.7 MiB | 10.80 s | 19.91 s |
| Indexed APFS build with other optimizations | 10 + 1 | 570.0 / 1329.5 ms | 33.25 s | 4,134.1 / 4,141.5 MiB | 4.53 s | 10.83 s |
| Retained shared gopls | 6 of 10 | — | — | — | — | — |
| Independent gopls processes | 5 of 10 | — | — | — | — | — |

Both indexed cells kept one native editor session before and after
admission. Each verified 80 warm saved-file pairs, eight warm overlay
queries, and all boundary results. Each used one Go metadata command to
admit the added checkout, hashed zero external input bytes in that build,
and reused 2,037 package artifacts while type-checking eight packages.
The optimized build combines several earlier experiments, so its CPU and
latency differences describe the whole build. Broker own CPU was 42.69 s
in the admission candidate and 26.45 s in the combined build. Native backend
own CPU was 8.22 and 4.05 s, respectively.

The first shared-daemon attempt stopped on an RPC error after six verified
agent attachments. Its sampled peak was 10,441.9 MiB. The independent
processes reached the 18 GiB process-tree guard while the sixth agent
was connecting. Five had returned verified answers and the editor was
still open. Both attempts remain in the archive and lack warm and admission
metrics. The launch failures describe these attempts on the measured host.
A diagnostic retry and ten-only controls are separate from this pilot.

Use the same pinned fixture, Go SDK, and gopls backend in all modes.
Use `--scenarios mixed-editor --contexts 10 --paced-append api --rounds 8
--extended --smoke --pre-warm-settle-seconds 20 --memory-settle-seconds 20`
with the archived driver and sampler patches. The 11-second schedule and
the six warm workers come from the frozen workload. The raw samples keep
both target and actual initial admission times. The sampler accounts for
the product tree and preserves all five settled physical-footprint samples.
[Raw mixed admission pilot, including incomplete direct controls](../research/performance-evidence/darwin-paced-editor-admission-pilot.json.gz)

## Ten-worktree controls with a live editor

The ten-only controls keep the same initial pacing, editor overlay, six warm
workers, and eight saved-file pairs per agent. Their boundary serves ten
background pairs and one editor operation. The API trials serve the same
operations while opening one more checkout. The warm stage is identical in
all completed cells up to that boundary.

| Mode | Initial agents | Agent p50 / observed p95 | Warm CPU | Settled footprint at ten | Editor p50 | Boundary CPU |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Admission candidate, API append | 10 ready | 831.5 / 1,504.2 ms | 56.49 s | 4,577.6 MiB | 5.26 ms | 19.91 s |
| Combined APFS build, API append | 10 ready | 570.0 / 1,329.5 ms | 33.25 s | 4,134.1 MiB | 1.90 ms | 10.83 s |
| Shared gopls, API append | 6 ready, RPC error | — | — | — | — | — |
| Independent gopls, API append | 5 ready, 18 GiB guard | — | — | — | — | — |
| Shared gopls, ten-only control | 10 ready | 176.3 / 460.8 ms | 20.21 s | 11,144.1 MiB | 0.65 ms | 2.07 s |
| Admission candidate, ten-only control | 10 ready | 786.1 / 1,532.2 ms | 54.61 s | 4,730.2 MiB | 4.30 ms | 5.55 s |

The matched ten-only pair measured 176.3 ms p50 for shared gopls and
786.1 ms for the admission candidate. The indexed control used 57.6% less
settled physical footprint. Agent attachment CPU was 152.32 s for the indexed
control and 369.08 s for shared gopls. The preceding editor startup used
44.35 and 43.13 CPU seconds, respectively.

The combined APFS build was 3.23× the shared median. The warm p50 threshold
for this control is 193.9 ms. Each completed row reports one trial.

After subtracting the 5.55 s indexed ten-only boundary from the 19.91 s
indexed API boundary, the estimated added CPU is 14.36 s. The boundaries
share ten fixed agent queries and one editor query. This subtraction combines
two fresh processes and includes any change in background scheduling during
the append.

The scope is saved-file agent definitions and references alongside one native
LSP editor. The agent result oracle and the shifted unsaved overlay checks
passed in every completed cell. The failed API attempts remain part of the
matrix. Read the pilot above for the API append and guard details.
[Raw attempts and reproducibility patches](../research/performance-evidence/darwin-paced-editor-admission.json.gz)

## Compare the API append with shared gopls

The shared-daemon retry completed the mixed API append. It kept the pinned
backend, identical oracle, cache preparation, initialization options,
11-second pacing, and memory guard. Additional diagnostic capture records
LSP error details locally. The retry produced no RPC error. The cause of the
original error remains unresolved and the original attempt stays in the
comparison archive.

| Mode | Warm p50 / observed p95 | Warm CPU | Settled footprint at ten / eleven | First correct pair at eleven | Boundary CPU |
| --- | ---: | ---: | ---: | ---: | ---: |
| Retained shared gopls, retry | 193.1 / 1,369.0 ms | 26.14 s | 10,878.7 / 8,604.5 MiB | 14.50 s | 43.71 s |
| Admission candidate | 831.5 / 1,504.2 ms | 56.49 s | 4,577.6 / 4,592.7 MiB | 10.80 s | 19.91 s |
| Indexed APFS build with other optimizations | 570.0 / 1,329.5 ms | 33.25 s | 4,134.1 / 4,141.5 MiB | 4.53 s | 10.83 s |

Each completed arm verified 80 warm agent pairs, eight warm overlay queries,
and the full admission boundary. The combined APFS build used 62.0% less
settled physical footprint at ten and 51.9% less at eleven. Its first correct
pair arrived 68.7% sooner. Its warm median remained 2.95× the shared median.
Shared gopls p95 was 1,369.0 ms here and 460.8 ms in the separate ten-only
control. These individual tails vary substantially between runs. The indexed
and shared cells also had maximum initial admission lags of 9.51 and 21.55 s,
respectively, so their runtime histories differed despite the same schedule.

Subtracting the shared ten-only boundary gives an estimated 41.63 s of
added shared CPU, compared with 14.36 s for the indexed admission candidate.
This produces a 2.90× difference for the selected API change. It combines
separate processes and applies to this pair of trials. Only the admission
candidate has a matching indexed ten-only control. The combined APFS row
therefore reports whole-boundary CPU.
[Raw retry and diagnostic driver patch](../research/performance-evidence/darwin-paced-editor-shared-retry.json.gz)


## Isolate the APFS directory proof with a live editor

The candidate applies bulk directory attributes, qualified shallow membership,
and relative small-leaf verification to the exact admission candidate. The
experiment uses five concurrent saved-file agents and one native editor. It
shifts an oracle reference in the unsaved overlay, verifies 60 agent pairs
and 12 editor queries per completed cell, and confirms one native editor
session in each indexed arm. The planned second block reversed the arm order.
Control B stopped on an RPC error before its first verified agent answer.
The report preserves the failed attempt and a retry after the direct arms.

| Mode | Outcome | Agent p50 / observed p95 | Warm CPU | Broker own CPU | Settled footprint | Editor p50 | Checkout / external scans |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Admission control A | Complete | 618.2 / 1,756.3 ms | 41.94 s | 32.12 s | 6,424.4 MiB | 1.50 ms | 60 / 24 |
| APFS directory proof A | Complete | 370.2 / 1,064.8 ms | 29.21 s | 21.91 s | 5,793.9 MiB | 3.16 ms | 60 / 27 |
| Admission control B | 0 ready, RPC error | — | — | — | — | — | — |
| APFS directory proof B | Complete | 345.8 / 1,059.5 ms | 27.48 s | 20.06 s | 5,131.9 MiB | 2.92 ms | 60 / 24 |
| Admission control B, retry | Complete | 617.9 / 1,204.3 ms | 37.52 s | 31.37 s | 6,782.0 MiB | 4.94 ms | 60 / 24 |
| Retained shared gopls | Complete | 603.5 / 1,093.1 ms | 27.44 s | — | 12,189.6 MiB | 3.31 ms | — |
| Independent gopls processes | Complete | 346.1 / 1,014.8 ms | 25.58 s | — | 14,925.2 MiB | 11.29 ms | — |

Block A measured 618.2 to 370.2 ms p50 and 41.94 to 29.21 s whole-tree warm
CPU. Broker own CPU moved from 32.12 to 21.91 s. Checkout proof counts were
60 and 60. External counts were 24 and 27.

The B comparison with the later control retry measured 617.9 to 345.8 ms p50
and 37.52 to 27.48 s whole-tree warm CPU. Broker own CPU moved from 31.37 to
20.06 s. Checkout proof counts were 60 and 60. External counts were 24 and
24.

Proof counts include the query burst and both settle windows after admission.
The status calls run outside measured warm CPU. The direct controls use the
same pinned backend and oracle. Each direct mode runs once. Each settled
footprint is one sample taken after ten seconds. Before the warm burst,
all arms wait 20 seconds after their first verified answers.

The candidate cut p50 by 40.1% against control A and by 44.0% against the
later control B retry. Whole-tree CPU fell by 30.4% and 26.8%. Both candidate
cells recorded 60 checkout scans and zero external bytes rehashed. External
scan counts stayed the same in the B comparison and rose in A. The savings
therefore survive the same number of checkout scans, with no decrease in
external checks.

The candidate's 345.8–370.2 ms p50 was close to independent gopls at
346.1 ms. The two candidate samples used 61.2%–65.6% less settled physical
footprint. Independent gopls used 25.58 CPU seconds in the warm phase and
the indexed candidate used 27.48–29.21 s. Shared gopls measured 603.5 ms
p50 in its one cell. These direct controls describe the measured host and
five concurrent saved-file agents with a live editor.

The exact candidate passed the Darwin race suites, the directory proof
regressions, and the three real-backend isolation and external-change checks.
The watch tests cross-compiled for Linux arm64 and Windows amd64. Apply the
archived source patch to the admission candidate and run `--contexts 5
--scenarios mixed-editor --rounds 12 --extended --smoke
--pre-warm-settle-seconds 20 --memory-settle-seconds 10` with the same prepared
fixture, Go SDK, and backend. The diagnostic retry completed, and the first
control B failure remains in the raw samples.
[Tested candidate source](https://github.com/go-extras/goplsd/commit/54253571dddea88ee0e265f44a25dadfd7d8562c)
[Raw attempts, exact patches, and checks](../research/performance-evidence/darwin-bound-directory-proof.json.gz)

## Isolated APFS proof at ten worktrees

The exact source from the five-worktree APFS study completed one API append
cell with ten indexed agents and one native editor. It served the same
80 verified agent pairs, eight overlay queries, and admission boundary as
in the preceding comparison.

| Mode | Agent p50 / observed p95 | Whole-tree warm CPU | Broker own warm CPU | Footprint at ten / eleven | First correct pair at eleven | Boundary CPU |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Shared gopls, completed retry | 193.1 / 1,369.0 ms | 26.14 s | — | 10,878.7 / 8,604.5 MiB | 14.50 s | 43.71 s |
| Admission candidate | 831.5 / 1,504.2 ms | 56.49 s | 42.69 s | 4,577.6 / 4,592.7 MiB | 10.80 s | 19.91 s |
| Combined APFS build with other optimizations | 570.0 / 1,329.5 ms | 33.25 s | 26.45 s | 4,134.1 / 4,141.5 MiB | 4.53 s | 10.83 s |
| Isolated APFS directory proof | 444.2 / 1,010.3 ms | 49.84 s | 29.19 s | 4,223.4 / 4,229.1 MiB | 4.70 s | 11.81 s |

The isolated change reduced warm agent p50 by 46.6% and broker own CPU by
31.6% relative to the admission candidate. Both cells recorded 100 checkout scans by
the end of the warm phase. The isolated candidate
performed 85 external observations versus 80. Shared gopls still had the
lower warm median by a factor of 2.30 in this comparison. Each row represents
one completed cell, and the shared row comes from the diagnostic retry.

The native backend's attributable warm CPU was 14.55 s in the isolated cell,
versus 8.22 s for the admission candidate and 4.05 s in the combined build.
The isolated cell's editor p50 was 25.62 ms across eight queries. The other
indexed cells observed 5.26 and 1.90 ms. This difference remains open for
attribution. The isolated source also reused 2,037 package artifacts, ran
one Go metadata command, hashed zero external input bytes in the build, and
checked eight packages on the API append.
[Raw isolated APFS trial](../research/performance-evidence/darwin-paced-editor-isolated-apfs.json.gz)

### Integrated admission candidate checks

The integrated candidate combines the admission optimization and APFS proof
with the Linux watcher and editor review fixes. The exact source passed
four Darwin race suites and ten product checks using the pinned native
backend. The product checks exercise independent disk and overlay results,
editor survival under eviction and native session pressure, retained graph
reuse after a body edit, divergent worktrees, and external module changes.
An offline Linux arm64 guest on the same Mac passed the watcher suite, the
editor polling and refresh tests, and an unprivileged watcher subset. The
record lists skipped cases. The Windows amd64 watcher tests cross-compiled.
The performance rows above use the separate isolated APFS commit.
[Integrated candidate source](https://github.com/go-extras/goplsd/commit/50725e2d044e2732e344e73ffdb47cd551a058bb)
[Exact candidate verification record](../research/performance-evidence/integrated-indexed-admission-checks.json)

## Warm CPU profile of the integrated broker

A diagnostic build of the integrated candidate recorded the broker's CPU
profile only during the warm burst. The local harness used start and stop
signals to an owned process and wrote the profile to its private output
directory. The benchmark kept ten active saved-file agents and one native
editor. It verified all 80 warm agent pairs and eight overlay queries.
Use the preceding uninstrumented trials for performance comparisons.

The 9.39-second window produced 26.61 sampled broker CPU seconds.
`syscall.rawsyscalln` and `syscall.Syscall6` accounted for 21.73 flat CPU
seconds together, or 81.66% of all broker samples.

| Stack or operation | Inclusive sampled CPU | Share |
| --- | ---: | ---: |
| Retained-snapshot verification workers | 20.07 s | 75.42% |
| APFS bulk record reads | 6.10 s | 22.92% |
| Openat | 5.56 s | 20.89% |
| Small-leaf descriptor verification | 5.20 s | 19.54% |
| Exact index lookup closure | 0.20 s | 0.75% |

Inclusive stack rows overlap. The dominant cost is still filesystem proof
work, including reading attributes and opening directories. The next
comparison measures whether requests registered before routing can share
more of the same live dependency verification. It keeps both the binding
checks and generation fence for each request.
[Decoded samples, exact instrumentation, and verified workload](../research/performance-evidence/darwin-integrated-warm-broker-profile.json.gz)


## Share more live dependency checks through routing registration

The candidate records each request's registration time before routing. Once
the binding and admission checks succeed, the request can join a live scan
for the same pinned dependency scope if its lease, published generation,
and request sequence still match. Only requests registered before that
scan began can join. Cancellation, later requests, and generation changes
use the observation coordinator's separate freshness windows.

Each completed cell serves ten saved-file agents alongside one native editor,
with 80 verified agent pairs and eight queries into the unsaved overlay. The
indexed pair runs in each order. The earlier direct shared gopls control
uses the same ten-only workload, SDK, backend, and prepared caches.

| Mode | Outcome | Agent p50 / observed p95 | Warm CPU | Broker own CPU | Settled footprint | Editor p50 | Checkout / external scans |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Integrated control, A | Complete | 413.2 / 727.9 ms | 38.00 s | 28.07 s | 5,090.6 MiB | 30.22 ms | 80 / 35 |
| Early registration, A | Complete | 343.2 / 523.0 ms | 37.07 s | 21.72 s | 4,465.1 MiB | 10.33 ms | 80 / 16 |
| Integrated control, B | Complete | 662.5 / 1,106.5 ms | 44.47 s | 28.05 s | 4,840.5 MiB | 30.52 ms | 80 / 34 |
| Early registration, B | Complete | 334.4 / 614.6 ms | 37.06 s | 21.76 s | 4,231.2 MiB | 9.73 ms | 80 / 16 |
| Shared gopls, earlier matched control | Complete | 176.3 / 460.8 ms | 20.21 s | — | 11,144.1 MiB | 0.65 ms | — |

Block A recorded 35 and 16 external observations, and 413.2 and 343.2 ms
p50. Both variants performed 80 checkout scans. Broker
own CPU moved from 28.07 to 21.72 s. Whole-tree CPU moved from 38.00 to
37.07 s.

Block B recorded 34 and 16 external observations, and 662.5 and 334.4 ms
p50. Both variants performed 80 checkout scans. Broker
own CPU moved from 28.05 to 21.76 s. Whole-tree CPU moved from 44.47 to
37.06 s.

The counts cover the burst and the two settle windows after initial
admission. Status sampling stays outside measured warm CPU.
The archive includes the exact control, profile reference, native comparison,
and all attempts. Each p95 describes 80 paired calls in one trial.

The candidate reduced the shared dependency observation count to 16 in
both orders and kept all 80 checkout observations per cell. Broker own CPU
fell by 22.6% and 22.4%. Whole-tree warm CPU fell by 2.4% and 16.7%. The
native editor backend had variable CPU across the four cells, so the
broker-only and whole-tree changes answer different questions. The earlier
matched native warm p50 of 176.3 ms leaves a gap to the candidate's
334.4–343.2 ms.

The lease and generation regression tests and the local pinned-backend
checks passed. The Linux arm64 watcher and editor tests passed in an offline
guest on the same Mac, including the registration regression and an
unprivileged watcher subset. The Windows amd64 command cross-built.
[Tested candidate source](https://github.com/go-extras/goplsd/commit/003d06c375a887b36269d7a6667b16e7a736c615)
[Raw attempts and reproducibility patches](../research/performance-evidence/darwin-integrated-registration.json.gz)

### Ending flat-directory bulk reads after the last expected record

A separate APFS probe changed directory membership by creating, renaming,
and unlinking a file. It restored the original directory mtime after each
mutation. The generation and change time differed from the original in all
72 observations. These samples cover the tested filesystem and operations.

The prototype fenced the retained directory observation before and after the
original scan. It stopped each of two later bulk reads once all expected
records matched and required the same path and directory generation again.
The restored-mtime mutation regression and the watch race suite passed.

| Flat directory scanner | Median | Sample range | Samples |
| --- | ---: | ---: | ---: |
| Complete bulk reads | 2.57 ms | 2.53–2.61 ms | 4 |
| Directory-fenced prefix | 3.95 ms | 3.72–4.36 ms | 4 |

Each sample ran 100 retained observations across 96 directories of 16 Go
files. Every successful observation matched the same revision and hashed
zero content bytes. Ending the reads early with the additional generation
fences cost 54.0% more at the median. The experiment remains a scanner-only
negative result.
[Raw directory mutations, samples, and experiment source](../research/performance-evidence/darwin-apfs-flat-prefix.json.gz)


### Two complete reads on one checked directory descriptor

The second APFS scanner prototype opens a flat leaf directory relative to
its pinned parent, checks its filesystem once, and rewinds that descriptor
for a second complete read. Both reads still cover every directory record.
The pathname, membership, and generation checks remain active. The race
suite passed, including a same-descriptor regression that detects a newly
created file after restoring the directory mtime.

| Order | Control median | One descriptor median | Observations per arm |
| --- | ---: | ---: | ---: |
| Control then candidate | 7.52 ms | 2.45 ms | 2 × 100 |
| Candidate then control | 2.89 ms | 2.25 ms | 2 × 100 |

The first control block varied from 4.50 to 10.54 ms. The reverse-order
block measured 2.85–2.94 ms for the control and 2.24–2.27 ms for the
candidate. Across all four samples per arm, allocations fell from about
3,762 to 3,089 per observation. This is a scanner-level result on 96 flat
leaf directories of 16 Go files. Measuring impact on the mixed agent and
editor workload requires an end-to-end comparison.
[Raw samples, regression, and prototype source](../research/performance-evidence/darwin-apfs-flat-stream.json.gz)


### APFS descriptor reuse with five agents and an editor

The product comparison used the pinned backend and the early-registration
build as control. All four cells completed with five saved-file MCP agents
and a native LSP editor. Each cell verified 40 agent pairs and eight queries
into the unsaved overlay. Block B reversed the order. The race suite and
three pinned-backend tests passed, including overlay and worktree isolation
and external dependency revalidation.

| Directory stream | Agent p50 / observed p95 | Whole-tree warm CPU | Broker warm CPU | Editor p50 | Settled footprint | Checkout / external scans |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Two descriptors, A | 709.8 / 897.2 ms | 26.85 s | 12.55 s | 23.37 ms | 6,528.6 MiB | 40 / 8 |
| One descriptor, A | 555.7 / 1,012.4 ms | 23.40 s | 11.20 s | 10.31 ms | 5,475.4 MiB | 40 / 9 |
| Two descriptors, B | 700.9 / 1,091.6 ms | 29.37 s | 12.16 s | 16.61 ms | 6,213.2 MiB | 40 / 8 |
| One descriptor, B | 639.2 / 1,240.3 ms | 27.04 s | 11.57 s | 9.70 ms | 6,609.0 MiB | 40 / 8 |

The candidate reduced agent p50 by 21.7% and 8.8%, and broker warm CPU by
10.8% and 4.9%. Observed agent p95 increased by 12.8% and 13.6%. The two
settled footprint samples moved in opposite directions. Each p95 describes
40 pairs in one trial, and each footprint is one sample after ten seconds.
The paired results support a median and CPU gain in this workload and raise
a tail-latency regression. The change remains experimental.
[Raw attempts and reproducibility inputs](../research/performance-evidence/darwin-apfs-flat-stream-product.json.gz)


## Reusing a directory descriptor for APFS descent and listing

The checkout proof profile attributed much of `openat` to two operations
on the same directory. The scanner opens it for rooted descent and opens
it again to obtain an independent name stream. This prototype reads the
first stream from the descriptor already selected for descent. Descendant
opens are relative to that descriptor and accept one component at a time.
Each directory must match its retained identity and nonzero generation.
A separate relative pathname check binds the nested descriptor to the name
its parent selected. Sparse directories still list all names and check each
regular file twice. Dense directories still use two complete bulk passes,
with an independent stream for the second pass. Unsupported or changed
inputs take the existing rooted scanner.

| Order | One checkout control → cursor | Five concurrent checkouts control → cursor | Five-checkout allocations control → cursor |
| --- | ---: | ---: | ---: |
| Control then cursor | 45.87 → 33.33 ms | 185.83 → 123.80 ms | 263,429 → 154,722 |
| Cursor then control | 36.07 → 40.72 ms | 133.61 → 113.75 ms | 263,434 → 154,724 |

Each cell contains two benchmark samples with five measured passes per
sample. The five concurrent checkouts improved in both orders. The one-checkout
latency moved in opposite directions. The first five-checkout control ranged
from 146.87 to 224.79 ms. The raw artifact retains that spread and the
reverse-order result. All passes verified the retained revision and hashed
zero source bytes.

The watch race suite passed. The recursive regression retained equality
with a cold scan across a hard-link content edit with restored mtime,
new-file membership with restored directory mtime, and a renamed child.
It also exercised symlink and FIFO replacements and cancellation. The
engineering comparison uses the [Darwin attribute ABI](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlist.2)
and [single-component descriptor-relative opens](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/open.2).
[Raw scanner samples, regression, and tested patch](../research/performance-evidence/darwin-apfs-recursive-cursor-scanner.json.gz)


### Five active worktrees with recursive APFS descent

Each completed cell used five saved-file agents and a live native editor.
It verified 40 semantic pairs and eight queries into the unsaved overlay.
The indexed cells ran in both orders. The direct shared and independent
controls each ran once with the same backend, SDK, fixture, and oracle.
The memory values are single settled physical-footprint samples.

| Mode | Outcome | Agent p50 / observed p95 | Whole-tree warm CPU | Broker warm CPU | Settled footprint | Editor p50 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Indexed control, A | Complete | 661.9 / 1,090.2 ms | 27.07 s | 11.48 s | 4,132.8 MiB | 16.34 ms |
| Recursive cursor, A | Complete | 878.4 / 1,122.2 ms | 28.22 s | 11.43 s | 6,017.6 MiB | 15.39 ms |
| Indexed control, B | Complete | 697.7 / 994.5 ms | 29.43 s | 11.05 s | 5,683.3 MiB | 9.35 ms |
| Recursive cursor, B | 0 ready, RPC `-32803` | — | — | — | — | — |
| Retained shared gopls | Complete | 818.3 / 1,325.3 ms | 22.46 s | — | 10,656.5 MiB | 3.59 ms |
| Independent gopls processes | Complete | 719.6 / 1,118.0 ms | 21.58 s | — | 16,372.5 MiB | 12.20 ms |

The completed candidate had higher latency and nearly identical broker CPU
in block A. Block B stopped on a request failure before the first verified
agent answer. The failure code does not identify the underlying cause.
The scanner result alone does not establish a product speedup. This
prototype remains experimental.

The save comparison uses one owned checkout with one agent and a native
editor. The fixture edits a function body and chooses an oracle answer that
differs from the original result. It checks the context and generation of
the correct answer and the retained index epoch. Each row describes one edit.

| Mode | Outcome | Save to first correct answer | Same index epoch | Failed attempts |
| --- | --- | ---: | --- | ---: |
| Indexed control | Complete | 538.4 ms | Yes | 0 |
| Recursive cursor | Complete | 594.4 ms | Yes | 0 |

The four pinned-backend service checks passed. The Linux arm64 and Windows
amd64 command builds succeeded. The experiment ran natively on macOS.
Both save cells published the independently expected answer, retained the
index epoch, and recorded zero additional metadata jobs. The 538.4 and
594.4 ms single edits describe latency in this pair.
[Raw attempts and direct controls](../research/performance-evidence/darwin-apfs-recursive-cursor-product.json.gz)


### Where the cursor ran in the product

A counted build verified 40 agent pairs and eight overlay queries in a
separate mixed run. The counters cover every retained verification worker.
During the timed query window they observed 47 deep-only scans and eight
scans with shallow roots. The manager counted 40 indexed checkout proofs
since admission. The deep-only diagnostic includes other scanner callers,
so it cannot be read as a per-agent count.

| Diagnostic scope | Scans | Manifest nodes examined by all paths | Nodes verified by the cursor | Cursor attempts completed |
| --- | ---: | ---: | ---: | ---: |
| Five-worktree scanner fixture | 10 | 106,110 | 78,440 | 460 / 460 |
| Mixed product, deep-only roots | 47 | 498,717 | 368,668 | 2,162 / 2,162 |
| Mixed product, includes shallow roots | 8 | 120,576 | 5,656 | 8 / 8 |

The cursor covered 73.9% of manifest nodes in both deep-only samples and
4.7% in observations with shallow roots. Every attempted cursor traversal
completed. The live deep-only traversal therefore reached the same coverage
as the scanner fixture. The remaining question is which stages account for
CPU and elapsed time during the live burst. The separate timing trials use
an uninstrumented build.
[Raw counts and diagnostic patches](../research/performance-evidence/darwin-apfs-recursive-cursor-coverage.json.gz)


## Why a faster checkout proof did not shorten the live request

The harness assigned a numeric marker to each agent pair. The broker used
that marker to record admission, binding revalidation, lookup, both filesystem
proofs, and response writing. Observation workers labeled their sampled CPU
by scope. Each completed cell verified 40 pairs and eight queries into the
unsaved editor overlay. This is diagnostic timing with tracing and CPU
profiling enabled. The uninstrumented product trial remains the comparison
for deciding whether to adopt the recursive cursor.

| Diagnostic cell | Outcome | Client p50 / observed p95 | Routing p50 | Checkout p50 | Dependency p50 | Combined proof p50 | Dependencies finished last | Sampled checkout / dependency / routing CPU | Total sampled broker CPU |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Indexed control, A | Complete | 413.8 / 1,000.0 ms | 175.6 ms | 157.3 ms | 230.0 ms | 230.2 ms | 40/40 | 6.20 / 2.16 / 0.74 s | 9.97 s |
| Recursive cursor, A | Complete | 479.4 / 1,040.3 ms | 208.4 ms | 126.7 ms | 229.9 ms | 230.2 ms | 40/40 | 5.63 / 2.03 / 0.71 s | 9.61 s |
| Recursive cursor, B | Complete | 431.1 / 862.7 ms | 216.2 ms | 131.2 ms | 196.9 ms | 198.1 ms | 40/40 | 5.19 / 2.01 / 0.74 s | 9.15 s |
| Indexed control, B | 0 ready, RPC `-32803` | — | — | — | — | — | — | — | — |

The first matched block reduced the checkout median from 157.3 to 126.7 ms
and sampled checkout CPU from 6.20 to 5.63 s. Its dependency median stayed
near 230 ms. The combined proof median moved from 230.2 to 230.2 ms. Both
filesystem proofs run concurrently. In all 120 verified queries the dependency
proof finished last. Routing contributed another 175.6–216.2 ms at the median.
The paired stage data preserves overlap and supports per-request attribution.

Each completed cell contained 40 independent checkout observations and eight
shared dependency observations. Thirty-two of the 40 dependency callers
joined a scan that had started by the time they reached its coordinator.
Their request registrations preceded the scan start. Starts after arrival
added at most 0.10 ms in these cells. The measured dependency cost was mainly
the live verification itself. Manager admission medians were below 0.02 ms.

The reverse control failed before the first verified agent answer with RPC
`-32803`. The earlier uninstrumented cursor cell also reported this generic
status. The traces do not identify their underlying causes.
[Raw request spans, observation timings, CPU labels, and instrumentation](../research/performance-evidence/darwin-apfs-critical-path.json.gz)


## Combine final shallow membership and pathname checks

The retained scanner ran a second shallow membership check and then opened
and statted every pinned pathname again. On APFS, the qualified membership
observation already binds the canonical pathname and returns the device,
inode, birth time, access, and generation. Its lookup rejects symlinks in
any path component. The candidate runs that second observation after all
other input checks and uses the matching attributes for both final checks.
Unqualified or changed directories still use the ordinary enumeration
and final pathname check. Root identity in the result stays the same.
[Darwin pathname attribute lookup](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/vfs/vfs_attrlist.c)

| Order | Existing scanner median | Combined check median | Existing allocations | Combined allocations |
| --- | ---: | ---: | ---: | ---: |
| Control then candidate | 29.65 ms | 23.15 ms | 9,945 | 8,920 |
| Candidate then control | 26.29 ms | 25.13 ms | 9,945 | 8,920 |

Each cell used two samples of 12 scans across 512 seeded shallow roots.
The reverse candidate samples ranged from 21.69 to 28.56 ms. The allocation
reduction held in both orders. The race suite passed. The focused check
exercised retained APFS identity, a benign membership change, replacement
after restoring mtime, a loss of list permission, and a symlinked root.
[Raw scanner measurements and tested patch](../research/performance-evidence/darwin-apfs-shallow-final-scanner.json.gz)


### Five worktrees with the combined final check

Five saved-file agents and one native editor run in each cell. Each successful
cell checks 40 agent pairs and eight queries into the unsaved overlay. The
pair runs in both orders. The status scan count covers the warm burst and
both settle windows. The measurements use the uninstrumented broker.

| Final root proof | Outcome | Agent p50 / observed p95 | Broker warm CPU | Whole-tree warm CPU | Settled footprint | External scans |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Existing check, A | Complete | 367.8 / 1,074.6 ms | 11.28 s | 23.86 s | 6,256.7 MiB | 8 |
| Combined check, A | Complete | 538.9 / 1,099.5 ms | 11.18 s | 24.89 s | 6,573.3 MiB | 8 |
| Existing check, B | Complete | 852.8 / 1,230.8 ms | 11.32 s | 28.98 s | 6,138.2 MiB | 8 |
| Combined check, B | Complete | 953.0 / 1,562.0 ms | 12.24 s | 30.38 s | 5,534.5 MiB | 8 |

All four cells completed with eight shared dependency scans and 40 checkout
scans after admission. The candidate increased agent p50 in both orders,
from 367.9 to 538.9 ms and from 852.9 to 953.0 ms. Broker CPU moved from
11.28 to 11.18 s and from 11.32 to 12.24 s. The single-cell settled memory
values moved in opposite directions. This experiment supports a scanner
allocation reduction. It does not justify enabling the combined check for
the product workload.

The native overlay, worktree isolation, external dependency change, and
incremental body edit service checks passed. The candidate builds for Linux
arm64 and Windows amd64. The runtime samples were collected on macOS.
[Raw attempts and reproducibility inputs](../research/performance-evidence/darwin-apfs-shallow-final-product.json.gz)


## Grouped Git membership with five worktrees and an editor

Five saved-file agents and one native editor run in each cell. Each successful
cell checks 40 agent pairs and eight queries into the unsaved overlay. The
pair runs in both orders. The status scan count covers the warm burst and
both settle windows. The measurements use the uninstrumented broker. The
integration uses a single rev-parse in the canonical membership case and retains separate
queries for ambiguous output. The workspace race suite verified both the
ordinary command count and a linked worktree with a newline in its path.

| Git membership proof | Outcome | Agent p50 / observed p95 | Broker warm CPU | Whole-tree warm CPU | Settled footprint | External scans |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Separate Git checks, A | Complete | 463.5 / 1,012.6 ms | 11.27 s | 26.22 s | 6,242.8 MiB | 8 |
| Grouped Git checks, A | Complete | 526.1 / 1,014.5 ms | 10.43 s | 25.05 s | 6,072.6 MiB | 8 |
| Separate Git checks, B | Complete | 775.2 / 1,392.0 ms | 12.21 s | 29.85 s | 5,868.3 MiB | 8 |
| Grouped Git checks, B | Complete | 413.6 / 977.7 ms | 10.37 s | 15.75 s | 6,086.1 MiB | 8 |
| Retained shared gopls, earlier matched cell | Complete | 818.3 / 1,325.3 ms | — | 22.46 s | 10,656.5 MiB | — |
| Independent gopls, earlier matched cell | Complete | 719.6 / 1,118.0 ms | — | 21.58 s | 16,372.5 MiB | — |

All four cells completed with 40 checkout scans and eight dependency scans
since admission. Broker warm CPU fell by 7.5% and 15.1% in the opposite
orders. Agent p50 moved from 463.5 to 526.1 ms in the first block and from
775.2 to 413.6 ms in the reverse block. Whole-tree warm CPU fell in both
blocks. In the reverse block the native editor backend used 13.80 s in
the control and 3.30 s with grouped Git checks. The measured broker CPU
reduction held across that variation, while the latency result differed by
order. The public source commit matches the tested files.
[Tested integrated source](https://github.com/go-extras/goplsd/commit/137d336d576b44b1d3021a6aec7953d7e075c170)

The native cells are earlier observations of the same workload, fixture,
pinned backend, SDK, and prepared caches. Their position in the table
provides a reference for scale. They were run in a separate series.

The native overlay, worktree isolation, external dependency change, and
incremental body edit service checks passed. The candidate builds for Linux
arm64 and Windows amd64. The runtime samples were collected on macOS.
[Raw attempts and reproducibility inputs](../research/performance-evidence/darwin-integrated-grouped-membership.json.gz)


## Guarded routing with five worktrees and an editor

Five saved-file agents and one native editor run in each cell. Each successful
cell checks 40 agent pairs and eight queries into the unsaved overlay. The
pair runs in both orders. The status scan count covers the warm burst and
both settle windows. The measurements use the uninstrumented broker. The
candidate builds on grouped Git membership. It runs the listing and the selected checkout
membership check concurrently when APFS binds the same Git administrative
paths across both observations. It uses a fresh generation proof to reuse
the previously verified Go executable bytes. Ambiguous Git and SDK inputs
retain the ordinary validation paths.

| Routing proof | Outcome | Agent p50 / observed p95 | Broker warm CPU | Whole-tree warm CPU | Settled footprint | External scans |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Grouped Git checks, A | Complete | 709.8 / 1,274.4 ms | 11.31 s | 24.04 s | 5,652.9 MiB | 8 |
| Guarded routing, A | Complete | 634.7 / 1,312.8 ms | 11.22 s | 26.90 s | 6,123.7 MiB | 8 |
| Grouped Git checks, B | Complete | 936.4 / 1,586.6 ms | 12.52 s | 27.81 s | 5,562.7 MiB | 8 |
| Guarded routing, B | Complete | 826.5 / 1,208.9 ms | 12.82 s | 28.16 s | 5,886.2 MiB | 12 |
| Retained shared gopls, earlier matched cell | Complete | 818.3 / 1,325.3 ms | — | 22.46 s | 10,656.5 MiB | — |
| Independent gopls, earlier matched cell | Complete | 719.6 / 1,118.0 ms | — | 21.58 s | 16,372.5 MiB | — |

The focused benchmark exercises five concurrent retained resolver bindings in
five real linked worktrees in an owned fixture. Each order has two samples of
five passes. All four cells performed zero Go subprocesses during retained
revalidation.

| Order | Grouped routing median | Guarded routing median | Git commands per five checkouts |
| --- | ---: | ---: | ---: |
| Grouped then guarded | 142.59 ms | 50.78 ms | 15 → 10 |
| Guarded then grouped | 155.70 ms | 54.80 ms | 15 → 10 |

In the mixed product runs agent p50 fell by 10.6% and 11.7%. Observed p95
moved in opposite directions. Whole-tree CPU rose by 11.9% and 1.3%.
Broker own CPU moved from 11.31 to 11.22 s and from 12.52 to 12.82 s.
The reverse candidate issued 12 dependency observations since admission,
compared with eight in the other cells. The first candidate also spent
3.38 more native-backend CPU seconds. These timings establish a routing
improvement in the focused check and a median gain in the mixed cells.
They leave the total CPU tradeoff open. Concurrent host activity was not
sampled in these four cells, so the timing variation remains unattributed.

The local race tests exercise cancellation while both Git commands are
active, a changed Git marker with restored mtime, nested and moved
worktrees, and an exact-size SDK replacement with restored mtime. The
observed file digest still has to match the generation on both sides of
the original content read.

The native cells are earlier observations of the same workload, fixture,
pinned backend, SDK, and prepared caches. Their position in the table
provides a reference for scale. They were run in a separate series.

The native overlay, worktree isolation, external dependency change, and
incremental body edit service checks passed. The candidate builds for Linux
arm64 and Windows amd64. The runtime samples were collected on macOS.
[Raw attempts and reproducibility inputs](../research/performance-evidence/darwin-integrated-routing-proofs.json.gz)


## MCP initialization and native editor CPU windows

The first diagnostic attempt on grouped Git routing admitted the editor and
verified its unsaved definition. Its first indexed agent then received RPC
`-32803` with `timeout` from `initialize`. The manager had applied the ordinary
30-second request budget to acquisition while the MCP bridge and the keeper
initializer allowed 120 seconds. That attempt did not capture the elapsed
initialization time. Earlier generic `-32803` recordings lack the underlying
error code.

The candidate applies the initialization budget when acquiring a context. An
earlier caller deadline still takes precedence. Ordinary tool dispatch keeps its
request budget. A simulated startup taking two seconds failed before the patch
with a one-second ordinary request budget. It passed after the patch, and a
500 ms caller deadline continued to cancel acquisition and release its pending
slot. Both manager and bridge packages passed with the race detector.

One local A/B set the ordinary deadline to two seconds. With the same pinned
SDK, backend, fixture, and oracle, the original CLI received `timeout` from MCP
`initialize` after 2.61 s. The patched CLI completed initialization
after 21.36 s and verified both subsequent warm request pairs.
Elapsed time covers the full MCP initialization RPC, including routing before
manager acquisition. Both arms captured service traces; this cell checks the
wire behavior under the forced limit. A separate mixed run with default
budgets completed all five initializations (28.47, 3.99, 4.28, 4.08, 4.26 s), 40 baseline warm
agent pairs, and eight unsaved editor definitions.

The mixed run then kept the same agents and editor connected. The window order was idle, editor only, agents only, agents + editor, agents + editor, agents only, editor only, idle. The harness ran an equal number of
operations on each repeated mode. It left five seconds after each active
window and collected the separate tail in the raw data. The diagnostic uses
the race-tested initialization patch on grouped Git routing.

| Active window | Agent pairs | Verified editor queries | Broker CPU | Native gopls CPU | Whole-tree CPU | Elapsed | Mac CPU busy |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Idle, 1 | 0 | 0 | 0.73 s | 0.0 ms | 0.73 s | 4,001 ms | 49.7 % |
| Editor only, 1 | 0 | 8 | 0.00 s | 7.6 ms | 0.01 s | 11 ms | 78.6 % |
| Agents only, 1 | 40 | 0 | 10.37 s | 0.3 ms | 12.08 s | 2,589 ms | 84.2 % |
| Agents + editor, 1 | 40 | 8 | 10.63 s | 6.6 ms | 12.45 s | 2,714 ms | 87.6 % |
| Agents + editor, 2 | 40 | 8 | 10.53 s | 5.7 ms | 12.29 s | 2,765 ms | 87.6 % |
| Agents only, 2 | 40 | 0 | 10.36 s | 0.0 ms | 12.06 s | 2,550 ms | 84.6 % |
| Editor only, 2 | 0 | 8 | 0.00 s | 6.7 ms | 0.01 s | 11 ms | 38.5 % |
| Idle, 2 | 0 | 0 | 0.62 s | 0.0 ms | 0.62 s | 4,002 ms | 44.1 % |

The first warm burst occupied 6.44 s and charged
12.95
CPU seconds to the native gopls process. In later editor-only and mixed windows,
the same live native gopls used under 8 ms per eight editor definitions. In the
later agent windows, the broker accounted for at least 85% of whole-tree CPU.
These observations separate the transient native spike from recurring broker
cost. They leave the source of the native spike open. The Mac was shared with
other work. Host-wide busy time was 84.2–87.6%
during the sustained agent windows. Host utilization over the approximately
11 ms editor windows reflects very few ticks.

The race tests and the pinned-backend service checks passed locally. The
candidate cross-built for Linux arm64 and Windows amd64. The runtime evidence
here is macOS arm64. [Raw attempts, phase samples, and patches](../research/performance-evidence/darwin-initialization-deadline-and-editor-cpu.json.gz)


## Matched steady worktree requests versus direct gopls

One local arm per mode ran in the order shared gopls, goplsd, independent
processes. Each used the same pinned backend and SDK, fixture revisions,
prepared offline Go caches, equivalent build profile, and native semantic
oracle. The native arms used direct LSP for five retained saved-file clients
and a sixth connection with its own unsaved buffer. The indexed arm ran five
MCP clients and one native LSP editor. Independent mode starts one gopls per
connection. Shared mode connects six sessions to one daemon. The indexed arm
uses the context initialization patch over grouped Git routing.

Each completed arm checked 40 saved-file definition/references pairs and
8 overlay definitions per mixed burst. It first ran a ten-second settle and
one warm burst. It then kept all sessions live and ran idle, editor, agents,
mixed, mixed, agents, editor, idle, with a five-second pause after each window.
The two later mixed windows serve the same number of operations as the first.
Each ordinal has 40 paired observations across five clients. The ranges
across ordinals show repeat variation within one process tree per mode.

| Mode | Outcome | First warm p50 | First warm CPU | Later mixed p50 | Later mixed CPU | Mac CPU busy, later mixed | Settled footprint | Sampled peak |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Retained shared gopls | Complete | 1,204.0 ms | 35.84 s | 157.9 ms / 141.3 ms | 7.91 s / 7.67 s | 97.8% / 96.2% | 10.60 GiB | 10.61 GiB |
| goplsd indexed + native editor | Complete | 528.1 ms | 26.17 s | 486.5 ms / 310.6 ms | 13.16 s / 11.86 s | 94.1% / 85.1% | 5.37 GiB | 5.63 GiB |
| Independent gopls processes | Complete | 828.9 ms | 22.18 s | 306.2 ms / 163.5 ms | 10.04 s / 6.40 s | 97.8% / 97.0% | 14.22 GiB | 15.59 GiB |

Compared with retained shared gopls, the indexed arm used 49.3% less settled physical footprint. Its later query p50 ratios were 3.08× and 2.20×. The corresponding whole-tree CPU ratios were 1.66× and 1.55×. Compared with independent gopls processes, the indexed arm used 62.2% less settled physical footprint. Its later query p50 ratios were 1.59× and 1.90×. The corresponding whole-tree CPU ratios were 1.31× and 1.85×.

The first warm burst follows admission and a fixed quiet window. The later
bursts expose the cost after the native sessions have served more requests.
The host varied in workload across arms. Host CPU busy ticks include the
measurement target and other host work. Whole-tree CPU sums the owned broker,
launchers, gopls and Go descendants. Settled memory is macOS physical footprint
sampled after the first burst. The measurements cover the two indexed semantic
operations and the editor overlay in this scenario. They use the pinned backend
directly for the native comparison.
[Raw attempts and matched inputs](../research/performance-evidence/darwin-steady-mixed-native-comparison.json.gz)


## Directory identity and access checks in late mixed bursts

A diagnostic build of the same initialization candidate recorded the steps of
retained filesystem verification. It kept five active agents and a native
editor connected. All previous result and unsaved-overlay verifications passed.
The two late mixed windows each verified 40 indexed pairs and eight editor
queries. A standalone diagnostic trace describes the scanner steps. Use the
preceding uninstrumented comparison for elapsed time and process-tree CPU.

| Proof inside the mixed window | Complete scans | Full proof | File workers | First shallow pass | Second shallow pass | Final bound paths | Provider presence |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| External, mixed 1 | 8 | 207.0 ms | 72.7 ms | 75.2 ms | 13.8 ms | 19.4 ms | 0.33 ms |
| Checkout-shaped, mixed 1 | 43 | 135.6 ms | 125.9 ms | 0.0 ms | 0.0 ms | 0.0 ms | 0.00 ms |
| External, mixed 2 | 8 | 212.4 ms | 97.2 ms | 50.3 ms | 13.5 ms | 17.5 ms | 0.33 ms |
| Checkout-shaped, mixed 2 | 43 | 132.8 ms | 126.5 ms | 0.0 ms | 0.0 ms | 0.0 ms | 0.00 ms |

The external scope had 15,072 entries, 1,213 shallow roots, and 108 possible
Go providers in each scan. Checkout-shaped scopes had 10,611 entries and
include the editor's periodic checks along with the agents' checkout checks.
The table reports an independent median for each stage. The first shallow
pass consumed 50.3–75.2 ms across the two external windows. Final pathname
checks took 17.5–19.4 ms. Provider checks took about 0.33 ms. The longest
external worker took 1.18 times the mean worker duration at the median in
both mixed windows. Equalizing observed worker durations alone would have
saved about 11–14 ms in those samples, with no change to the serial steps.

### Replace an open/stat/close path check with directory attributes

The first candidate tries the existing positive no-symlink attribute proof
before the descriptor-based path check. It requires the returned device,
inode, birth time, directory type, generation and list/search access to
qualify. Other results use the ordinary descriptor path. The identity check
regressions passed on the local Mac, including an ancestor symlink, exact-path
replacement with restored mtime, and removal of list permission.

| Order | Control | Candidate | Allocations per observation | Change |
| --- | ---: | ---: | ---: | ---: |
| Control then candidate | 5.64 ms | 8.54 ms | 1,024 → 512 | +51.4% |
| Candidate then control | 5.34 ms | 7.01 ms | 1,024 → 512 | +31.2% |

Each observation covers 512 directory identity checks. One syscall replaces
three for a qualified directory. The kernel still checks the individual
access flags when asked for `ATTR_CMN_USERACCESS`. The candidate increased
median elapsed time in both orders despite halving allocations. It did not
advance to product timing. [Darwin attribute lookup and access checks](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/vfs/vfs_attrlist.c)

### Recheck permission at the existing final boundary

The second candidate changes the intermediate membership passes on already
qualified directories. It compares all their retained structural attributes
without requesting `ATTR_CMN_USERACCESS` again. The existing final descriptor
check still verifies canonical pathname, incarnation and access after both
membership passes and the selected-file proof. Unqualified or changed
attributes fall back to the full membership procedure. The local race tests
cover shallow membership changes with restored mtime, hard-link and mapped
writes, pathname replacement, aliases and loss of directory access.

| Order | Control | Candidate | Allocations per observation | Change |
| --- | ---: | ---: | ---: | ---: |
| Control then candidate | 33.97 ms | 24.66 ms | 25,848 → 25,848 | -27.4% |
| Candidate then control | 33.67 ms | 24.60 ms | 25,848 → 25,848 | -26.9% |

This scanner fixture has 512 shallow directories and 6,144 selected Go files.
Each successful observation verifies the complete retained revision and
rehashes zero content bytes. There are two 32-iteration samples per arm in
each order. The following live MCP/LSP comparison measures how much of that gain reaches
the full process tree. [Raw traces, scanner samples and patches](../research/performance-evidence/darwin-steady-proof-steps-and-directory-attributes.json.gz)


## Shallow generation proof in the live mixed workload

Both builds use the same pinned Go SDK, backend, fixture, oracle, and offline
caches. Each build ran twice as a fresh process tree. Block A ran the control
first. Block B reversed the order. The metadata-only candidate changes just
the two shallow membership passes for already qualified roots. The original
filesystem and delivery fences remain active.

Each completed cell initialized five **indexed** agents and one **native**
LSP editor. The first warm burst follows admission and a ten-second settle.
Each of the two late mixed windows verified an additional 40 agent pairs
and eight unsaved editor definitions. Agent-only and idle phases also ran.
The table reports each late window separately. The p95 is descriptive for
40 correlated pairs. The separately sampled settled footprint follows the
first burst. Host busy ticks include both the product and other host work.

| Mode | Outcome | Late p50 / observed p95, windows 1 and 2 | Broker CPU | Whole-tree CPU | Mac CPU busy | Settled footprint | Broker / native gopls footprint |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Existing, A | Complete | 267.3 / 304.0 · 250.1 / 335.2 ms | 10.04 s / 9.99 s | 11.62 s / 11.41 s | 84.8% / 83.2% | 3.87 GiB | 0.78 GiB / 3.03 GiB |
| Metadata-only, A | Complete | 214.7 / 272.9 · 231.6 / 355.9 ms | 9.90 s / 9.83 s | 11.21 s / 11.33 s | 81.3% / 83.3% | 5.68 GiB | 0.91 GiB / 4.72 GiB |
| Metadata-only, B | Complete | 237.5 / 285.2 · 354.0 / 831.7 ms | 10.00 s / 10.39 s | 11.45 s / 12.43 s | 85.0% / 100.0% | 5.67 GiB | 0.74 GiB / 4.87 GiB |
| Existing, B | Complete | 439.2 / 1,148.0 · 447.6 / 829.8 ms | 12.15 s / 11.87 s | 14.15 s / 13.69 s | 99.1% / 97.9% | 6.71 GiB | 0.83 GiB / 5.72 GiB |

| Block | p50 change | Observed p95 change | Broker CPU change | Whole-tree CPU change |
| --- | ---: | ---: | ---: | ---: |
| A | -19.6% / -7.4% | -10.2% / +6.2% | -1.3% / -1.7% | -3.6% / -0.8% |
| B | -45.9% / -20.9% | -75.2% / +0.2% | -17.6% / -12.4% | -19.1% / -9.3% |

All four cells completed and preserved the five-agent, one-editor topology.
All late agent and overlay answers verified. Both builds recorded 40 checkout
scans and eight shared external observations since admission at the first
settled sample. The candidate improved late p50 and broker CPU in both
windows of both blocks. The two build orders show different magnitudes.
Host load also differed, most notably in the first late window of block B.
Observed p95 moved in both directions. The first-burst median dropped from
606.9 to 297.3 ms in block A and rose from 504.7 to 593.6 ms in block B.

The settled tree footprint rose from 3.87 to 5.68 GiB in block A and fell
from 6.71 to 5.67 GiB in block B. Most of each difference came from the
unchanged native gopls executable serving the editor. Its sampled footprint
rose by 1.69 GiB in A and fell by 0.86 GiB in B. Broker footprint moved by
+0.13 and −0.09 GiB. One settled sample per cell establishes the process-role
breakdown at that instant. It leaves sustained memory and the cause of the
native footprint variation unresolved.

This supports keeping the change available for source review. It leaves
larger-cohort latency, sustained memory, and the p95 effect open. The
preceding direct native comparison provides a reference from a separate
series. Its shared gopls late medians were 141.3 and 157.9 ms, while this
candidate's late windows ranged from 214.7 to 354.0 ms.

The local candidate passed four pinned-backend service checks for worktree and
editor isolation, external content changes, and retained graph reuse after a
function body edit. It cross-built for Linux arm64 and Windows amd64. These live
latency and footprint observations were collected on macOS arm64.
[Exact candidate source](https://github.com/go-extras/goplsd/commit/46413686e04c0ab04f4ce7573c1ec06db4824a42)
[Raw attempts, answer digests, and matching inputs](../research/performance-evidence/darwin-shallow-generation-metadata-live.json.gz)


## Current ten-worktree steady comparison

Each completed arm kept ten saved-file clients and one editor with an unsaved
buffer live. Admission was scheduled at 11 s intervals.
The initial warm burst and the two later mixed windows each used the frozen
six-worker concurrency. Each mixed window verified 80 agent definition and
references pairs and eight queries into the unsaved overlay. The ten-only
boundary ran ten fixed background pairs and one editor operation without
opening another worktree. The raw samples keep actual admission times and
include the five settled physical-footprint observations in each arm.

The direct shared mode uses the same pinned backend and SDK, fixture, build
profile, prepared offline caches and oracle. The benchmark obtained the ten
native agent views through direct LSP. Both goplsd arms used indexed MCP for
saved-file queries and an independent native editor session for the overlay.
Two attempts stopped in progress logging before any timed burst. The corrected series ran existing goplsd first, followed by direct
shared gopls and then current goplsd.

| Mode | Outcome | First warm p50 / observed p95 | Later p50 | Later observed p95 | Later whole-tree CPU | Mac CPU busy, later | Settled footprint | Ten-only boundary CPU | Maximum admission lag |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Previous goplsd | Complete | 292.7 / 922.4 ms | 279.9 ms / 279.1 ms | 350.3 ms / 354.6 ms | 23.35 s / 23.62 s | 79.0 % / 82.7 % | 4.42 GiB | 3.26 s | 10.07 s |
| Direct shared gopls | Complete | 478.2 / 1,476.0 ms | 758.2 ms / 639.3 ms | 2,624.8 ms / 1,662.0 ms | 19.93 s / 16.90 s | 100.0 % / 100.0 % | 7.59 GiB | 2.29 s | 49.52 s |
| Current goplsd | Complete | 413.0 / 810.2 ms | 356.8 ms / 335.2 ms | 617.7 ms / 679.5 ms | 25.41 s / 24.02 s | 89.9 % / 88.0 % | 4.05 GiB | 2.93 s | 21.68 s |

Compared with the previous build, the current build changed later p50 by +27.5% and +20.1%. The corresponding tree CPU changes were +8.9% and +1.7%. Settled footprints were 4.42 and 4.05 GiB. The broker occupied 0.61 and 0.72 GiB. The native editor backend occupied 3.72 and 3.23 GiB.

Compared with direct shared gopls in this block, the current build changed later p50 by -52.9% and -47.6%, and changed tree CPU by +27.5% and +42.1%. The current build's settled footprint was 46.7% lower. These are single observations per build. The host was 100.0 and 100.0% busy in the two later shared windows and 89.9 and 88.0% busy in the corresponding indexed windows. The native process tree averaged 1.21 and 1.53 cores worth of CPU during those shared windows. This spread in host conditions prevents a stable relative latency claim.

Both indexed arms recorded 80 checkout scans, 16 external proofs, zero newly
hashed external bytes, and zero new type checks between admission and the
first settled sample. The five-worktree latency and CPU gains do not
reproduce against the earlier build in this ten-worktree block. The
candidate remains under evaluation at this scale.

The paced ten-only results preserve a denominator for measuring incremental admission. This block leaves identical and body-change 10-to-11 admission, the ten-worktree latency target under comparable host load, and sustained footprint across process restarts open.

Whole-tree CPU covers the owned product processes and their descendants.
The Mac was running other work. Its busy ticks include the measured processes,
so the percentages provide context for variability. They do not measure other
work's CPU independently. The steady ten-only boundary is the fixed-work
control for separately measured 10-to-11 admission.
[Raw attempts, answer digests, and harness patch](../research/performance-evidence/darwin-current-ten-steady-mixed.json.gz)


## Grouping sibling package directories in one APFS read

A separate scanner probe checked whether Darwin can return the same retained
structural attributes for several shallow roots through their common parent.
It used the existing metadata-only scalar check as the control. The bulk
path opened the parent with no symlink traversal, read its full directory
stream, and required each selected child to match its retained identity and
generation. Records for mount points, triggers, and unsupported attribute
sets are ineligible. A live APFS race test observed two bulk calls for an
unchanged group and rejected a substituted parent symlink, a child symlink,
and changed membership with the old mtime restored.

| Selected siblings | Scalar, A | Bulk, A | Scalar, B | Bulk, B |
| ---: | ---: | ---: | ---: | ---: |
| 2 | 2.25 µs | 17.41 µs | 1.87 µs | 17.03 µs |
| 4 | 4.23 µs | 17.99 µs | 3.65 µs | 16.86 µs |
| 8 | 7.90 µs | 21.88 µs | 7.54 µs | 17.60 µs |
| 16 | 16.74 µs | 28.54 µs | 15.73 µs | 24.59 µs |
| 32 | 32.39 µs | 36.69 µs | 30.14 µs | 30.17 µs |
| 64 | 63.50 µs | 63.00 µs | 65.39 µs | 47.40 µs |

Each group also contained three unrelated entries. The table reports medians
of two 750-iteration samples in each order. Bulk reads lost through 16
siblings in both orders. At 32 they were slower or tied. At 64 the difference
ranged from 0.8% to 27.5% faster. The result gives no basis for substituting
bulk reads across the ordinary shallow-root population. This probe stopped at
the scanner gate. [Darwin bulk attribute ABI](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/man/man2/getattrlistbulk.2)
[Raw samples and probe source](../research/performance-evidence/darwin-sibling-directory-generation.json.gz)

Darwin separately exposes a recursive generation count on APFS directories
with directory statistics enabled. The ordinary unmarked case returns zero.
An independent filesystem study found mapped stores visible to readers before
that count changed. Equality of that counter therefore cannot replace the
current content-verification contract. [Darwin generation attribute](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/man/man2/getattrlist.2)
[Independent APFS mutation measurements](https://github.com/jlevy/fdu/blob/main/docs/project/research/research-2026-09-27-disk-growth-change-sources.md)


## Current append of an identical or body-edit worktree

The exact current candidate and direct retained shared gopls use the same
pinned Go SDK, backend, fixture, build profile, offline caches, and oracle.
Ten active clients and one unsaved editor remain live while an additional
checkout connects. The body-edit variant changes an answer verified against
its own independent oracle. The ten initial agents always read the unchanged
fixture. The append boundary runs the same ten fixed agent pairs and editor
operation as the corresponding ten-only boundary, and also admits the
additional checkout and verifies its two pairs. The first-correct time
starts when that boundary starts and ends with the first verified pair.

| Mode | Outcome | First correct pair at 11 | Full boundary CPU | Ten-only CPU | Estimated added CPU | Footprint at 10 / 11 | Initial warm p50 | Mac busy in boundary | Maximum initial admission lag |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Shared gopls, body edit | Complete | 20.68 s | 44.97 s | 2.29 s | 42.68 s | 7.45 GiB / 8.28 GiB | 450.3 ms | 92.2 % | 40.96 s |
| goplsd, body edit | Complete | 5.45 s | 10.95 s | 2.93 s | 8.02 s | 4.08 GiB / 4.07 GiB | 472.9 ms | 66.3 % | 26.12 s |
| goplsd, identical | Complete | 4.83 s | 10.95 s | 2.93 s | 8.02 s | 4.08 GiB / 4.08 GiB | 417.3 ms | 64.2 % | 14.98 s |
| Shared gopls, identical | Complete | 24.22 s | 46.34 s | 2.29 s | 44.05 s | 9.27 GiB / 6.92 GiB | 429.7 ms | 80.5 % | 60.86 s |

**Function-body edit.** Estimated incremental CPU was 42.68 s with direct gopls and 8.02 s with the indexed service, a 5.32× ratio. First-correct user time was 20.68 s and 5.45 s, respectively. The indexed service recorded 2,037 package artifact hits, 8 type checks, one metadata job, and 0 newly hashed external bytes around admission. In the two later mixed windows, direct-to-indexed tree CPU changed from 18.69 to 24.10 s and from 14.38 to 25.62 s. Pair p50 changed from 381.8 to 331.5 ms and from 214.1 to 385.4 ms. The broker accounted for 85.1% and 83.6% of indexed tree CPU in those windows. With the editor still connected and idle, the two agent-only windows changed from 16.66 to 24.72 s and from 11.62 to 24.05 s.

**Identical checkout.** Estimated incremental CPU was 44.05 s with direct gopls and 8.02 s with the indexed service, a 5.50× ratio. First-correct user time was 24.22 s and 4.83 s, respectively. The indexed service recorded 2,045 package artifact hits, 0 type checks, one metadata job, and 0 newly hashed external bytes around admission. In the two later mixed windows, direct-to-indexed tree CPU changed from 19.14 to 23.75 s and from 17.51 to 24.70 s. Pair p50 changed from 288.2 to 305.1 ms and from 240.4 to 348.7 ms. The broker accounted for 84.2% and 84.0% of indexed tree CPU in those windows. With the editor still connected and idle, the two agent-only windows changed from 20.81 to 22.90 s and from 16.09 to 23.02 s.

The shared identical arm went from 9.27 to 6.92 GiB between its settled windows. These process-tree snapshots show current physical footprint and cannot isolate per-worktree allocation.

Added CPU subtracts the ten-only boundary from a separate process tree
measurement using the matching executable and fixture. Host conditions
and actual start times varied across arms. Each mode and variant has one
cell. Both fixture verification and fixed background work are required for
reporting an estimated ratio. These local runs inform the acceptance gate
while the full latency, sustained-memory, and platform qualification remain
open.
[Raw attempts, answer digests, and harness patch](../research/performance-evidence/darwin-current-eleven-admission.json.gz)


## Size of the remaining dependency freshness work

### Descriptor-relative checks for small shallow groups

A scanner prototype used two descriptor-relative generation observations per
selected file from one open APFS directory when the manifest selected two
to four files there. One-file groups kept the scalar path and groups with
five or more kept the bulk path. The before and after directory membership
checks and the final bound-root access checks stayed in place. Five focused
race tests passed, including live mapped writes, a hard-link edit with
restored mtime, and a new package file.

Each measurement covered 256 shallow roots and verified the retained
revision with zero content bytes hashed. The table shows medians of two
32-scan samples per block, reversing order in block B.

| Selected files per root | Control to candidate, block A | Control to candidate, block B | Allocations per scan |
| ---: | ---: | ---: | ---: |
| 1 | 5.77 → 6.01 ms (+4.1%) | 5.12 → 6.26 ms (+22.3%) | 4,996 → 4,996 |
| 2 | 7.02 → 8.43 ms (+20.2%) | 5.81 → 7.92 ms (+36.4%) | 7,047 → 6,275 |
| 3 | 7.73 → 8.26 ms (+6.8%) | 8.70 → 8.24 ms (-5.3%) | 9,099 → 6,791 |
| 4 | 7.59 → 8.32 ms (+9.6%) | 9.92 → 9.11 ms (-8.1%) | 11,147 → 7,303 |
| 8 | 12.09 → 11.33 ms (-6.3%) | 12.59 → 14.42 ms (+14.6%) | 10,903 → 10,903 |

The two-file shape was slower in both orders by 20.2% and
36.4%. The three- and four-file shapes changed direction by order.
The reduction in allocations did not establish a repeatable scan latency
gain. The prototype stops at the scanner gate.

A separate instrumented service sample counted 1,213 shallow
roots in the 15,072-entry external input scope.
463 (38.2%) roots were eligible for the
two-to-four-file path, covering 1,228 selected files.
The instrumented trial is used for coverage counts only. Its initial
sandboxed attempt could not bind its private Unix socket. A later attempt
used a diagnostic harness that also expected an editor. The pinned saved-file
harness completed and matched the oracle.

### Defer the retained directory generation check

A second scanner variant deferred the first membership check only when the
published snapshot already recorded a qualified root generation. It required
an exact match after checking the files. A mismatch sent the scope to the
ordinary full scanner, including a benign membership change. Unseeded
roots kept both checks. The final bound-root access and file-generation
checks stayed in place. Six focused race tests passed.

The fixture used 512 shallow roots with 12 files each. Each number is the
median of two 32-scan samples, keeping the raw samples in both orders.
Control and candidate elapsed time were 26.40 and 27.74 ms
in block A and 21.91 and 22.01 ms in block B.
Median allocations fell from 25,848 to 25,336 per scan.
The variant missed the latency gate in both orders and adds a full-scanner
fallback on a formerly cheap membership refresh. It remains a scanner
experiment.

### Narrowing the external package graph per query

For each of the two frozen definitions and references pairs, traverse the
pinned Go metadata graph backward from the declaration package to find all
workspace importers, then include those packages' transitive dependencies.
This is a fixed-graph size estimate. Include the query origin, declaration,
and every workspace package that currently transitively imports the
declaration package. Both queries produced the same counts.

| Candidate input scope | External packages | Selected external files | Directories with selected files |
| --- | ---: | ---: | ---: |
| Whole selected external graph | 1,217 | 6,638 | 1,218 |
| Definition prerequisites | 1,173 | 6,419 | 1,174 |
| All workspace importers and definition prerequisites | 1,174 | 6,420 | 1,175 |

Closing over the workspace importers would reduce selected files by only
3.3% for these queries with this graph. The count excludes inputs
needed to detect a changed graph or build selection and says nothing about
the size of other projects' closures. It gives little reason to build a
query-specific dependency verifier for this workload. Prioritize reducing
the cost of proving the existing input sets and avoiding repeated work
within a live proof.
[Raw samples, regression source, group histogram, and closure calculation](../research/performance-evidence/darwin-sparse-shallow-and-query-scope.json.gz)

The earlier broker CPU profile also gives little evidence for optimizing the
Go syscall transition in isolation. Classifying leaf frames in the decoded
profile attributes 0.02 of 26.61 sampled CPU seconds to named runtime
syscall-state functions. The syscall frames contain much more time, which
this profile cannot split between their wrapper and the kernel. A meaningful
low-level candidate would need to reduce the number or cost of kernel
operations, with separate measurements for the wrapper and filesystem work.
[Decoded CPU samples](../research/performance-evidence/darwin-integrated-warm-broker-profile.json.gz)


## Checking shallow membership in the existing bulk reads

A shallow external root can join the new path after the ordinary scanner
has established its supported directory generation and the manifest holds a
regular-file generation fingerprint for every immediate input. The two
existing APFS attribute streams then verify both the selected files and the
presence or absence of relevant names. The scans accept ordinary child
directories and ignored names. A visible new regular file, symlink, other
record type, or missing attribute fails the combined proof. The full scanner
handles that result. The ordinary final pathname, binding and access checks
remain in place. [Darwin bulk attribute ABI](https://raw.githubusercontent.com/apple-oss-distributions/xnu/main/bsd/man/man2/getattrlistbulk.2)

The scanner fixture had 512 shallow roots with 12 files each. It checked the
same authoritative revision with zero content bytes hashed on every reuse.
An initial 32-scan screen had two samples per arm per block and mixed elapsed
results. A second screen recorded getrusage process CPU and elapsed time over
48 scans per sample, three samples per arm per block. The table shows sample
medians. Six focused race tests and four service tests with the private backend
passed. They cover renamed directories, symlink replacement, removed access,
new files, incomplete or changed input proofs, live mappings on external
hard links, worktree isolation, editor overlays and ordinary source edits.

| Block | Elapsed per scan, ms | Process CPU per scan, ms | Allocations per scan |
| --- | ---: | ---: | ---: |
| A | 28.11 → 22.15 (-21.2%) | 69.65 → 60.43 (-13.2%) | 25,847 → 24,823 |
| B | 28.37 → 20.41 (-28.1%) | 72.84 → 58.01 (-20.4%) | 25,847 → 24,823 |

### Cost across five active worktrees with an editor

Both arms run indexed MCP with the same pinned native backend and a separate
native editor. The first burst follows admission and a fixed quiet window.
In each later mixed window, five agents run 40 saved-file definition and
references pairs while the editor requests eight definitions from its unsaved
buffer. Each cell has one complete or failed attempt and one footprint sample after
a ten-second settle. The raw series exposes host CPU load and per-process
attribution.

| Build and block | Outcome | Later saved-file p50 | Later observed p95 | Later broker CPU | Later whole-tree CPU | Mac CPU busy, later | Settled footprint |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Existing A | Complete | 258.5 ms / 279.3 ms | 327.2 ms / 328.2 ms | 9.41 s / 9.43 s | 10.93 s / 11.04 s | 86.6 % / 87.6 % | 5.15 GiB |
| Fused A | Complete | 357.5 ms / 341.5 ms | 491.2 ms / 456.1 ms | 12.34 s / 12.03 s | 14.07 s / 13.69 s | 92.5 % / 92.3 % | 4.05 GiB |
| Fused B | Complete | 704.4 ms / 367.9 ms | 1,106.6 ms / 622.1 ms | 9.98 s / 8.03 s | 11.91 s / 9.61 s | 99.9 % / 99.4 % | 5.77 GiB |
| Existing B | Complete | 457.2 ms / 249.5 ms | 1,909.8 ms / 311.5 ms | 11.81 s / 9.35 s | 14.01 s / 10.98 s | 84.5 % / 86.7 % | 6.11 GiB |

| Block | Change in p50 | Change in observed p95 | Change in broker CPU | Change in whole-tree CPU |
| --- | ---: | ---: | ---: | ---: |
| A | +38.3% / +22.3% | +50.1% / +39.0% | +31.1% / +27.6% | +28.8% / +24.0% |
| B | +54.1% / +47.4% | -42.1% / +99.7% | -15.5% / -14.2% | -15.0% / -12.5% |

Broker CPU across the two later windows changed by +29.3% in block A. Indexed checkout scans were 50 and 50, and external observations were 31 and 31, sampled after the first burst.

Broker CPU across the two later windows changed by -14.9% in block B. Indexed checkout scans were 50 and 50, and external observations were 31 and 31, sampled after the first burst.

The screening gate required at least 5% less combined broker CPU in both blocks and at most 10% higher per-window p50 and observed p95. The candidate did not meet the local screening gate. The scanner improvement alone leaves the full-service change experimental. Each p95 describes 40 correlated requests from one cell. The matched blocks preserve host activity and check counts because CPU and latency can move independently.

### Coverage of the combined proof

A separate instrumented one-worktree run verified the same saved-file answers
with the native oracle. Its 15,072-entry external scope had
1,213 shallow roots and recorded 549 to 549 eligible roots per seeded scan. In that
scope, 10 of 10 seeded observations completed retained reuse. The scanner recorded
5,500 passed group proofs and 0 failed group
proofs. This counts worker attempts, so a group can be counted more than once.
The instrumentation did not contribute to any of the paired timings.

### Build-profile filename exclusions

A separate directory count agreed with the 13,646 immediate regular files
from the service scope diagnostic. With the frozen Linux amd64 analysis
profile, the pinned Go loader reports 1,381 Go source names with mismatching
platform suffixes as ignored. The 1,376 names in roots using the bulk path
already arrive in the same full directory attribute streams. Only five
were in scalar roots, and seven roots would cross below the current bulk
threshold. This static count establishes no reduction in filesystem calls
and gives little reason to build a standalone filename filter. Deep embed
scopes stayed outside the count.

[Raw samples, exact patches, and filename scope counts](../research/performance-evidence/darwin-fused-shallow-membership.json.gz)


## Acknowledging a native source change before rebuilding the keeper

The qualified gopls v0.24.0 dispatcher can report the return value of its
watched-file handler when exercised as a request on the original keeper
connection. The probe verified a null success acknowledgment and a JSON-RPC
parse error for malformed parameters. The externally documented LSP method
is a notification. This experimental build uses the request shape only on
the owned connection to the exact pinned backend. Shipping the capability
requires an explicit, versioned private contract and qualification of newer
backends. [LSP watched-file notification](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification#workspace_didChangeWatchedFiles)
[Gopls v0.24.0 dispatch](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/protocol/tsserver.go#L926-L932)

The first probe times the supervisor's rebuild or acknowledged update,
followed by two reference requests on the native keeper's authenticated MCP
connection. The second probe routes the first reference request through the
real broker while a second disk agent shares the keeper and a separate native
editor retains an unsaved overlay. Each arm uses a fresh process tree on local
macOS and a small owned Go module. Each cell has eight function-body edits,
split between ordinary writes and writes preserving inode, size, and mtime.
Every operation checked the expected change to the reference set. The table
reports medians and ranges. Keeper and broker columns describe different
cycles.

| Arm | Keeper-only write to two verified answers | Broker write to first verified answer | Broker ordinary writes | Broker equal-mtime writes |
| --- | ---: | ---: | ---: | ---: |
| Rebuild A | 260.24 ms (133.01–621.94) | 211.03 ms (180.83–258.26) | 220.30 ms (190.04–258.26) | 204.66 ms (180.83–222.40) |
| Retain A | 1.62 ms (1.26–3.12) | 45.16 ms (41.42–59.73) | 47.54 ms (41.43–59.73) | 42.69 ms (41.42–46.39) |
| Retain B | 2.07 ms (1.43–2.83) | 44.60 ms (42.08–60.62) | 44.60 ms (42.52–51.50) | 44.19 ms (42.08–60.62) |
| Rebuild B | 200.72 ms (139.29–487.85) | 167.64 ms (157.58–182.71) | 167.64 ms (160.56–182.71) | 166.60 ms (157.58–178.52) |

Broker median time fell by a factor of 4.67 in block A and
3.76 in reverse order. Both disk clients saw the correct post-save
reference set on the same published generation. The sequence and disk
revision advanced. The editor kept its unsaved content. Adding a source
file took the ordinary reconstruction path and produced its expected answer
in all four cells. Four focused race checks also passed, covering the product
probe, existing editor and worktree isolation, and pinned editor behavior
under a native-session budget.

The experimental broker routes eligible saved-file changes through the
acknowledgment after revoking previous delivery rights. It scans the exact
scope again and publishes only a matching post-acknowledgment revision.
A failed or ambiguous acknowledgment takes the ordinary reconstruction
path. This first proof covers body edits to existing Go files. The
experimental classifier's existing-file guard still needs a qualified
source-versus-loader-metadata boundary, including build constraints, embed
directives, generated inputs and dependency or scope changes. The test
checks responses through the existing SDK/backend rather than waiting for
asynchronous diagnostics. The [large-checkout comparison](#retained-native-saves-on-a-large-checkout)
measures CPU and memory through the broker. Direct gopls and production
qualification remain open.
[Raw timings, exact research patch, and tests](../research/performance-evidence/darwin-native-acknowledged-save.json.gz)


## Retained native saves on a large checkout

The frozen large corpus ran in a new disposable checkout per cell with
copied offline module and Go build caches. Every cell kept two native MCP
agents on one disk keeper and one separate native editor with an unsaved
buffer. The six timed writes alternate the frozen function-body edit and its
reversal. The first agent queried references immediately after writing. The
test required the explicit edited reference line and both normalized
control-answer digests. The second agent checked the same result and
generation. A subsequent editor query proved its unsaved declaration stayed
visible. These latter checks ran outside the first-answer timing.

The first reconstruction attempt encountered a closed connection after
initial readiness and before recording a verified edit. The retry added
phase-specific diagnostics and completed all four cells in the planned
opposite orders. The initial incomplete result remains in the raw data.

| Arm | Write to first correct answer, s | Process-tree CPU per edit, s | Settled physical footprint, GiB | Sampled peak, GiB |
| --- | ---: | ---: | ---: | ---: |
| Rebuild A | 8.83 (4.63–20.05) | 14.49 (12.26–38.22) | 6.96 | 7.19 |
| Retain A | 1.35 (0.53–7.00) | 4.27 (0.89–20.64) | 7.23 | 7.36 |
| Retain B | 2.77 (0.48–5.64) | 8.49 (0.86–15.01) | 7.51 | 7.54 |
| Rebuild B | 14.15 (6.41–20.63) | 22.56 (13.88–34.95) | 7.48 | 7.91 |

Values show the median and range across six edits, except for footprint.
The retained path was 6.55× and 5.11× faster in the
two blocks and used 70.5% and 62.4% less median
process-tree CPU. It kept the keeper generation through all 12 retained edits.
The background process mix on the Mac was uncontrolled. The settled
footprint is one snapshot ten seconds after the edits. The peak comes from
periodic samples. These measurements show a latency and CPU gain for the
body-edit operation along with broadly similar physical footprint. The
experiment compares two broker paths using the same pinned backend.
[Raw timings, resource samples, and verifier](../research/performance-evidence/darwin-native-acknowledged-save-large.json.gz)


## Versioned native disk proof

A separate private backend build replaces the request-shaped LSP notification
experiment with an explicit versioned method. Its qualified manifest identifies
the changed binary and combined patch. The broker supplies the old and new
digests from its independent observations. The backend checks the predecessor
against its retained disk snapshot, checks the current regular file against the
new digest, and compares exact bytes outside top-level function bodies. It
rejects cgo files, malformed syntax, compiler and line directives in changed
body regions, and unavailable or ambiguous predecessor data.

The backend invokes its ordinary on-disk transition and checks that the
successor snapshot carries the requested hashes. The receipt names the same
native session. The broker verifies the complete observed disk revision again
before publishing it. Refusal or ambiguity uses reconstruction. Tests reject a
false previous or current hash and a changed build constraint. The real service
test additionally verifies topology fallback, continued editor overlays, and
denial of the private method on the editor connection.

The following small-corpus measurements use the same research backend in the
rebuild and retained arms. There are eight edits per arm, four preserving size,
inode and mtime. The second agent queries only after the first response.

| Arm | Write to first verified answer, ms | Equal-mtime median, ms | Second agent median, ms |
| --- | ---: | ---: | ---: |
| Rebuild A | 167.04 (150.65–226.65) | 188.75 | 43.05 |
| Verified retain A | 44.24 (39.18–50.46) | 44.46 | 43.94 |
| Verified retain B | 39.97 (37.81–60.46) | 39.60 | 39.36 |
| Rebuild B | 162.43 (151.76–179.62) | 162.06 | 42.64 |

The source-shape, bounded-input and real keeper wire checks passed. The
first-response broker path also passed a focused race run. These experiments
qualify the tested scope. Other workspace/profile transitions, additional
platforms, and full resource comparisons for this exact private wire variant
need separate evidence.
[Exact backend and broker patches, tests, and raw timings](../research/performance-evidence/darwin-native-versioned-save-proof.json.gz)


## Direct save controls on a large checkout

The fixed Go SDK, backend binary, checkout revision, and build profile match
across the three completed cells. Each cell verified six writes against the
same normalized references oracle with two saved-file agents and one active
editor holding an unsaved overlay. The shared direct cell keeps the two
agents on one disk session and the editor on a separate session. The
independent cell runs three backend processes. The broker cell uses its native
MCP fallback and rebuilds the disk keeper after each edit.

| Mode | Native processes / sessions | Write to first verified answer, ms (median and range) | Owned tree CPU, s (median and range) | Settled / sampled peak footprint, GiB |
| --- | ---: | ---: | ---: | ---: |
| Direct shared gopls | 1 / 2 | 159.5 (113.4–537.9) | 0.217 (0.166–2.153) | 8.07 / 8.08 |
| Direct separate gopls processes | 3 / 3 | 72.7 (69.4–208.3) | 0.154 (0.124–1.350) | 9.57 / 9.57 |
| goplsd with keeper reconstruction | 1 / 2 | 10,247.5 (5,434.7–15,590.1) | 18.519 (12.466–30.356) | 7.15 / 7.95 |

Direct measurement sends the known changed path by a standard LSP file
notification, then fences the first session and measures its semantic
response. The other agent and the editor verify their results outside that
elapsed interval. The broker must discover and prove the on-disk change.
Each mode ran one cell on local macOS arm64 in this study. The broker control
ran before the two direct cells in a separate launch. Process sampling
excludes the harness. Footprint describes this single-checkout load and cannot
be extrapolated to ten independently active worktrees.

The large strict-retain attempt produced a correct answer after falling back
to a new keeper on the first write. The verifier rejected that cell because
retention failed. In a separate diagnostic build, the first edit kept the
session and the next edit, its reversal, refused the predecessor proof. This
narrows the failure to the pinned backend's prior-snapshot check in that
attempt. The reason for the predecessor mismatch is open. The older
request-shaped experiment and the stricter contract have different
qualification evidence.

Two controlled race tests passed five times each. Cancellation after a
partially applied native update retires the keeper before a second agent can
use it. A second write before publication rejects the intermediate snapshot
and triggers reconstruction. Large-checkout retention and a repeated
comparison against both direct modes remain open.
[Raw timings, incomplete attempts, and diagnostic driver](../research/performance-evidence/darwin-native-versioned-save-proof.json.gz)


## One disk update path for the native keeper

The traced large-checkout control delivered one ordinary watch notification
from the unchanged-request path after the private update had already been
acknowledged. The next write reversed the first edit and the backend refused
the predecessor proof. Advancing registrations that matched the acknowledged
predecessor removed the duplicate on that path. The next diagnostic trial
retained the keeper through three edits and fell back on the fourth.

The keeper uses client-owned watch registrations and explicitly disables the
backend's autonomous file watcher. The manager's background sweep was still
allowed to send a standard file notification outside the private transition.
To reproduce that ordering, the fixture waited for an observed change from
maintenance before submitting the first saved-file query. With ordinary
delivery enabled, both control writes sent an event and both failed the
predecessor proof. The first correct answers came from rebuilt keepers.

One experimental broker binary then ran with maintenance limited to observing
disk and invalidating readiness. The next request verifies the exact old and
new inputs through the retained keeper's acknowledgement. A successful
transition also advances matching registration baselines. Both agents and
the editor's independent unsaved overlay were verified after every completed
edit. The fixed backend, checkout, profile, SDK, and oracle match within the
following three diagnostic cells.

| Maintenance path | Same keeper and verified | First request to correct answer, ms (median and range) | Owned-tree CPU from write through first answer, s (median) |
| --- | ---: | ---: | ---: |
| Notify through maintenance | 0/2 | 6,622.1 (4,658.8–8,585.4) | 22.634 |
| Observe only in maintenance | 4/4 | 1,847.7 (684.2–4,124.6) | 9.269 |
| Observe only, immediate query | 6/6 | 664.2 (424.9–2,560.8) | 2.831 |

The first two cells exclude the forced pre-request waiting from the response
column and include it in the CPU sampling interval. The immediate-query cell
has no deliberate pre-request wait. Small samples and instrumentation limit
performance inference. The same-binary forced ordering isolates a source of
predecessor divergence. Ordinary update and fallback coverage now need the
unmodified versioned wire build with interleaved timing trials and fresh
large-checkout runs.

[Trace events, complete and incomplete samples, and patches](../research/performance-evidence/darwin-native-disk-notification-authority.json.gz)


## Interleaved versioned native keeper timings

The qualified versioned backend ran with uninstrumented broker builds in
retained, rebuild, rebuild, retained order. Each cell verified six writes
on the same large checkout under a fixed SDK and build profile, using two
saved-file MCP clients and a separate editor holding an unsaved overlay.
Every answer from the first and second agents matched the expected
references. The editor overlay remained available after every write. Both
retained cells held the same keeper throughout. Both rebuild cells verified
the expected new keeper on each write.

| Mode | Verified writes | Write to first correct answer, ms (median and range) | Owned-tree CPU per edit, s (median) | Settled / sampled peak footprint, GiB |
| --- | ---: | ---: | ---: | ---: |
| Verified retain A | 6 | 566.5 (373.0–1,762.0) | 2.861 | 7.73 / 8.20 |
| Rebuild A | 6 | 5,120.2 (4,303.8–7,404.5) | 13.420 | 7.82 / 8.06 |
| Rebuild B | 6 | 5,274.3 (4,419.9–8,076.0) | 11.911 | 7.36 / 7.78 |
| Verified retain B | 6 | 538.6 (384.9–2,531.2) | 2.040 | 7.54 / 7.56 |
| Direct shared gopls | 6 | 159.5 (113.4–537.9) | 0.217 | 8.07 / 8.08 |
| Direct separate gopls | 6 | 72.7 (69.4–208.3) | 0.154 | 9.57 / 9.57 |

The direct rows are the previously collected same-backend controls. They
receive the changed pathname explicitly. The four broker cells provide the
interleaved comparison and run the complete saved-file observation path.
The backend, SDK, fixture, build profile, and answer oracle match across
the six cells. The direct and broker launches have their own host conditions.

The focused race suite exercised cancellation after a native acknowledgement
could have changed the keeper, another write before publication, and
maintenance between a write and first query. It also checked that a
registration with unrelated undelivered changes keeps its own baseline.
The real product race test covered two MCP connections, editor isolation,
same-size and same-mtime writes, and reconstruction for changed topology and
build constraints. These runs cover one large checkout on macOS arm64.
Large multi-worktree retention, long churn, and cross-platform native
qualification remain separate.

[Complete samples, private transition patch, and race tests](../research/performance-evidence/darwin-native-disk-notification-authority.json.gz)


## Reusing the observed revision for native watch subscriptions

The traced retained-keeper path separated the first correct MCP response
from subsequent work on the same saved revision. The first request
observes the saved state, obtains a private receipt, and independently
verifies disk after application and before result delivery. The watch subscription
poll subsequently performed a full scan even when matching registrations
held the revision just observed by the manager.

| Traced stage | Samples | Elapsed, ms (median and range) |
| --- | ---: | ---: |
| Initial checkout proof after write | 8 | 253.6 (138.9–727.8) |
| Private native receipt | 8 | 2.7 (2.1–92.0) |
| Post-receipt proof | 8 | 28.0 (24.0–99.7) |
| First native tool call | 8 | 111.7 (91.5–1,721.9) |
| First result proof | 8 | 28.8 (23.7–69.1) |
| Subscription poll on unchanged revision | 12 | 434.5 (356.8–1,175.6) |

The candidate checks that each complete registration's baseline matches the
current revision in the same pinned scope. Pending registrations, mismatched
baselines, unhealthy sets, and a missing revision use the full poll. The
request still verifies disk after dispatch. The existing editor route keeps
separate subscriptions. The focused race and real service checks verify
preserved pending changes and the native and editor paths.

The six instrumented cells ran on macOS with the same broker executable,
qualified backend, fixed checkout, build profile, SDK, two disk MCP clients,
and an editor holding an unsaved overlay. Each cell verified both agents
and that overlay after each of six writes. All keepers remained live. The
first pair ran full poll then reuse. The remaining four cells ran in the
order shown below. Every second agent call took the intended branch.
Each first-agent trace remained on the edit transition and never used the
shortcut.

| Mode | Write to first correct answer, ms (median and range) | Second agent on the same revision, ms (median and range) | Tree CPU through both agents, s (median and range) |
| --- | ---: | ---: | ---: |
| Full poll, first pair | 555.5 (342.2–2,139.5) | 837.6 (669.1–2,107.2) | 5.043 (1.629–17.631) |
| Observation reuse, first pair | 957.3 (387.4–3,350.8) | 288.1 (192.3–1,005.6) | 3.866 (1.244–19.881) |
| Observation reuse A | 753.0 (440.2–3,167.7) | 500.6 (193.1–1,120.4) | 4.833 (1.211–19.269) |
| Full poll A | 947.7 (436.0–5,162.6) | 1,223.9 (821.6–2,253.3) | 7.924 (2.208–21.420) |
| Full poll B | 417.1 (384.5–2,451.6) | 781.5 (550.8–1,451.5) | 4.727 (1.561–16.580) |
| Observation reuse B | 703.1 (417.9–4,338.9) | 404.8 (187.9–1,139.4) | 4.252 (1.259–22.890) |

The first-answer latency and combined CPU also contain the source-change
proof and native query before the shortcut runs. Host and native work varied
between launches. The repeated-query measurement is the directly affected
metric. Six observations per cell support reporting medians and ranges.
The direct gopls save controls above measured the first query after a known
path notification. They do not measure the second-agent interval here.

[Raw samples, stage traces, and exact candidate diff](../research/performance-evidence/darwin-native-observed-watch-poll.json.gz)


## Checking changed source with a compact native manifest

The initial native scan tried the compact retained proof, then rebuilt the
complete inventory when one file identity changed. The experiment hashes
one bounded changed Go file through its pinned parent and builds a temporary
candidate from existing entries. It independently verifies the full compact
manifest before it can return that candidate. An unproved input, another
changed member, or a changed namespace uses the ordinary full scan.

| Mode | Verified writes | Initial checkout proof, ms (median and range) | First response, ms (median and range) | Tree CPU through first response, s (median and range) |
| --- | ---: | ---: | ---: | ---: |
| Full initial scan A | 6 | 261.5 (140.4–569.2) | 703.3 (521.3–1,767.2) | 3.172 (1.176–10.530) |
| One-file repair A | 6 | 85.0 (43.9–114.2) | 429.8 (282.3–1,928.4) | 1.431 (0.796–9.482) |
| One-file repair B | 6 | 106.5 (47.4–174.9) | 683.4 (322.7–2,602.8) | 3.332 (0.901–12.296) |
| Full initial scan B | 6 | 245.1 (159.6–453.9) | 581.2 (415.9–4,082.3) | 2.404 (0.967–16.773) |
| One-file variant, atomic save | 6 | 354.6 (321.0–1,557.5) | 1,189.6 (1,041.9–5,099.7) | 3.074 (1.325–11.954) |

The two matched comparisons used opposite treatment order. The first-response
and CPU changes did not repeat, while the initial scan was faster in both
comparisons. The one-file candidate's atomic control kept the same native
keeper and returned the expected answers, using the full scan on every edit.
The native tool call and the complete broker path varied across launches.

### Same-keeper comparison

A separate instrumented cell kept the same warm editor, keeper, and two
agents alive across 32 verified saves. Four blocks of eight balanced the
save mechanism and repair treatment across the edit and its reversal.
The driver changes an experiment control file outside the observed
checkout. Both treatments read the same control file. Atomic saves replace
the file by rename and the harness checks its inode changed. The in-place
writes preserve the inode. The file-and-directory treatment can refresh the
parent hint only after checking its bound identity and exact child names.
A complete compact observation still validates the proposed revision.

| Mode | Verified writes | Initial checkout proof, ms (median and range) | First response, ms (median and range) | Tree CPU through first response, s (median and range) |
| --- | ---: | ---: | ---: | ---: |
| In-place, full initial scan | 8 | 283.4 (159.6–541.1) | 581.2 (364.6–3,435.2) | 2.749 (1.066–14.537) |
| In-place, bounded repair | 8 | 73.2 (46.3–144.5) | 387.3 (310.6–641.1) | 1.498 (1.075–3.658) |
| Atomic, full initial scan | 8 | 195.8 (150.4–233.1) | 540.4 (384.0–1,186.2) | 1.822 (1.061–5.998) |
| Atomic, bounded repair | 8 | 78.5 (61.0–115.2) | 318.6 (259.4–884.5) | 1.277 (0.815–4.627) |

The race checks compared repaired inventories with fresh scans and rejected
an extra file, two changed source files, and a symlink substitution. The
instrumented single-session timing covers one large checkout on macOS and
removes cross-launch workspace startup as a source of variance. One
background proof from the preceding write finished in a control interval.
Its hashed byte count identified the preceding revision. The timing table
uses the foreground scan recorded by the request.

### Direct repeat controls

Two saved-file MCP agents and a real editor with an unsaved overlay verified
the same committed fixture and alternated the same six writes. Direct agents
receive the changed path explicitly. The second single-process query uses
the updated shared session, while the independent second process also
receives its own notification. The last query repeats the same tool on the
already updated second agent. These are separate launches.

| Direct mode | Native processes / sessions | First response, ms | Second agent, ms | Repeat at same revision, ms | Settled / peak footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Direct shared gopls | 1 / 2 | 84.8 (79.1–272.0) | 79.6 (72.6–365.4) | 80.1 (72.8–508.8) | 8.39 / 8.39 |
| Direct separate processes | 3 / 3 | 71.5 (67.3–342.1) | 75.1 (72.0–228.5) | 64.2 (61.6–139.9) | 9.40 / 9.42 |

[Complete raw samples, test drivers, and experimental source](../research/performance-evidence/darwin-native-source-manifest-repair.json.gz)


## Current 10-to-11 worktree comparison

The macOS cohort uses the standalone broker at `37b73dd`, the qualified
private backend, and the same Go SDK across all arms. The prior oracle bound
an older backend digest. The preflight refused it, so the oracle was
regenerated with the measured executable before any timed cohort. The
prepared checkout and answer schedule stay fixed. All complete modes hold
ten saved-file worktrees plus one real editor, then add a worktree with a
body-only edit while the first ten clients and the editor remain active.

| Mode | Verified worktrees | Warm pair p50 / observed p95, ms | Warm tree CPU, s | Added first correct answer, s | Combined boundary CPU, s | Settled before / after / peak footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| goplsd indexed batch | 10 → 11 | 355.1 / 661.2 | 35.93 | 5.92 | 12.83 | 4.48 / 4.49 / 6.67 |
| Direct shared gopls | 10 → 11 | 280.1 / 2,431.1 | 27.72 | 14.35 | 38.84 | 10.37 / 8.31 / 11.14 |
| Direct separate processes | 6/10, incomplete | — | — | — | — | 18.06 at guard |

- Direct separate processes ended after 6 of ten initial worktrees. Reason recorded by the harness is `local process-tree footprint guard reached`.

The completed indexed boundary records 2,037 package
artifact hits, 8 type checks, 1
metadata job, and 0 hashed external
bytes across the interval. Within this indexed cohort, the editor, native
session and native backend counts stay at one before and after the add.
Five steady physical footprint samples bracket admission in each complete
mode. The ceiling recorded for a partial cohort describes its process tree
at interruption, with a different number of concurrently verified clients.

The indexed warm burst recorded 80 checkout observations and 16 shared
external observations, with zero rehashed external bytes, type checks, or
metadata jobs. The broker accounted for 22.36 seconds of the 35.93 seconds
of whole-tree warm CPU. The observed cost includes validating retained
inputs and dispatching queries over existing analysis.

The combined boundary CPU includes ten existing worktree queries and the
editor overlay query alongside the new worktree. It omits subtraction of
the same background workload, so it remains a combined observation. Each
mode ran once. The result uses macOS physical footprint, an offline copied
Go cache, and a fresh per-cell gopls disk cache. Late host load observations
and per-role CPU counters remain in the archive.

[All attempts, digests, process samples, and counters](../research/performance-evidence/darwin-native-indexed-10-to-11-current.json.gz)


## Standalone native builds after atomic saves

The regular Go build at `f86e0af` runs the compact proof through the native
manager's observation path on macOS. It retains newly verified identities
when a same-content atomic replacement leaves the semantic revision
unchanged. The comparison build is `37b73dd`. Both ran the exact same SDK,
qualified backend, fixed checkout, answer oracle, and mixed agent/editor
workload. The candidate ran first and the control second. Each cell verified
six atomic replacements, two agent answers per write, and the independent
editor overlay. Every edit retained the same native keeper.

| Mode | First correct answer, ms (median and range) | Whole-tree CPU before first result, s (median and range) | Settled / peak physical footprint, GiB |
| --- | ---: | ---: | ---: |
| Compact repair build | 319.3 (255.8–896.9) | 1.292 (0.697–5.821) | 8.14 / 8.30 |
| Ordinary scan build | 588.2 (377.7–1,634.8) | 2.459 (0.923–10.212) | 7.60 / 7.66 |

The confirmation uses uninstrumented broker binaries and one checkout
per arm. The footprint rose in this pair. It has one sample series per
build and cannot establish a stable memory effect. The separate direct
controls received the changed path explicitly. The source candidate
passed the native service and watch race tests for atomic and same-stat
changes, stale response refusal, concurrent writes, and unsaved editor
isolation.

[Ordinary-build samples, workloads, and exact identities](../research/performance-evidence/darwin-native-source-manifest-repair.json.gz)


## Same-process background control for adding worktree eleven

With the ten agents and editor already warm, each mode ran three control
bursts in its own process tree. Each burst verified the same ten
definition/reference pairs and an unsaved overlay query. The next burst
kept that load and added the edited checkout. The marginal estimate subtracts
the median of the three control CPU samples from the combined boundary
CPU. Native background work can still differ between intervals. One edited
addition was observed per mode. The preceding independent-process cohort
ended at the 18 GiB guard and does not have a matched ten-worktree control.

| Mode | Three background CPU samples, s | Combined boundary CPU, s | Estimated added CPU, s | First correct answer at eleven, s | Pre-boundary warm p50, ms | Pre-boundary warm CPU, s | Settled at ten / eleven, GiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Direct shared gopls | 1.77 / 1.09 / 1.35 | 36.66 | 35.31 | 10.76 | 215.0 | 18.81 | 10.52 / 6.12 |
| goplsd indexed batch | 2.89 / 2.81 / 3.01 | 9.62 | 6.73 | 4.34 | 497.3 | 30.27 | 4.46 / 4.46 |

The indexed side recorded 2,037 artifact hits, eight package type checks,
one metadata job, and zero newly hashed external bytes during this
boundary. All answers matched the same native oracle. The CPU estimate
supports cheaper admission of the additional worktree. The warm median
and CPU still exceed direct shared gopls in this repeat. Footprints are
physical process-tree observations. The shared tree's lower observed
footprint after admission prevents interpreting the before/after
difference as memory attributable to the extra worktree.

[Raw controls, complete attempts, and harness delta](../research/performance-evidence/darwin-native-indexed-10-to-11-same-process.json.gz)

### Lower-cost filesystem proof candidates

The preceding warm broker profile attributes 75.4% of sampled CPU to
retained-snapshot verification workers and 20.9% inclusive to `openat`.
The index lookup closure accounts for 0.75%. These observations motivate
changes that remove kernel operations or shorten the critical path of their
execution. They leave room for a measured compiler optimization pass.

| Candidate | Why it may help | First proof and rejection criterion |
| --- | --- | --- |
| Locality-preserving work chunks | Static file-count partitions can have uneven work when the directory shapes and kernel latency differ. Keep bound parent locality while allowing idle workers to finish another chunk. | Trace worker completion skew for checkout and shared dependency proofs in the verified mixed workload. Test a bounded queue only if skew is material. Use the same freshness checks and reject throughput, CPU, or tail regressions against a matched control. |
| Bound reusable directory descriptors | Preserve a verified directory handle across live observations and avoid reopening it for each pass. The parent-to-name binding still needs fresh verification. | Start with a bounded cache for repeatedly scanned shallow dependency scopes. Compare actual open counts and CPU and measure descriptor retention. Reject changed names, replaced or moved roots, symlinks, unavailable generation attributes, and missed same-stat or mapped writes. |
| Linux metadata submission batches | `io_uring` supports descriptor-relative `statx` requests. A batch can reduce submission transitions for supported Linux proofs. | Keep every existing filesystem identity and freshness fence. Measure on a local Linux system against the current journal path. The path only applies where a validated scan remains necessary. |
| Go PGO with a warm-phase profile | Go can recompile the broker and standard library using representative CPU profiles. | Build the same commit with PGO disabled and with the warm profile. Count verified requests and compare whole-tree CPU and latency in both orders. Prioritize syscall reduction first given the current profile. |

On Darwin the XNU attribute interface explicitly marks generation zero as
unusable and reports invalid generations for mapped files. Filesystem
events are useful to prioritize work. Apple's flush waits for pending
delivery and requires rescans after dropped events. Snapshot mounting
would give a frozen input, with superuser and entitlement requirements on
the documented API. These interfaces have different guarantees from the
existing saved-workspace contract. [XNU file attribute ABI](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlist.2)
[Apple FSEvents guide](https://developer.apple.com/library/archive/documentation/Darwin/Conceptual/FSEvents_ProgGuide/UsingtheFSEventsFramework/UsingtheFSEventsFramework.html)
[XNU snapshot API](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/fs_snapshot_create.2)

The fixed-input pruning in Bazel Skyframe and Buck2 DICE is analogous to
reusing our verified package artifacts after a small edit. Its strongest
benefit applies after the changed inputs are established. A filesystem
mutation signal and an equivalent index artifact are separate facts.
[Skyframe design](https://be.bazel.build/designs/skyframe.html)
[Buck2 DICE](https://buck2.build/docs/insights_and_knowledge/modern_dice/)
[Linux liburing statx submission](https://github.com/axboe/liburing/blob/master/man/io_uring_prep_statx.3)
[Go PGO guide](https://go.dev/doc/pgo)


## Three-way x/net comparison with an exported API edit

The local Darwin arm64 run used public [golang.org/x/net input](
https://go.googlesource.com/net/+/88d385c99a78826b3b1c65abafca3e52234d7952),
Go 1.27.4 and the [indexed candidate](
https://github.com/go-extras/goplsd/commit/f86e0afaac88a71e9d990df7e2b23e8d77af72da).
Every arm used the same pinned backend executable. The Go build and module
caches came from the prepared offline fixture. The gopls disk cache started
empty for each arm. The OS page cache and background host load were
uncontrolled. The execution order was independent, indexed, then shared.

Each arm kept ten active worktrees and one native editor session with an
unsaved overlay. Independent gopls used eleven backend processes before
admission. Shared gopls used eleven sessions in one backend. The broker served
ten MCP clients through the shared index and one editor session through its
backend. The measurement included the broker and client launchers. Each mode
verified 80 warm definition/reference pairs and eight warm editor overlay
queries before admitting the eleventh worktree. The three matched control
bursts ran in the same live tree. Estimated added CPU subtracts their median
from the CPU of the measured admission and background burst.

| Mode | Background CPU, s (3 bursts) | Estimated added CPU, s | Eleventh first verified answer, s | Warm pair median (min–max), ms | Whole-tree warm CPU, s | Settled at ten / eleven, GiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 1.33 / 0.95 / 0.91 | 2.33 | 0.823 | 77.5 (33.1–325.5) | 9.86 | 3.845 / 4.106 |
| Retained shared gopls | 2.10 / 1.18 / 1.02 | 4.35 | 1.030 | 63.4 (30.2–205.7) | 9.39 | 1.336 / 1.199 |
| goplsd indexed batch | 0.94 / 0.83 / 0.69 | 1.10 | 0.883 | 81.2 (65.0–203.2) | 6.36 | 0.514 / 0.530 |

All three arms finished and matched the independent native oracle, including
the result changed by the exported API edit. During admission, the indexed
arm recorded 285 artifact hits, four type checks, one metadata job, and zero
newly hashed external bytes. Estimated added CPU was 53% lower than
independent gopls and 75% lower than retained shared gopls.

In the warm burst goplsd used 35% less CPU than independent gopls and 32%
less than shared gopls. It still took 5% longer at the median than independent
gopls and 28% longer than shared. Its settled physical footprint at ten was
87% below independent gopls and 62% below shared gopls. The goplsd first
answer at eleven took 60 ms longer than independent gopls and 147 ms less
than shared gopls. There is one observed process tree and one edited
addition per mode. The results describe this workload and cannot settle
run-to-run variance or the large-corpus warm CPU regression.
[Raw observations, oracle digests, and harness delta](../research/performance-evidence/darwin-x-net-api-admission-three-way.json.gz)

## Narrowing the filesystem proof to the semantic operation

`internal/manager/lease.go` currently certifies the checkout and external
scopes for an indexed query. The same broad proof runs even when a
definition depends on one package and its imports. Measure the input set
of each query in shadow mode before changing delivery. The shadow study
counts the selected files in the candidate package graph and compares its
coverage with answers from the native oracle. Counts measure potential
work reduction. They do not predict request latency.

Two frozen queries per corpus were examined with the fixture build profile
and tests excluded. The query package and its transitive imports came from
`go list -deps -json`. The workspace column counts build-selected Go files.
The full graph also counts listed dependency Go files and embed inputs. These
are graph counts. They exclude additional path and membership checks that a
runtime proof would have to perform.

| Corpus | Definition scope, selected workspace Go files | Definition scope, listed Go and embed inputs | Hypothetical reference scope, selected workspace Go files |
| --- | ---: | ---: | ---: |
| x/net | 20–52 of 260 | 739–777 of 1,645 | 74 of 260 |
| Large corpus | 2,580–2,651 of 3,024 | 9,146–9,217 of 9,816 | 2,702 of 3,024 |

Each shadow scope contained the files returned by its corresponding oracle
answers. This establishes coverage for the four frozen queries. The
reference calculation assumes direct importers and includes their import
closures, so its counts cannot establish completeness for general queries.
On the large fixture, the broad package closure retains 93–94% of the listed
inputs. Closing the warm gap there will require a more selective semantic
rule or a separate reduction in filesystem work.
[Shadow graph counts](../research/performance-evidence/darwin-operation-scope-shadow.json)

For definitions, start with the source file's build-selected package and
the required import closure. Tie the proof to the pinned workspace
configuration, toolchain, package selection, and module providers. Keep
membership and build selection checks so a new file, build tag, embed, or
module replacement can expand or invalidate the scope. Reject incomplete
graphs and route overlay queries through the existing native session.

For references, an exported package-level object can have new direct
importers. The retained reverse dependency graph needs a fresh proof of
package membership and import headers outside the body scope. Methods,
interface relationships, test variants, and ambiguous resolution require
separate expansion rules or the existing proof. Use same-stat edits,
new importers, generated files, build profile changes, local replacements,
and requests during atomic saves as oracle comparison cases. Upstream
gopls uses per-package indexes and has separate method expansion logic.
Demand-driven dependency tracking in rust-analyzer supplies another
design reference. [gopls scalability design](https://go.dev/blog/gopls-scalability)
[gopls references implementation](https://go.googlesource.com/tools/%2B/d4b1eff55d748b5fe64f65925c7002f10e758826/gopls/internal/golang/references.go)
[rust-analyzer architecture](https://rust-analyzer.github.io/book/contributing/architecture.html)

Apple documents heterogeneous core throughput and recommends dynamic
work distribution where static partitioning leaves cores idle. Any
dynamic variant here should retain directory locality and stay within the
measured imbalance budget. A separate local libc probe compares the
same two APFS directory passes with one cgo transition to the current
style of individual Go calls. It keeps the kernel operation counts the
same to isolate the call-boundary hypothesis. Product acceptance would
still require descriptor and pathname binding tests and a whole-tree
comparison. [Apple Silicon performance guidance](https://developer.apple.com/documentation/apple-silicon/tuning-your-code-s-performance-for-apple-silicon)
[Go Darwin runtime calls](https://github.com/golang/go/blob/master/src/runtime/sys_darwin.go)
[Darwin bulk attributes interface](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlistbulk.2)

### Worker completion in an instrumented warm window

Five active worktrees and one native editor verified 60 saved-file pairs
and 12 overlay queries. Four fixed frontier partitions ran within each
recorded worker phase. The trace reattempt completed after the first run's
unrelated late-window assertion. The earlier attempt had a different
warm contention pattern. Its result file was unavailable.

| Scope | Recorded worker phases | Median phase elapsed | Median slowest / mean worker wall time | Median slowest minus mean | Observed range of that gap |
| --- | ---: | ---: | ---: | ---: | ---: |
| Checkout-shaped | 65 | 132.8 ms | 1.26× | 28.2 ms | 5.4–101.1 ms |
| Shared external | 12 | 124.8 ms | 1.20× | 21.2 ms | 3.8–46.3 ms |

Slowest minus mean is an estimate based on keeping the observed sum of
worker times fixed and distributing it evenly. It excludes serial stages
and does not account for new locality or scheduling costs. The phases can
overlap across scopes and requests. Keep the 28 ms checkout estimate as a
latency hypothesis for bounded dynamic chunks and measure CPU, descriptors,
and the full query latency separately before adopting them.
[Relative trace samples and instrumentation patch](../research/performance-evidence/darwin-proof-worker-wall-trace.json.gz)


## Compiler, native call, and scheduler screening

The isolation builds used the same candidate source and SDK. The results
cover three different hypotheses and should be interpreted at their own
measurement boundaries.

**Profile-guided optimization.** The broker and standard library were
built with PGO disabled or with a warm broker profile from an earlier
integrated candidate. The same pinned gopls executable supplied native
answers. Each arm kept five worktrees and one native editor. Every mixed
window verified 60 saved-file pairs and 12 editor queries. The first
control failed in a later harness diagnostic. The B pair ran PGO then
control. The recovered A2 pair ran control then PGO. The extra completed
PGO arm from the original A pair is retained in the archive.

| Build and block | First warm p50, ms | First warm whole-tree CPU, s | Later mixed p50, ms (two windows) | Later mixed CPU, s | Host busy fraction in later mixed windows |
| --- | ---: | ---: | ---: | ---: | ---: |
| B-control | 507.7 | 36.07 | 255.2 / 241.2 | 17.22 / 17.13 | 85% / 85% |
| B-pgo | 404.4 | 29.44 | 268.6 / 264.4 | 16.99 / 17.53 | 86% / 89% |
| A2-control | 359.0 | 30.33 | 227.4 / 225.8 | 16.36 / 16.63 | 83% / 87% |
| A2-pgo | 351.6 | 31.41 | 312.4 / 310.3 | 22.63 / 21.84 | 90% / 89% |

PGO reduced first-burst CPU by 18% in block B and raised it by 4% in A2.
Both blocks had higher PGO medians in both later windows. Late-window CPU
across the two windows increased by 0.5% and 35%, respectively. Host
utilization and settled memory varied across arms. This screen does not
support enabling the tested profile for production.
[Go PGO guide](https://go.dev/doc/pgo)

**One native call for two APFS directory passes.** The microbenchmark
kept the same opens, filesystem and file metadata calls, bulk directory
reads and closes in each arm. It verified that both passes returned all
16 entries. Go took 43.43 µs median (41.3–45.9). One cgo
call enclosing the same work took 46.24 µs
(45.9–46.4), 6.5% longer at the median.
Four samples per arm used Go/native and native/Go blocks. The cgo arm
removed two Go allocations per operation. This probe isolates the call
boundary. Complete proof behavior and product effects were outside its
scope.
[XNU bulk attributes interface](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlistbulk.2)

**Bounded dynamic chunks.** The overlay retained the four-worker limit
and each worker's bounded directory cache. It split the same visit
frontier into up to 12 contiguous chunks. Workers claimed chunks through
an atomic cursor. The same proof fences ran before and after the joined
worker phase. The `internal/watch` race suite passed. Across four
scanner samples per arm on 10,611 entries, fixed partitions took
26.92 ms median and dynamic chunks took
27.00 ms. The two order blocks moved in opposite
directions. This benchmark uses one checkout. Mixed concurrency is the
remaining test for this scheduler hypothesis.

[Raw comparisons, tested overlay, and native probe](../research/performance-evidence/darwin-warm-compiler-libc-and-chunks.json.gz)


### Dynamic chunks with five worktrees and one native editor

The fixed and dynamic proof builds used the same backend, SDK and pinned
inputs on the local Mac. Each cell served five active MCP agents and a
native editor. The first burst and both later mixed bursts each verified
60 saved-file query pairs and 12 overlay queries. The second execution
block reversed the variant order. The late diagnostic runs only the two
mixed windows and keeps all connections alive between them.

| Block and arm | First warm p50, ms | First warm CPU, s | Later mixed p50, ms | Total CPU over both later mixed windows, s | Host busy fraction in later mixed windows |
| --- | ---: | ---: | ---: | ---: | ---: |
| A-control | 454.1 | 34.27 | 222.5 / 291.0 | 32.43 | 85% / 92% |
| A-dynamic | 471.3 | 32.26 | 241.1 / 286.9 | 33.50 | 85% / 90% |
| B-dynamic | 376.2 | 31.79 | 241.6 / 243.3 | 34.68 | 85% / 86% |
| B-control | 635.0 | 25.66 | 419.0 / 442.4 | 37.05 | 99% / 100% |

Dynamic scheduling changed the combined CPU of the two late mixed
windows by +3.3% in block A and -6.4% in block B.
Host utilization includes the measured process tree and concurrent host
work. The block B control ran at 99–100% host utilization, 13–15 percentage
points higher than its dynamic arm. The CPU deltas change sign between
blocks. This screen gives insufficient grounds for adopting the tested
scheduler. The trace's ideal balancing estimate holds total worker time
fixed. Dynamic chunks can change parent-cache locality and the number of
times a parent directory is opened.
[Raw timings and driver delta](../research/performance-evidence/darwin-dynamic-worker-mixed-comparison.json.gz)


## Fusing identity and generation for opened APFS leaves

The candidate replaces the descriptor `Stat` and separate pathname
generation call with `fgetattrlist` for directories with a retained
nonzero generation. It compares device, inode, birth time, type, mode,
flags, and generation from the open directory descriptor. The existing
relative pathname fences and two selected-file proofs remain. The
ordinary descriptor path handles unavailable attributes or zero retained
generation. This candidate keeps the existing decision to open each
stream; it does not retain descriptors across requests.

Five focused race tests passed, including explicit confirmation that the
new path qualified on this Mac, exact-directory replacement, a mode change,
a hard-link edit with restored mtime, and live mapped writes. One scan
covered 10,611 entries. The concurrent benchmark used five owned roots and
53,055 entries. Each sample verified the pinned revision without hashing
any source bytes. The table shows two samples per arm in each order.

| Order | Workload | Median wall time, ms | Median allocations / operation |
| --- | --- | ---: | ---: |
| Control then fused | One checkout | 52.22 → 43.62 | 52,708 → 49,955 |
| Control then fused | Five concurrent checkouts | 184.86 → 115.45 | 263,463 → 249,702 |
| Fused then control | One checkout | 30.27 → 33.41 | 52,706 → 49,953 |
| Fused then control | Five concurrent checkouts | 126.04 → 137.74 | 263,450 → 249,703 |

Allocation counts fell by about 5% in both orders. The wall-time deltas
changed direction with the execution order. The scanner evidence supplies
no general latency conclusion. Use the mixed product comparison to
establish the effect on verified queries.
[XNU descriptor attribute ABI](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlist.2)
[Raw samples, tests, and source overlay](../research/performance-evidence/darwin-fused-apfs-leaf-attributes-scanner.json.gz)


### Fused APFS attributes with five worktrees and one native editor

The base and fused builds used the same backend binary, Go SDK and
fixed fixture. Each cell served five active MCP worktrees and one native
editor with an unsaved overlay. The first burst and both later mixed
bursts each verified 60 saved-file query pairs and 12 overlay queries.
The second execution block reversed the variant order.

| Block and arm | First warm p50, ms | First warm CPU, s | Later mixed p50, ms | Whole-tree CPU over both later windows, s | Broker CPU over both later windows, s | Host busy fraction in later mixed windows |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A-control | 496.7 | 29.27 | 274.7 / 291.5 | 34.82 | 29.64 | 90% / 94% |
| A-fused | 458.9 | 28.95 | 317.1 / 254.9 | 34.50 | 29.50 | 91% / 88% |
| B-fused | 379.7 | 31.96 | 339.2 / 426.5 | 36.61 | 30.52 | 98% / 98% |
| B-control | 463.7 | 33.94 | 270.6 / 275.3 | 34.61 | 29.70 | 87% / 88% |

Combined CPU over the two late mixed windows changed by
-0.9% in block A and +5.8% in block B.
Host utilization includes the measured processes and concurrent host
work. It was about 10 percentage points higher for the fused build in
block B. The first-burst pair median improved in both blocks. The two
later medians moved in opposite directions in A and both rose in B. The
broker's own CPU moved by -0.5% and +2.8% over the later windows. These
observations provide insufficient grounds to adopt the fused path for
the purpose of reducing steady request cost.
[Raw timings and oracle-verified observations](../research/performance-evidence/darwin-fused-apfs-leaf-attributes-mixed.json.gz)


## Retained APFS directory streams and ACL reauthorization

The prototype reuses one open bulk directory stream across successive
observations of a flat leaf. The observer owns the stream and clears it
after a changed revision, an observation failure, or observer shutdown.
The pool caps reservation at 96 per observation and 1,024 per broker.
Both full membership and file-attribute passes run on every visit.
The code rewinds the stream, verifies its identity and generation,
and performs the existing relative pathname checks around the reads.

A local list-only ACL change caused a fresh open to fail even though
`fgetattrlist` on the previously opened descriptor still reported effective
access. Both pathname and descriptor-relative `faccessat` checks observed
the denial. The actual bulk operation separately returned `EACCES` on an
already-open stream for list-only and search-only ACL changes. The XNU
implementation computes the current VFS context and authorizes listing
and, for the requested attributes, search on each bulk call. The extra
preflight variant still requires the actual read to succeed.
[The XNU bulk authorization and rewind path](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/vfs/vfs_attrlist.c#L4064-L4105)
[Darwin access preflight semantics](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/access.2)

The scan benchmark used five independently pinned roots with 53,055
entries. The observer verified the expected revision with zero newly
hashed bytes in every measured scan. Each block contains three samples
per variant. Block B reverses the order. The control uses the fused
descriptor attributes and opens a new stream for each pass.

| Retained variant | Block | Median elapsed per five observations, ms | Median test-process CPU per five observations, ms | Held cached descriptors |
| --- | --- | ---: | ---: | ---: |
| Extra effective-access check | A | 112.3 → 111.2 | 824.1 → 820.7 (-0.4%) | 0 → 480 |
| Extra effective-access check | B | 114.8 → 120.0 | 820.5 → 808.9 (-1.4%) | 0 → 480 |
| Authorization in the bulk read | A | 139.3 → 109.1 | 833.7 → 786.7 (-5.6%) | 0 → 480 |
| Authorization in the bulk read | B | 105.7 → 118.3 | 831.0 → 777.1 (-6.5%) | 0 → 480 |

The race tests exercised same-mtime hard-link writes, generation and
permission failures, bounded admission, and release after invalidation.
The actual-read variant also tested both kinds of ACL denial directly at
the kernel call. It reduced process CPU by 5.6% and 6.5% with 480 retained
descriptors. Elapsed time improved in A and rose in B. The explicit-access
variant reduced CPU by 0.4% and 1.4%. A product trial is needed to determine
whether the read-authorized variant warrants the descriptor reserve. The
scanner screen supplies no evidence of improved agent latency.
[Raw attempts, timing samples, and tested patch](../research/performance-evidence/darwin-retained-apfs-bulk-stream-boundary.json.gz)


### Retention switched on and off in the mixed product

The two builds differ only in the link-time value enabling stream
retention. They used the same backend binary, Go SDK and fixed fixture.
Each cell served five active MCP worktrees and one native editor with an
unsaved overlay. The first burst and both later mixed bursts each verified
60 saved-file query pairs and 12 overlay queries. The second execution
block reversed the variant order. The first A control reached the 120-second deadline on the second MCP initialization. It had verified one worktree and the editor overlay. Block B completed and was retained. A was then repeated from the same binaries and with the original harness, cache setup, and timeout.

Descriptor counts cover the broker
process immediately after the memory settle. CPU totals cover both late
mixed windows and include the whole product tree. The p95 is descriptive
for the 60 correlated pairs in each window.

| Block and arm | First warm p50, ms | Later mixed p50, ms | Later observed p95, ms | Later whole-tree CPU, s | Later broker CPU, s | Later host busy fraction | Settled broker descriptors | Settled product footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| A-fused | 243.3 | 224.4 / 221.7 | 249.5 / 288.4 | 35.93 | 31.81 | 79% / 79% | 18 | 5.04 |
| A-retained | 211.5 | 213.2 / 220.4 | 264.2 / 240.0 | 33.22 | 29.20 | 78% / 85% | 512 | 5.07 |
| B-retained | 223.1 | 210.8 / 213.3 | 272.7 / 243.1 | 35.29 | 31.27 | 78% / 77% | 512 | 5.69 |
| B-fused | 352.6 | 365.8 / 299.2 | 481.9 / 359.7 | 45.74 | 39.91 | 90% / 94% | 18 | 6.09 |

Combined CPU over the two late mixed windows changed by
-7.5% in block A and -22.9% in block B.
Host utilization includes the measured processes and concurrent host
work. Block B's control ran at 90–94% host busy versus 77–78% with retention.
Block A's closer-load comparison lowered the broker's own CPU from 31.81
to 29.20 s. Its two medians changed from 224.4 to 213.2 ms and 221.7 to
220.4 ms. Its first observed p95 rose and its second fell. The broker held
512 descriptors with retention and 18 without it in every settled sample.
These observations support a directionally repeatable whole-tree CPU
reduction at five worktrees. They do not establish the size of the gain
at ten worktrees or a shared-gopls parity result. The descriptor cost
motivates a separate comparison targeting the shared dependency scope.
[Raw timings, oracle results, and sampler changes](../research/performance-evidence/darwin-retained-apfs-stream-product.json.gz)


## Assigning the retained stream pool to shared external dependencies

This prototype allocates stream capacity to the shared external-input
observation. It uses no retained checkout streams. Each qualifying package
root already has a verified directory-membership generation. Its retained
stream runs both selected-file passes with the same bulk reads and
authorization. The two membership checks and the final pinned-path fence
still run for all roots. An unqualified group, changed observation, or
failed stream check uses the ordinary scanner. Each shared observer can
retain up to 512 streams within the 1,024-stream broker limit.

The scanner fixture had 512 shallow package roots and 6,144 selected Go
files. Two warm-up observations seeded directory-membership evidence and
the stream pool. Every timed call checked the pinned revision and newly
hashed zero bytes. There were three samples per arm in each order. The
five focused race tests included live pool activation, a hard-link edit
with preserved mtime, a newly selectable file, revocation of permissions,
and release after invalidation. An initial test fixture assumed that a
cold snapshot already carried a membership generation. The corrected
test uses the actual observation sequence.

| Block | Median elapsed per external proof, ms | Median test-process CPU, ms | Allocations per proof | Held cached descriptors |
| --- | ---: | ---: | ---: | ---: |
| A | 19.20 → 15.85 | 52.80 → 37.06 (-29.8%) | 25,870 → 15,490 | 0 → 512 |
| B | 23.61 → 14.96 | 63.15 → 33.92 (-46.3%) | 25,870 → 15,490 | 0 → 512 |

The prototype reduced both elapsed time and process CPU in this synthetic
scope. The next comparison measures the actual shared witness in the
mixed product, with fresh-stream control and both direct gopls modes.
[Raw timings, tested overlay, and race coverage](../research/performance-evidence/darwin-retained-external-stream-scanner.json.gz)


### Shared dependency streams in the live comparison

The indexed arms used two counterbalanced blocks on the same Mac. The two
indexed builds differ only in the link-time value enabling shared external
stream retention. The direct shared and independent gopls arms followed
these blocks and use the same native binary directly. Each completed cell
served five worktrees plus one native editor session with an unsaved overlay.
Its first burst and both later mixed bursts each verified 60 saved-file query
pairs and 12 overlay queries. Native controls use one retained shared backend
or separate processes. The product sampler includes every owned descendant.
CPU totals cover both late mixed windows. Each p95 describes 60 correlated
pairs in the respective window. Descriptor counts cover the broker after the
first warm burst and its memory settle.

| Arm | Outcome | Later mixed p50, ms | Later observed p95, ms | Later whole-tree CPU, s | Later broker CPU, s | Later host busy fraction | Settled broker descriptors | Settled / peak product footprint, GiB |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| A · Fresh streams | Complete, 5/5 | 370.6 / 276.5 | 435.8 / 300.5 | 39.00 | 33.15 | 94% / 89% | 18 | 5.50 / 6.81 |
| A · Retained external | Complete, 5/5 | 201.0 / 256.3 | 238.6 / 306.9 | 35.18 | 30.62 | 78% / 89% | 530 | 5.73 / 6.50 |
| B · Retained external | Complete, 5/5 | 267.8 / 262.0 | 297.6 / 323.4 | 34.83 | 29.17 | 100% / 100% | 530 | 4.72 / 6.46 |
| B · Fresh streams | Complete, 5/5 | 332.6 / 346.7 | 364.2 / 402.5 | 36.47 | 30.61 | 100% / 100% | 18 | 3.75 / 5.30 |
| Retained shared gopls | Complete, 5/5 | 127.3 / 122.4 | 202.9 / 404.6 | 15.60 | — | 100% / 100% | — | 12.12 / 12.13 |
| Independent gopls | Complete, 5/5 | 105.9 / 94.2 | 158.5 / 184.9 | 18.70 | — | 77% / 95% | — | 15.97 / 16.66 |

Whole-tree late CPU changed by -9.8% in block A. Whole-tree late CPU changed by -4.5% in block B.
Host utilization includes the measured processes and concurrent host work.
During the initial warm burst, all four indexed cells performed 60 checkout
scans, with zero newly hashed external bytes, package type checks, and
metadata jobs. The external scan counts were 12 in both A arms and the
B control, and 20 in the B retained arm. Retention improves a scan's cost,
and the service-level outcome can also depend on how many requests share it.

The retained indexed arms occupied 4.72–5.73 GiB, compared with 12.12 GiB
for shared gopls and 15.97 GiB for independent gopls. They used 512
additional broker descriptors. Their combined late CPU was 2.23–2.25 times
shared and 1.86–1.88 times independent gopls. All four indexed-retained late
medians exceeded both direct controls' medians. The native baselines have
one process tree per mode and the comparison covers five worktrees. The
ten-worktree warm and admission budgets remain open.
[Raw timings, oracle results, and driver delta](../research/performance-evidence/darwin-retained-external-stream-product.json.gz)


## Retained SDK file proof with shared external streams

The indexed builds share the retained external stream patch. This delta
captures the Go executable digest with a pinned, single-file observation and
uses the retained content identity only where the filesystem can prove it.
It falls back to the full executable digest if that identity is unavailable.
The binding still checks configuration, providers, and SDK defaults.
Darwin race tests verified rejection of an atomically replaced executable
and of equal-stat changes. A separate race test with the real retained
streams rejected both a replacement directory with the original hard-linked
files and restored mtime, and a symlink to the moved directory. Linux arm64
and Windows amd64 watch tests cross-compiled.

The retained-evidence binding microbenchmark measured fresh → proof medians
of 78.03 → 60.56 ms in the first block and
63.85 → 58.43 ms in reverse order. Each cell has
three 50-iteration samples. Both variants recorded zero Go subprocesses.

The local Darwin arm64 product trial used the frozen x/net corpus, five
simultaneously active worktrees, and one editor with an unsaved overlay.
An initial 12-round attempt stopped at the workload assertion in all four
arms. The corrected run used eight rounds. The two indexed blocks reversed
order and the direct native controls ran afterward. All completed arms
verified 40 saved-file definition/references pairs and eight editor queries
in each mixed window. There are 40 correlated samples per reported p95.
The CPU sampler includes the product process tree. Every trial reused the
same pinned backend and prepared Go caches.

| Arm | Outcome | First warm p50, ms | Later mixed p50, ms | Later observed p95, ms | First warm whole-tree CPU, s | Combined later mixed whole-tree CPU, s | Settled / peak product footprint, GiB |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| A · Fresh SDK hash | Complete, 5/5 | 80.77 | 73.59 / 71.19 | 102.95 / 98.06 | 3.28 | 5.92 | 0.84 / 0.87 |
| A · Retained SDK proof | Complete, 5/5 | 84.34 | 75.86 / 64.14 | 106.47 / 96.38 | 2.94 | 5.44 | 0.77 / 0.79 |
| B · Retained SDK proof | Complete, 5/5 | 74.05 | 71.56 / 68.57 | 89.93 / 93.26 | 2.89 | 5.87 | 0.94 / 0.97 |
| B · Fresh SDK hash | Complete, 5/5 | 72.62 | 77.02 / 72.45 | 97.58 / 112.35 | 3.08 | 6.07 | 0.69 / 0.73 |
| Retained shared gopls | Complete, 5/5 | 94.94 | 57.12 / 68.97 | 106.15 / 136.30 | 5.30 | 9.33 | 1.33 / 1.65 |
| Independent gopls | Complete, 5/5 | 60.12 | 50.65 / 49.97 | 82.85 / 84.18 | 4.17 | 8.15 | 2.43 / 2.68 |

Combined later mixed CPU changed by -8.0% and -3.3%.
The first warm median increased slightly in both paired comparisons.
All four indexed arms still made 40 checkout scans in the first warm burst,
and their external proof counts varied. On this five-worktree workload the
retained SDK arms used 5.44–5.87 CPU seconds and held 0.77–0.94 GiB. Direct
shared gopls used 9.33 CPU seconds and held 1.33 GiB. Independent gopls used
8.15 CPU seconds and held 2.43 GiB. Independent gopls had the lowest median
in all three windows. The direct shared arm had the lowest median in the
first later mixed window among shared and indexed arms. Both direct modes
ran once. The result covers this corpus on macOS and leaves large-corpus warm
latency and native Linux and Windows qualification open.
[Raw timings, oracle results, and exact overlays](../research/performance-evidence/darwin-retained-external-sdk-product.json.gz)


## CPU and request latency after retaining external directory streams

The diagnostic build uses the same indexed source and retained external
streams as the preceding large product comparison. It labels broker samples
and joins request spans from one fresh local macOS arm64 process tree. Five
active worktrees verified 60 saved-file definition/references pairs. The
native editor verified 12 queries into the unsaved overlay. The measurement
covers the first warm burst. Use the uninstrumented comparisons for product
latency and CPU claims.

| Path | Request elapsed p50 (range), ms | Sampled broker CPU, s | Unique observations | Finished last |
| --- | ---: | ---: | ---: | ---: |
| Full client cycle | 336.81 (271.78–468.29) | 13.88 | — | — |
| Routing and binding checks | 123.89 (82.45–340.69) | 0.83 | — | — |
| Index lookup | 2.36 (0.56–62.59) | — | — | — |
| Concurrent filesystem verification | 202.51 (111.29–269.89) | 11.90 | — | — |
| Checkout proof | 150.88 (85.56–235.17) | 9.59 | 60 | 1/60 |
| External input proof | 192.49 (103.67–269.83) | 2.31 | 12 | 59/60 |

Checkout verification accounted for 69.1%
of sampled broker CPU. External verification finished last in 59 of 60
queries. Forty-seven callers joined an external scan that had already
started after their registration. External scans themselves had a
232.62 ms median across 12 observations.
Median coordinator queue time was 0.004 ms
for checkout and 0.000 ms for external
inputs. These paths overlap. The per-request timings and sampled CPU answer
different questions. Reducing checkout work is the larger CPU opportunity
in this diagnostic. The external proof and route validation are the larger
opportunities on the latency path.

Four focused observation race tests passed. The first instrumentation setup
failed because Go vet could not enter an overlay-only package directory.
The rerun disabled vet for those diagnostic race tests. This was an isolated
experimental build.
[Normalized request spans, profile labels, oracle checks, and exact instrumentation](../research/performance-evidence/darwin-retained-external-critical-path.json.gz)


## Parallel membership phases on the retained external witness

The isolated delta applies only to retained external witnesses with at least
128 shallow directories. It partitions each membership pass into at most four
contiguous groups. Workers retain the existing checks and own their descriptor
caches and any replacement generation evidence. The first set joins before
selected-file verification. The final set joins before publication. A failing
group cancels the rest and discards private updates. The path and access fences
still run. Four real-backend service race tests and the focused watch suite
passed, including out-of-partition scope changes with restored directory mtime,
a harmless membership reseed, external hard-link changes and editor isolation.

The scanner fixture had 512 shallow directories and 6,144 selected files. It
verified the same revision with zero bytes rehashed and held 512 descriptors
in every arm. Each cell has three 32-observation samples. Block A went serial,
two and four workers. Block B reversed the order.

| Order block | Serial elapsed / CPU, ms | Two workers elapsed / CPU, ms | Four workers elapsed / CPU, ms |
| --- | ---: | ---: | ---: |
| A | 15.12 / 33.43 | 14.29 / 33.59 | 13.36 / 32.77 |
| B | 14.22 / 31.61 | 13.59 / 32.28 | 12.85 / 31.69 |

The product ran on the local Mac with five active worktrees and one native
editor with an unsaved overlay. Each completed burst verified 60 saved-file
definition/references pairs and 12 editor queries. The two indexed builds had
the same retained descriptor setting, backend, SDK, and harness. The second
block reversed their order. The direct shared and independent gopls references
come from the earlier [matched workload](#shared-dependency-streams-in-the-live-comparison).
Their host load can differ from this experiment. Observed p95 describes 60
correlated pairs per window. CPU includes the owned product process tree.

| Arm | Outcome | First warm p50, ms | Later mixed p50, ms | Later observed p95, ms | Combined later CPU, s | Later host busy | Settled / peak footprint, GiB |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A · Serial membership | Complete, 5/5 | 251.6 | 207.8 / 205.8 | 249.3 / 368.6 | 34.43 | 83% / 84% | 5.56 / 6.81 |
| A · Four membership workers | Complete, 5/5 | 215.5 | 228.2 / 244.9 | 269.3 / 261.7 | 34.54 | 83% / 85% | 6.40 / 6.62 |
| B · Four membership workers | Complete, 5/5 | 477.0 | 446.9 / 368.6 | 614.0 / 488.4 | 36.35 | 100% / 100% | 3.71 / 6.26 |
| B · Serial membership | System file limit during cleanup | — | — | — | — | — | — |
| Retained shared · earlier reference | Complete, 5/5 | 337.2 | 127.3 / 122.4 | 202.9 / 404.6 | 15.60 | 100% / 100% | 12.12 / 12.13 |
| Independent · earlier reference | Complete, 5/5 | 182.0 | 105.9 / 94.2 | 158.5 / 184.9 | 18.70 | 77% / 95% | 15.97 / 16.66 |

The final serial arm reached the late windows. Fixture cleanup then hit the
host-wide open-file limit (ENFILE) before the harness saved its measurements.
Only block A provides a paired product comparison.

Block A changed per-window medians by +9.8% and +19.0%, observed p95 by +8.0% and -29.0%, and summed CPU by +0.3%.
The product screen gives insufficient grounds to select the parallel variant as the default. The experiment leaves the ten-worktree and cross-platform gates open.
[Raw timings, verified results, and exact patch](../research/performance-evidence/darwin-parallel-retained-shallow-membership.json.gz)

## Can reference queries inspect fewer file bodies?

Once gopls resolves a package-level object, it searches the workspace packages
that directly import its declaring package. Fields and methods can require
transitive reverse dependencies. This distinction applies to finding
references after resolving the object at the cursor. [Pinned gopls source](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/golang/references.go#L329)

We counted build-selected Go and embedded files on the frozen dependency graph.
The direct scope includes the query package, the declaration package and its
direct workspace importers. Each qualifying query targeted a known exported
package-level function. The native oracle supplied its definition and reference
locations. The counts measure possible search scope. They do not measure bytes
read, CPU saved, or response time.

| Corpus | Qualifying queries | All listed files | Transitive closure | Direct scope | Native reference files covered per query |
| --- | ---: | ---: | ---: | ---: | --- |
| Large | 2 of 2 | 9,816 | 9,270 | 9 | 2/2, 2/2 |
| x/net | 1 of 2 | 1,645 | 799 | 66 | 3/3 |

On the large fixture, 3,015 selected workspace files lie outside those nine.
Any fast path still needs fresh evidence about package membership, build
selection, imports, and provider identity there. It also must establish that
the token under the cursor still denotes the same object. The indexed service
currently requires a fresh snapshot generation. The counts alone cannot
authorize returning a cached response against an old generation.

A separate small native-gopls experiment checked definition and reference
ranges in four independent sessions on successive snapshots. Adding a dot
import of the original function in a new file increased its reference count
from two to three (including the declaration). Binding the same qualifier
to a local value changed the definition to a method and produced two references.
Excluding the new importer with a build tag and restoring the original
qualified call returned the initial answer. This checks native semantics for
these mutations. A live broker still has to discover them and return the same
locations, including when a client has unsaved edits.

Reproduce the four snapshots with
`python3 scripts/reference_scope_oracle.py --go /path/to/go --backend /path/to/gopls`.
The accompanying data includes the scope-counting script for prepared workloads
and all four native answers. [Counts and raw locations](../research/performance-evidence/darwin-direct-function-reference-scope.json)


## Finding indexed reference facts across worktrees

The published snapshot now has a candidate implementation that selects packages
using the file under the cursor and the owner package encoded in a type-checked
symbol. The first checkout builds the shared lookup tables. Every lookup still
checks the checkout's package delta, including new packages, and honors
replacements and deletions. Mapped locations still invalidate unsupported
results. A second change stores the definition span by value. The original loop
took the address of a loop-local span for every successful lookup of a
declaration. The allocator ran per inspected package in the original build.

On a published snapshot we measured a definition and references for each frozen
query and verified all positions against the independent native oracle. Each
number covers 200 repeated pairs. Ranges span the two run orders on this Mac.
Time is in microseconds per pair, followed by allocations per pair.

| Corpus and query | Scan, pointer | Scan, value | Shared routes, value |
| --- | ---: | ---: | ---: |
| large 1 | 248.06–275.19 / 1660 | 215.24–234.39 / 4 | 0.91–0.99 / 4 |
| large 2 | 263.71–333.13 / 1662 | 230.70–235.02 / 6 | 1.06–1.06 / 6 |
| x-net 1 | 13.58–14.31 / 92 | 12.67–12.87 / 8 | 0.93–0.96 / 8 |
| x-net 2 | 19.31–20.16 / 104 | 18.77–18.82 / 20 | 6.51–6.57 / 20 |

The large graph had 2,045 packages and 3,024 source-file keys. The x/net graph
had 289 packages and 260 file keys. A real MCP session observed a new dot
importer on the next query, refused a selector rebound to an unsupported
method, and dropped the importer once a build constraint excluded its file.
The race checks also covered diverging worktrees and native editor overlays.

The following x/net comparison used five active worktrees, one native editor,
the same pinned backend and oracle, and 40 agent pairs per mixed window.
Each row used a fresh product process tree. The direct shared and independent
gopls controls ran on the same Mac after the two reversed broker comparisons.
The OS file cache and other applications were uncontrolled. Observed p95 is
descriptive for the 40 correlated requests in each window.

| Arm | Later mixed p50, ms | Later observed p95, ms | Combined later CPU, s | Settled footprint, GiB |
| --- | ---: | ---: | ---: | ---: |
| A · Scan | 69.9 / 75.8 | 87.3 / 97.5 | 5.78 | 0.78 |
| A · Value and routes | 70.0 / 68.7 | 106.8 / 89.5 | 5.54 | 0.76 |
| B · Value and routes | 86.6 / 87.7 | 112.7 / 116.1 | 8.24 | 0.74 |
| B · Scan | 71.8 / 65.9 | 93.5 / 85.5 | 5.48 | 0.74 |
| Retained shared gopls | 57.9 / 55.7 | 135.7 / 111.6 | 9.82 | 1.57 |
| Independent gopls | 50.0 / 49.9 | 67.2 / 70.2 | 7.40 | 2.64 |

The narrow lookup reduced CPU work inside the index. The two order blocks
did not show a repeatable reduction in user-visible latency or whole-tree CPU.
All ordinary calls still verified the checkout and external files. These
measurements support the small allocation fix. They leave the incremental
cost and end-to-end benefit of maintaining lookup tables open.
[Raw timings, oracle checks, and exact patch](../research/performance-evidence/darwin-index-fact-routes.json.gz)


## Reusing importer artifacts after private package edits

The shared index normally includes every direct dependency's complete artifact
key in the importing package's key. A private implementation edit can
therefore invalidate every transitive importer. The experimental build
keeps the complete source key for the package being edited. For an importer
it computes a separate key from the exact serialized Go export data, the
recursive import proofs, selected file names, non-Go input digests, toolchain,
profile, module/provider identity, and import aliases. Imported external
packages still use their full keys. Every checkout goes through its ordinary
freshness checks. New or incompatible inputs rebuild the relevant packages. [Reviewable Go implementation and regression test](../research/goplsd-patches/importer-export-key.patch)

### Two simultaneous checkout snapshots

Both builds admitted the base checkout and then a second checkout to the same
engine. In the frozen workload the API variant followed the body variant.
The private-literal workload used a separate fresh engine per arm. The
one-byte mutation kept file length and mtime fixed. We selected its package
by counting workspace importers, then verified the changed checkout's
definition and references with the independent native backend. Elapsed time
includes discovery, inventory, and index construction for the added checkout.
These are engine timings with one observation per cell on a shared Mac.

| Corpus and edit | Packages type-checked | Go files parsed | Added checkout elapsed, s |
| --- | ---: | ---: | ---: |
| large · frozen · body | 8 → 8 | 10 → 10 | 1.414 → 2.573 |
| large · frozen · api | 8 → 8 | 10 → 10 | 1.397 → 2.634 |
| large · private-literal · body | 611 → 1 | 2555 → 24 | 8.735 → 1.501 |
| x-net · frozen · body | 4 → 4 | 82 → 82 | 0.293 → 0.292 |
| x-net · frozen · api | 4 → 4 | 82 → 82 | 0.311 → 0.296 |
| x-net · private-literal · body | 7 → 7 | 47 → 47 | 0.455 → 0.392 |

In the large private-literal workload, 610 workspace packages depended
transitively on the changed package. The candidate checked one package
and kept the other 610 artifacts. The owning package's updated source still
went through the checker. The x/net private edit had six transitive importers.
A diagnostic found that the changed package emitted different export bytes,
so the candidate correctly declined reuse along that chain. The frozen edits
also kept their original check counts. The size of the dependency graph and
export equivalence both matter.

The synthetic regression distinguishes a private change (18 checks to one)
from an exported constant change (18 checks), confirms independent definition
positions in divergent checkouts, and rejects an edit that makes a caller
ill-typed. The semantic index race suite and four real service race tests passed.
A separate regression compared a cold, source-checked package with an importer
rehydrated from export data. It checked exact facts for a generic alias and
an interface with a private method, an owning-package reference that changed
between checkouts, and refusal to publish a now-invalid interface assignment.

The measured patch omitted its two new hash operations from the internal
hash counters. Measured wall time and process-tree CPU include both operations.
The reviewable patch accounts for both export bytes and encoded proof bytes.
It passed the index race suite and reproduced one type check in 3.69 seconds on
the large independent checkout. The final row below measures that exact build. The archive includes both source revisions.

### From saving a file to a changed answer

This independent experiment used one large checkout on macOS and the same
pinned backend in both indexed builds and both direct modes. It added a private test function to the
high-fanout package. A save swapped two equal-length local variable names.
The independent oracle confirmed different definition and reference positions
before and after the write. Each completed row returned the new answer.
The harness sent each direct LSP session a watched-file notification after the write.
The indexed MCP connection discovered the edit on its next ordinary query.
Each indexed arm also had to publish a successor generation. CPU covers
the product process tree during the save. Footprint is the settled sample
and run peak. Each row contains one save. The two indexed builds repeat in reverse order after the direct gopls controls. The first setup attempt
failed before product startup while copying history from the source snapshot.
The next attempt reached the save but then called a mixed-editor diagnostic in a saved-only cell. The measured trials used a one-revision clone and ran the editor diagnostic only when an editor was present.

| Arm | First correct answer, ms | Save CPU, s | Failed attempts before success | Settled / peak footprint, GiB |
| --- | ---: | ---: | ---: | ---: |
| goplsd · Full dependency keys | 9054.4 | 10.11 | 0 | 0.83 / 0.90 |
| goplsd · Export-based keys | 455.6 | 0.95 | 0 | 0.81 / 0.82 |
| Retained shared gopls | 56.9 | 0.21 | 0 | 3.13 / 3.13 |
| Independent gopls | 48.0 | 0.12 | 0 | 2.96 / 2.96 |
| goplsd · Export-based keys, reverse order | 395.2 | 0.77 | 0 | 0.82 / 0.82 |
| goplsd · Full dependency keys, reverse order | 7473.8 | 8.63 | 0 | 0.81 / 0.86 |
| goplsd · Export-based keys, corrected counters | 384.2 | 0.84 | 0 | 0.80 / 0.84 |

Across the two order blocks, the save-to-correct time changed from
9.05 to 0.46 seconds and from
7.47 to 0.40 seconds.
The single direct observations were 57 and 48 ms for shared
and independent gopls. The final build with the corrected counters returned the new pair in 384 ms.
The broker still took longer to return its verified answer.

The checkout experiment establishes a type-check reduction for one
high-fanout edit. The service comparison tests the independently observable
effect for an edit in that package. The share of ordinary edits with identical
export bytes, the cost across longer churn, and parity with direct gopls for
unchanged requests remain open. [Exact patch, raw observations, and selection rule](../research/performance-evidence/darwin-export-closure.json.gz)


## Admitting a divergent eleventh worktree with an active editor

One local macOS arm64 host admitted ten clients at scheduled 11-second intervals and kept an editor attached to the first worktree. The editor used an unsaved overlay. With all ten clients connected, six workers issued 80 saved-file definition/references pairs and the editor checked its unsaved definition eight times. The next worktree changed a private function in a widely imported package. A fresh native session on that checkout established that both its definition and reference ranges differed.

While each existing client issued a background pair and the editor queried its overlay, the eleventh client connected and queried the changed symbol first. Its second pair exercised an unchanged symbol. Three preceding ten-client bursts on the same live sessions measured background CPU without adding a worktree. Both direct controls used the same pinned backend executable as the goplsd editor session. Each arm ran once with a fresh process tree. macOS physical footprint covers the product process tree. Each steady value is the median of five samples after a 20-second settle. Each warm median covers correlated requests in one run.

| Mode | Outcome | First changed pair at 11, s | Warm pair at 10, ms | Background pair during admission, ms | Steady footprint at 10 / 11, GiB | Admission burst CPU, s | Ten-only burst CPU median, s |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| goplsd with export-based keys | Complete | 4.01 | 299.7 | 301.0 | 4.63 / 4.64 | 10.42 | 2.99 |
| Retained shared gopls | Complete | 8.54 | 63.2 | 1200.2 | 10.27 / 8.30 | 37.82 | 1.71 |
| goplsd with full dependency keys | Complete | 11.13 | 262.4 | 298.4 | 5.55 / 4.35 | 18.55 | 3.10 |
| Independent gopls | local process-tree footprint guard reached, 5/10 initial clients verified | — | — | — | — | — | — |

goplsd with export-based keys checked one package and reused 2,044 package artifacts during admission. goplsd with full dependency keys checked 611 packages and reused 1,434 package artifacts during admission. Independent gopls reached 18.06 GiB in the recorded peak sample. The first changed pair took 4.01 seconds with export-based keys, 11.13 seconds with full keys, and 8.54 seconds with shared gopls. The median warm pair at ten worktrees was 299.7 ms with export-based keys and 63.2 ms with shared gopls. These are separate workloads. Steady footprint readings can fall when the Go runtime or the OS reclaims memory. A single before/after footprint difference cannot establish the owned size of a worktree.

[Redacted samples, exact runner changes, and replay parameters](../research/performance-evidence/darwin-export-worktree-admission.json.gz)


## Where the first correct answer spends time after a save

Two diagnostic runs traced the first correct definition/references pair after the same private local binding swap in one large checkout on macOS arm64. Both verified a new generation and the changed ranges on the first attempt. The instrumented research build took 389.6 and 378.8 ms from the write to the verified answer. The previously measured uninstrumented final build took 384.2 ms. The rows below describe elapsed time on the request path.

| Stage | First save, ms | Second save, ms |
| --- | ---: | ---: |
| Request routing | 52.1 | 51.5 |
| Initial checkout and external verification | 166.2 | 162.3 |
| Metadata discovery and verification | 29.0 | 28.1 |
| Package artifacts | 59.4 | 56.3 |
| Lookup in replacement snapshot | 1.3 | 1.1 |
| Final checkout and external verification | 76.8 | 75.4 |

The checkout scan finished last during the initial verification. The external dependency scan finished last at publication. Each combined row includes the concurrent checkout and external observations. Within the package build, forming and verifying package keys took 40.0 and 38.4 ms. Type checking took 3.1 and 2.7 ms. These nested timings are included in the package row. The largest measured opportunities are checkout verification after a source edit, the final external observation, and route validation. The final observation protects against concurrent input changes before publication.

### Isolated change against master

The uninstrumented comparison used ordinary builds of master (`1383a542`) and the [isolated importer change](https://github.com/go-extras/goplsd/pull/70) (`4c6653eb`). Both executables reported clean Git sources. The original setup attempt on each build stopped before serving because the research backend had a different private patch digest. We used the backend pinned by master for all four measured arms and independently regenerated the native answers. Each arm verified both original queries and the changed pair. Each indexed arm also verified a successor generation. The harness sent a watched-file notification to each direct LSP session. Each arm ran once.

| Build | Save to correct answer, ms | Save CPU, s | Settled footprint, GiB |
| --- | ---: | ---: | ---: |
| Master | 7448.5 | 8.76 | 0.64 |
| Retained shared gopls | 46.7 | 0.15 | 3.27 |
| Independent gopls | 70.4 | 0.13 | 3.22 |
| Isolated PR | 593.9 | 1.25 | 0.41 |

In the separate two-checkout engine workload on master and the first PR commit (`03927ec4`), admission of the divergent checkout took 10.471 seconds on master and 1.788 seconds on the PR. Type checks fell from 611 to 1, and Go parses from 2,555 to 24. The native oracle checked the selected answers in both snapshots. [Raw observations, instrumentation, and replay method](../research/performance-evidence/darwin-importer-master-and-save-stages.json.gz)


## Package keys and one-file checkout verification after a save

Eight fresh broker processes each served one agent in a large checkout on macOS arm64. Each experiment used its own control/candidate/candidate/control sequence and the same exporter-enabled baseline. The first experiment changes package identity computation after metadata verification. The second enables the existing bounded Darwin source repair on the indexed checkout. The changes were measured independently.

The two numbers in a cell follow launch order **within that row**. Each warm value is the median of two definition/references pairs before the edit. The save column runs from the completed write to the first response with both the new definition and reference ranges. Direct sessions received a watched-file notification. All eight broker saves published a successor generation in the original epoch, and all ten displayed runs matched the independent answers on the first attempt. Settled physical footprint covers the product process tree before the save. The two direct gopls rows are earlier single observations on the same fixture, backend binary, Go SDK, and cache settings. The OS file cache and workstation load were uncontrolled.

| Mode | Save to correct pair, ms | Save tree CPU, s | Settled tree footprint, GiB | Warm pair, ms |
| --- | ---: | ---: | ---: | ---: |
| Existing package keys | 356.8 / 421.1 | 0.717 / 0.809 | 0.82 / 0.83 | 126.8 / 142.0 |
| Reuse verified package keys | 341.7 / 356.5 | 0.697 / 0.705 | 0.82 / 0.84 | 117.7 / 146.8 |
| Existing checkout scan | 531.0 / 376.9 | 1.021 / 0.782 | 0.83 / 0.80 | 172.1 / 121.0 |
| One-file checkout proof | 330.1 / 543.5 | 0.823 / 1.086 | 0.81 / 0.82 | 235.3 / 199.3 |
| Independent gopls | 48.0 | 0.124 | 2.96 | 23.3 |
| Retained shared gopls | 56.9 | 0.205 | 3.13 | 24.8 |

### What changed inside the request

Two additional marked requests per checkout variant give the following durations. The checkout and external observations overlap within each combined row. The timings come from different launches than the uninstrumented comparison above.

| Stage | Existing checkout scan, ms | One-file checkout proof, ms |
| --- | ---: | ---: |
| Routing | 52.1 / 51.5 | 65.1 / 43.0 |
| Initial checkout | 166.2 / 162.3 | 56.1 / 59.0 |
| Initial external dependencies | 70.4 / 68.1 | 56.1 / 59.0 |
| Initial checks together | 166.2 / 162.3 | 56.1 / 59.0 |
| Package build | 59.4 / 56.3 | 50.5 / 52.9 |
| Final checkout | 43.6 / 41.7 | 32.7 / 48.3 |
| Final external dependencies | 76.7 / 75.4 | 59.7 / 74.3 |
| Final checks together | 76.8 / 75.4 | 59.7 / 74.3 |

Reusing verified package keys reduced save latency in both adjacent comparisons, by 15.0 and 64.6 ms. CPU fell in both. The samples overlap across launches, and two comparisons cannot establish a typical percentage. The one-file checkout proof had opposite whole-request outcomes, 531.0 to 330.1 ms in the first pairing and 376.9 to 543.5 ms in the second. Its settled footprint stayed within the control range. Neither experiment approached the single-checkout latency of direct gopls in these fresh-process trials.

The request traces localize a repeatable reduction within the initial checkout stage, from 162–166 ms to 56–59 ms. The two candidate requests took 287.7 and 286.3 ms end to end. Final verification of external dependencies still took 59.7 and 74.3 ms, and metadata discovery took 51.3 and 52.7 ms. The final freshness check prevents a changed dependency from entering a published answer. These measurements justify comparing both checkout paths in the same live broker, reversing the treatment order and the direction of the edit, before selecting a default. The external task in the initial check includes time waiting until cancellation. Both controls completed its observation, and neither used speculative metadata. In both candidate traces the checkout found the edit first, canceled that task, and the engine used speculative metadata once. Both candidates still completed the final external observation before publication. This changes where work happens when the checkout gets faster.

The package-key fast path needs a fully verified graph from the same checkout and unchanged importer identities. Inputs embedded as resources, assembly, and syso objects keep their complete keys. Every selected input is charged against the existing cumulative byte budget. A negative control that omitted this step accepted an over-budget graph. The corrected build passed the regression, a test with an embedded Go file billed in both roles, and the semantic index race suite. The Darwin candidate matched an independent full scan after equal-size/equal-mtime edits, atomic replacement, multiple edits, and directory membership changes. Focused race tests covered cancellation and recovery, worktree isolation and changes in an external Go module.

[Raw process-tree samples, source diffs, verified traces, and replay method](../research/performance-evidence/darwin-indexed-save-verification.json.gz)


### Alternating checkout verification in the same live broker

The crossover keeps the checkout, client, and broker process alive. Only the checkout verification method switches. Each process first performs four warm-up saves. The next 16 alternate the original edit and its reversal, with equal counts in each direction for each method. A second broker process runs the inverse treatment order. Separate fresh shared and independent gopls processes exercise the same edit/restore sequence with their LSP sessions held open. All four use the same backend binary and SDK. All 80 writes, including the 16 warm-ups, returned the expected definition and references on the first attempt. Each indexed write advanced the generation in the original epoch.

| Process and verification | Measured writes | Save to correct pair, ms (median and range) | Tree CPU, s (median and range) | Pre-save settled tree footprint, GiB |
| --- | ---: | ---: | ---: | ---: |
| Indexed first, existing scan | 8 | 396.2 (378.8–446.9) | 0.838 (0.773–0.872) | 0.82 |
| Indexed first, one-file proof | 8 | 317.4 (300.4–351.7) | 0.867 (0.802–0.940) | 0.82 |
| Indexed reversed, existing scan | 8 | 356.4 (340.5–373.7) | 0.704 (0.665–0.762) | 0.80 |
| Indexed reversed, one-file proof | 8 | 288.8 (266.2–300.8) | 0.788 (0.692–0.805) | 0.80 |
| Retained shared gopls | 16 | 51.8 (31.1–63.1) | 0.249 (0.126–0.299) | 2.83 |
| Independent gopls | 16 | 38.7 (35.1–50.0) | 0.192 (0.170–0.278) | 3.09 |

The one-file proof reduced median save-to-answer time by 19.9% in the first process and 19.0% with treatment order reversed. Both candidate ranges fall below their corresponding control ranges. Median tree CPU increased by 3.4% and 12.0%. The result supports using the one-file path to improve responsiveness for this workload. CPU remains an open tradeoff. The traces show that the faster checkout can cancel the first external observation and enter speculative metadata reuse, which restores a compressed copy of external inputs. The observer already retains immutable input entries. The next comparison tests borrowing those entries for a private successor while preserving the independent final check. The direct shared and independent gopls controls still delivered the changed semantic pair substantially sooner.

Each indexed process has one pre-save memory reading for both methods. This comparison measures a single already-active saved-file checkout. The direct controls implement native LSP, and the indexed comparisons exercise the broker's batched saved-file definition/references path. Editor overlays and new worktree admission have separate measurements.

[All 80 write observations, process-tree samples, treatment order, source diffs, and replay method](../research/performance-evidence/darwin-indexed-checkout-crossover.json.gz)


### Borrowing external input entries during a private rebuild

The one-file checkout proof can finish before the initial dependency scan. In that case the existing private rebuild decompresses the prior generation's external input map. The watcher already holds immutable entries for its most recent successful observation. This candidate borrows that map when its witness, revision, file count, byte count, and alias checks allow it. It keeps the compressed fallback, drops the borrowed map on a mismatching scan, and runs the same final publication check. The map contains fingerprints. It gives the private build its original inputs and carries no authority to deliver a result.

| Treatment order | Source of external inputs | Timed writes | Save latency, ms (median and range) | Tree CPU, s (median and range) | Pre-save tree footprint, GiB |
| --- | --- | ---: | ---: | ---: | ---: |
| First | Decode external inputs | 8 | 274.4 (265.7–279.7) | 0.724 (0.707–0.783) | 0.81 |
| First | Borrow observed entries | 8 | 250.1 (243.4–275.0) | 0.717 (0.653–0.778) | 0.81 |
| Reversed | Decode external inputs | 8 | 295.2 (271.0–406.5) | 0.785 (0.745–0.854) | 0.81 |
| Reversed | Borrow observed entries | 8 | 271.1 (252.8–295.0) | 0.782 (0.698–0.865) | 0.81 |
| Prior direct control | Retained shared gopls | 16 | 51.8 (31.1–63.1) | 0.249 (0.126–0.299) | 2.83 |
| Prior direct control | Independent gopls | 16 | 38.7 (35.1–50.0) | 0.192 (0.170–0.278) | 3.09 |

The same-process comparison used two live indexed clients in successive processes, with the one-file checkout proof active throughout. The median fell by 24.3 ms (8.9%) and 24.1 ms (8.2%) when treatment order reversed. Independently sampled counters show 16 actual borrows and 16 actual decodes across the measured writes. The four warm-up writes in each process are available in the archive. All 40 writes returned the expected definition and references in a new generation of the original epoch, on the first attempt. Median CPU differed by less than 1.1% within each comparison. The memory reading is shared by both methods within each process. The previous direct controls ran the same edit/restore sequence at 51.8 ms (shared) and 38.7 ms (independent) on the same backend and SDK. The new driver reads counters outside the timed interval after each write.

Four additional fresh launches marked the changed request and timed the following work within metadata discovery. Nested durations are included in the end-to-end column.

| Run | External input source | Source selection/recovery, ms | Decode package order, ms | Workspace declaration digest, ms | Save to correct pair, ms |
| --- | --- | ---: | ---: | ---: | ---: |
| 1 | Decoded | 25.2344 | 11.2 | 13.3 | 292.8 |
| 2 | Borrowed | 0.0015 | 11.4 | 14.1 | 266.8 |
| 3 | Borrowed | 0.0023 | 16.2 | 19.4 | 335.3 |
| 4 | Decoded | 35.2769 | 18.4 | 16.5 | 417.4 |

The two marked decodes took 25.2 and 35.3 ms. Borrowing took 1.5 and 2.3 microseconds. Package-order decoding and computing the workspace declaration digest still took 11–19 ms each across the four runs. The semantic index race suite passed. Focused service tests exercised divergent worktrees and external module edits. A regression test checked the original private reader across a revision change, alias rejection and fail-closed fallback on a corrupt compressed inventory. The reported gain applies to private rebuilds that enter speculative metadata reuse with matching immutable entries.

[Raw samples, per-write counters, request traces, experimental diffs, and replay method](../research/performance-evidence/darwin-indexed-borrowed-inputs.json.gz)


## Reviewed importer reuse and a scope-bound checkout proof

The saved-file index reduces rechecking of importers after private edits. The reviewed implementation preserves the declaring package of private interface methods reexported by other packages. It can reuse a package's lookup facts even when a changed consumer needs to load its Go types from verified source. The compiler-oracle regression also checks that unrelated private methods cannot become interchangeable.

On the large two-checkout engine workload the reviewed build (`4101c4be`) admitted a checkout with one changed private literal in 3.145 s, with 1 package type-check, 24 Go parses and 2,044 artifact hits. Master (`1383a542`) took 10.471 s with 611 checks, 2,555 parses and 1,434 hits. Each arm ran once. Independent native answers verified the selected ranges in both checkout generations. [Importer implementation and regression](https://github.com/go-extras/goplsd/pull/70)

### Fresh processes on macOS arm64

One active saved checkout underwent the same private binding swap in each fresh process. All ten cells returned the original pairs, verified two warm pairs, and returned the changed answer on the first attempt. All indexed saves stayed in the original epoch. Each row is one observation. The warm column is the median of two ordinary query pairs. Memory is the product tree's settled physical footprint before editing. The native controls used the same pinned binary directly with watched-file notifications. The indexed controls used the broker's batched saved-file definition/references path. The offline Go caches were seeded, the gopls disk cache started empty in every cell, and host load and filesystem cache were uncontrolled.

| Process | Save to correct pair, ms | Save tree CPU, s | Warm pair, ms | Steady tree, GiB |
| --- | ---: | ---: | ---: | ---: |
| Master | 7685.8 | 9.19 | 317.4 | 0.47 |
| Master + early checkout proof | 7053.9 | 8.23 | 287.9 | 0.41 |
| Earlier PR, first process | 645.1 | 1.40 | 294.7 | 0.40 |
| Earlier PR + early proof, first process | 776.9 | 1.40 | 431.2 | 0.83 |
| Earlier PR + early proof, second process | 507.3 | 1.06 | 299.0 | 0.42 |
| Earlier PR, second process | 819.4 | 1.91 | 322.1 | 0.41 |
| Retained shared gopls | 72.4 | 0.18 | 44.9 | 3.29 |
| Independent gopls | 63.8 | 0.27 | 43.6 | 2.65 |
| PR with reviewed fix | 611.0 | 1.33 | 402.3 | 0.39 |
| Reviewed PR + scope-bound checkout proof | 437.8 | 0.99 | 291.9 | 0.42 |

The first eight rows came from the earlier round. The early proof could miss a newly added shallow input root. Tightening scope binding and matching the Darwin generation count to the stat-observed object are part of the reviewed combination. The fresh early pairs favor opposite methods in their two process orders. The last two rows use clean builds of the reviewed importer and its combination with the corrected checkout change. Whole-process comparisons also include startup and host-load differences in the state preceding each observation.

### Alternating scope-bound checkout verification

The following experiment alternated the regular scan and a single-source repair in the same live, scope-bound broker. Both paths checked the same filesystem identity and observed roots. The second broker inverted the order. The first four of twenty writes in each process were warm-ups. Each indexed method then served four edits and four reversals per process. Two direct native controls ran the same twenty-write sequence. The driver verified all 80 answers on the first attempt and checked that every indexed save advanced its generation in the original epoch. Each memory measurement applies to both methods within that process.

The original indexed-first process stopped during initialize after 30.7 s (timeout). Its raw observation is retained. The successful repeat used the same binary and limits.

| Method | Measured writes | Save to correct pair, ms (median and range) | Tree CPU, s (median and range) | Steady tree, GiB |
| --- | ---: | ---: | ---: | ---: |
| First broker, regular scan | 8 | 751.5 (552.3–911.6) | 1.597 (1.173–1.668) | 0.39 |
| First broker, single-file proof | 8 | 637.5 (497.5–757.0) | 1.310 (1.069–1.377) | 0.39 |
| Second broker, regular scan | 8 | 713.2 (595.0–1106.2) | 1.502 (1.281–1.613) | 0.33 |
| Second broker, single-file proof | 8 | 536.3 (493.5–772.4) | 1.214 (1.100–1.547) | 0.33 |
| Retained shared gopls | 16 | 58.5 (47.8–95.9) | 0.237 (0.182–0.457) | 3.29 |
| Independent gopls | 16 | 60.7 (33.6–105.5) | 0.262 (0.095–0.486) | 3.28 |

The single-file proof reduced median save latency by 15.2% in the first completed indexed sequence and 24.8% with the opposite order. Median tree CPU fell by 17.9% and 19.1%, respectively. The ranges overlap. The original first indexed launch timed out at initialization and its repeat ran last. This is grounds to carry the scope-bound change forward for this edit pattern. Latency after eight ordinary edits per treatment remains far above the direct native controls. The next implementation should start reconciliation from a filesystem change event before another agent asks for a current result, while preserving recovery when events are delayed or lost.

[Raw process-tree samples, source patches, verified answer ordinals, treatment order, and replay method](../research/performance-evidence/darwin-reviewed-importer-and-checkout-proof.json.gz)


## Publishing a successor from a native checkout event

The broker on the local macOS arm64 host listened for recursive FSEvents. A confirmed checkout edit can publish a successor through the existing index and final input checks before an agent asks. A separate service regression changed a call site in one of two Git worktrees and waited for the publication using only status. The next MCP references call found both sites in the edited checkout and the original single site in its sibling. [Implementation and integration test](https://github.com/go-extras/goplsd/pull/71)

The large saved-checkout run compared polling at `4101c4b`, the native observer at `67584c8`, and the same directly invoked native backend in two modes. Every process kept one live client and performed eight writes. Four requests followed the write immediately, and four followed a planned one-second pause. Each timing group includes two edits and two reversals. The native LSP clients notified gopls of each change before the pause. The broker received no client save notification. All completed writes returned the independent oracle's changed definition and reference ranges on the first attempt. Each indexed write advanced the generation within its original epoch. The observer counted 4 background publications over eight writes. That aggregate cannot assign a publication to a specific write.

| Mode | Planned pause, s | Request to correct pair, ms (median and range) | Write to correct pair, ms (median) | Save-through-answer tree CPU, s (median) | Pre-save tree footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Verified importer, polling | 0 | 529.2 (523.7–531.2) | 529.2 | 1.09 | 0.38 |
| Verified importer, polling | 1 | 1920.4 (529.7–3344.2) | 2925.4 | 6.39 | 0.38 |
| Verified importer, native observer | 0 | 549.6 (537.8–601.7) | 549.6 | 1.23 | 0.42 |
| Verified importer, native observer | 1 | 308.5 (268.7–324.0) | 1313.2 | 1.70 | 0.42 |
| Retained shared gopls | 0 | 55.1 (45.5–68.3) | 55.1 | 0.27 | 2.92 |
| Retained shared gopls | 1 | 51.6 (35.3–66.1) | 1052.8 | 4.77 | 2.92 |
| Independent gopls | 0 | 61.4 (54.1–82.0) | 61.5 | 0.34 | 3.09 |
| Independent gopls | 1 | 46.8 (26.3–71.6) | 1048.0 | 5.79 | 3.09 |

After the planned one-second pause, all four observer requests returned within 269–324 ms. Two polling requests took roughly 530–546 ms and the other two took 3.30–3.34 s. The polling series recorded four metadata jobs across eight saves. The observer series recorded zero metadata jobs and eight speculative metadata reuses. Those aggregate counters do not identify the cause of an individual slow request. Immediate requests showed no speedup in this run. The native controls still answered sooner in both groups. The observer gives a subsequent agent an already published version after an external save and reduces the delayed request's wait in this sample. Its ordinary current-input validation remains on the critical path. The sampled footprint for the indexed observer was 0.42 GiB, compared with 2.92 GiB for retained shared gopls and 3.09 GiB for independent gopls.

Each group has four correlated observations in one process on a shared host. Host contention and the OS cache were uncontrolled. The uninstrumented broker versions and resources, including work during the pause, appear in the raw rows. The benchmark uses saved files, one checkout and the supported indexed build profile. The native editor owns unsaved overlay results through a separate path. Four preliminary driver setup attempts failed before product launch because a fixture manifest had not been staged. The measured cells used the original pinned fixture manifest.

[Redacted observations, exact driver changes and replay parameters](../research/performance-evidence/darwin-native-checkout-event-wakeup.json.gz)
