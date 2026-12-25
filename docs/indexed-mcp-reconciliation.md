# Indexed source reconciliation

> **Current production qualification:** the owner-policy implementation and
> final ten-agent comparison are documented in the
> [agent worktree report](agent-worktree-results.md). That contract treats
> stable modification time plus size as unchanged, rereads files younger than
> two seconds, validates the complete worktree source scope on every latest
> request, and checks dependencies and the SDK on attach or workspace
> configuration change. Earlier equal-size/equal-mtime and per-request external
> proof experiments below are retained as historical measurements, not current
> requirements.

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

With a verified direct Go 1.26.11, 1.27.4, or 1.27.5 SDK, indexed verification can hash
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

Go 1.27.5 was added without a new probe run. Its sources are identical to
those of Go 1.27.4 in `go/build`, `go/parser`, `go/scanner`, and the `load`,
`modload`, `modindex`, `imports`, `search`, `fsys`, and `list` packages of
`cmd/go`, apart from a test of `go/build`. The regressions above run under it
in CI.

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

The current build compares the header by what the Go loader reads: the bytes
through the line of the package clause, and the imports. A comment above the
imports therefore keeps the graph. A refresh after a failed load, such as a
type error, first observes the predecessor's external scope, so the repair
reuses the graph as well.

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
events. If the journal cannot establish coverage, the observer scans the
inventory. A system without fanotify file identifiers has no file marks. There a
checkout relies on the watches of its directories and a periodic
[comparison](runtime.md). Earlier builds, including the inotify runs below, watched every file with inotify
there.

All journals of one process share one fanotify group. Sibling build profiles
track largely the same module cache and SDK files, and the kernel limits inode
marks per user, so a file costs one mark however many journals track it. The
shared group also shares one event queue, which an unprivileged group cannot
grow past `fs.fanotify.max_queued_events`, 16384 events by default. An
overflow invalidates every journal, and one package load opens more tracked
files than that, so the group reads its queue whenever it becomes readable
rather than only when a journal checks freshness.

When more than 64 files were opened since the last check, the journal proves
them again in batches of 64 read leases instead of scanning the checkout. A
batch fails the check if a file changed, lost its lease or lacks its own
verification open. A file that another process opened while its batch verified
it is verified again in a later batch. Right after a repair gopls reads many
tracked files at once, so this is common. Beyond one verification of each
opened file, these retries are bounded by the number of tracked files; past
that bound, the observer scans the inventory.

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

### Which part of cold initialization used the request budget?

Two instrumented processes built the same previously unindexed 2,045-package graph on macOS ARM64 at `ba67f62`. Both started from private APFS copies of the same prepared Go caches. The normal 30-second broker deadline expired inside package construction. The extended process completed on the same host. Timing starts at client initialization. The trace and the matched performance runs use separate binaries.

| Measurement | 30 s request budget | 90 s request budget |
| --- | ---: | ---: |
| Observed client initialize | Timeout at 31.21 s | Ready at 37.05 s |
| Elapsed before metadata stage | 4.55 s | 4.63 s |
| Metadata stage | 12.82 s | 10.36 s |
| Package construction | 13.91 s through cancellation | 21.64 s |
| Packages completed | 1,099 / 2,045 | 2,045 / 2,045 |
| Time inside fact indexing | 4.87 s | 9.80 s |

The canceled builder recorded its last counter 57 ms after the client received the timeout. The completed builder parsed 9,223 files and ran 2,044 type checks. Fact indexing, type checking and input verification contribute to package construction. Some internal counters overlap. These two observations identify where one initialization ran out of time. They do not establish the frequency of timeouts or the cause of earlier save latency. A second default-budget process was deferred before admission because of local disk headroom.

### Building symbol keys once per package

The original [encoder study](#reusing-the-go-object-path-encoder-during-indexing) measured 17.18 → 13.74 s to the first verified result on an earlier revision. The candidate ports the archived change onto the current semantic index. A package-local `objectpath.Encoder` and a temporary map reuse the same symbol key across occurrences of one `types.Object`. Each call to `plainFacts.index` owns its encoder and map. The published facts keep the resulting strings. The source, toolchain, profile and dependency keys controlling reuse across worktrees are unchanged.

Five fresh paired processes indexed public Go 1.27.4 SDK source in alternating order. Each process measured 100 calls per package with two Go workers. Type checking happened before the timer. Correctness used a digest of every occurrence, definition, reference and mapped-position flag, including the symbol key and exact range, normalized for iteration order. Both builds agreed on all 2,153 records in `unicode/utf8` and all 3,239 in `go/token` across the ten processes. The semantic index race suite also passed.

| Public package | Fact indexing, master → candidate (ms, median and range) | Bytes per indexing call | Allocations per call |
| --- | ---: | ---: | ---: |
| `unicode/utf8` | 6.62 (5.72–9.91) → 1.68 (0.93–1.99) | 824,328 → 377,053 | 6,364 → 1,291 |
| `go/token` | 39.90 (30.68–50.67) → 4.10 (2.06–4.43) | 2,087,470 → 633,508 | 12,854 → 3,228 |

The small public module exercised real saved-file MCP and direct LSP on the local Mac. The fixed profile was Linux/amd64, cgo disabled. Initial latency covers attach and both verified probes. Warm latency covers one definition/references pair. The two indexed process orders reversed. Independent and retained shared gopls each ran once. Each process made four warm requests. Memory is settled physical footprint across the product tree.

| Process | Initial two probes, s | Warm median, ms | CPU from attach through initial probes, s | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: |
| Master, first order | 2.293 | 263.83 | 1.34 | 22.4 |
| Candidate, first order | 1.844 | 233.24 | 1.19 | 24.1 |
| Candidate, reverse order | 2.083 | 251.81 | 1.32 | 23.6 |
| Master, reverse order | 1.761 | 243.08 | 1.17 | 19.2 |
| Independent gopls | 0.161 | 2.27 | 0.18 | 35.9 |
| Retained shared gopls | 0.330 | 2.05 | 0.30 | 35.3 |

All 36 initial and warm query pairs matched the independent answers. The candidate reduced small-module initial latency in one order and increased it in the reverse order. Both direct modes were faster. The public-package allocation and indexing reductions are reproducible. Six small-fixture preflights had previously stopped before starting any product process under the large-fixture disk check. The small comparison used the repository’s normal private cache copy for its 356 KiB seed.

**Replay.** Use Go 1.27.4, compare `ba67f62` and the archived `productPatch`, and build both products using `go build -trimpath -pgo=off ./cmd/goplsd`. For the public component, extract `.component.testSource` into `internal/semanticindex/encoder76_study_test.go` on both revisions. Run the following in a fresh process for each arm, five pairs in alternating order.

```sh
GOMAXPROCS=2 go test -count=1 -v -run TestStudyFactDigest -bench BenchmarkStudyFactIndex -benchtime=100x -benchmem ./internal/semanticindex
```

For the product rows, use `scripts/shared_index_oracle.py` to prepare the public small fixture and generate its oracle. Run `scripts/scale_indexed_mcp.py` for one saved context, the matching broker/backend/manifest, and four rounds per fresh process; select the indexed batch, independent, and retained shared arms shown above. The macOS process-tree sampler and timed driver are from the [integrated comparisons](#selected-build-against-direct-gopls). The diagnostic archive contains the full verified trace patch and the additional progress patch. Apply them in that order. The public package benchmark needs no private fixture. [Raw observations, public benchmark and diagnostic patches](../research/performance-evidence/darwin-package-symbol-encoder.json.gz)

### Current large-workload comparison

Each fresh process served one active checkout from the same private APFS copies of the prepared offline Go caches. The candidate binary was built at `516bed8`, the control at `ba67f62`. The only production code difference was how the two trees construct symbol keys. Both used Go 1.27.4 and the same backend. The broker request budget for these cells was 90 s; the preceding 30-second diagnostic used the normal broker request budget. Attach starts after broker startup and registration. It ends after both initial query pairs exactly match the independent oracle. Each fresh process then executed four warm pairs after a four-second pause.

| Process | Completed | Attach through two correct pairs, s | Attach tree CPU, s | Warm pair, ms | Settled / peak tree footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Master | 5/5 | 50.29 | 44.09 | 405.4 | 0.761 / 0.789 |
| PR #78 | 5/5 | 30.65 | 32.00 | 388.5 | 0.639 / 0.764 |
| Independent gopls | 1/1 | 16.39 | 53.06 | 55.9 | 3.236 / 3.236 |
| Retained shared gopls | 1/1 | 14.68 | 52.22 | 26.9 | 3.139 / 3.139 |

Each indexed row reports a median across five fresh processes. Each direct control was a single fresh process. Times from the small module and the two earlier instrumented large processes are separate cohorts.

| Block | Order | Cold wall, master → PR (s) | Attach CPU, master → PR (s) | Warm median, master → PR (ms) |
| ---: | --- | ---: | ---: | ---: |
| 1 | Master first | 31.90 → 23.35 | 34.41 → 28.80 | 224.5 → 388.5 |
| 2 | PR first | 46.58 → 30.65 | 44.09 → 32.19 | 405.4 → 294.9 |
| 3 | Master first | 53.48 → 33.25 | 45.32 → 32.00 | 444.8 → 481.0 |
| 4 | PR first | 50.29 → 48.20 | 41.28 → 36.62 | 276.4 → 424.4 |
| 5 | Master first | 56.29 → 25.56 | 47.51 → 28.09 | 496.5 → 346.2 |

Cold attach was faster in 5/5 completed blocks and attach CPU was lower in 5/5. The median paired changes were -34.2% for cold latency and -27.0% for attach CPU. The four warm pairs per process were a separate endpoint.

The initial interrupted disk-headroom control and four manifest preflight failures produced no product timings. The driver restored and rechecked the frozen manifest before the completed blocks. OS file-cache state and concurrent host load were uncontrolled. Product CPU includes child Go commands. Footprint is macOS physical footprint across the product tree. [Per-process samples and replay sources](../research/performance-evidence/darwin-package-symbol-encoder.json.gz)

The observed cold-time reduction applies to the index construction that the first saved-file client triggers. The direct controls used more settled physical memory and more CPU during this admission, and returned correct results sooner. Warm results favored the candidate in two of the five blocks. No warm speedup is established by this study.

#### Standard initialization deadline

One additional uninstrumented process per revision used the standard 30 s broker deadline with the same one-checkout inputs and extended context limits. The client waited up to 150 s so that a broker timeout remained visible.

| Process | Correct initial pairs | Initialize RPC, s | Outcome |
| --- | ---: | ---: | --- |
| Master | 0/2 | 31.66 | Broker timeout |
| PR #78 | 2/2 | 28.46 | Completed |

Two processes do not estimate the timeout rate. The five timed comparison blocks above retained the longer budget.

### Simultaneous saved-file agents and an editor

Each row starts a fresh broker, one independent MCP client per worktree, and one editor with an unsaved overlay. Each active agent checks two initial and eight warm definition/references pairs against the direct oracle. The editor checks its own overlay during the burst. The ten-client run then adds a worktree with a changed function body, queries the original ten clients, and checks the overlay again. Each revision ran once per configuration. These rows test topology, isolation, and resource use. This sample size cannot establish a latency distribution across runs.

| Fixture | Revision | Active agents | Verified initial + warm pairs | Warm overlay checks | Type checks / artifact hits | Settled tree GiB | Steady tree FDs¹ | Added checkout to first correct pair, s² |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Public small | Master | 5 | 10 + 40 | 8 | 5 / 20 | 0.105 | 121 | — |
| Public small | PR #78 | 5 | 10 + 40 | 8 | 5 / 20 | 0.197 | 121 | — |
| Public small | Master | 10 | 20 + 80 | 8 | 5 / 45 | 0.246 | 206 | 1.30 |
| Public small | PR #78 | 10 | 20 + 80 | 8 | 5 / 45 | 0.154 | 206 | 1.92 |
| Large | Master | 5 | 10 + 40 | 8 | 2,044 / 8,180 | 3.870 | 131 | — |
| Large | PR #78 | 5 | 10 + 40 | 8 | 2,044 / 8,180 | 3.532 | 131 | — |
| Large | Master | 10 | 20 + 80 | 8 | 2,044 / 18,405 | 3.775 | 237 | 13.17 |
| Large | PR #78 | 10 | 20 + 80 | 8 | 2,044 / 18,405 | 3.783 | 226 | 12.82 |

¹ Highest descriptor count among settled product-tree samples, before the extra checkout.
² The added-checkout clock starts at admission and stops when the first divergent definition/references pair returns. Both divergent probes are verified. The raw archive also contains per-probe times and background client checks.

#### Large mixed workload against native sessions

One fresh process cohort per configuration. Native controls are the earlier matched runs. Their SDK, backend, fixture, oracle, cache policy, context limits, sampler settings, workloads and requested context counts match the current rows. They ran at a different time on the same host. Warm latency is the median across all verified pairs. CPU covers the full concurrent burst, including the editor. Peak footprint covers the whole product tree.

| Worktrees | Mode | Agents admitted | Warm pairs | Median pair, ms | Burst CPU, s | Settled / peak tree, GiB |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 5 | Master | 5/5 | 40 | 986.5 | 39.66 | 3.870 / 5.549 |
| 5 | PR #78 | 5/5 | 40 | 1077.3 | 40.75 | 3.532 / 6.024 |
| 5 | Independent gopls · earlier | 5/5 | 40 | 51.1 | 4.66 | 15.256 / 15.698 |
| 5 | Retained shared gopls · earlier | 5/5 | 40 | 49.0 | 3.77 | 10.760 / 11.398 |
| 10 | Master | 10/10 | 80 | 764.0 | 63.66 | 3.775 / 6.058 |
| 10 | PR #78 | 10/10 | 80 | 758.1 | 62.88 | 3.783 / 5.415 |
| 10 | Independent gopls · earlier | 6/10 | 0 | — | — | — / 18.207 |
| 10 | Retained shared gopls · earlier | 10/10 | 80 | 43.2 | 4.22 | 10.277 / 11.229 |

The ten-worktree independent process tree reached the same 18 GiB guard after six successful admissions. Its warm and settled endpoints are unavailable. [Earlier native controls and resource limits](#selected-build-against-direct-gopls)

In the PR cohort, the ten identical worktrees needed 2,044 type checks in total, the same count measured at five. The eleventh worktree changed a function body, bringing the total to 2,045. Between admission and the end of the warm burst, 80 verified pairs caused 80 checkout inventory scans and 32 external observations. These observations rehashed zero external bytes and added zero type checks. Master recorded the same four counters. The package encoder operates during construction. These counters explain why the warm workload offers it no work to accelerate. The [stage timings](#which-check-finishes-last-in-the-release-candidate) show where to evaluate a different warm-path change.

#### Changes to a saved source file

One fresh process per mode performed eight alternating edits and reversions. Every edit changed the independent oracle answer. The timer starts immediately after writing. Four requests were issued immediately and four after a one-second pause. The direct controls used the same mutations and oracle in an earlier run, after eight warm pairs. The current runs used two warm pairs. The three clocks below separate foreground latency from work that could happen before dispatch.

| Process | Correct edits | Immediate write → correct, ms | Delayed write → correct, ms | Delayed dispatch → correct, ms | Failed attempts |
| --- | ---: | ---: | ---: | ---: | ---: |
| Master | 8/8 | 920.8 | 1,407.8 | 405.4 | 0 |
| PR #78 | 8/8 | 824.8 | 1,344.2 | 341.3 | 0 |
| Independent gopls · earlier | 8/8 | 53.6 | 1,051.8 | 42.7 | 0 |
| Retained shared gopls · earlier | 8/8 | 52.5 | 1,053.1 | 47.7 | 0 |

Each cell summarizes four edits in one process. It is a correctness and regression screen for the symbol encoder. A stable save-speed effect would require independent repeated process pairs.

## Verifying one observed Go source on macOS

The indexed agent can verify a changed regular Go file through its pinned parent, then check the complete candidate checkout inventory. Over-budget growth, scope changes, and ambiguous or multiple modifications use the ordinary scan. The serial fallback also checks that a reusable generation survives hashing. A concurrent same-inode rewrite with a restored timestamp cannot bind an old digest to a new generation.

The component workload used the public goplsd tree at `1383a542` on macOS arm64 with Go 1.27.4 and `GOMAXPROCS=2`. Each of eight fresh processes performed five timed scans. The benchmark alternated a same-size edit and reversal, and checked the expected digest and hashed byte count for every scan. The table shows medians of four block averages per build. The ranges overlap.

| Product source | Changed-file scan, ms (range) | Allocated bytes per scan | Allocations per scan |
| --- | ---: | ---: | ---: |
| Observer, `3dbc2ff` | 14.72 (14.16–18.48) | 1,786,514 | 13,497.5 |
| Observer with source repair, `abf1edf` | 11.97 (10.59–17.20) | 1,452,872 | 11,975 |

Median scan time fell 18.7% and allocated bytes fell 18.7%. The byte counter measures cumulative Go allocations in the scanner. Retained memory and semantic request latency require process-tree measurement. [Raw blocks and rejected product attempts](../research/performance-evidence/darwin-observed-checkout-source-proof.json)

Six preliminary attempts ended during system-wide file-table exhaustion. A host sample found 219 free slots out of 276,480. The sampler failed to finish cleanup or launch later cells. After capacity recovered, six fresh processes completed the comparison below.

In an earlier large-checkout experiment without the event observer, one-file verification reduced median time from save to correct answer from 751.5 to 637.5 ms in one order and from 713.2 to 536.3 ms in the reverse order. Direct shared gopls took 58.5 ms and independent gopls 60.7 ms. The observer alone has a separate completed experiment including both native modes. [Earlier checkout proof and controls](https://github.com/go-extras/goplsd/blob/54baadc728a934d6a09f4ee3b113af13ef2d7558/docs/indexed-mcp-reconciliation.md#alternating-scope-bound-checkout-verification) · [Observer and controls](https://github.com/go-extras/goplsd/blob/54baadc728a934d6a09f4ee3b113af13ef2d7558/docs/indexed-mcp-reconciliation.md#publishing-a-successor-from-a-native-checkout-event)

### Reproduce the scanner comparison

Use the PR checkout and two disposable directories. The baseline uses the same benchmark with its existing production entry point. Go test binaries run outside the checkout being edited. Warm filesystem cache and host load are uncontrolled.

```sh
study=$(mktemp -d)
mkdir "$study/fixture"
git archive 1383a542 | tar -xf - -C "$study/fixture"
git worktree add --detach "$study/control" 3dbc2ff
sed -e 's/benchmarkChangedFile(b, ScanIndexedCheckout, true)/benchmarkChangedFile(b, ScanReuse, true)/' \
    -e 's/entry.Size > maximumRepairBytes/entry.Size > 1<<20/' \
    internal/watch/scan_bench_test.go > "$study/control/internal/watch/scan_bench_test.go"
go test -c -o "$study/candidate" ./internal/watch
(cd "$study/control" && go test -c -o "$study/base" ./internal/watch)
for arm in base candidate candidate base candidate base base candidate; do
  GOMAXPROCS=2 GOPLSD_WATCH_BENCH_ROOT="$study/fixture" "$study/$arm" \
    -test.run '^$' -test.bench '^BenchmarkScanExistingTreeChangedGoSource$' \
    -test.benchtime 5x -test.benchmem
done
git -C "$study/control" restore -- internal/watch/scan_bench_test.go
git worktree remove "$study/control"
```

### Large-checkout comparison with the observer active

On macOS arm64, six fresh processes exercised one active worktree and one saved-file client. Each process started with prepared offline Go caches and an empty gopls disk cache, then warmed its live session. Go 1.27.4, the backend binary, fixture, build profile, eight-write sequence, and answer oracle were identical. The file cache and machine load were uncontrolled. Direct gopls received a watched-file notification at the write. Both goplsd builds had a native observer armed and checked foreground freshness.

Request latency starts when the client asks for the changed references and ends at the first correct answer. The first timing column uses an immediate request. The second column waits one second before sending it. Parentheses give the observed minimum and maximum. CPU starts at the write and includes work during the delay. Footprint is the pre-save physical footprint of the product process tree in GiB.

| Mode | Processes sampled separately | Immediate request, ms | Request after 1 s, ms | Write to answer after 1 s, ms | CPU from write, s (immediate / delayed) | Footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| goplsd observer | 2 | 634.2 (532.3–761.8) | 356.7 (311.7–411.0) | 1361.6 | 1.43 / 1.81 | 0.326 |
| goplsd observer + source repair | 2 | 550.6 (461.0–2604.2) | 298.4 (261.4–506.6) | 1300.8 | 1.31 / 1.78 | 0.335 |
| Direct independent gopls | 1 | 52.6 (36.3–78.1) | 40.3 (20.2–69.5) | 1044.4 | 0.30 / 4.34 | 2.820 |
| Direct shared gopls | 1 | 49.4 (35.2–59.4) | 45.2 (42.9–81.8) | 1050.3 | 0.25 / 4.56 | 2.940 |

All 48 changes returned the expected answer on the first attempt. All 32 indexed saves retained the index epoch. Each process contributed four samples per delay, split evenly between changing and restoring the binding. The product revisions were `3dbc2ff` (observer) and `abf1edf` (observer plus repair), measured before the subsequent review adjustments. This workload exercises the macOS implementation.

The delayed request improved in both run orders. In the first pair the medians went from 337.5 to 298.4 ms and in the second from 391.5 to 331.8 ms. Immediate requests had mixed results. The first pair went from 539.7 to 550.6 ms and the second from 740.4 to 582.6 ms. One candidate request took 2.60 s. Both direct controls used more memory and answered faster in both timing groups. These six processes establish neither a tail percentile nor a stable immediate-request improvement.

Replay the eight-write sequence in fresh processes in the recorded order: candidate, observer, shared gopls, independent gopls, observer, candidate. Before each launch, the sampler required 4,096 free system file slots. Recompute the request columns from the raw save records by subtracting `writeToRequestMs` from `firstCorrectMs` before taking the median. The archive retains tool and public build identities, per-process records and failed-attempt exit codes. The large fixture is private. The public driver describes the workload and the normalized raw data supports checking the reported statistics. [Raw observations](../research/performance-evidence/darwin-combined-checkout-source-proof.json.gz) · [Driver and native control setup](https://github.com/go-extras/goplsd/blob/54baadc728a934d6a09f4ee3b113af13ef2d7558/research/performance-evidence/darwin-native-checkout-event-wakeup.json.gz)

### Borrowing dependency fingerprints after a saved edit

The macOS study reused the preceding one-worktree workload, prepared offline Go caches, one-second delay, semantic oracle, and pinned backend. Master `5e8799b` decoded the compressed inventory on a speculative rebuild. Candidate `5b8ddba` could read the matching immutable entry map held by the observer. Both builds performed a new checkout and external-input verification before publication. Direct shared and independent gopls received the same writes and explicit watched-file notifications.

| Mode | Fresh processes | Immediate request, ms | Request after 1 s, ms | Write to answer after 1 s, ms | CPU from write, s (immediate / delayed) | Pre-save footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls | 1 | 50.4 (22.9–59.8) | 54.5 (24.8–77.4) | 1057.8 | 0.22 / 6.03 | 3.385 |
| Shared gopls | 1 | 60.5 (55.3–72.7) | 98.8 (56.3–155.2) | 1101.9 | 0.24 / 5.16 | 3.187 |
| goplsd master | 2 | 496.2 (427.7–633.6) | 312.1 (278.5–352.5) | 1316.6 | 1.44 / 1.52 | 0.779 |
| goplsd with borrowed inputs | 2 | 440.8 (403.2–559.7) | 315.3 (268.2–338.0) | 1319.9 | 1.25 / 1.40 | 0.567 |

The order was candidate, master, shared gopls, independent gopls, master, candidate. Each process contributed four observations per delay, balanced between editing and reverting the same binding. Request medians and ranges exclude the planned pause. CPU includes it. Footprint covers the product process tree. All 48 saves returned the changed reference on the first attempt and all 32 indexed saves retained the epoch. The candidate borrowed the map in 16 of its 16 speculative metadata reuses. Counters span all eight writes per process.

| Paired process order | Immediate request, master → candidate | Request after 1 s, master → candidate |
| --- | ---: | ---: |
| Candidate first | 466.3 → 436.4 ms | 292.2 → 320.1 ms |
| Master first | 543.3 → 450.2 ms | 323.9 → 311.3 ms |

Immediate request latency fell in both orders, by 29.9 ms and 93.1 ms respectively. The pooled median fell 11.2%, from 496.2 to 440.8 ms. Median CPU from an immediate write to its answer fell from 1.44 to 1.25 CPU seconds. After a one-second pause the paired changes had opposite signs and the pooled request median increased from 312.1 to 315.3 ms. This comparison supports using the borrowed inputs for immediate saves. Both direct gopls controls still answered faster. The two processes per indexed build give limited evidence about typical gains or tail latency.

The observer performed 12–13 external scans per eight saves on master and 13 on the candidate. Their respective hashed-byte counts were 0 and 0. A borrowed map removes work from private reconstruction. Live input verification still runs, including when a foreground request arrives after background publication. Pre-save footprint was recorded before the private reconstruction being optimized. After the clients disconnected, the median resident product footprint was 0.347 GiB on master, 0.336 GiB on the candidate, 3.345 GiB for shared gopls, and 0.000 GiB for independent gopls (its process exited).

Reproduce the product comparison with the delayed eight-write driver, the two clean revisions above, the order shown, and one fresh gopls disk cache per process. The host file cache and background load were uncontrolled. Source and SDK setup took place outside the measured phase. The anonymized observations suffice to recompute the table. Exact end-to-end reruns require access to the frozen private corpus. [Raw observations](../research/performance-evidence/darwin-observed-dependency-map.json.gz) · [Driver and sampler](https://github.com/go-extras/goplsd/blob/54baadc728a934d6a09f4ee3b113af13ef2d7558/research/performance-evidence/darwin-native-checkout-event-wakeup.json.gz)

## Where a warm macOS query waits

One saved-file MCP client queried one large checkout on macOS arm64. Each batch requested definition and references for one of two alternating probes. Both native controls used the same backend binary directly via LSP. All displayed times cover verified answers.

On the traced #73 revision (`02d8030`), the client median was **257.5 ms** across twelve pairs. The broker spent 81.8 ms validating the binding, including 74.2 ms in Git discovery. Each discovery started four `rev-parse` processes and one `worktree` process. The indexed lookup took 0.96 ms. The two filesystem checks then ran concurrently. The external check finished last on all twelve requests.

| Diagnostic path | Median | Observed range |
| --- | ---: | ---: |
| Validate binding | 81.80 ms | 79.85–100.71 ms |
| Find answers in the index | 0.96 ms | 0.82–1.08 ms |
| Check worktree inputs | 56.24 ms | 49.81–65.88 ms |
| Check external inputs | 175.37 ms | 169.63–194.66 ms |
| Both directory membership passes within the external check | 108.95 ms | 104.39–122.36 ms |
| File partitions within the external check | 35.65 ms | 33.49–44.18 ms |

The directory row sums the two passes for each request before taking the median. Nested rows and overlapping filesystem checks cannot be added to recover client latency. This trace used instrumentation; the comparisons below used ordinary builds.

| Ordinary build | Fresh processes | Warm pairs | Client median (range), ms | Median CPU per 12 pairs, s | Settled tree footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Direct independent gopls | 1 | 12 | 22.0 (7.6–40.9) | 0.48 | 2.934 |
| Direct shared gopls | 1 | 12 | 23.5 (8.4–41.8) | 0.50 | 2.838 |
| Original, Git comparison | 2 | 24 | 299.9 (271.0–392.2) | 8.26 | 0.506 |
| Grouped Git membership | 2 | 24 | 281.9 (237.6–339.8) | 7.87 | 0.468 |
| Original, directory comparison | 2 | 24 | 282.3 (271.0–324.0) | 7.55 | 0.391 |
| Parallel directory membership | 2 | 24 | 240.1 (226.3–411.2) | 10.35 | 0.495 |
| Original, final Git comparison | 2 | 24 | 274.3 (226.2–324.0) | 6.81 | 0.483 |
| Grouped Git with canonical checks | 2 | 24 | 231.2 (213.5–302.0) | 6.56 | 0.645 |

The native rows reuse two previously completed processes with matching SDK, backend, fixture, oracle, probe order, caches and client settings. Host load and OS file cache were uncontrolled and the native rows came from an earlier time window. The uninstrumented broker control (`5b8ddba`) has the same product code as `02d8030`. Adjacent comparisons share their boundary control process. Each relevant control row includes that process.

| Candidate | Control first → candidate, ms | Candidate first → control, ms |
| --- | ---: | ---: |
| Git membership | 334.5 → 299.0 | 248.4 → 278.6 |
| Directory membership | 278.6 → 244.9 | 238.8 → 287.0 |
| Final grouped Git | 287.0 → 239.3 | 222.9 → 231.5 |

Git membership (`41bfe12`) combines three canonical path checks in one Git invocation when paths have unambiguous boundaries. The directory candidate (`d07c183`) splits large macOS shallow-root sets among up to four workers. Each worker releases its directory root after enumeration. Both passes, the file identity checks between them, the external-input fallback, and the final publication check still run. The final Git build (`77cabd7`) uses the same canonical path comparisons for individual and grouped output, including Windows path separators and aliases. The two mechanisms were evaluated separately.

The final grouped Git build reduced warm latency in both orders. Its pooled median fell from 274.3 to 231.2 ms (15.7%). CPU per 12 pairs was 6.81 and 6.56 seconds, with opposite directions in the two ordered blocks. The parallel directory candidate reduced its pooled median from 282.3 to 240.1 ms, but raised CPU from 7.55 to 10.35 seconds (37%). Keep that candidate experimental. Replacing redundant work in the external verification is the higher-priority CPU opportunity.

Each fresh process answered twelve pairs in a warmed session with two distinct oracle answers. Two processes per indexed candidate establish the direction for these ordered blocks. Other worktrees, editor overlays, machines and workloads require separate comparisons. The archive includes every timing and relative diagnostic span, the instrumentation patch, the binary identities, and replay arguments. Exact end-to-end reruns require the private frozen fixture.

[Raw timings and diagnostic spans](../research/performance-evidence/darwin-pr73-warm-critical-path.json.gz) · [Native control source](https://github.com/go-extras/goplsd/blob/839e83cac0028130c43cf0ae7482f16e4c1102eb/research/performance-evidence/darwin-current-apfs-leaves.json.gz) · [Driver and sampler](https://github.com/go-extras/goplsd/blob/54baadc728a934d6a09f4ee3b113af13ef2d7558/research/performance-evidence/darwin-native-checkout-event-wakeup.json.gz)

## macOS routing without Git children

One ordinary warm definition/references batch on #73 spent a median 74.2 ms in Git discovery. An isolated Darwin/cgo build opened fresh local repositories with libgit2 1.9.7 during binding revalidation. Initial registration and public worktree discovery still used the configured Git CLI. The probe compared the physical checkout, administrative and common directories, verified the administrative worktree roster before and after the observation, and retained the existing checkout generation and nested exclusions.

The native API lists linked working trees. The prototype added the primary checkout separately and checked that native names matched the administrative roster, including entries whose paths had disappeared. Missing, unsupported, or ambiguous records took the CLI path. The differential test compared just the fields consumed by warm routing for main, linked, nested, locked, renamed and newline-containing paths. It also checked the CLI fallback for a missing nested checkout, a bare repository, an environment override, and cancellation. The optional build links to libgit2. On the integrated revision the CLI build was 19,333,186 bytes and the native build was 19,653,282 bytes. The native executable added a load-time dependency on `libgit2.1.9.dylib`. That shared library and its dependencies are outside the executable-size comparison. [libgit2 worktree list](https://libgit2.org/docs/reference/v1.9.7/worktree/git_worktree_list.html) · [libgit2 repository open](https://libgit2.org/docs/reference/v1.9.7/repository/git_repository_open_ext.html)

| One large worktree, one saved-file client | Fresh processes | Correct warm pairs | Pair median, ms | CPU per 12 pairs, s | Settled tree footprint, GiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Original Git discovery | 2 | 24 | 278.1 | 6.85 | 0.393 |
| Fresh libgit2 discovery | 2 | 24 | 201.2 | 5.93 | 0.339 |
| Direct independent gopls, earlier matched workload | 1 | 12 | 22.0 | 0.48 | 2.934 |
| Direct shared gopls, earlier matched workload | 1 | 12 | 23.5 | 0.50 | 2.838 |

The control-first pair went from 282.2 to 202.4 ms. In the reverse order the candidate took 197.8 ms and the control took 275.6 ms. Pooled latency fell 27.7% and median CPU per burst fell 13.5%. All 48 answers matched the same oracle. The diagnostic window counted twelve successful native routing validations and zero Git launches. Absolute process footprint varied across fresh runs and remains an observation for this workload. The two direct modes used the same backend, fixtures, SDK and probes in the earlier uninstrumented comparison. Their launch path does not use either broker routing implementation.

The original routing comparison used clean product code from #73 (`5b8ddba`) and research revision `7d006ba`. This measures replacing the original Git discovery. Its improvement cannot be added to the separate grouped-Git result above. The harness initially set `GIT_CONFIG_GLOBAL` and `GIT_CONFIG_NOSYSTEM` on the broker. These settings selected the conservative fallback. Two original candidate processes completed in that configuration. An additional diagnostic process timed out during initialization before warm sampling. The supported comparison removed those two variables from the broker environment in **both** arms. It retained the isolated home, prepared inputs, Go caches and independent answers.

A subsequent compatibility check found that native routing also needs to honor the resolver's Git home and handle a missing Git executable. The guarded research patch adds both fallbacks and passed the differential test twice with the race detector. The guarded source has a distinct revision. The two timed blocks above describe the original native probe. The following section tests the guarded integration. This experiment qualifies native routing for further integration. Library distribution and compatibility with custom Git installations remain open. The integrated comparison below covers multiple active worktrees and a live editor on this Mac. [Readable routing patch](../research/goplsd-patches/darwin-libgit2-warm-routing.patch) · [Native observations and replay delta](../research/performance-evidence/darwin-libgit2-routing.json.gz)


#### libgit2 against the grouped Git CLI

Five pairs started ten fresh broker processes from the **same clean source** (`8b54155` on #74 at `8a488f5`). Only the native build tag changed. The new guards verified the configured Git executable and home, required a physical worktree registry and bounded enumeration to fewer than 4,096 records. Both arms used the same saved-file client, one worktree, two alternating definition/references probes, and a 30-second RPC deadline.

| Paired run | First arm | Grouped CLI median, ms | libgit2 median, ms |
| --- | --- | ---: | ---: |
| 1 | CLI | 203.2 | 161.6 |
| 2 | libgit2 | 208.4 | 161.9 |
| 3 | CLI | 202.8 | 164.4 |
| 4 | libgit2 | 204.1 | 161.6 |
| 5 | CLI | 203.3 | 177.5 |

The integrated routing candidate had lower warm latency in **5 of 5 completed pairs**. Across 60 verified CLI and 60 verified native requests, pooled medians were **203.7 and 162.3 ms** (20.3% lower). Median whole-tree CPU consumption per 12 requests was 5.54 and 5.07 seconds. The corresponding settled physical footprints were 0.538 and 0.341 GiB. One separate traced process verified twelve native bindings and zero Git launches in its warm window. This comparison covers one worktree. Independent and retained shared gopls on the earlier matched workload took 22.0 and 23.5 ms respectively.

### What the current filesystem checks cost

A separate instrumented #73 process traced twelve warm pairs and eight alternating edits and reversals. The changed answer matched the independent oracle on the first attempt for all eight saves. A settled process-tree sample saw 25 descriptors across the broker and launcher. The broker counted 51,368 file-generation `getattrlist` syscalls and 53,866 verifier `Lstat` calls on every warm pair. These counts cover the instrumented sites. Other metadata calls and work in child processes also exist. Go runtime counters across a request had medians of 364,616 allocations and 35,793,568 allocated bytes, including concurrent broker work and diagnostic overhead.

| Instrumented save window | Writes | Write to first correct answer, median | Dispatch to correct answer, median | Final publication check, median |
| --- | ---: | ---: | ---: | ---: |
| Immediate request | 4 | 505.4 ms | 505.4 ms | 192.9 ms |
| Request after a planned one-second pause | 4 | 1,283.6 ms | 277.0 ms | 190.1 ms |

The final checkout and external observations overlap. A background publication can finish during the planned pause. Its cost is part of the write-to-answer interval and may be outside the eventual RPC. Use the paired uninstrumented save comparison for product performance claims. [Per-save spans, warm allocation and filesystem counters, descriptor sampling, and driver patches](../research/performance-evidence/darwin-pr73-save-trace.json.gz)

### Screening verifier changes

| Change | Status and evidence | Decision |
| --- | --- | --- |
| Importer artifact reuse, native notification, checked one-file repair | #70, #71 and #72 merged. #69 integrated Linux filesystem evidence. | Preserve worktree, overlay and generation checks in the next build. |
| Borrowed external fingerprints | #73 reduced immediate save latency from 496.2 to 440.8 ms. Delayed requests showed mixed results. | Keep the save change independent from warm-routing work. |
| Grouped Git membership | The final ordinary CLI candidate reduced the warm median from 274.3 to 231.2 ms. | Review the portable change in #74. |
| Standalone APFS leaf reader, PGO, existing syscall pair moved to C | Earlier full-request screens gave mixed latency or higher cost. | Reopen only when the number of operations or the measured critical path changes. |
| Parallel external directory validation | 282.3 to 240.1 ms, and 7.55 to 10.35 CPU seconds per 12 pairs on #73. | Keep out of the default configuration. |
| Compact Go directory plan | A retained sorted name segment and exact membership bitmap remove the temporary name list and sort. Same 10,612 observed entries, no new hashes. The two blocks went from 103.32 to 100.92 ms and from 101.76 to 101.05 ms per scan. Allocation fell from about 13.95 to 13.78 MB and from about 133,042 to 132,316 allocations. | The small scanner gain comes with an extra name index. No full-product or native-code promotion. |
| Direct fingerprint IDs and prepared basenames | Three 15,072-entry in-memory passes per layout took a median 0.288 ms using string-keyed lookups and 0.017 ms with dense slots. A second fingerprint array would occupy 1,688,064 bytes. | Replacing this one pass saves 0.27 ms. Preserve one canonical copy of the fingerprints. No assembly experiment for this pass. |
| Retained external directory streams | Prior five-worktree mixed measurements reduced late whole-tree CPU in both orders with 512 extra broker descriptors. The archived patch depends on four watch files absent from #73. Its original applicability check failed. | Port completed. On the integrated one-worktree workload, bulk checks used 29 descriptors and took 117.2 ms. Keeping streams open used 541 descriptors and took 125.1 ms. The ordinary build closes each stream. |

The compact Go binary passed the existing change, alias, external forest and repair tests. The warm scanner comparison used four fresh processes in opposite orders, five scans per process, two Go workers and the same checkout. The synthetic direct-slot test measures one pass through records with a consumed result. It does not estimate savings over all filesystem verification. [Compact measurements and replay patches](../research/performance-evidence/darwin-compact-and-qos.json.gz) · [Prior shared-stream comparison](https://github.com/go-extras/goplsd/blob/300764efa5f893814d639551076b1f0f96786057/docs/indexed-mcp-reconciliation.md#shared-dependency-streams-in-the-live-comparison)

### Checking external package directories on the integrated revision

The ordinary build of #74 includes the non-retaining APFS verifier and grouped portable Git CLI. It has no libgit2 load dependency. The libgit2 build and retained-stream build are research variants. The ordinary build passed native macOS race tests for APFS identity, cancellation, ACL revocation, alternate module packages, worktree isolation and editor overlays. The watch package cross-compiled for Linux arm64 and Windows amd64. Formatting, Go lint, qtlint, suppression validation, and repository policy passed locally.

The old stream patch did not apply directly. The new port extracts its external-directory verifier and preserves the current checkout repair and publication paths. It checks the current list and search permissions on both directory-generation passes. Unqualified metadata, generation zero, and uncertain bindings fall back to ordinary verification. Each eligible directory supplies the attributes of its selected files in two bounded bulk passes. Only the stream variant keeps an open directory between requests. The caps are 512 per observation and 1,024 per broker. Invalidation clears the observation's streams.

| Mode with native Git routing | Forward median, ms | Reverse median, ms | Pooled median, ms | CPU per 12 pairs, s | Settled footprint, GiB | Settled product descriptors |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Scalar | 172.0 | 197.9 | 182.5 | 5.81 | 0.343 | 29 |
| Bulk | 106.1 | 119.7 | 117.2 | 5.65 | 0.606 | 29 |
| Stream | 125.1 | 126.7 | 125.1 | 5.85 | 0.606 | 541 |

The bulk verifier lowered pooled latency from 182.5 to 117.2 ms (35.8%) at 29 descriptors in each process tree. CPU was 5.81 versus 5.65 seconds per burst. The two bulk processes settled at 0.341 and 0.871 GiB; attributing the difference to the patch requires more fresh processes. Keeping streams open increased the observed descriptor count by exactly 512 and had higher latency in both orderings. The non-retaining bulk verifier advanced to the direct gopls comparison.

The forward order was scalar, bulk, retained streams. The second block reversed the order. The scalar mode uses the integrated native-routing revision without a watch change. The two bulk modes share a single source revision. Per-process wall times exclude fixture preparation and the instrumented save run. Race-enabled checks exercised linked worktrees, editor overlays, external module changes, same-mtime and mmap writes, access revocation, root replacement and stream cleanup. [Readable verifier patch](../research/goplsd-patches/darwin-external-bulk-verification.patch) · [Checks and per-request evidence](../research/performance-evidence/darwin-external-bulk-verification.json.gz)

Separate instrumented processes counted the verifier calls across twelve correct warm requests per build. The Lstat column counts five explicit Go call sites. Mach traps and other metadata operations outside these sites are outside the counts. Directory generations can replace enumeration only when the full identity and access checks succeed.

| Median calls per warm request | File getattrlist | Verifier Lstat | Directory getattrlist | getattrlistbulk |
| --- | ---: | ---: | ---: | ---: |
| Scalar | 51,368 | 53,866 | 0 | 0 |
| Bulk | 26,930 | 26,920 | 2,426 | 2,210 |

### Selected build against direct gopls

Saved-file agents query the index. The one-checkout indexed arm had zero live native sessions. The mixed indexed arms had one native editor session alongside the saved-file clients. Direct rows served agent requests through independent or retained shared gopls sessions. The external bulk verifier closes every directory stream during the observation. The research build uses libgit2 routing. The release candidate uses the grouped Git CLI. All arms used the same SDK, backend, semantic probes, and per-process descriptor ceiling (4,096). A separate whole-product guard stopped a cell at an observed 18 GiB. These experiments used the extended product limits and one fresh cohort per table row. Warm latency is per verified definition/references pair. Burst CPU covers all concurrent product requests; compare it within the same workload.

| Workload | Mode | Completion | Verified initial clients | Warm pairs | Median, ms | Burst CPU, s | Settled GiB | Peak GiB | Settled FDs |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| save | goplsd, libgit2 + bulk | Complete | 1/1 | 8 | 98.8 | 2.94 | 0.787 | 0.884 | 25 |
| save | Retained shared gopls | Complete | 1/1 | 8 | 19.8 | 0.34 | 2.856 | 3.520 | 13 |
| save | Independent gopls | Complete | 1/1 | 8 | 20.3 | 0.35 | 2.927 | 3.648 | 11 |
| five | goplsd, libgit2 + bulk | Complete | 5/5 | 40 | 330.6 | 21.46 | 6.199 | 6.549 | 131 |
| five | Retained shared gopls | Complete | 5/5 | 40 | 49.0 | 3.77 | 10.760 | 11.398 | 18 |
| five | Independent gopls | Complete | 5/5 | 40 | 51.1 | 4.66 | 15.256 | 15.698 | 66 |
| ten | goplsd, libgit2 + bulk | Complete | 10/10 | 80 | 398.5 | 42.34 | 5.339 | 6.459 | 226 |
| ten | Retained shared gopls | Complete | 10/10 | 80 | 43.2 | 4.22 | 10.277 | 11.229 | 23 |
| ten | Independent gopls | local process-tree footprint guard reached | 6/10 | 0 | — | — | — | 18.207 | — |
| save | goplsd, grouped CLI + bulk | Complete | 1/1 | 8 | 158.2 | 3.68 | 0.635 | 0.753 | 25 |
| five | goplsd, grouped CLI + bulk | Complete | 5/5 | 40 | 346.2 | 23.34 | 5.564 | 6.912 | 131 |
| ten | goplsd, grouped CLI + bulk | Complete | 10/10 | 80 | 427.9 | 48.20 | 6.174 | 6.411 | 226 |

Initial-client time includes attaching and obtaining correct answers to both probes. The initialization and readiness columns come from the driver. Clients enter sequentially; the ten-worktree workload separately records each admission offset. For failed cells, these rows cover successful initial admissions only.

| Requested worktrees | Mode | Verified initial clients | Attach to both answers, ms | Range, ms | Initialize, ms | Ready, ms |
| ---: | --- | ---: | ---: | --- | ---: | ---: |
| 1 | indexed-batch | 1 | 14,155.4 | 14,155.4–14,155.4 | 13,949.1 | — |
| 1 | shared-gopls | 1 | 8,804.3 | 8,804.3–8,804.3 | 1.3 | 8,737.0 |
| 1 | independent-gopls | 1 | 7,113.3 | 7,113.3–7,113.3 | 104.2 | 7,056.9 |
| 5 | indexed-batch | 5 | 5,331.6 | 5,251.8–15,836.9 | 5,080.2 | — |
| 5 | shared-gopls | 5 | 5,467.1 | 3,799.1–5,936.5 | 0.3 | 5,423.8 |
| 5 | independent-gopls | 5 | 5,287.0 | 3,588.3–11,643.5 | 24.8 | 5,235.9 |
| 10 | indexed-batch | 10 | 5,892.9 | 5,720.2–17,924.2 | 5,620.7 | — |
| 10 | shared-gopls | 10 | 7,470.6 | 3,508.6–10,785.2 | 0.6 | 7,347.8 |
| 10 | independent-gopls | 6 | 5,411.1 | 3,603.2–6,065.6 | 47.6 | 5,358.6 |
| 1 | goplsd CLI + bulk | 1 | 13,863.1 | 13,863.1–13,863.1 | 13,581.3 | — |
| 5 | goplsd CLI + bulk | 5 | 5,492.9 | 5,450.8–16,068.9 | 5,169.9 | — |
| 10 | goplsd CLI + bulk | 10 | 6,737.4 | 5,910.0–18,251.1 | 6,306.5 | — |

| Save mode | Planned delay, ms | Writes | Write to correct, ms | Dispatch to correct, ms | Retried probes |
| --- | ---: | ---: | ---: | ---: | ---: |
| indexed-batch | 0 | 4 | 251.8 | 251.8 | 0 |
| indexed-batch | 1000 | 4 | 1,161.3 | 151.3 | 0 |
| shared-gopls | 0 | 4 | 52.5 | 52.4 | 0 |
| shared-gopls | 1000 | 4 | 1,053.1 | 47.7 | 0 |
| independent-gopls | 0 | 4 | 53.6 | 53.5 | 0 |
| independent-gopls | 1000 | 4 | 1,051.8 | 42.7 | 0 |
| goplsd CLI + bulk | 0 | 4 | 306.3 | 306.3 | 0 |
| goplsd CLI + bulk | 1000 | 4 | 1,227.7 | 217.6 | 0 |

The two service status reads bracket the pre-warm pause, warm burst and settling period. Each verified warm request still incurred one checkout inventory scan on this host. Concurrent clients shared some external observations. The counters locate the residual work even when no new dependency bytes were hashed and no packages were type-checked.

| Worktrees | Indexed mode | Warm pairs | Checkout scans | External observations | External bytes hashed | Type checks | Metadata jobs |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | indexed-batch | 8 | 8 | 8 | 0 | 0 | 0 |
| 5 | indexed-batch | 40 | 40 | 16 | 0 | 0 | 0 |
| 10 | indexed-batch | 80 | 80 | 32 | 0 | 0 | 0 |
| 1 | goplsd CLI + bulk | 8 | 8 | 8 | 0 | 0 | 0 |
| 5 | goplsd CLI + bulk | 40 | 40 | 16 | 0 | 0 | 0 |
| 10 | goplsd CLI + bulk | 80 | 80 | 32 | 0 | 0 | 0 |

Late windows used the same live processes. Each of the editor-only, agents-only and mixed tasks ran twice. The editor operation observes the unsaved overlay; agent pairs observe files on disk.

| Five worktrees | Active clients | Agent pair, ms | Editor overlay query, ms | Whole-tree CPU per window, s |
| --- | --- | ---: | ---: | ---: |
| indexed-batch | editor | — | 0.24 | 0.01 |
| indexed-batch | agents | 331.4 | — | 21.13 |
| indexed-batch | mixed | 330.2 | 1.13 | 21.27 |
| shared-gopls | editor | — | 0.46 | 0.01 |
| shared-gopls | agents | 32.2 | — | 2.23 |
| shared-gopls | mixed | 45.9 | 0.98 | 3.48 |
| independent-gopls | editor | — | 0.15 | 0.00 |
| independent-gopls | agents | 76.0 | — | 5.60 |
| independent-gopls | mixed | 33.8 | 0.71 | 2.23 |
| goplsd CLI + bulk | editor | — | 0.74 | 0.01 |
| goplsd CLI + bulk | agents | 491.7 | — | 24.09 |
| goplsd CLI + bulk | mixed | 509.2 | 0.37 | 24.37 |

For the libgit2 plus bulk broker, the median CPU window went from 0.01 seconds with only the editor querying to 21.13 seconds with agents querying and 21.27 seconds with both. The additional work follows saved-file requests even while the same editor session remains connected. These short windows cannot establish long-idle power use.

| 10 to 11, one unsaved editor | Admission to first correct, ms | Existing client median, ms | Editor overlay, ms |
| --- | ---: | ---: | ---: |
| indexed-batch | 5,993.4 | 590.0 | 0.9 |
| shared-gopls | 7,881.9 | 420.8 | 0.4 |
| goplsd CLI + bulk | 6,237.8 | 660.7 | 2.6 |

The save workload used one writable clone. Five and ten used separate linked worktrees plus a live editor. The ten-worktree workload requests a divergent eleventh client while the original ten and the editor send queries. Each cell records the last completed stage. The two corpus manifests differed only in the initial worktree count. Direct independent gopls separately regenerated both semantic variants under the pinned backend for the larger fixture. [Raw samples, counts and failed observations](../research/performance-evidence/darwin-integrated-direct-comparisons.json.gz)

At the default product limits a separate five-worktree indexed process verified 5 initial clients out of five. Its 40 correct warm pairs had a median of 335.4 ms, with 21.30 CPU seconds and 5.639 GiB settled across the product tree. The extended-limit rows use separate processes with up to 24 contexts and six concurrent initializations.

#### Five paired comparisons of the combined candidate

Each of the five blocks started three fresh processes. Base used grouped Git with scalar verification. Release used grouped Git with the non-retaining APFS verifier. Fast used the experimental libgit2 build with bulk verification. All processes used the same saved client and the same descriptor sampler. Each completed process served twelve correct warm requests.

| Block | Order | Grouped CLI + scalar, ms | CPU, s | Grouped CLI + bulk, ms | CPU, s | libgit2 + bulk, ms | CPU, s |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | Base, Release, Fast | 203.8 | 5.54 | 141.4 | 5.13 | 123.6 | 5.95 |
| 2 | Fast, Release, Base | 246.6 | 6.71 | 143.0 | 5.39 | 120.5 | 5.99 |
| 3 | Release, Base, Fast | 252.5 | 6.65 | 161.1 | 6.55 | 109.3 | 5.48 |
| 4 | Fast, Base, Release | 204.3 | 5.52 | 141.6 | 5.37 | 121.0 | 5.92 |
| 5 | Base, Fast, Release | 216.7 | 5.95 | 143.1 | 5.38 | 103.6 | 4.98 |

Pooled medians were **217.5, 143.4 and 119.8 ms**, respectively. The release candidate changed median latency by **-34.1%** and the native research build by **-44.9%** relative to the grouped CLI control. Median CPU per 12 was **5.95, 5.38 and 5.92 seconds**. The mixed-editor and save rows above use independent single processes for each arm.

#### Which check finishes last in the release candidate

A separate instrumented process used the ordinary #74 code at `4684699`, one large checkout and the same oracle. The twelve warm client pairs had a median of **165.9 ms**. Checkout and external verification overlapped. External verification finished last **12/12** times.

| Median per verified pair | ms |
| --- | ---: |
| Route and verify binding | 50.33 |
| Git discovery within binding | 42.85 |
| Go executable digest within binding | 7.15 |
| Index lookup | 0.85 |
| Checkout verification | 68.36 |
| External verification | 114.44 |

External dependency verification still determined when most warm requests could return. Routing runs before the two checks. Nested routing spans and overlapping filesystem spans cannot be added. In the same diagnostic process, all eight edited or reverted answers matched on the first attempt. The four immediate writes took a median of 342.3 ms to a correct reply. Publication spent a median of 108.3 ms in its final input check across these writes. The direct-performance tables use separate uninstrumented processes.

#### Which external roots account for warm verification

One diagnostic build based on `68c31fd` collected twelve oracle-checked warm pairs in one checkout. It recorded physical path groups without retaining names. The median client pair took **164.0 ms** and external verification took **114.0 ms**. All observed paths in these phases belonged to the Go SDK or the prepared module cache. This fixture gives no timing estimate for external local replacements.

| External stage | SDK visits | Module cache visits | SDK, ms | Module cache, ms | Stage wall, ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| Check header coverage | 4,363 | 10,709 | 1.03 | 2.29 | 3.32 |
| Verify directory membership twice | 544 | 1,882 | 10.45 | 24.02 | 34.62 |
| Check explicit inputs twice | 0 | 980 | 0.00 | 6.99 | 7.00 |
| Verify files in parallel | 4,363 | 9,611 | 44.57 | 126.15 | 45.97 |
| Check potential package providers | 0 | 108 | 0.00 | 0.28 | 0.28 |
| Recheck physical root bindings | 272 | 1,116 | 3.07 | 12.68 | 15.74 |

Visits count loop entries. A selected APFS package can validate several files in one bulk operation. The SDK and module-cache columns measure elapsed time within each worker or serial pass. The wall column counts overlapping intervals only once within a stage. The parallel file pass took about 46 ms wall time, even though its workers spent more than 120 cumulative milliseconds on module-cache paths. The table excludes queueing, revision assembly, and setup outside the timed phases.

The observer visited 1,213 shallow package directories twice and then performed 1,388 final physical binding checks. We tested whether the second qualified APFS observation of a package directory could also prove its precise path, inode, birth time, nonzero generation, and effective list/search access. The hypothesis removes a second path open/stat/close at the final fence. It keeps both membership observations, all per-file checks, and full scanning when evidence is uncertain. Only about 15.7 ms of the 114 ms external stage was spent in final bindings on this host.

| Block | First arm | Individual, ms | Combined, ms | Individual CPU per 12, s | Combined CPU per 12, s |
| --- | --- | ---: | ---: | ---: | ---: |
| 1 | Individual | 158.0 | 148.9 | 5.86 | 6.25 |
| 2 | Combined | 177.4 | 158.9 | 6.80 | 6.58 |
| 3 | Individual | 147.9 | 180.4 | 5.53 | 6.87 |
| 4 | Combined | 164.7 | 144.1 | 6.41 | 5.99 |
| 5 | Individual | 161.6 | 147.5 | 6.26 | 6.13 |

Across 60 correct pairs per arm, pooled warm latency went from 161.7 to 153.0 ms (-5.4%). Median tree CPU per burst went from 6.26 to 6.25 s and settled physical footprint from 0.630 to 0.654 GiB. One earlier matched direct cohort measured 19.8 ms on retained shared gopls and 20.3 ms on independent gopls. Host load and filesystem cache were uncontrolled.

The mixed workload started a separate process cohort per arm with 5 active worktrees and one independent editor with an unsaved overlay. Agent pairs were checked against the saved-file oracle. The direct shared and independent controls use the already measured matching corpus, SDK, and backend.

| Mode | Warm pair, ms | Burst CPU, s | Settled physical GiB |
| --- | ---: | ---: | ---: |
| Individual | 350.8 | 23.70 | 6.134 |
| Combined | 340.8 | 24.90 | 5.234 |
| Retained shared gopls | 49.0 | 3.77 | 10.760 |
| Independent gopls | 51.1 | 4.66 | 15.256 |

Four of five single-worktree pairs favored combining the checks. The five-worktree workload gave a 2.8% faster initial median and 5.1% higher tree CPU in the candidate-first comparison. The later mixed windows on the same live processes changed from 348.4 to 356.9 ms and from 23.34 to 25.66 CPU seconds per window. With only agents issuing queries, latency changed from 351.6 to 353.2 ms and CPU from 23.46 to 25.20 seconds. The extra path check demonstrably disappeared. Its removal did not produce a repeatable CPU saving or a consistent concurrent latency benefit. Keep this patch experimental. The ten-worktree and 10-to-11 results above continue to describe the ordinary build.

A separate instrumented process confirmed a median of 1,213 combined checks and 175 individual bindings on the twelve warm requests. All eight edits/reverts returned the independent answer on their first probe in the same index epoch.

An isolated race-enabled build inserted a synchronous test hook immediately before the final bindings loop. After the first pass, it exercised unchanged inputs, addition of an unselected directory, addition of a Go source with restored directory mtime, same-shape root replacement, an alias back to the original root, separate ACL denials of list and search, and cancellation. The tests compared recovery with a fresh full scan. An unselected new directory during the gap forces a full scan even though its semantic revision is unchanged.

Earlier native checks tested two ways to skip all root scans. A synchronous FSEvents flush returned before any of 200 independently visible mutations had been delivered. In a separate run, file and directory vnode watches missed 48 of 48 second writes to an already dirty mapped page. Both results limit which events can certify an unchanged external root. [FSEvents samples](https://github.com/go-extras/goplsd/blob/99233165132387483af56820b7ea270eb89cfc51/research/performance-evidence/darwin-sparse-directory-repeat.json.gz) · [Vnode observations](https://github.com/go-extras/goplsd/blob/1102793ce238a9304dbb211e438310c64f28c034/research/performance-evidence/darwin-vnode-freshness.json.gz)

To replay, use separate clean checkouts at `68c31fd`. Extract `.sourcePatch` for the diagnostic build and `.candidate.patch` for the uninstrumented experimental one. Apply each with `git apply` and build with `go build -trimpath -pgo=off ./cmd/goplsd`. Use the one-context saved run with twelve rounds described below and enable driver trace capture only for the diagnostic process. The optional `.candidate.betweenPassTests.testOnlyPatch` applies on top of the candidate. Run `go test -race -count=1 -run TestStudyChangeAtFinalDirectoryFence ./internal/watch` in an unprivileged user session on local APFS. The archived `external[].stage` rows contain visit counts and per-class time, with intervals relative to the start of each external check.

[Normalized timing windows, comparison samples, and replay patches](../research/performance-evidence/darwin-external-root-attribution.json.gz)

#### Can a local-variable request use a smaller proof?

The two frozen workload probes exercise different Go semantics. One refers to a top-level exported function with references in two directories. The other refers to a short-declared local variable. Its three occurrences in the declaring function are direct children of assignments. Their exact UTF-16 ranges matched the full independent gopls reference set. This describes one position in this fixture. It does not measure typical client coverage or demonstrate a safe file-only cache.

Two self-contained direct gopls controls showed why visibility alone is insufficient. Each kept the queried file byte-identical and compiled both versions. Another source changed a composite literal’s type from a map to a struct. The same key expression then denoted a field instead of a reference to the local variable. This occurred both with a sibling type declaration and with an imported type.

| Only change | Map version, references including declaration | Struct version, references including declaration |
| --- | ---: | ---: |
| Sibling file in same package | 3 | 2 |
| File in imported package | 3 | 2 |

A narrower proof would need to distinguish unambiguous uses, verify lexical binding and package selection, and preserve error behavior following changes to build tags, imports, and target availability. The exported cross-package query still needs its own proof. The first acceptance test for a new implementation is differential agreement on values and errors across these changes, followed by full request timing for each query class. The archive includes the private-data-free shape classifier and the direct control with both package layouts. Extract `.queryScope.replaySource` as a Python file and run it with absolute paths to a Go SDK executable and the matching gopls binary.


The original one-checkout direct comparison alternated these same probes in a known order. Splitting its eight warm pairs gives four observations per probe per mode. Each observation covers a definition/references pair.

| One checkout, already warm | Exported function, median ms | Local variable, median ms |
| --- | ---: | ---: |
| Independent gopls | 33.3 | 7.8 |
| Retained shared gopls | 33.0 | 7.4 |
| Ordinary goplsd | 157.2 | 158.5 |

A separate five-process ordinary goplsd series had 30 samples per probe and medians of 144.4 and 142.6 ms. The full freshness check still charged nearly the same latency for both query classes. The direct shared control answered the local query faster than the exported query on this workload. Four direct samples per class cannot establish a typical ratio across projects. [Original matched controls](../research/performance-evidence/darwin-integrated-direct-comparisons.json.gz)

A second control queried a local short declaration used only in ordinary assignments. Its checkout imported an external module for side effects. An undefined type made that external package fail to build without changing the queried file, its lexical scope, or its two references. Three fresh direct gopls processes returned those same two references before the failure, during it, and after repair. On one live indexed MCP connection the healthy answers matched, the broken dependency produced `workspace_load_failed` with no locations, and repairing it restored the answer. The same service test also verified the map/struct cases above through indexed MCP.

There are two distinct product decisions. Enforcing the current graph-health contract requires preserving its error when a dependency becomes invalid. Serving an independently verified local fact in that situation could improve availability and would change that policy. Reusing an old file-only answer for the map/struct example would return incorrect positions even when both builds succeed. The archive includes the native replay program and the isolated service test. Install the latter as `internal/service/query_scope_study_test.go` at `39cac53` and run `go test -race -count=1 -run TestStudySavedQueryWithUnchangedSource ./internal/service`.

#### Checking the Go executable on a warm route

The ordinary Darwin indexed route can reuse a previously verified SDK executable digest. The initial hash reads the observed inode between two matching nonzero data-generation observations. A warm check reopens the regular file read-only, verifies its current identity and generation, and falls back to hashing on uncertainty. Executable path, Git membership, module and SDK defaults retain their ordinary checks.

A separate traced process verified twelve warm pairs and used the generation proof for all twelve. The qualified Go executable measured **16,172,482 bytes**. This removed **194,069,784 bytes of repeated user-space hashing** across the twelve requests. The operating system could serve those bytes from its page cache. In three isolated 16-iteration benchmarks the median per check was **6.97 ms and 34,146 allocated bytes** for full hashing and **0.027 ms and 1,034 allocated bytes** for reopening and verifying the generation.

| Paired run | Ordinary #74, ms | SDK proof, ms | Ordinary CPU, s per 12 | SDK proof CPU, s per 12 |
| --- | ---: | ---: | ---: | ---: |
| 1 | 170.3 | 156.1 | 6.51 | 6.31 |
| 2 | 160.7 | 154.5 | 6.12 | 6.22 |
| 3 | 155.1 | Initialization timeout | 5.77 | — |
| 4 | 168.5 | 142.2 | 6.22 | 5.46 |
| 5 | 168.3 | 154.6 | 6.76 | 6.08 |
| 6 | 152.2 | 136.1 | 5.52 | 5.35 |

Five of six matched attempts produced a warm window on both sides. All five completed pairs favored the SDK proof. Across those pairs the pooled medians were **166.1 → 153.6 ms** (7.5% lower, 60 verified answers per arm). Median whole-tree CPU per twelve requests was **6.22 → 6.08 s**. Retained shared and independent gopls previously answered the same alternating points in **19.8 and 20.3 ms**, respectively. The failed candidate initialization took 30.8 seconds and did not produce warm samples. The sixth pair used fresh processes in the reverse order. The traced and isolated benchmark processes are excluded from these timings.

The post-warm settled physical footprint medians were **0.631 and 0.883 GiB**. Both arms sampled 29 descriptors. Individual paired memory differences ranged from −0.223 to +0.421 GiB, with a median difference close to zero. This trial establishes no reduction in memory. The process-footprint distributions and all startup outcomes are retained in the archive.

| Integrated workload | Completed | Correct warm pairs | Warm median, ms | Tree CPU, s | Settled footprint, GiB |
| --- | --- | ---: | ---: | ---: | ---: |
| SDK proof · five worktrees + editor | True | 40 | 340.3 | 22.03 | 5.503 |
| Ordinary #74 · five worktrees + editor | True | 40 | 369.1 | 23.65 | 5.115 |
| SDK proof · ten worktrees + editor | True | 80 | 424.5 | 46.91 | 6.264 |
| Ordinary #74 · ten worktrees + editor | True | 80 | 416.1 | 46.37 | 5.272 |
| SDK proof · one worktree before edits | True | 8 | 148.0 | 3.91 | 0.586 |
| Ordinary #74 · one worktree before edits | True | 8 | 148.0 | 3.52 | 0.616 |
| Ordinary #74 (reverse order) · one worktree before edits | True | 8 | 143.9 | 3.25 | 0.773 |
| SDK proof (reverse order) · one worktree before edits | True | 8 | 133.3 | 3.27 | 0.549 |

The two five-worktree samples attribute **0.401 → 0.402 GiB** to the broker and **4.657 → 5.044 GiB** to the separate native editor backend. The backend accounts for almost all of the observed 0.388 GiB tree difference in this pair. One pair cannot establish why its footprint moved.

With ten worktrees, early warm latency was **416.1 → 424.5 ms** and CPU was **46.37 → 46.91 s**. The late mixed phases instead measured **430.4 → 394.6 ms**. At the early settled sample the broker used **0.492 → 0.423 GiB**, while the native editor backend used **4.686 → 5.746 GiB**. Each build served the eleventh checkout and all ten resident probes. These scale comparisons use one fresh process per arm.

| Active worktrees | Independent gopls | Retained shared gopls | Ordinary #74 | With SDK proof |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 20.3 ms / 2.927 GiB | 19.8 ms / 2.856 GiB | 166.1 ms / 0.631 GiB | 153.6 ms / 0.883 GiB |
| 5 | 51.1 ms / 15.256 GiB | 49.0 ms / 10.760 GiB | 369.1 ms / 5.115 GiB | 340.3 ms / 5.503 GiB |
| 10 | Footprint guard at 6/10 | 43.2 ms / 10.277 GiB | 416.1 ms / 5.272 GiB | 424.5 ms / 6.264 GiB |

Each cell gives the warm client median and settled physical footprint of the process tree. The one-checkout broker cells use the five completed matched process pairs. Both direct controls come from the earlier identical workload with the same backend. The five- and ten-checkout arms include an active native editor. [Direct control timings, footprints and guard](../research/performance-evidence/darwin-integrated-direct-comparisons.json.gz)

Late mixed windows use two intervals per process with simultaneous editor and agent calls.

| Workload | Agent median, ms | Editor median, ms | Tree CPU, s per interval |
| --- | ---: | ---: | ---: |
| SDK proof · five | 347.4 | 0.5 | 22.60 |
| Ordinary #74 · five | 363.1 | 1.0 | 23.51 |
| SDK proof · ten | 394.6 | 0.2 | 45.99 |
| Ordinary #74 · ten | 430.4 | 0.2 | 47.52 |

| Eight alternating writes and reversions, one checkout | Immediate write to first correct response, ms | Response after dispatch following a one-second pause, ms | Correct on first attempt |
| --- | ---: | ---: | ---: |
| SDK proof (candidate first) | 573.2 | 249.9 | 8/8 |
| Ordinary #74 (candidate first) | 309.5 | 237.1 | 8/8 |
| Ordinary #74 (control first) | 304.3 | 205.0 | 8/8 |
| SDK proof (control first) | 290.6 | 203.7 | 8/8 |

The second save block reversed process order. Immediate write-to-answer medians were 309.5 → 573.2 ms in the candidate-first pair and 304.3 → 290.6 ms in the control-first pair. The two slowest immediate responses in the first candidate process were 807.2 and 849.6 ms. All 32 first answers matched both direct controls across writes and reversions. The independent and shared direct controls previously measured 53.6 and 52.5 ms on immediate saves. The first pair recorded 13 full external observations in each arm, the second recorded 12 in each arm, and all four processes published four background updates. No external source bytes were rehashed. These counters do not explain the slow saves. Two process pairs are insufficient to attribute save latency changes to the SDK check.

| Addition of an eleventh worktree | First correct answer for the new checkout, s | Resident agent median, ms | Editor check, ms |
| --- | ---: | ---: | ---: |
| SDK proof | 6.27 | 679.3 | 1.7 |
| Ordinary #74 | 6.25 | 808.1 | 3.3 |

The regular Darwin indexed route uses the SDK proof because it removes verified duplicate hashing, retained its fallback, and reduced the full client median in all five completed one-context pairs. A universal improvement in latency, init, or memory is unproven.

The focused native race tests exercised equal-size/equal-mtime executable changes, writable mappings, exact digest fallback, read permission, cancellation, size limits, replacement and a symlink to the previously verified inode. The ordinary route also exercised module edits, SDK defaults, vendor and nested checkout changes. The six warm attempts used a clean candidate derived from `7c3b97c`. Subsequent hardening also rejects the unsupported `math.MaxInt64` file budget. The product always supplies a 256 MiB budget. The five- and ten-context and edit workloads used the locally built hardened production sources before commit. The archive contains both source deltas, all timings, and the isolated benchmark. Use the one-context saved driver with twelve rounds and the same prepared offline inputs described below. [Raw observations and replay patches](../research/performance-evidence/darwin-sdk-routing-proof.json.gz)

#### Can one APFS parent listing verify several package directories?

On master `ba67f62`, a trace of twelve verified warm requests on one macOS checkout put the median index lookup at **0.83 ms**, Git discovery at **38.29 ms**, the checkout check at **50.60 ms**, and the external check at **91.79 ms**. External verification finished last in **12/12** warm requests. The two file checks overlapped. The full median in that instrumented process was 131.20 ms. All twelve results and eight edits matched independent and retained shared gopls. [Trace and per-request timings](https://github.com/go-extras/goplsd/pull/74#issuecomment-7334754165)

The scalar membership probe counted 24 passes for twelve verified requests. Every pass visited 1,213 shallow external roots. Across those passes **29,112 membership observations matched the existing generation and zero fell back to enumerating names**. Separate file-content proofs still enumerated selected children where appropriate. There was no second list of names to remove from this membership stage.

| Minimum selected siblings per parent | Qualifying parents | Covered shallow roots |
| ---: | ---: | ---: |
| 2 | 207 | 983 |
| 4 | 78 | 675 |
| 8 | 24 | 416 |
| 16 | 11 | 287 |

The candidate groups at least four previously qualified child directories and reads their identity, generation and metadata from the common parent on each membership pass. Both passes, file checks, final path binding and scalar fallbacks still run. The initial prototype timed out on both launches at the standard 30-second broker request budget. The control completed one of its two launches. No paired warm comparison was possible in that block.

Darwin supplies underlying directory attributes when bulk enumeration crosses a mount point. The guarded version requires a reported zero mount/trigger status and rejects duplicate selected names, partial records, or changed parents. XNU can obtain effective access from different sources for native bulk and path-based queries. Every otherwise matching child therefore receives its own path-based user-access and physical identity check. The native race tests exercised directory ACL revocation, additions, parent symlinks, replacement and cancellation. Synthetic decoder tests covered missing mount status, a mount, a trigger, and conflicting duplicate records in both orders. Live mounts and independently changed MAC policy were not exercised. [Darwin bulk attributes](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlistbulk.2) · [XNU effective-access handling](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/vfs/vfs_attrlist.c)

| Ordered pair | Arm | Request budget, s | Initialize, s | Verified warm pairs | Warm median, ms | Tree CPU, s per 12 | Settled physical GiB |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 · control first | Master | 30 | 23.4 | 12 | 196.9 | 7.30 | 0.600 |
| 1 · control first | Initial batch | 30 | 30.6 | 0 (timeout) | — | — | — |
| 2 · candidate first | Initial batch | 30 | 31.3 | 0 (timeout) | — | — | — |
| 2 · candidate first | Master | 30 | 30.6 | 0 (timeout) | — | — | — |
| 1 · control first | Master | 90 | 39.3 | 12 | 206.9 | 7.30 | 0.864 |
| 1 · control first | Guarded batch | 90 | 42.6 | 12 | 395.4 | 8.43 | 0.349 |
| 2 · candidate first | Guarded batch | 90 | 39.5 | 12 | 456.3 | 9.92 | 0.560 |
| 2 · candidate first | Master | 90 | 41.4 | 12 | 393.0 | 9.32 | 0.895 |

The 90-second rows are a separate matched diagnostic series. Both arms used freshly cloned private Go build and module caches and fresh gopls disk caches. An earlier extended-budget setup stopped before product launch because the driver could not find the fixture manifest. Another control was interrupted before warm sampling when the ordinary cache copy consumed local disk headroom. The isolated APFS clones preserved contents, permissions and independent writes. The ordinary broker uses its original request budget.

| Matched workload on one checkout | Warm client median, ms | Settled physical GiB |
| --- | ---: | ---: |
| Independent gopls | 20.3 | 2.927 |
| Retained shared gopls | 19.8 | 2.856 |
| Integrated master | 381.7 | 0.879 |
| Guarded sibling batch | 450.7 | 0.455 |

Direct controls are the previously recorded same backend, SDK, checkout and alternating probes. Their eight samples per mode were obtained in an earlier run. The broker rows pool warm samples from completed extended-budget processes. OS file-cache temperature and competing applications were uncontrolled. The candidate consumed more tree CPU in both orders. The two candidate processes had a lower settled footprint, but the paired process counts do not establish an attributable memory saving.

A separate guarded process used the batch result plus path-based access for a median of **675/1,213 roots per pass** across 24 passes. It matched both gopls oracles on 12 warm pairs and 8 consecutive edits/reversions. Scalar and guarded diagnostic processes had median membership pass times of 29.98 and 50.69 ms, respectively. Their separate instrumentation and load limit attribution.

The isolated C experiment found all 32 child records byte-equivalent to scalar metadata on a disposable flat APFS directory. Across three 128-iteration series its median per group went from 838.7 to 87.7 microseconds. That experiment omits the per-child path-based access checks and parent binding required by the full candidate.

**Decision.** Keep the ordinary scalar membership path. The guarded batch improved 0 of 2 completed paired medians. Effective access still needs an individual path check on this route. The remaining opportunity is to avoid whole external observations when the application can prove equivalent freshness for the query. The full 5/10-worktree matrix applies once a candidate passes the one-checkout screen.

**Replay.** Use the base tree and the one-checkout twelve-round driver documented here. For the C probe, extract the archived source as `sdk-bulk-children.c` and the synthetic driver beside it, compile with `cc -O2 sdk-bulk-children.c -o sdk-bulk-children`, and run the driver using Python 3. Apply the archive’s `source.guardedPatch` only to the candidate tree. Run `go test -race -run TestStudySibling ./internal/watch` on local APFS. For timing, use `go build -trimpath -pgo=off ./cmd/goplsd` for both binaries. Apply `source.requestBudget` and `source.cloneIsolation` to both copies of the macOS research driver for the extended-budget comparison. The raw archive includes individual observations, the two instrumented patches, complete replay source for the isolated C check, and the original failures. [Download measurements and replay sources](../research/performance-evidence/darwin-sibling-membership.json.gz)

#### What identical worktrees actually shared

The broker exposes semantic artifact hits, type checks, and completed checkout and external observations. The driver took a counter snapshot after client admission and another after the verified warm burst and settling. Both builds had one saved-file MCP client per checkout. The five- and ten-worktree trials also had a separate native editor. Its internal type checks are outside these broker counters.

| Active worktrees | Verified warm pairs | Total broker type checks | Total semantic artifact hits | External inventories retained | Checkout scans during the window | External scans during the window, control / SDK proof |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 12 | 2,044 | 0 | 1 | 12 | 12 / 12 |
| 5 | 40 | 2,044 | 8,180 | 1 | 40 | 16 / 17 |
| 10 | 80 | 2,044 | 18,405 | 1 | 80 | 32 / 32 |

At ten worktrees the engine still retained one external inventory of 15,072 files. Its own type-check counter stayed at 2,044 across all three scales, with zero new type checks during each warm window. This demonstrates actual sharing in the broker. The settled process-tree footprint includes the native editor as well and cannot be attributed entirely to this mechanism.

The remaining scaling cost is visible in the same windows. At ten contexts there were 80 checkout scans for 80 warm pairs and 32 actual external observations. The shared observer already groups eligible calls; a later arrival can require a new observation to establish freshness. The one-checkout row uses the first matched twelve-pair block. Five and ten each have one process per arm. [Before/after counter samples](../research/performance-evidence/darwin-sdk-routing-proof.json.gz)

#### Sharing external checks across simultaneous readers

In the [five-agent diagnostic](https://github.com/go-extras/goplsd/pull/78#issuecomment-7346443292), 40 real warm MCP calls shared 16 sequential external scans. Eight scans served one caller each and eight served four each. Median lookup was 3.9 ms. A reader waited a median 506.2 ms between enrolling after lookup and the start of its external scan. Physical scans occupied 10.45 s of the 10.93 s burst. The measurements below test two ways of sharing that work. Production code at the measured PR head `7193ab6` matches master `630c2d5`.

**Registering during routing changes the observable answer.** The [earlier experimental patch](https://github.com/go-extras/goplsd/pull/69#issuecomment-7300326253) lets an indexed client join a still-running observation if it registered before the observation started. We ported that patch and tested two real MCP clients in the same checkout. One client paused during routing. Its peer finished reading the external files and paused before delivering its observation. An equal-size edit in an external Go module changed a map into a struct and restored the file's modification time. The delayed client then performed its lookup and enrolled. Both clients finished before a third, ordinary lookup checked the new state.

The unchanged checkout contains `const Key = 1` and `dependency.T{Key: 3}`. The map literal uses the package constant. The struct literal names a field. Both versions compile. Two independent fresh gopls processes returned exactly the declaration and use at zero-based positions (2, 6) and (3, 21) for the map, and only the declaration for the struct. The comparison below uses the same positions and URI.

| Implementation | Before save | Overlapping peer | Lookup after save | Following request | Trials |
| --- | ---: | ---: | ---: | ---: | ---: |
| Current goplsd | 2 | 2 | 1 | 1 | 3/3 |
| Earlier registration | 2 | 2 | **2** | 1 | 3/3 stale on the delayed lookup |

Synchronization hooks fixed the interleaving without replacing the filesystem, semantic index, transport or tool response. The peer's lookup preceded the save. The disagreement is specific to the client whose lookup followed it. Keep the existing observation boundary for ordinary current-state MCP reads.

**Each reader can share work that starts after it enrolls.** A separate component experiment partitions public SDK directories into two independent sets. The first strategy batches readers before starting both physical checks. The second runs one physical check at a time, alternates sets, and records which sets each reader still needs. A caller arriving halfway through the first check can share the next check, then receives a new check of the first set. The same production filesystem verifier reads each set in both arms. Every successful read requires both stored revisions to match. A real equal-stat edit to the first set during an in-flight check was detected for the later reader in 12/12 controlled trials.

On the local Apple M3 Pro, Go 1.27.4, four Go scheduler threads, each process checked 404 shallow SDK directories containing 5,070 Go files (59,213,096 bytes). Five readers made eight requests each. Within each round, the five offsets came from the preceding real MCP trace, scaled to one fixed 283.34 ms solo calibration. Each round waited for all five readers before the next round. Setup and five solo calls precede the timed burst. OS cache state and concurrent host load were uncontrolled.

| Metric across five process pairs | Whole pass | Alternating sets | Median within-pair change | Pairs improved |
| --- | ---: | ---: | ---: | ---: |
| Median reader latency | 252.0 ms | 167.3 ms | −14.0% | 4/5 |
| Process CPU for all 40 reads | 2.540 s | 2.228 s | −14.9% | 5/5 |
| Sum of eight round durations | 3.816 s | 2.904 s | −11.8% | 4/5 |
| Physical half-scans per process | 46 | 37 | −14.3% | 5/5 |

The first two columns are medians across independent processes. Paired percentages are calculated separately within each alternating block. One block had slower reader latency, 82.1 → 166.7 ms. The two strategies use the same one-at-a-time I/O limit.

| Block | First arm | Median reader, whole → alternating (ms) | All-read CPU, whole → alternating (ms) | Physical half-scans, whole → alternating |
| ---: | --- | ---: | ---: | ---: |
| 1 | Whole | 258.3 → 185.4 | 2,540 → 2,162 | 42 → 37 |
| 2 | Alternating | 283.1 → 243.5 | 2,701 → 2,148 | 42 → 36 |
| 3 | Whole | 155.5 → 153.3 | 2,424 → 2,322 | 46 → 40 |
| 4 | Alternating | 82.1 → 166.7 | 2,301 → 2,229 | 48 → 36 |
| 5 | Whole | 252.0 → 167.3 | 2,929 → 2,228 | 46 → 39 |

**Separate replay with caches on a second APFS volume.** The archive replay ran another five alternating pairs and 400 timed reads on the same Mac. SDK source files stayed on the original volume. Calibration for this series was 92.48 ms. Arrival spacing and host load differed between series, so compare paired arms within each series. The replay repeated the equal-stat correctness case 12/12 times.

| Metric across five replay pairs | Whole pass | Alternating sets | Median within-pair change | Pairs improved |
| --- | ---: | ---: | ---: | ---: |
| Median reader latency | 160.0 ms | 130.7 ms | −16.1% | 4/5 |
| Process CPU for all 40 reads | 1.688 s | 1.556 s | −10.0% | 4/5 |
| Sum of eight round durations | 1.924 s | 1.658 s | −15.0% | 4/5 |
| Physical half-scans per process | 32 | 30 | −9.4% | 5/5 |

**Production decision.** Retain the package encoder already merged in #78. Reject early registration for the normal fresh-read path. Advance the alternating-set approach to an integrated experiment. The [subsequent full CLI comparison](#five-agents-on-one-checkout-through-the-real-cli) completed this step and rejected the integration. The prototype only proves the two disjoint shallow scopes. Integration needs the original common filesystem and provider checks around each reader's leaf work, exact checkout/generation ownership, bounded cancellation when all readers leave, and the complete verifier on uncertainty. A benefit to full MCP latency, whole-tree CPU or product memory remains unmeasured. Use the existing [direct gopls comparison](#large-mixed-workload-against-native-sessions) for the product baseline. No gopls comparison is defined for individual half-scans.

**Replay on macOS.** The [evidence archive](../research/performance-evidence/darwin-segmented-observation.json.gz) contains both series of 400 timed reader samples each, CPU observations, the scheduling code, synchronized service tests, direct oracle, rebased earlier patch and source hooks. Run in a local checkout containing `630c2d5` with Go 1.27.4, the repository Go modules available offline, and the pinned backend. The build and module caches and test scratch space can live on a separate mounted volume. Set `GOCACHE`, `GOMODCACHE`, and `TMPDIR` to directories there. The replay creates only its private service socket directory beneath the system temporary directory to meet the broker's socket ownership checks. Each output directory must be new.

```sh
archive="$PWD/research/performance-evidence/darwin-segmented-observation.json.gz"
replay="$TMPDIR/replay-observations.py"
python3 -c 'import gzip,json,sys; open(sys.argv[2],"w").write(json.load(gzip.open(sys.argv[1]))["sources"]["replay.py"])' "$archive" "$replay"
python3 "$replay" boundary --archive "$archive" --repo "$PWD" --go "$(command -v go)" --backend "$backend" --out "$TMPDIR/proof-boundary"
python3 "$replay" sdk --archive "$archive" --repo "$PWD" --go "$(command -v go)" --out "$TMPDIR/proof-sdk"
```

#### Five agents on one checkout through the real CLI

The follow-up integrated the preceding segmented verifier and exercised actual broker and gopls processes. One small Git checkout imports a downloaded module and the Go standard library. Five MCP launchers share its saved-file index. The direct controls have five independent gopls processes or five retained LSP sessions in one daemon. All five clients stay connected during both windows. The single-caller column uses one of those clients. This workload does not measure five separate worktrees, editor overlays or startup.

Each process ran eight single requests followed by eight five-client rounds with 2 ms between scheduled submissions. Each request asks for the references of the same declaration, including that declaration. All accepted responses matched both full UTF-16 ranges and the source URI. The gate caps each product process at 224 descriptors and monitors system headroom. Sampled Darwin physical footprint and CPU cover the product process tree, including launchers and child Go processes. The Python controller is outside the sampler. Memory is one post-warmup sample per run. Each process used an isolated home, module and gopls caches. The Go build cache was warm and shared across runs. Local machine load and OS file caching were uncontrolled.

| Implementation | Fresh process cohorts | One caller, ms | Five callers, median and range of cohort medians, ms | Tree CPU, 40 queries, s | Settled tree footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Current goplsd with Git CLI | 5 | 135.9 | 171.1 (71.1–188.6) | 2.919 | 67.3 |
| Guarded libgit2 build | 5 | 21.0 | 33.8 (30.5–42.7) | 0.526 | 71.1 |
| Five independent gopls processes | 2 | 6.9 | 9.3 (8.6–10.0) | 0.317 | 481.7 |
| Five retained sessions in one shared gopls daemon | 2 | 6.9 | 9.9 (9.1–10.6) | 0.272 | 125.4 |

**Git routing dominated this checkout.** In a separate instrumented control, 40 calls issued 80 `git rev-parse` and 40 `git worktree` commands. Per-call medians were 132.6 ms for Git discovery, 0.08 ms for indexed lookup, 0.45 ms for checkout verification, 22.1 ms for external verification and 164.5 ms at the client. Checkout and external checks overlap. The larger five-worktree trace above had a different dominant cost.

Two routing options were tested at the current revision. Batching identical future Git commands reduced total CPU in all five pairs (3.008 → 2.285 s across cohort medians, −21.5% paired). Callers arriving during an execution waited for the next execution. Latency increased in four pairs (171.6 → 230.5 ms, +16.2% paired). A separate diagnostic counted **59 physical Git children (40 rev-parse, 19 worktree)** in a separate 40-call window. Reject this queue for the ordinary warm path.

The existing [guarded libgit2 patch](../research/goplsd-patches/darwin-libgit2-warm-routing.patch) was applied to `630c2d5` with libgit2 1.9.7. Both arms of this series used their own empty Git home without global Git environment overrides. The diagnostic build completed all 40 warm routing checks natively with zero Git children in that window. In the five uninstrumented pairs, full five-client latency fell in 5/5 (median within-pair change −78.4%), and tree CPU fell in 5/5 (−82.1%). The first verified answer after the imported source edit improved in 4/5 pairs (764.1 → 575.9 ms across cohort medians). The native build is still slower than either direct control for warm reads. Keep it as the leading integration candidate for supported layouts. User Git configuration, custom executables and library packaging remain production qualification requirements. The shipped path continues to use the Git CLI.

**Preserving the configured Git executable.** The previous patch checked that Git existed. A disposable launcher that returned an error for discovery nevertheless received a successful native worktree result in 2/2 controlled trials. The [system Git guard and regression test](../research/goplsd-patches/darwin-libgit2-system-git.patch) require the selected executable to resolve to `/usr/bin/git` for the native fast path. Other installations, including user wrappers, go through the selected Git CLI. With this additional patch the custom launcher took the fallback in 2/2 race-detector trials; the existing main, linked, nested, moved, missing and bare Git comparisons also passed twice. Packaging libgit2 and qualifying the supported Git configuration still precede enabling this in release builds.

| Exact system-Git candidate, uninstrumented | Current goplsd | System Git native path | Median within-pair change | Pairs improved |
| --- | ---: | ---: | ---: | ---: |
| One caller | 156.8 ms | 23.4 ms | -83.3% | 5/5 |
| Five callers | 177.9 ms | 34.6 ms | -82.1% | 5/5 |
| CPU for 40 queries | 2.871 s | 0.514 s | -82.1% | 5/5 |

The two medians for settled footprint were 74.7 and 61.6 MiB in this separate five-pair series. The earlier direct controls used the same checkout definition and Git environment. In a separate counted window the guarded candidate handled 40 overlapping current-state queries with 40 native routing checks and zero Git children. Replay `system` for this binary and `system-race` for the configured-launcher and worktree differentials.

**The segmented verifier lost after integration.** The first version rebuilt shallow directory membership on every fence. The instrumented service counted 688 enumerations over eight single requests, versus zero on the current service. Retaining membership after successful final checks brought this count back to zero in two independent diagnostics. The full CLI still measured 143.6–181.3 ms across two five-client cohorts. A unified scheduler grouped opening and closing structural fences at physical dispatch and retained both post-enrollment leaf checks for every reader. It measured 130.9–213.5 ms across three cohorts, versus 108.5–131.8 ms on the corresponding control series. A focused race test detected a same-size, same-mtime edit after enrollment, rejected replacement of the pinned root, and verified cancellation when the last reader left, eight times each. These integrated results supersede the component-only promotion decision above. Keep both prototypes out of the product.

**What the extra checks bought in this fixture.** A write changed a downloaded dependency from a map to a struct, retained size and mtime, and changed the valid references from two to one in an untouched checkout file. No editor opened the modified dependency. In both short trials per mode, the ordinary indexed broker returned one on its first post-write request. Both live direct modes still returned two on all three probes through one second without a notification. A fresh independent gopls process returned one in every trial. With an explicit LSP file-change notification the independent sessions returned one in both short trials. Shared sessions still returned two in both short trials, but returned one in the subsequent one- and five-session probes after notification and through eight seconds. Notification delivery timing and shared session state were not instrumented. This establishes automatic detection on this controlled external edit. It does not characterize routine editor saves or all dependency changes.

[Raw times, footprints, traces, source patches and standalone replay](../research/performance-evidence/darwin-five-agents-one-checkout.json.gz). For a local macOS replay, set the three cache directories below, point `backend` and `manifest` to the pinned backend, and start from a checkout containing `630c2d5`. The tagged native comparison also requires libgit2 1.9.7 discoverable through pkg-config. The archive stores every attempted arm in its original cohort, including unfavorable results.

```sh
export GOCACHE GOMODCACHE TMPDIR
archive="$PWD/research/performance-evidence/darwin-five-agents-one-checkout.json.gz"
replay="$TMPDIR/replay-five-agents.py"
python3 -c 'import gzip,json,sys; open(sys.argv[2],"w").write(json.load(gzip.open(sys.argv[1]))["sources"]["replay.py"])' "$archive" "$replay"
# Repeat with native, shared, and independent using distinct output files.
python3 "$replay" base --native-environment --archive "$archive" --repo "$PWD" \
  --go "$(command -v go)" --backend "$backend" --manifest "$manifest" --out "$TMPDIR/base-agents.json"
```

The `routing`, `fixed` and `unified` variants replay the rejected candidates. `trace`, `route-count` and `native --count-native` collect diagnostics separately. `--freshness short` or `--freshness extended` on a direct mode replays the saved-dependency checks. The `service-first`, `service-fixed`, `service-base` and `race` modes exercise the instrumented service and the coordinated edit cases. The archive records the SDK and backend hashes.

#### Static native Git with five divergent worktrees and an editor

Five clients queried saved versions of the same symbol through the real CLI. The main checkout and four linked worktrees had 2, 3, 4, 5 and 6 references respectively. A sixth client kept an unsaved LSP document open in the third checkout with 9 references. Every response matched the exact workspace URI and source spans. The two direct controls used the pinned backend with six live LSP sessions. The broker kept five indexed MCP contexts, five agent connections and one native editor session.

The fixture was a tiny offline module with no imports outside the project. Each of five blocks rotated the order of the four variants. After initialization and one checked read per client, each process ran eight rounds of five concurrent saved references and one overlapping editor read. The table shows medians across the five processes and their ranges. Each latency observation is a process median over 40 saved-file calls. CPU covers those 40 calls and eight editor requests. Physical footprint and descriptors cover the live product tree sampled after warmup. The OS cache and host load were uncontrolled.

| Strategy | Saved references, ms | Tree CPU, s | Physical footprint, MiB | Open FDs |
| --- | ---: | ---: | ---: | ---: |
| Current goplsd | 134.4 (123.4–198.6) | 2.525 (2.050–2.578) | 188.7 (96.8–193.9) | 116 (116–116) |
| Static native Git candidate | 8.4 (7.5–9.4) | 0.202 (0.196–0.217) | 181.1 (88.9–184.0) | 116 (116–116) |
| Independent gopls | 2.6 (2.1–3.4) | 0.102 (0.096–0.115) | 282.5 (187.3–376.5) | 66 (66–66) |
| Shared gopls | 2.6 (2.1–2.8) | 0.093 (0.089–0.097) | 36.8 (36.7–37.5) | 18 (18–18) |

The static candidate won latency and CPU in all five broker pairs. Its median saved-file call still took about 3.2 times as long as either direct control. Its footprint was lower than six independent gopls processes and higher than the single shared daemon. Footprint changed direction across the five broker pairs. These runs cannot establish a memory benefit from static linking. A separate diagnostic recorded 40 native routing calls and zero Git children in the measured window. The fixture needed zero external source checks, so these latency figures cannot predict performance on projects with large dependency graphs.

**Portable build.** The arm64 broker links a pinned libgit2 1.9.7 static archive. HTTPS, SSH and NTLM support are disabled. The executable loads only system libraries and frameworks and declares macOS 15.0 as its minimum. Runtime tests used macOS 27.2.1 on Apple Silicon. Earlier builds included local C source paths through compiler file macros. The build recipe maps the paths to source-relative names. Two separate output directories and initially empty Go build caches produced byte-identical unsigned research ZIPs, including libgit2 and Go dependency notices. The package contains the existing private backend. Its independent reproduction was outside this check. Verification and extraction used the repository release tooling. Both extracted broker/backend pairs passed the editor and five-worktree oracle, with 40 readable native route markers in one replay and 39 in the other. A concurrent log line interrupted the remaining marker. The raw report classifies it as unreadable. The timing cohort used the pre-packaging executable. The portable builds separately passed the Git CLI differential and custom-executable fallback tests twice under the race detector. No Intel Mac or macOS 15 runtime was tested.

**Reproduction.** Start in this report checkout with Go 1.27.4, Apple command line tools, CMake, Ninja, pkg-config, prepared Go modules and the pinned private backend. Obtain the [libgit2 1.9.7 source archive](https://github.com/libgit2/libgit2/archive/refs/tags/v1.9.7.tar.gz). The build recipe checks its SHA-256 before extraction. Set the cache and temporary directories on your chosen local volume. Use a new build destination for each repeat. The [compressed raw observations and replay sources](../research/performance-evidence/darwin-static-git-mixed-worktrees.json.gz) include exact order, per-request timings, process-tree samples, source pins, archive digests and both extracted-package checks.

```sh
report="$PWD"
replay=$(mktemp -d "$TMPDIR/static-study.XXXXXX")
python3 - "$replay" <<'PYTHON'
import gzip, json, sys
from pathlib import Path
with gzip.open("research/performance-evidence/darwin-static-git-mixed-worktrees.json.gz", "rt") as evidence:
    sources = json.load(evidence)["sources"]
for name in ("build.sh", "mixed.py", "darwin_tree.py", "study-release.patch"):
    (Path(sys.argv[1]) / name).write_text(sources[name])
PYTHON
export GOCACHE="$replay/go-build" GOMAXPROCS=4 PYTHONDONTWRITEBYTECODE=1
bash "$replay/build.sh" "$report" "$LIBGIT2_TARBALL" "$replay/build"
src="$replay/build/broker"
git -C "$src" apply "$replay/study-release.patch"
(cd "$src" && python3 scripts/release.py build --version v0.0.0-routing.1 \
  --backend "$BACKEND" --allow-dirty --native-git-study "$replay/build" --output "$replay/bundle")
zip="$replay/bundle/goplsd_v0.0.0-routing.1_darwin_arm64.zip"
sha=$(cut -d' ' -f1 "${zip%.zip}.sha256")
python3 "$src/scripts/release.py" extract --archive "$zip" --sha256 "$sha" --destination "$replay/extracted"
python3 "$replay/mixed.py" --repo "$src" --go "$(command -v go)" --sampler "$replay" \
  --broker "$replay/extracted/bin/goplsd" --backend "$replay/extracted/bin/gopls" \
  --mode indexed-mcp --count-routing --out "$replay/checked.json"
```

For timings, omit `--count-routing`. Select the stock broker from `$replay/build/stock` for the CLI control. Use `--mode independent-gopls` and `--mode shared-gopls` for the two direct controls and give each execution its own output file. The packaging patch applies only to the disposable study checkout. The [imported-dependency workload](#five-worktrees-with-external-dependencies-and-an-unsaved-editor) adds both direct controls. Remaining user Git configuration cases still need qualification.

#### Five worktrees with external dependencies and an unsaved editor

Five saved-file clients and one editor ran eight concurrent rounds on a local Apple Silicon Mac. A synthetic module imports a public dependency through a small adapter. The Go build profile is Linux/amd64 with cgo disabled. Its dependency closure contains 69 Go packages and the external verifier retains one inventory of 2,296 files. Each row summarizes five fresh process trees. Latency is the median of process medians for the 40 saved-file calls. Parentheses show the minimum and maximum across processes. CPU includes all 40 saved-file calls and eight concurrent editor calls. Memory is the sum of settled Darwin physical footprints. The two direct controls run the same backend binary as the indexed service. Median live process counts, including descendants, were 12 for independent gopls, two for shared gopls and nine in both indexed arms. The indexed workload had five saved contexts and one native editor session. The direct controls retained six independent LSP views.

| Mode | Warm saved references, ms | CPU for 48 calls, s | Settled footprint, MiB | Open FDs |
|---|---:|---:|---:|---:|
| Independent gopls | 4.3 (2.9–6.0) | 0.112 (0.108–0.130) | 615.6 (516.8–809.2) | 66 |
| Retained shared gopls | 3.5 (1.8–6.2) | 0.110 (0.076–0.139) | 315.0 (303.5–402.4) | 18 |
| goplsd with Git CLI | 201.4 (167.4–345.3) | 3.264 (3.141–3.472) | 369.8 (319.9–437.6) | 116 |
| goplsd with static native Git | 55.9 (53.0–58.9) | 0.886 (0.744–0.986) | 332.8 (305.0–518.0) | 116 |

The editor returned ten reference spans from its unsaved buffer. The five checkouts returned three through seven spans from their saved files. After timing, each indexed run changed an external map into a struct while preserving file size and modification time. The first subsequent reference answer from each of the five clients lost exactly the map-key reference. Each diagnostic also verified the changed answers against five independent fresh backend sessions. The warm direct-control timings cover the original files. The first-correct-response measurements after the dependency edit apply to the indexed arms.

In this cohort static native Git still took 15.8× as long per saved query as shared gopls and 13.0× as long as independent gopls. Its median footprint was 45.9% smaller than the independent processes and 5.7% larger than the shared daemon. These memory differences describe the four process layouts and workloads, including the live editor.

**Repeated work.** A bulk APFS directory check visits all eligible siblings twice. The original contiguous worker partitions split three directories. Three redundant bulk attempts repeated work for 1,653 file entries on each complete instrumented scan. All 40 timed MCP routes used native Git in the baseline and final worker diagnostics. The physical checks can run on behalf of several concurrent requests. The static package made a median of 17 external observations per burst of 40 saved-file calls.

| Instrumented arm | Scans traced | Bulk checks per scan | Repeated file entries | Slowest worker, ms | Worker stage, ms |
|---|---:|---:|---:|---:|---:|
| Existing verifier | 19 | 45 | 1653 | 11.18 | 11.67 |
| Redistributed workers | 18 | 42 | 0 | 7.92 | 8.13 |
| Shared proof, original partitions | 16 | 42 | 0 | 12.26 | 12.68 |

**Paired experiments.** Within each experiment the two variants alternated first position across five process pairs. Each arrow connects medians across the arm. The percentage is the median change within pairs. Tracing was disabled for timing. The regular CLI verifier comparison uses ordinary CGO-disabled binaries. The packaged comparison above uses a CGO-enabled untagged CLI control. Each pair uses matching compiler and linker settings. Background activity on the Mac was uncontrolled.

| Experiment and build | Warm ms, before → after | Paired latency change | CPU seconds, before → after | Paired CPU change |
|---|---:|---:|---:|---:|
| Cache the fingerprint digest, native Git | 53.3 → 51.1 | -3.0% (3/5 faster) | 0.863 → 0.852 | +1.5% (2/5 used less CPU) |
| Regroup all workers, native Git | 55.8 → 48.6 | -8.8% (3/5 faster) | 0.815 → 0.671 | -19.0% (5/5 used less CPU) |
| Regroup all workers, regular CLI | 192.8 → 168.6 | -8.4% (4/5 faster) | 3.231 → 3.190 | -1.3% (5/5 used less CPU) |
| Share split directory proofs, native Git | 56.9 → 53.3 | -13.0% (4/5 faster) | 0.835 → 0.709 | -19.4% (5/5 used less CPU) |
| Share split directory proofs, regular CLI | 171.9 → 167.2 | -3.2% (3/5 faster) | 3.451 → 3.232 | -5.4% (5/5 used less CPU) |

Caching the immutable fingerprint digest saved about 0.8 ms in its instrumented stage. Its effect on total CPU varied across pairs. Regrouping whole directories reduced duplicate reads but could scatter unrelated scalar files and serialize expensive fallback work. Both remain experiments. The final implementation shares one bulk result between the original workers in one observation. Each worker keeps its own pinned parent and scalar fallback. The instrumented check confirms that all redundant bulk attempts disappeared. Worker wait time and operating system scheduling still affect latency. The measurements apply to the mixed workload shown here. Qualification on the large fixture is pending sufficient system file descriptors. The next local large-project comparison needs the same per-reader timing boundaries for route selection, index lookup, wait for an eligible observation and actual verification. This will quantify how much of the remaining gap comes from waiting. The editor overlay and equal-stat dependency mutation remain correctness gates.

**Reproduction.** The [raw observations, phase and worker traces, patches and replay drivers](../research/performance-evidence/darwin-external-bulk-workers.json.gz) include measurement order, exact hashes and source code. Start at `630c2d5`, using Go 1.27.4, the pinned backend and manifest from the preceding packaging experiment. Seed the Go module cache once with `go mod download golang.org/x/mod@v0.41.0`. Set `TMPDIR`, `GOCACHE`, `GOMODCACHE` and `GOPLSCACHE` on a local APFS volume. Each run creates a private offline module proxy and disposable module cache. The Go build cache is shared. OS caches are warmed by setup and are never flushed. Initializing each view and verifying all six first answers happen before timing.

```sh
python3 - "$TMPDIR" <<'PYTHON'
import gzip, json, sys
from pathlib import Path
archive = Path("research/performance-evidence/darwin-external-bulk-workers.json.gz")
for name, data in json.load(gzip.open(archive, "rt"))["sources"].items():
    (Path(sys.argv[1]) / name).write_text(data)
PYTHON
# Run in a disposable checkout of the measured base. Build the ordinary control first.
CGO_ENABLED=0 go build -p 2 -trimpath -buildvcs=false -ldflags '-s -w' -o "$TMPDIR/control" ./cmd/goplsd
git apply "$TMPDIR/once.patch"
CGO_ENABLED=0 go build -p 2 -trimpath -buildvcs=false -ldflags '-s -w' -o "$TMPDIR/candidate" ./cmd/goplsd
python3 "$TMPDIR/timing.py" --repo "$PWD" --go "$(command -v go)" --sampler "$TMPDIR" \
  --broker "$TMPDIR/candidate" --backend "$BACKEND" --mode indexed-mcp --out "$TMPDIR/candidate-1.json"
```

For the direct controls select `independent-gopls` and `shared-gopls`. Use a new output file for every run. The native Git pair uses the preceding static build recipe. Apply `once.patch` to that builder's broker checkout and rebuild with its same native flags. To reproduce the diagnostic comparison, use either a clean native base or that base with the matching candidate, apply the corresponding worker instrumentation patch on top of each variant and run `diagnostic.py --count-routing` with the same arguments. Diagnostics and repeated instrumented stage counts are excluded from the timing comparisons.

#### When five readers become eligible for an external check

All 160 warm calls produced a joined reader trace on the five-worktree, 69-package fixture from the preceding section. The tracing code records each reader’s own eligibility time, the start and end of the exact scan that served it and the return to its caller. The rows below are separate processes, each serving 40 saved-file calls and eight concurrent editor calls. The regular Git CLI ran through the disabled native hook. Native routing used the guarded static Git build. Both included the split-directory fix from `cfd96f8`. The per-call checkout and external checks overlap. Each column reports its own median.

| Diagnostic process | Routing including service admission, ms | Index lookup, ms | Checkout complete after lookup, ms | Wait to start external scan, ms | External scan, ms | Checked call, ms |
|---|---:|---:|---:|---:|---:|---:|
| cli1 | 120.52 | 0.12 | 0.64 | 10.19 | 22.25 | 150.82 |
| native1 | 6.67 | 0.08 | 0.45 | 12.22 | 22.31 | 48.52 |
| native2 | 6.52 | 0.07 | 0.41 | 5.54 | 17.52 | 40.07 |
| cli2 | 110.40 | 0.12 | 0.56 | 10.30 | 18.25 | 137.46 |

In all 32 rounds, the five requests had already entered the checked binding when the first caller enrolled for an external observation. The other readers still had to finish routing and their own immutable index lookup. In the native traces the median time spent waiting for an eligible scan was 12.2 and 5.5 ms. Executing that scan took 22.3 and 17.5 ms. In the regular CLI traces routing took 120.5 and 110.4 ms per reader. Both bottlenecks survive the directory deduplication.

**Scheduling experiment.** Only ordinary indexed definition and references calls announce interest during routing. If the external verifier is idle when a reader enrolls after its lookup, it can wait for already-announced peers in the same project and named build profile. The hold expires after half its preceding successful pass, capped at 12 ms. A solo caller or a verifier without a preceding successful pass begins immediately. Each observer still admits a request to a particular scan only after its lookup. A hint from another worktree can affect scheduling but never certifies its membership, revision or data. A canceled or failed routing operation releases its hint.

| Workload | Median call, ms | Slowest call per round, ms | Total tree CPU, s | External scans |
|---|---:|---:|---:|---:|
| Five requests, native Git | 42.2 → 34.2 (-17.1%, 5/5) | 44.1 → 51.1 (+16.0%, 2/5) | 0.596 → 0.544 (-3.7%, 4/5) | 16 → 16 (-5.9%, 3/5) |
| Five requests, regular Git CLI | 160.6 → 148.9 (-5.4%, 4/5) | 178.0 → 154.8 (-10.8%, 4/5) | 3.139 → 3.115 (-4.5%, 4/5) | 21 → 18 (-14.3%, 5/5) |
| One active caller, native Git | 18.1 → 19.9 (+10.2%, 2/5) | 18.1 → 19.9 (+10.2%, 2/5) | 0.513 → 0.523 (+3.2%, 2/5) | 20 → 20 (+0.0%, 0/5) |
| Five arrivals 6 ms apart, native Git | 26.8 → 27.2 (+1.4%, 2/5) | 32.6 → 33.6 (+3.2%, 2/5) | 0.782 → 0.766 (-3.2%, 4/5) | 26 → 25 (-3.8%, 3/5) |

Each arrow connects medians across five fresh process trees. Parentheses give the median change within pairs and the number of pairs that decreased. The slowest-call column takes the maximum client latency in each round before computing medians. A staggered round schedules submissions 6 ms apart. Solo rounds rotate a single active caller across all five connected agents, with the editor open. CPU covers 20 calls for a solo row and 40 calls plus eight editor calls for concurrent rows. Earlier direct gopls controls on the identical simultaneous fixture were 4.3 ms independent and 3.5 ms shared. Both use the same backend. They are the preceding section’s controls.

**Correctness.** Every warm response matched the saved-file reference spans. The editor’s unsaved overlay returned ten spans. After changing an external map into a struct with size and modification time preserved, the first answer from every saved context lost exactly one reference. Each trace process also checked the new answers with five fresh independent LSP sessions. A synchronized race test paused the first scan, changed the state, then enrolled a previously announced caller. Only the second caller saw the change. The tests also exercised slow and canceled peers, isolation between projects, and shutdown of an active observer.

**Decision.** Keep the scheduling prototype in research. Simultaneous native callers had lower median latency in all five pairs, but the per-round slowest caller got slower in three pairs. Solo calls showed no reduction in observations, and staggered calls did not show a consistent latency gain. A faster median for a synchronized burst does not establish a general product benefit. The observed gaps point to reducing the cost of each physical external proof and the cost of ordinary Git routing. Pausing an eligible caller introduces a tradeoff even when all other clients have already arrived.

**Replay.** The [raw reader timelines, timed runs, instrumentation and scheduling patches](../research/performance-evidence/darwin-external-reader-timeline.json.gz) include the full sample order, binary hashes and exact drivers. Start at `cfd96f8874aa1fcec6abf3cc5b95c904124a6068` with the Go SDK, backend, source pin, cache preparation, descriptor limits and public module described in the preceding section. The candidate applies `gate.patch`; the traced control applies `trace.patch` in a separate checkout. The native arms also use the two static Git study patches and build settings from the packaging experiment. The ordinary pair uses a plain CGO-disabled broker built with `-trimpath -buildvcs=false -ldflags '-s -w'`. The additional preliminary `releaseB/releaseG` rows in the archive used a disabled study hook in the candidate. The published regular CLI row uses the subsequent matched `exactB/exactG` pair from the same untagged source base. The process controller stays outside the product tree.

Run `timing.py` for the simultaneous workload, `shapes.py` for the solo and staggered cohorts and `trace.py --count-routing` for per-reader traces. Each accepts the preceding replay's `--repo`, `--go`, `--sampler`, `--broker`, `--backend`, `--mode indexed-mcp` and unique `--out` arguments. Apply `test.patch` on top of the scheduling patch and run `go test -race -count=4 -run '^(TestStudyAnnouncedPeerStillNeedsANewObservation|TestStudyRoutingHintsDoNotCrossScopesOrSurviveCancel|TestObservation.*)$' ./internal/watch`.

For a code checkout already at `cfd96f8`, use the preceding static build recipe to prepare libgit2 and its pkg-config files in a separate build directory. Set `PKG_CONFIG_LIBDIR` to that directory’s `install/lib/pkgconfig`, `PKG_CONFIG_PATH=`, `MACOSX_DEPLOYMENT_TARGET=15.0`, `CC=/usr/bin/clang`, `CGO_ENABLED=1` and `CGO_LDFLAGS='-O2 -g -lz -liconv'`. Apply `darwin-libgit2-warm-routing.patch` and `darwin-libgit2-system-git.patch` from the report checkout. The timed native build command is `go build -p 2 -trimpath -buildvcs=false -tags goplsd_libgit2_study -ldflags '-s -w -buildid=' -o "$BROKER" ./cmd/goplsd`.

#### Where warm requests spend time with two Git commands

On the public 69-package fixture, five agents read five different worktrees while one editor held an unsaved overlay. The ordinary #81 binary runs the system Git twice to establish the worktree identity for each warm request. One call reads the roster and its common directory. The other confirms the selected checkout. Two separate instrumented processes timed both child calls on the requesting reader, including the wait for exit. Each served 40 warm saved-file queries. Git occupied a median **71.1% and 71.9% of the time inside the checked binding**, calculated on each reader before taking the median. End-to-end client medians in those instrumented runs were 196.7 and 169.1 ms.

| Stage, wall ms per reader | Trace 1 | Trace 2 |
|---|---:|---:|
| Two Git commands | 142.35 | 113.23 |
| Other routing work | 4.71 | 4.23 |
| Index lookup | 0.11 | 0.11 |
| Checkout verification after lookup | 0.69 | 0.50 |
| Wait for a shared external scan | 13.53 | 13.72 |
| External scan | 30.75 | 24.99 |
| Entire checked binding | 189.66 | 164.35 |

Checkout and external verification overlap. Several readers can use one external scan. Adding the stage medians would double-count time. The index found references in 0.11 ms in each process. The shared external observation remains visible even when the lookup uses a fully warm index.

**Replacing just the two Git calls.** An isolated pure-Go reader projects the worktree roster for a disposable primary repository with a pristine local config, following the reciprocal markers for linked checkouts. Initial discovery still uses Git. The driver supplies the eligible root and config. It checks checkout-specific URI and ranges, the editor's independent overlay and the first five results after an external dependency edit that preserves size and mtime. The fixture reader produced the same warm projection as Git in 40 alternating standalone comparisons. Eight unsupported configurations or layouts declined twice each. In a separate integration run, all 40 warm routes used the reader, and all five post-edit results agreed with fresh independent gopls sessions.

| Metric | Ordinary #81, median [range] | Fixture-only Go reader, median [range] | Median paired change | Pairs lower |
|---|---:|---:|---:|---:|
| Warm saved references, ms | 169.0 [142.4–184.8] | 51.0 [21.1–109.9] | -68.9% | 5/5 |
| Slowest agent per round, ms | 172.6 [152.0–188.6] | 54.7 [36.8–118.8] | -69.1% | 5/5 |
| Whole-tree CPU for 48 calls, s | 2.384 [2.302–2.429] | 0.608 [0.515–0.672] | -74.8% | 5/5 |
| Settled physical footprint, MiB | 363.9 [310.5–415.7] | 414.6 [334.6–497.3] | +7.1% | 2/5 |
| Settled descriptors, FDs | 116 [116–116] | 116 [116–116] | +0.0% | 0/5 |
| First query in each checkout after dependency edit, ms | 1,171.7 [981.7–1,283.7] | 1,015.9 [919.4–1,300.7] | -5.8% | 4/5 |

Each cell summarizes five fresh-process values. The timed phase in each process contains eight rounds of five concurrent saved-file calls plus eight editor calls. Post-edit probes were sequential, outside the warm timing and CPU window. Each checkout's first query duration starts when it is issued. The fifth checkout's query can start after earlier work completes. These cells measure individual call latency, not elapsed time from the original write to the fifth answer. Memory is one settled physical-footprint sample of the entire product tree per process. Background load and filesystem cache were uncontrolled.

The separate direct controls on the same fixture and backend measured 4.3 ms for independent gopls and 3.5 ms for retained shared gopls. The [large-workspace comparison](#checking-the-go-executable-on-a-warm-route) covers a different workload and revision. It shows the memory tradeoff for five and ten simultaneously active worktrees.

**Decision.** Keep the reader experimental. In two fresh runs per case, it still accepted a checkout after the primary repository lost its `HEAD` or `objects` directory. System Git rejected both. With a missing linked `HEAD`, Git returned a different projection. The fixture template and environment do not qualify real repositories. System and user Git configuration, repository validity, ownership, output limits, and concurrent topology changes can affect native Git's answer. An eligible reader must agree with fresh Git or delegate to the configured executable. A production trial should first compare both routes under ordinary configuration and topology changes, then repeat the paired full-client timing. External freshness is the next independent cost to address after routing. A reused observation needs a way to detect intervening changes, including external writes with unchanged size and mtime.

**Replay.** The [raw observations, per-reader traces and source patches](../research/performance-evidence/darwin-pure-go-routing-study.json.gz) include the drivers, sampler, build hashes, array field definitions and process order. Extract the archive's `sources` dictionary into a directory. At `f0e3b8db28b4d54a20edbedee4faf823f741a243`, use three separate checkouts for the ordinary, `pure.patch` and `trace.patch` builds. Apply an individual patch with `git apply`. Build each broker with Go 1.27.4, `CGO_ENABLED=0` and `go build -p 2 -trimpath -buildvcs=false -ldflags '-s -w' -o "$BROKER" ./cmd/goplsd`. Use the same backend with its sibling manifest, caches and system Git as in the following roster study. For each label in `order`, run the command below with the matching broker. Use `trace.py --count-routing` for the diagnostic build and `oracle.py --count-routing` for the separate candidate check. To exercise the topology cases, apply only `projection-tests.patch` in a fresh checkout and run `go test -count=2 -v -run '^(TestPureGoRoutingProjectionStudy|TestStudyGitStructuralBoundary)$' ./internal/workspace`.

```sh
python3 timing.py --repo "$REPO" --go "$GO" --mode indexed-mcp --broker "$BROKER" \
  --backend "$BACKEND" --sampler . --out "$OUT/$LABEL.json"
```

#### Sharing one Git roster probe among simultaneous readers

The #81 warm routing path runs a roster command against the primary checkout, then checks the requested checkout's membership with a separate command. Several requests to the same repository often run identical roster commands. The experimental build waited 1.5 ms before starting the existing roster probe and supplied its result to callers that enrolled in that window. Once a probe had started, a later caller required a fresh probe. The subsequent checkout-membership commands, filesystem proof and stock fallback remained in place.

One separate counted process handled 40 warm saved-file queries in eight rounds with 25 roster-probe starts. The previous instrumented #81 processes each ran 40 roster processes and 40 membership processes. These are separate diagnostic runs. The counted candidate matched the first post-edit answers from five independent fresh gopls sessions. In the native race test, a late reader observed an actual new worktree while an earlier probe held its original roster. Cancellation before enrollment issued no Git call. The #81 roster fallback and path replacement checks also passed twice under the race detector.

| Metric | Ordinary #81, median [range] | Shared roster, median [range] | Median paired change | Pairs lower |
|---|---:|---:|---:|---:|
| Warm saved references, ms | 157.1 [138.0–209.7] | 161.3 [147.0–166.8] | -0.7% | 3/5 |
| Slowest agent per round, ms | 167.1 [146.3–230.0] | 167.9 [155.2–177.0] | -1.5% | 3/5 |
| Whole-tree CPU for 48 calls, s | 2.351 [2.304–2.434] | 2.141 [1.895–2.230] | -10.0% | 5/5 |
| Settled physical footprint, MiB | 321.4 [306.6–461.2] | 419.3 [349.9–458.3] | +12.4% | 2/5 |
| Settled descriptors, FDs | 116 [116–116] | 116 [116–116] | +0.0% | 0/5 |
| First query in each checkout after dependency edit, ms | 1,162.5 [985.7–1,695.6] | 1,005.1 [963.5–1,616.2] | +2.0% | 1/5 |

The five pairs alternated order on the same small macOS fixture as the preceding study. Every process checked all 40 saved-file references, eight concurrent editor calls with an unsaved overlay, and the first result for each of five checkouts after an external dependency edit with the same size and mtime. The CPU window includes all 48 warm calls. External-edit samples are individual first calls for each checkout, issued sequentially outside the warm timing. Host load and filesystem cache were uncontrolled. The earlier same-backend direct controls had warm medians of 4.3 ms for independent gopls and 3.5 ms for retained shared gopls.

**Decision.** Leave this fixed gather window out of the ordinary build. The candidate lowered CPU in all five pairs, with mixed client latency and footprint results. It saves only redundant roster launches that arrive close enough to share a probe. Every request still confirms its selected checkout through Git. A single client also pays the gather delay. Further work should target per-request Git launches or overlap their latency with independently necessary work.

**Replay.** The [raw paired samples, counted run, focused test output and build patches](../research/performance-evidence/darwin-git-roster-batching.json.gz) include the drivers and process-tree sampler. At `a84ccdfa6ef41b452e8236ae08b3f759e1bc06f2` use the build and fixture commands from the previous section. Apply `batch.patch` only for the candidate. Run `timing.py` for fresh processes in the recorded order, and `oracle.py --count-routing` once for the candidate. Apply `batch-with-tests.patch` separately to the same base to run `go test -race -count=2 -run '^(TestRosterStudy.*|TestWarmAppleGitRoster|TestWarmGitRosterRechecksPrimaryDirectory)$' ./internal/workspace`.

#### Overlapping Git routing with index verification

After confirming the registered project, this experimental build started the existing Git and SDK binding check in parallel with a private read of a published index. Checkout and external file observations followed the semantic lookup. The manager awaited routing before delivering a result, marking a snapshot degraded or starting reconciliation. A request without a usable published snapshot had to wait for routing before refresh. The experiment kept both warm Git commands.

The race tests controlled the order of private lookup, source observation and routing. A valid route returned the expected answer only after passing the binding gate. With a rejecting route and a changed checkout observation, the manager returned an error and retained the original metadata and session. A separate five-worktree process preserved the editor overlay and agreed with five fresh gopls sessions after a size- and mtime-preserving external edit. These tests exercise the sequencing gate. They leave arbitrary concurrent changes in Git resolution and filesystem proofs unverified. Both builds returned the same error codes for a redirected linked worktree and a missing linked HEAD accompanied by a save. After restoring the Git metadata, both returned the new saved spans and preserved the editor overlay.

| Metric | Ordinary #81, median [range] | Overlapped, median [range] | Median paired change | Pairs lower |
|---|---:|---:|---:|---:|
| Warm saved references, ms | 241.6 [176.5–342.0] | 133.9 [128.2–172.7] | -45.8% | 5/5 |
| Warm saved references p95, ms | 317.0 [227.8–662.8] | 227.6 [196.7–435.5] | -34.8% | 4/5 |
| Slowest agent per round, ms | 243.6 [189.1–509.6] | 151.8 [142.8–296.1] | -38.0% | 5/5 |
| Whole-tree CPU for 48 calls, s | 2.561 [2.439–2.706] | 2.329 [2.305–2.544] | -7.3% | 5/5 |
| Settled physical footprint, MiB | 407.4 [365.7–418.9] | 314.9 [308.9–501.6] | -19.4% | 4/5 |
| Settled descriptors, FDs | 116 [116–116] | 116 [116–116] | +0.0% | 0/5 |
| External observations during warm calls, scans | 19 [17–27] | 16 [16–16] | -15.8% | 5/5 |
| First query in each checkout after dependency edit, ms | 1,508.1 [1,340.9–1,593.8] | 1,171.8 [1,130.1–1,654.9] | -15.8% | 4/5 |

Each of the 5 alternating pairs used a fresh process for each variant and the same small macOS fixture as the preceding study. Every process checked all 40 saved-file references, eight concurrent editor calls with an unsaved overlay, and the first result for each of five checkouts after an external dependency edit. Each process percentile uses nearest rank over 40 saved-file calls. Its range describes five process samples. The warm CPU window covers 48 calls. Post-edit durations are individual calls issued sequentially outside that window. The overlapped requests also enrolled for external verification earlier in each round. Completed external observations fell from 17–27 to 16 per process. That counter shows less work on this workload. The timing does not isolate its contribution from the overlap itself. Earlier same-backend direct controls measured 4.3 ms for independent gopls and 3.5 ms for retained shared gopls.

**Decision.** Reject this ordering for ordinary saved-file reads. A later synchronized test produced a reply marked fresh using a combination of Git membership and dependency state that never held during the request. The timing table measures the rejected implementation. [Controlled saved-file interleaving](#when-the-binding-and-source-proofs-describe-different-states)

**Replay.** The [raw observations, focused tests and build patches](../research/performance-evidence/darwin-index-routing-overlap.json.gz) include both timed and independent-oracle runs. Use `a84ccdfa6ef41b452e8236ae08b3f759e1bc06f2` with the build and fixture commands from the previous studies. Apply `overlap.patch` for the experiment. Run `timing.py` in the listed order and `oracle.py` once for the candidate. If present, run `topology.py` for both builds to replay the Git metadata changes and recovery. Apply `overlap-with-tests.patch` separately to the same base to run `go test -race -count=2 -run '^(TestSpeculativeIndexedReadWaitsForRoute|TestConcurrentIndexedReadersRecheckGenerationAfterSave|TestIndexedDeliveryRequiresOverlappingCheckoutAndExternalProofs)$' ./internal/manager`.

#### When the binding and source proofs describe different states

The diagnostic brokers wait at the selected checkout's actual `git rev-parse` command. The experiment then places an equal-size, equal-mtime edit after the early source proof and before Git resumes. The ordinary and ordered arms have no completed source proof at that point. All three execute the same Git command when the driver releases the gate. The ordered arm can run the private index lookup early, but waits for routing before observing either checkout or external inputs. The save changes an imported map into a struct, which removes one location from the local constant's reference set.

The second case removes the linked checkout's `HEAD` before invocation. Independent system Git rejects the selected checkout in this state. The driver writes the new dependency contents while `HEAD` is absent, then restores `HEAD`, checks that system Git accepts it, and resumes the blocked command. Both writes occur inside the pending request. The overlapped reply describes the pre-save source and the restored Git binding, even though no moment during that request had both. Every blocked reply succeeded and reported `fresh: true`.

| Interleaving | Ordinary #81 | Overlapped | Source proof ordered after Git | Fresh independent gopls |
|---|---:|---:|---:|---:|
| Valid checkout throughout the request | 2 | **3** | 2 | 2 |
| Linked HEAD absent until after the save | 3 | **4** | 3 | 3 |

Cells give the number of exact reference spans from two separate processes per variant and case. The overlaps contain one obsolete location. A subsequent call returned the new locations in all 12 processes. The editor kept its 10 unsaved reference locations in all runs. The diagnostic gates control order and intentionally change scheduling. These runs supply correctness evidence only.

**Replay.** The [raw observations, three patches, two drivers and process-tree sampler](../research/performance-evidence/darwin-overlap-freshness-interleaving.json.gz) use source revision `b2ddfa4c889864724bec4d1071834fee0492df9b`. Apply each patch to a separate checkout and build the corresponding broker with the Go version and flags above. Run `drive.py` for the first case and `invalid.py` for the second using the previous replay's arguments plus `--experiment base`, `--experiment overlap`, or `--experiment ordered`. Select the matching binary and a fresh output file for each label in the archive's order.

#### Registering five fixed checkout directories

The ordinary #81 binary supports explicit root registration with [`discovery: none`](workspace-resolution.md#physical-checkout-identity). This measurement registers the five existing worktree directories as separately listed project roots. Their Go build profiles, source, dependencies, and live editor workload match the Git-discovery arm. The resolver uses physical root identity and the ordinary source freshness checks for explicit roots. It does not derive membership or additional checkouts from Git metadata.

In both arms one semantic group held five checkout snapshots, 72 total type checks, 272 artifact hits, and one retained external inventory before the timed burst. The type-check and artifact counts were unchanged after the burst. Separately registered directories still share the same semantic engine for equivalent profiles. The result does not depend on the experimental Git reader or the rejected change in verification order.

| Metric | Automatic Git discovery, median [range] | Fixed roots, median [range] | Median paired change | Pairs lower |
|---|---:|---:|---:|---:|
| Warm saved references, ms | 141.5 [126.0–143.9] | 46.3 [37.2–49.5] | -66.3% | 5/5 |
| Warm saved references p95, ms | 172.6 [168.0–251.9] | 58.8 [53.0–405.9] | -65.6% | 4/5 |
| Slowest agent per round, ms | 155.0 [145.7–168.4] | 50.9 [46.4–72.2] | -65.9% | 5/5 |
| Whole-tree CPU for 48 calls, s | 2.295 [2.284–2.471] | 0.635 [0.541–0.654] | -73.1% | 5/5 |
| Settled physical footprint, MiB | 323.8 [319.1–425.3] | 412.6 [316.8–567.4] | -2.0% | 3/5 |
| Settled descriptors, FDs | 116 [116–116] | 116 [116–116] | +0.0% | 0/5 |
| First query in each checkout after dependency edit, ms | 952.5 [830.9–1,047.8] | 819.6 [712.4–1,029.3] | -14.0% | 3/5 |

Each of the 5 alternating pairs used a fresh broker process for each configuration. Each timed burst checked 40 saved-file calls and eight editor calls with an unsaved overlay. Each process p95 is the nearest-rank observation among its 40 requests. The CPU window includes all 48 calls and child processes. Both configurations checked five sequential first calls after the equal-size, equal-mtime dependency edit. An additional explicit-root process agreed with five fresh independent gopls sessions after the edit. Two fresh processes per direct strategy used the same fixture, backend and overlay after the paired trials. Their warm medians were 4.8 ms per warm query for independent gopls and 5.7 ms for retained shared gopls. Physical footprint included the editor and every live process in the product tree. Memory varied across pairs. Host load and filesystem cache were uncontrolled.

The modes have different registration contracts. Fixed roots must be registered individually, including after a move or when adding a worktree. They use physical directory identity and file freshness rather than Git membership. The result measures current behavior for explicitly managed directories. It does not qualify an optimization of automatic worktree discovery.

**Replay.** The [raw observations and drivers](../research/performance-evidence/darwin-explicit-checkout-registration.json.gz) use the ordinary binary at `b2ddfa4c889864724bec4d1071834fee0492df9b` with the Go version and flags above. Run `timing.py` with the previous replay's arguments and `--registration git` for the `b` labels or `--registration explicit` for `p`. Run `oracle.py --registration explicit` once for the independent post-edit comparisons. Replay the direct controls with `direct.py` using each row's `--mode` in the archive's `directOrder`.

#### Sharing APFS file proofs across dependency scopes

Saved-file contexts in one semantic engine can share a completed two-pass APFS file check for the same physical package directory. The consumer must have entered its own observation before the producer started. A match requires the same qualified directory state and the same selected names, file modes, sizes, modification times, and native reuse identities. Each scope independently verifies directory membership, explicit inputs, alternate Go providers, and final root bindings. A late arrival, different selection, or failed proof proceeds through the ordinary verifier. The engine retains at most 2,048 completed directory proofs and drops them when the last overlapping observation exits. It opens no handles on behalf of another scope.

A local Darwin arm64 component replay used Go 1.27.4, `GOMAXPROCS=3`, and three real standard-library closures with 60, 188, and 198 package directories selected for Linux/amd64 with cgo disabled. The closures required 255 qualified bulk directory checks per round across 113 distinct directory and file-selection keys. The five blocks alternated clean baseline and candidate processes. Each process primed two rounds and measured 36 rounds of three observations each, with admission gaps of 0, 1, 5, and 15 ms. All 1,080 timed observations returned the unchanged revision with zero rehashed bytes.

| Component metric | Ordinary scanner, median [range] | Shared checks, median [range] | Median paired change | Pairs lower |
| --- | ---: | ---: | ---: | ---: |
| Observation, ms | 63.44 [49.42–71.34] | 57.85 [51.61–63.69] | -6.2% | 4/5 |
| Observation p95, ms | 109.18 [87.57–160.43] | 84.30 [79.63–97.99] | -22.8% | 5/5 |
| Slowest observation per round, ms | 72.62 [59.12–81.21] | 65.98 [55.84–69.53] | -9.1% | 4/5 |
| Warm process CPU, s | 5.330 [5.202–5.472] | 4.817 [4.721–4.915] | -7.8% | 5/5 |
| Warm allocations, count | 1,097,351 [1,097,346–1,097,382] | 946,467 [944,894–961,036] | -13.8% | 5/5 |
| Setup before first round, s | 1.089 [0.753–1.938] | 1.278 [0.914–2.149] | +21.4% | 1/5 |

Latency cells summarize per-process medians or nearest-rank p95 over 108 observations. The measurements cover the scanner process only. CPU and allocations cover the 36 warm rounds. Setup includes pinning and scanning all three scopes. Host activity and the OS cache were uncontrolled. The setup samples warrant a separate cold-admission check. The component replay measures the external verifier. The product replay below measures the full client path separately.

The APFS tests exercise two independently built scopes sharing a real proof, a later observation seeing an equal-size edit with restored modification time, cancellation, and a compact source repair replacing the key before publishing a proof of changed data. The tests also exercise removal of proofs after the last participant and rejection of different file selections. [Raw observations, reducer and replay sources](../research/performance-evidence/darwin-shallow-proof-sharing.json.gz)

##### Cold attribution and mixed product replay

Ten alternating pairs within one candidate test process toggled creation of the selection keys while pinning and scanning the same three external scopes. Both sides rebuilt the inventories from scratch and matched each expected revision. Median pin-and-scan time was **792.0 ms with key creation off** and **793.3 ms with it on**. The median paired change was **−10.8 ms**, with the enabled arm slower in four pairs. An isolated compact-manifest timing gave a median paired overhead of **0.55 ms** across all three scopes. Building the keys increased allocation traffic by a median **0.60 MiB** during pin-and-scan. These samples do not reproduce the earlier 21% warm-benchmark setup difference.

A separate bounded product run compared clean builds of the ordinary scanner at `38050a6` and the candidate at `2ce993a`. Two saved clients queried two divergent worktrees with 195- and 205-package dependency closures. A live editor on the second worktree retained its own unsaved buffer. The candidate and baseline each kept one semantic engine and two external inventories. The native controls used the same SDK and backend, with three independent processes or three session views in one retained daemon. Explicit checkout roots were used in both indexed arms. The process descriptor limit was 224.

| Mode | Completed processes | Warm p50, ms | Warm p95, ms | Whole-tree CPU, s | Settled footprint, MiB | First agent attach, ms | Settled FDs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 4 | 60.6 | 83.3 | 3.77 | 682.6 | 2,980 | 68 |
| Shared APFS checks | 4 | 55.8 | 74.3 | 3.63 | 617.1 | 2,868 | 68 |
| Retained shared gopls | 1 | 46.5 | 124.3 | 3.62 | 687.1 | 581 | 16 |
| Separate gopls processes | 1 | 40.6 | 56.5 | 2.2 | 775.8 | 685 | 33 |

Indexed columns summarize medians across the four complete paired blocks. The median within-pair changes were **−0.5% for p50**, **+2.5% for p95**, and **−3.1% for CPU**, with lower values in 2/4, 2/4, and 3/4 pairs respectively. The **−5.9%** paired median footprint change varied with the live editor and its descendants. Each measured process served 60 exact saved-file reference calls and 30 editor calls. A separate candidate process also checked both first replies after a same-size, same-mtime external dependency edit against fresh independent gopls sessions. One baseline process was interrupted during the fifth block. Its paired candidate and two planned direct repeats did not start.

This two-worktree series reproduced correct mixed behavior and gave mixed whole-request timings. [Raw product results, cold-probe samples and replay sources](../research/performance-evidence/darwin-shallow-proof-product-replay.json.gz) · [Preceding descriptor study](#closing-unused-shallow-roots-during-a-full-scan) · [Large-project comparison](#selected-build-against-direct-gopls)

##### Five worktrees and exact proof counts

A separate five-worktree replay used source-stamped ordinary and candidate builds at `78aad5a` and `abd0ac7`, the same pinned Go and backend, and 69, 195, 195, 205, and 205 Go packages per closure. Each cohort included a live editor with an unsaved overlay. The indexed arms used explicit checkout roots, one semantic engine, and three external inventories. The native controls used the same reference probes. Each process served 40 exact saved-file calls and eight editor calls in the warm burst. The two indexed pairs reversed order. Each direct control ran once. Each process used a 224-descriptor limit, and the harness sampled global headroom and the owned process tree every 250 ms.

| Mode and block | Warm p50, ms | Warm p95, ms | Whole-tree CPU, s | Settled footprint, MiB | Sampled peak tree FDs |
| --- | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd, block 1 | 75.6 | 213.0 | 2.560 | 673.5 | 150 |
| Shared APFS checks, block 1 | 117.0 | 309.4 | 1.774 | 602.3 | 185 |
| Ordinary goplsd, block 2 | 69.2 | 125.2 | 1.795 | 695.5 | 161 |
| Shared APFS checks, block 2 | 117.3 | 250.8 | 2.002 | 658.4 | 168 |
| Retained shared gopls | 63.4 | 136.3 | 1.416 | 584.7 | 30 |
| Separate gopls processes | 39.1 | 56.0 | 1.451 | 978.2 | 110 |

There were 40 complete external observations and 40 checkout observations in every indexed timing process. External observations rehashed zero bytes. A separate candidate process matched fresh independent gopls responses in all five checkouts after an equal-size, equal-mtime dependency edit. The protected series retained at least 265,158 sampled free system descriptors, including the diagnostic and oracle replays. The largest sampled owned-tree descriptor count was 233.

The instrumented candidate recorded **3,872** qualified native check attempts across the 40 observations. **911** used an eligible completed proof from another observation. **362** missed the completed table while an eligible same-key proof was running. **436** had a completed proof older than the reader's admission; miss classifications can overlap. Six observations used zero shared proofs. The instrumented timing does not enter the paired comparison. Background activity varied across the samples.

Keep the coalescer experimental. It removed nearly a quarter of qualified bulk checks while leaving the number of per-scope observations unchanged. Product latency increased in both paired blocks, and product CPU changed in opposite directions. Waiting for in-progress checks could cover at most the 362 recorded additional opportunities on the diagnostic schedule, and may add wait time. The larger opportunity is to eliminate repeated scope observations while preserving each request's file and workspace freshness. [Raw observations, descriptor samples, and diagnostic replay](../research/performance-evidence/darwin-shallow-proof-five-worktrees.json.gz)

##### One covering observation for eligible scopes

A separate scanner experiment checked whether sharing the complete native observation could remove more work than sharing individual directory checks. The qualified covering plan required matching pinned roots and roles, matching expected fingerprints and selected Go-header boundaries, and exact file membership within each smaller scope. A larger inventory with a newer additional file in the smaller scope was refused. The experimental qualification declined aliases, filters, and alternate Go-provider directories. A covering observation had to start after all covered readers were eligible. An invalidated covering scope could still leave a smaller scope current after its own independent proof.

The public SDK closures contained 60, 188, and 198 package directories. The largest closure covered the middle one. The smallest included an additional package, so the complete union held 199 package directories and 3,646 entries. One local Darwin arm64 process ran five alternating blocks of 16 simultaneous reads per scope after two warmup rounds. Both arms used the ordinary verifier. The covering arm started after all three scopes were eligible by construction. The original observation errors, exact revisions, and zero rehashed bytes were checked. The correctness test used owned files and confirmed both a same-size, same-mtime edit inside the shared scope and an extra-scope edit followed by a successful narrow proof.

| Scanner metric | Three parallel observations | One prebuilt covering observation | Median paired change |
| --- | ---: | ---: | ---: |
| Warm CPU per 16 rounds, s | 2.08 | 0.86 | -57.7% |
| Last result per round, ms | 85.07 | 47.66 | -43.2% |
| Median of all three reader latencies, ms | 71.41 | 47.65 | -34.1% |
| Smallest scope, ms | 38.27 | 47.65 | +24.5% |

CPU and time to the last result improved in all five pairs. The smallest scope was faster in two pairs. The experiment excludes live request admission, selection of the covering plan, and any extra time a real reader would wait for a peer to become eligible.

A separate five-worktree trace on the ordinary broker recorded 40 post-lookup reader arrivals and 40 complete external observations. The live inventories contained 2,296, 3,589, and 3,670 entries. At the start of the warm burst the larger inventories qualified to cover each smaller member of that chain. The replay matched each original reader to its actual observation. It counted an observation as removable only when another retained observation covered its scope, started after the reader enrolled, and completed within the specified extra time relative to the original reply.

| Maximum added wait per reader | Original observations removable with hindsight | Removable when a covering reader was already eligible |
| --- | ---: | ---: |
| 0 ms | 11 of 40 | 3 of 40 |
| 15 ms | 14 of 40 | 3 of 40 |
| 30 ms | 17 of 40 | 3 of 40 |
| 60 ms | 21 of 40 | 4 of 40 |

Hindsight rows describe one observed execution and know future eligible readers. The right column also requires an already eligible covering reader when the narrower request arrives. The replay preserves the recorded observation starts. It neither predicts a new scheduler nor measures service gains. The next candidate needs to find overlap without certifying a read from before its lookup, adding handoff overhead to isolated requests, or forcing a small scope to wait for unrelated changed files. [Raw scope and reader timelines, scanner experiment, and replay tools](../research/performance-evidence/darwin-covering-external-observation.json.gz)

##### Confirming peer worktree metadata during attachment

A new checked-out worktree normally runs the qualified Go loader twice. The second call confirms the graph after the first call identifies the external inventory. The experimental candidate kept the first Go call. It attempted to eliminate confirmation by observing an existing sibling's external scope before the loader, comparing the complete package graph after projecting only checkout-local location fields, and matching the tracked alternate-provider paths and configuration inputs. Matching module-file checksums and tags select a candidate sibling. They do not prove graph equivalence. A dirty external scope, changed graph, or absent sibling continues through ordinary discovery and confirmation. Manager admission still checked the observed external witness and checkout before serving.

The paired product replay starts from `fd9b044`, including the merged #83 code. It selects five real worktrees created from a public fixture, using an identical 205-package graph in one workload and 69, 195, 195, 205, and 205 packages in the other. Source spans differ by checkout. Every cohort concurrently retains an editor with an independent unsaved overlay. Agent attachment starts with the launch and ends after the first exact saved-file reference reply. The attachment metric below sums the second through fifth agents. The first indexed checkout has no peer. It continues to run both loads.

| Workload and mode | Processes | First attach, s | Additional four, s | Go metadata loads | Warm reference p50, ms | Warm tree CPU, s | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Identical graph, ordinary goplsd | 5 | 2.56 | 4.49 | 10 | 80.1 | 0.84 | 619.8 |
| Identical graph, peer confirmation | 5 | 2.71 | 2.67 | 6 | 93.9 | 0.95 | 594.5 |
| Identical graph, retained shared gopls | 1 | 0.47 | 2.61 | — | 44.0 | 1.43 | 549.6 |
| Identical graph, separate gopls processes | 1 | 0.86 | 2.80 | — | 61.9 | 1.35 | 965.9 |
| Diverse graphs, ordinary goplsd | 2 | 2.15 | 6.47 | 10 | 84.3 | 1.98 | 579.6 |
| Diverse graphs, peer confirmation | 2 | 1.90 | 4.83 | 8 | 72.4 | 2.14 | 581.1 |

Additional attach time fell by a paired median of **35.6%** for the identical graph and **25.4%** for the diverse graphs. It improved in all seven indexed pairs. The identical-graph warm p50 moved in both directions and its paired median rose **17.2%**. The diverse-graph warm p50 also moved in both directions. The series establishes a repeated attach improvement and leaves warm latency open for qualification. First attach, steady footprint, and native controls use the observed product tree. Host activity and OS file caches were uncontrolled. The saved-file burst checked 40 exact results and eight editor results per process. The candidate matched five fresh independent gopls sessions on the first reply from each checkout after an equal-size, equal-mtime edit to an external module.

The focused race tests confirmed the new checkout's definition location, ordinary confirmation for an added local package, and invalidation on a same-stat edit to selected external source. Independent review identified a distinct module-graph case. The real Go 1.27.4 loader read a dependency's transitive `go.mod` in a `go 1.16` workspace even though no packages from that module appeared in the package graph. The fixture removed only that file from an owned offline cache immediately after the first successful load. The candidate then attached with one load and its external barrier reported current. The ordinary second package load rejected the missing metadata. Both `go list -m all` and `go mod graph` also detected the missing input in this fixture.

The original shortcut failed this correctness gate. Its implementation and evidence are archived for replay. [Original samples, patch, and module-only input reproducer](../research/performance-evidence/darwin-peer-worktree-metadata.json.gz)

##### Observing offline module declarations during attachment

Two cheaper Go commands were tested as alternatives to the second package load. Twelve blocks per fixture rotated all command orders on the pinned Go 1.27.4 SDK. The fixture uses an already populated offline module cache. These are elapsed times for the Go command alone.

| Fixture | `go list -deps -json=… ./...` | `go list -m -json all` | `go mod graph` |
| --- | ---: | ---: | ---: |
| Go 1.16 main and dependency | 203.7 ms | 17.1 ms | 17.5 ms |
| Pruned modern main and dependency | 219.4 ms | 20.0 ms | 18.8 ms |

Both module commands reject the missing transitive declaration in the original fixture and when the main module selects a newer version of that transitive dependency. In a separate fixture with a modern main module and a Go 1.16 dependency, both module commands reject the missing declaration even though the ordinary package load succeeds. In the modern pruned fixture and the tested workspace case, all three commands succeed after removal. The tested module commands have different failure behavior from the package loader.

A second experiment supplemented peer pre-observation with the offline cached `.mod` and `.info` paths derived from `go.sum`, plus `go.mod` for local replacements. The prototype observes these declarations before and after the first real package load. It confines the shortcut to a single module in the explicitly offline readonly profile. If an observation cannot be made or its fingerprint changes, it runs the ordinary package confirmation. The observations are limited to attachment and are not retained for warm lookup.

A focused race-enabled engine test removed the same `.mod` between loads in both fixtures with a Go 1.16 dependency. The unpruned graph returned the ordinary Go error. The modern graph still published a current index after two package loads. Both fixtures took one load on a subsequent attachment with a stable full cache. The existing peer regression also passed for a changed package graph and a same-size, same-mtime edit to selected external source.

Two new process pairs use the same five distinct worktrees, identical 205-package graph, and live unsaved editor described above. All warm saved-file references and editor results were checked within each process. The two direct gopls rows each represent one control run with the same five agent clients and one editor. The private backend binary and build profile match across modes.

| Mode | Process runs | First attach, s | Additional four, s | Go metadata loads | Warm reference p50, ms | Warm tree CPU, s | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 2 | 2.84 | 4.27 | 10 | 82.7 | 1.02 | 671.8 |
| Peer confirmation with declarations | 2 | 2.82 | 2.50 | 6 | 93.4 | 1.10 | 758.4 |
| Retained shared gopls | 1 | 0.52 | 2.41 | — | 69.0 | 2.09 | 696.0 |
| Separate gopls processes | 1 | 0.48 | 2.01 | — | 45.6 | 1.47 | 1,255.1 |

The additional attachments improved by **35.1%** and **46.7%** in opposite process orders. Candidate warm p50 increased by **24.0%** and **4.2%**. The first indexed attachment still takes both package loads. Two pairs with uncontrolled host load and file cache are insufficient to attribute footprint or warm latency changes to the declaration observer. The product tree peaked at 166 sampled descriptors and the host retained at least 264,871 free slots.

The declaration verification cost grows with checksummed versions even when their packages are unused. A separate APFS component test filled the cache with two paths per version, ran both observations, and discarded one warm-up per inventory size. It recorded seven consecutive samples per size in one process. It did not run Go package loading or exercise the broker.

| Cached versions in the checksum inventory | Paths | Median time for both observations, ms | Range, ms |
| --- | ---: | ---: | ---: |
| 2 | 4 | 0.43 | 0.43–0.57 |
| 32 | 64 | 12.74 | 10.10–13.44 |
| 128 | 256 | 46.80 | 38.08–66.66 |
| 512 | 1,024 | 242.12 | 186.15–294.67 |

At 512 versions, the proof by itself costs about as much as the package load measured above on the smaller fixture. These separate measurements give the scan's scale and do not estimate the net effect on a large project.

Two further engine replays found inputs outside the supplemental declaration proof. When a checkout imports only a downloaded module's subpackage, the Go loader separately reads the module's extracted root `go.mod`. Changing only its Go version after the first load made ordinary Go report a newer-toolchain requirement. With a dotless import path already provided by the checkout, adding the same package under a disposable SDK's `src` made ordinary Go report an ambiguous import. The candidate attached after one load and reported current in both cases.

A narrow guard variant also observes extracted declarations and retains the second load for module-provided packages whose first import-path component has no dot. Both targeted replay cases then return the ordinary Go errors. Stable dotted imports still use one load, and the earlier lazy-versus-unpruned regressions still pass. The measurements in the tables above precede these guard changes.

Keep this approach experimental. Standard-library vendored imports in a modified SDK remain a separate provider case, and the supplemental proof only covers the two observations within attachment. It does not become an ongoing barrier witness. The scale test shows why a general replacement should identify the inputs actually needed by the loader instead of scanning the entire checksum inventory. The archive includes the exact supplemental patch, both added regressions and guards, the command and cardinality screens, and the product runs. [Raw observations, binary identities, and replay source](../research/performance-evidence/darwin-peer-worktree-metadata.json.gz)

##### Verifying the module files the Go loader actually reads

A local instrumented copy of Go 1.27.4 recorded open and directory-query outcomes through the standard library and captured digests of module declarations, checksums, and version files as the Go command read them. A compact mode retained those digests, directory open outcomes, and extraction marker probes. The build used an overlay and the originally installed SDK remained intact. All ten fixtures matched the ordinary Go process for exit status, stdout, and stderr. This tracer starts in the Go command's main function and covers the instrumented operations.

The large-checksum synthetic workload has 512 historical versions with populated cache metadata and no imported packages. Including those entries leaves the 200-package graph unchanged. The unpruned loader records five distinct module-cache file reads with either 2 or 514 versions in `go.sum`. The modern, lazily loaded graph records four reads out of the same inventory. It never consults the unused dependency's cached declaration. On the public goplsd checkout the loader reads 11 downloaded declarations out of 23 checksummed versions and records 44 distinct module-cache metadata observations, including other kinds of files.

| Loader workload | Order-balanced blocks | Ordinary Go, ms | Full trace, ms | Compact trace, ms | Median paired compact minus ordinary, ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| 200 packages, unpruned, 514 versions | 6 | 87.15 | 91.21 | 86.13 | -2.06 |
| 200 packages, lazy, 514 versions | 6 | 87.45 | 91.17 | 90.46 | 2.61 |
| Public goplsd checkout, 321 packages | 6 | 142.18 | 146.49 | 142.78 | 0.42 |

The compact trace keeps 1,418 of 8,038 events in the unpruned case. Host activity and OS file caches were uncontrolled in these elapsed-time samples. A separate verifier reads the observed files through the ordinary pinned inventory scanner and compares the digests with those emitted by Go. It also checks the observed missing paths. Ten samples per fixture put the unpruned 514-version case at **0.51 ms** for 8 paths, and the public checkout at **2.67 ms** for 57 paths. It rejects the removed cache declaration, the changed extracted declaration, and the newly created SDK provider directory. The lazy test remains valid with the unused declaration removed. Editing an unrelated historical file leaves the unpruned case valid.

One research-only broker combines the captured module input observations with the ordinary checkout validation and a pre-observed sibling external inventory. The first worktree still uses the two normal loads. Further matching worktrees use one audited Go load and verify its recorded inputs before sharing confirmation. Another arm uses the earlier full declaration sweep. The same pinned backend and matching Go profile were used for all five-worktree arms. Each process runs five saved-file clients and one editor with an unsaved overlay. All 40 timed saved-file references and editor results are checked. The selected graphs have 205 packages and all worktrees inherit 512 unused historical checksums.

| Mode | Process runs | First attach, s | Additional four, s | Go metadata loads | Warm reference p50, ms | Warm tree CPU, s | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 2 | 1.93 | 3.14 | 10 | 57.9 | 0.83 | 621.1 |
| Peer confirmation with full declaration sweep | 2 | 2.23 | 1.94 | 6 | 50.2 | 0.79 | 600.4 |
| Peer confirmation with loader observations | 2 | 2.05 | 1.51 | 6 | 49.3 | 0.76 | 635.3 |
| Retained shared gopls | 1 | 0.25 | 0.95 | — | 33.8 | 1.33 | 580.5 |
| Separate gopls processes | 1 | 0.26 | 0.98 | — | 20.7 | 1.03 | 1,359.4 |

Compared with the ordinary broker, the median paired change for the four additional attachments is **-47.1%** (-69.2% and -24.9%). The median paired change was **-23.2%** versus the full sweep (-29.8% and -16.6%). Warm p50 moved in opposite directions between paired blocks. The separate oracle run matched five fresh independent native sessions on their first answers after an equal-size, equal-mtime edit to the selected external module. The largest observed product tree used 182 descriptors and the host retained at least 266,456 free slots.

Independent review found a missing observation in this comparison. With a readable SDK directory already in place, the absence of a Go package depends on the directory entries. A race test adds the first `.go` file after the audited load in an owned SDK copy. The initial candidate attaches after one load and reports the result current. Ordinary Go rejects the resulting ambiguous import. The follow-up tracer records the SDK package lookup outcome itself. Its focused verifier checks for the same presence predicate and preserves the ordinary ambiguity error while the unchanged checkout still uses one load. The table above uses the initial trace. Two further reversed pairs measure the corrected audit and the same ordinary broker. Each direct gopls control below ran once in this series.

| Mode | First attach, s | Additional four, s | Go metadata loads | Warm reference p50, ms | Warm tree CPU, s | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 1.14 | 1.87 | 10 | 38.1 | 0.78 | 744.9 |
| Peer confirmation with SDK lookup outcomes | 1.12 | 1.08 | 6 | 39.7 | 0.76 | 718.9 |
| Retained shared gopls | 0.23 | 0.88 | — | 37.9 | 1.54 | 675.3 |
| Separate gopls processes | 0.24 | 0.88 | — | 24.3 | 1.32 | 1,177.9 |

The additional attachments improved **43.3%** and **41.2%** in opposite process orders, with a paired median of **42.3%**. The first attachment still uses two loads and remained slower than either direct control. Warm latency and footprint changed in opposite directions between pairs. The corrected process tree peaked at 158 sampled descriptors and all arms retained at least 266,637 free system slots.

The experiment supports replacing a blind checksum sweep with compact outcomes emitted by the loader. The current hooks do not establish completeness for all Go filesystem decisions or provide a proof retained by subsequent warm barriers. Production evaluation needs an explicit loader input contract, including directory and provider decisions, initialization, and a publication fence for those inputs. [Trace generator, verifier, product runs, and regression replay](../research/performance-evidence/darwin-go-loader-input-trace.json.gz)

##### Keeping loader input validation through publication and reconciliation

The loader-observation prototype verified the captured inputs during discovery. It discarded that proof before package analysis and publication. A race-enabled engine fixture removed the metadata-only cached declaration in the private inspector after package analysis. The old prototype published the candidate and reported it current. The first correction pins the observed files and retains their verification state per snapshot. This state can refer to checkout-local paths, so the existing sharing of external inventories stays independent. The engine rechecks the loader inputs after analysis and any private inspection, before making the generation visible. The same witness participates in live freshness and in reusable external observations. The fixture confirms rejection before publication, one metadata load for a stable peer attachment, and invalidation after publication.

Independent review found a separate transition where the first correction lost its witness. A new local package forced an ordinary two-load reconciliation. The original implementation discarded the prior witness along this path. Removing the declaration during the successor's private inspection again let a stale generation publish. The revised path renews the witness from an audited load for the previously witnessed checkout, including ordinary discovery after a topology change. A stable witnessed generation can still reuse retained metadata when the normal proof allows it. Failed renewal aborts the private proposal.

The second race test rejects late deletion during a graph change and verifies the stable two-load successor. Changing only the declaration's modification time preserves freshness. Rewriting the declaration with the same size and restoring its modification time invalidates it. A negative-path scan checks cancellation between paths. These observations cover the recorded loader inputs. The compatibility boundary for unobserved Go decisions and external local replacements still needs coverage.

The first publication correction was measured separately in two reversed three-arm blocks. A fresh five-session oracle matched all post-edit answers. The candidate kept six metadata loads, while warm p50 moved by +13.3% and -4.0% relative to the preceding trace candidate. The same source had a +60.7% and -1.3% paired change in additional attach time. First-attach time also varied despite keeping both ordinary loads, so this series does not isolate a latency cost for the fence. All samples are retained.

The full candidate was then measured in two reversed pairs against the ordinary broker. The public five-worktree fixture retains the same 205-package graph, 512 unused historical checksums, and an editor with an independent unsaved overlay. Each direct gopls control ran once. All arms used the pinned backend and matching Go profile.

| Mode | First attach, s | Additional four, s | Go metadata loads | Warm reference p50, ms | Warm tree CPU, s | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 1.18 | 1.92 | 10 | 39.1 | 0.72 | 712.7 |
| Peer confirmation with retained loader validation | 1.12 | 1.08 | 6 | 40.0 | 0.78 | 706.3 |
| Retained shared gopls | 0.24 | 0.88 | — | 35.9 | 1.30 | 583.4 |
| Separate gopls processes | 0.25 | 0.91 | — | 21.9 | 0.97 | 1,172.2 |

The four additional attachments improve by **43.7%** and **43.6%**. Warm p50 changes by +5.0% and -0.5%, while warm whole-tree CPU increases by 4.1% and 12.1%. Settled footprint moves in both directions. The full candidate peaked at 179 sampled descriptors and all arms retained at least 266,635 free slots. The first connection still runs both metadata loads without a peer. The high-variance footprint and warm results need more exact replication to support a product claim.

The implementation remains experimental. It preserves the proven attach saving through the tested publication and reconciliation boundaries. The production blockers include the complete input contract and the remaining gap to either native control on the initial connection. [Raw product results, test fixtures, and patches](../research/performance-evidence/darwin-go-loader-publication.json.gz)

##### Reusing warm compiler exports on the first attachment

Three separate trace processes with the ordinary broker measured the first saved-file attachment in the same 205-package mixed-editor workload. Median client time through the first correct reference answer was **1.20 s**. Package construction took **530 ms**, discovery took **485 ms**, and the readiness barrier took **32 ms**. Discovery includes the two Go metadata loads (**303 ms**) and the external inventory (**159 ms**). The indexed builder ran 204 type checks and parsed 1,163 files for the first attachment. Type checking took **312 ms** and parsing took **130 ms**. These measurements are nested spans. The two resolution calls together took a median of **113 ms**. The first client query after initialization took a median of **18 ms**.

In a separate 200-package component probe, eight order-balanced pairs compared ordinary metadata and the Go compiler export command after explicitly preparing the compiler cache. Their respective medians were **94.8 and 148.9 ms**. The initial compiler export command took **6.65 s** before these warm trials. On the same profile the dry run listed 199 existing exports from the warm cache and zero from an empty owned cache. This lets the broker try a warm cache without adding a compiler build to the critical path. [Go list documentation](https://pkg.go.dev/cmd/go#hdr-List_packages_or_modules)

The research implementation requests these archives in the existing second metadata load, after observing external files. It compares the ordinary package metadata and uses cached compiler exports only for external dependency-only packages. The file is opened under the selected cache, and its bytes are checked against the content hash in the cache filename. With a warm compiler cache, a race-enabled engine fixture verified identical definition and reference answers to the empty-cache source path. It used 197 archives, reducing type checks from **199 to 2** and parsing from **1,146 files to 2**.

Independent review found two correctness failures in the initial implementation. The first fixture briefly changed a dependency while Go calculated the compiler action, then restored the original source bytes and modification time. The ordinary source check rejected the restored program. The first prototype accepted an archive for the transient source and reported the result current. The revised candidate compares the Go 1.27.4 action's file hashes with the pinned source observation and checks the action prefix of the returned build ID before using the archive. It rejects the mismatched archive and returns the ordinary source error in the same fixture.

The second fixture uses a valid external package that imports a local facade whose private-method type requires source reconstruction. In the first implementation a later body edit failed because decoding the external archive created a partial facade identity before its direct source import. The revised candidate retains the source path for importers of source-only exports. The same successor succeeds. Both regressions and the stable warm and empty-cache cases passed under the native race detector.

In the initial unguarded comparison the first attachment fell from **1.40 to 0.84 s** in two reversed pairs. That series is retained separately. The following table measures the corrected action-check candidate in two new reversed pairs. The product arms use the same warm Go build cache, five saved-file clients, the 205-package graph, and one editor with an unsaved overlay. Each direct control ran once. The additional-attachment column sums checkouts two through five.

| Mode | First attach, s | Additional four, s | Type checks across five attaches | Warm reference p50, ms | Warm tree CPU, s | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Previous loader-witness prototype | 1.08 | 1.07 | 208 | 33.6 | 0.70 | 703.2 |
| Action-checked compiler exports | 0.83 | 1.08 | 11 | 36.8 | 0.72 | 667.2 |
| Retained shared gopls | 0.23 | 0.86 | — | 33.5 | 1.21 | 576.1 |
| Separate gopls processes | 0.24 | 0.92 | — | 23.3 | 1.22 | 1,075.1 |

The first attach improved **27.2%** and **19.9%**. Warm p50 increased **13.4%** and **5.8%**. Both product versions still used six metadata loads across the five attachments. The corrected candidate matched five fresh independent native sessions on their first answers after an equal-size, equal-mtime external edit. Its product tree peaked at 164 sampled descriptors, with at least 233,606 free system slots across the corrected series.

The tested improvement applies to an existing compiler cache. The component test confirms the empty-cache fallback and does not measure a full empty-cache product comparison. The compiler action check uses the diagnostic format of the pinned SDK, and archive selection still relies on the Go tool's build-cache mapping. Production needs broader action and format qualification. The discovery and first-answer gap to either native control is still visible. [Attribution, matched process samples, and regression replay](../research/performance-evidence/darwin-compiler-export-startup.json.gz)

##### Overlapping package graph confirmation and index construction

The second Go metadata load confirms the graph after the external inventory has
identified and observed dependency inputs. This prototype starts confirmation
and private index construction from the same inventory. It joins them before
publishing package artifacts or the snapshot. The manager still verifies the
checkout and external witness before serving. Only an observed attachment that
would run both metadata loads uses the new scheduling. Reconciliation follows
its existing order.

Five macOS arm64 APFS process pairs alternated launch order, using the attach
routing change from [PR #86](https://github.com/go-extras/goplsd/pull/86) as the
control. Each process used five real worktrees with the same 205-package closure,
five saved-file agents, one native editor with an independent unsaved overlay,
and a warm Go build cache. Each direct control ran once. Attachment time ends
at the first exact reference answer. The CPU column covers all five saved-file
attachments and excludes native editor startup. Settled footprint is the sum
of Apple physical footprints in the process tree at the settled observation.

| Mode | First attach, s | Additional four, s | Attach tree CPU, s | Warm reference p50, ms | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Sequential confirmation and construction | 1.100 | 1.697 | 8.22 | 36.7 | 628.9 |
| Overlapping confirmation and construction | 1.019 | 1.632 | 8.23 | 37.6 | 699.8 |
| Retained shared gopls | 0.224 | 0.986 | 4.23 | 30.4 | 645.2 |
| Separate gopls processes | 0.395 | 1.028 | 4.87 | 22.8 | 1,073.8 |

First attachment improved in all five pairs. The median paired change was
**−9.2%**, with individual changes from −15.8% to −1.2%. The four subsequent
attachments had a median paired change of −2.2% and improved in three pairs.
Both arms performed ten Go metadata loads and 208 type checks. Median paired
changes were +1.6% for attachment CPU, +4.5% for warm latency, +0.5% for settled
footprint, and −1.3% for peak sampled footprint. The two footprint measures
varied in both directions. The editor's first-answer latency, which is outside
the changed path, also varied between pairs. The series left at least 265,834
descriptors free and recorded a peak of 169 sampled product-tree descriptors.

A controlled race test held the confirming command, added a source file to
an external package, and then released the command. The new graph was rejected.
Cancellation during the same wait returned without publishing a snapshot or
retaining an artifact or build slot. Native editor and worktree isolation race
tests passed. A separate oracle confirmed all five first responses after an
equal-size, equal-mtime external edit against fresh independent gopls sessions.

The overlap remains experimental. It saves startup wall time on this workload
while performing the same work, and the first attachment is still 4.6 times as
long as in the direct shared control.

A separate component probe tested Go's built-in package metadata index on the
existing external-module fixture. Across 16 order-balanced pairs, the
uncached-metadata and cache-enabled commands produced identical bytes. Median
wall time was **81.9 vs. 31.5 ms**, and median child CPU was **192 vs. 53 ms**.
The Go build cache was warm in both arms. A separate controlled edit changed a
build tag while preserving file size and modification time. The cached load
still selected the file, and the fresh load correctly excluded it. This supports
testing the cache as provisional discovery with independent fresh confirmation.
Package selection that fails or disagrees would require fresh discovery.
The component result includes no broker or editor time. [Raw runs, probe, patch, and replay](../research/performance-evidence/darwin-overlapped-metadata-confirmation.json.gz)

##### Using cached Go metadata as a provisional graph

A follow-up changes the first observed-attachment load to allow Go's package
index. It still obtains the authoritative graph with the module index disabled
after inventory. The candidate must match every field in the fresh graph.
A failed or divergent candidate starts ordinary fresh discovery and drops its
private inventory. A focused race test first warms a stale build-tag entry, then
reproduces matching size and mtime and checks that the published answers exclude
the stale file. Native mixed-editor and worktree isolation tests also pass.

Three reversed macOS pairs on the same saved-file and editor workload measured
a lower attachment CPU in every pair. The first correct answer was slower in
two pairs. Both builds still ran ten metadata loads. The direct shared and
separate controls above belong to the separate overlap series.

| Mode | First attach, s | Additional four, s | Attach tree CPU, s | Warm reference p50, ms | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Two fresh metadata loads | 1.289 | 2.920 | 9.73 | 59.5 | 715.3 |
| Cached discovery with fresh confirmation | 1.583 | 2.687 | 8.59 | 61.7 | 649.5 |

The individual first-attachment changes were −18.6%, +35.4%, and +20.9%.
Attachment CPU changed by −13.8%, −11.7%, and −14.0%. The four subsequent
attachments improved in two of three pairs. Footprint changed in both
directions. The six runs left at least 265,795 descriptors free, with a peak
of 182 sampled descriptors across the product tree.

The CPU saving merits retaining the replay. The mixed latency and first-answer
regressions keep this variant experimental. The isolated timing probe does
not predict the combined attachment latency. [Raw product samples and stale-cache replay](../research/performance-evidence/darwin-provisional-go-index.json.gz)

##### Compiler exports without a modified Go metadata loader

This variant adds only compiler export reuse to the ordinary attachment code
from #86. Both builds use the same unmodified Go SDK, and each starts ten Go
metadata loads. The candidate confirms the first checkout's graph after
inventory, checks the compiler action against pinned source hashes, and binds
each imported archive to its embedded build ID and full content hash. It uses
the archive only for an external dependency without source-only imports.
Missing archives keep the source path. Neither build compiles missing packages
as part of discovery.

Five order-balanced pairs used five saved-file worktrees with 205 packages
each, one native editor with an unsaved overlay, explicit registration, and a
warm Go build cache. Both direct modes use the same backend and each ran once.
All six live clients remained connected during the warm window. CPU covers
the five agent attachments and excludes editor setup. Memory uses sampled
Apple physical footprint.

| Mode | First saved answer, s | Additional four, s | Attach tree CPU, s | Warm reference p50, ms | Settled tree, MiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd from #86 | 2.351 | 3.285 | 10.10 | 61.1 | 608.9 |
| Verified compiler archives | 1.233 | 3.480 | 9.10 | 58.8 | 612.3 |
| Retained shared gopls | 0.294 | 1.474 | 5.62 | 39.7 | 590.3 |
| Separate gopls processes | 0.563 | 1.669 | 5.97 | 28.5 | 981.4 |

Type checks fell from **208 to 11 in all five pairs**. Attach CPU fell in all
five pairs (median paired change **−9.9%**, range −12.6% to −1.0%). First saved
answer improved in four pairs (−61.7% to +0.4%, median paired change −49.7%).
Cold response times varied substantially across launches. Four later
attachments, warm latency, and settled tree footprint each moved in both
directions. The broker component went from 66.7 to 42.0 MiB and improved
in four pairs, with a median paired change of −40.5%. The candidate's native
editor backend alone had a median footprint of 515.1 MiB. The whole tree
measurement includes that backend, its children, and the launchers.

In the race-enabled warm/empty cache check, 197 compiler archives reduced type
checks from 199 to 2 and parsed files from 1,146 to 2 while preserving exact
definition and reference results. The transient-source and source-only
dependency regressions also pass on the unmodified SDK. Separately, the
negative control accepted an intact archive from a different build of the
same package. Matching the archive's embedded build ID against the selected
action rejects that archive and still accepts the exact one. A live oracle
compared the first responses after a dependency edit with preserved size and
mtime against five fresh independent native gopls sessions. All replies
matched.

The product comparison qualifies one warm-cache profile. It establishes a
CPU and construction-work saving, and leaves whole-tree memory, cold-cache
product latency, and the gap to the direct controls open. The product series
left at least 265,713 free system descriptors and peaked at 181 sampled
product-tree descriptors. [Paired product results, source diff, and four race replays](../research/performance-evidence/darwin-isolated-compiler-exports.json.gz)

##### Compiler input changes during cache production

Independent review identified a difference between the bytes that Go hashes
for the build action and the bytes that its compiler later opens. A controlled
race test reproduces it with an unmodified compiler and an owned build cache.
The tool wrapper forwards the ordinary compiler version and schedules a source
edit after action hashing. The compiler reads the changed file, and the fixture
restores the original source before goplsd starts. The content hash and
embedded build ID both validate on the resulting archive.

Two consumers expose both effects. The ordinary source path accepts the
program that matches the restored source, and the experimental path rejects it.
For a separate consumer that matches only the temporary source, ordinary
checking returns an error, and the experimental path publishes an index. An
error-triggered source retry could address the first case. Publication in the
second case would still require evidence tying the archive to the bytes the
compiler actually consumed. Leave this compiler-cache path out of production.

Before that finding, one screening process per arm extended the same mixed
workload to ten active saved-file worktrees and one native editor. Every process
served 80 verified warm queries. Both indexed arms returned the expected first
answers after the selected external edit. These controls are single
observations under extended limits with a 224-descriptor cap per process.

| Mode | First saved answer, ms | Warm reference p50, ms | Attach tree CPU, s | Settled tree, MiB |
| --- | ---: | ---: | ---: | ---: |
| Ordinary goplsd from #86 | 1,297 | 39.6 | 13.55 | 741.8 |
| Compiler archive experiment | 1,878 | 85.0 | 15.83 | 663.5 |
| Retained shared gopls | 239 | 143.4 | 7.68 | 568.7 |
| Separate gopls processes | 306 | 32.2 | 8.22 | 1,560.7 |

Ordinary goplsd used about half the physical footprint of separate gopls in
this screen and exceeded shared gopls. The varied startup and warm timings
need paired replication and the scale fixture does not exercise the 10-to-11
transition. [Native race replay and raw ten-worktree screen](../research/performance-evidence/darwin-compiler-provenance-and-ten-worktrees.json.gz)

##### Agent-only fanout from one commit

Ten agents use one main checkout and nine linked Git worktrees. Each linked
checkout changes a small source file from the common commit. All ten agents
remain active during eight concurrent rounds of reference queries. The driver
then creates an eleventh linked worktree from the common commit and waits for
its first correct answer while each existing agent issues one additional
reference query. No editor or editor backend is present. The indexed broker
reports zero native sessions, ten live snapshots before the append, and eleven
after it. Direct controls use the same backend over LSP with the corresponding
reference scopes. The independent control ran once. Five broker/shared pairs
reverse order. The Go build cache is warm, broker limits are extended, and
the host is macOS arm64 APFS.

| Mode | First correct answer, ms | Warm p50, ms | Tree footprint at ten, MiB | 10-to-11 plus existing calls, ms | 10-to-11 tree CPU, s |
| --- | ---: | ---: | ---: | ---: | ---: |
| Shared goplsd index | 1,231 | 108.6 | 108.1 | 754.0 | 1.85 |
| Retained shared gopls | 677 | 55.3 | 256.9 | 304.5 | 0.92 |
| Separate gopls processes | 428 | 31.7 | 1,204.6 | 268.5 | 0.73 |

At ten worktrees, the indexed process tree used **58.3% less physical
footprint** than shared gopls by paired median. All five pairs improved,
with changes between −54.8% and −61.5%. All five indexed appends reused
**205 package artifacts** and performed **zero additional type checks**.
The indexed arm still performed **two extra Go metadata loads** per append.
The combined append window took longer and used more CPU in all five pairs.
Warm latency improved in one pair. Whole-tree CPU for the 80 warm requests
was 4.17 s for the indexed broker, 2.29 s for retained shared gopls, and 2.56 s
for separate gopls.

The append wall time includes checkout creation, the original clients' fixed
burst and the new agent. Process-tree CPU excludes the harness and its Git
checkout creation process. The steady footprint is one Apple physical-footprint
sample at a fixed half-second settle point before the warm burst. These are
reference-query measurements. They leave the cost of diagnostics, unsupported
indexed operations, and a native keeper fallback open.

Two separate single-pair screens add a local package that imports the
edited package. A body-only edit changed reference membership and reused
205 of 206 package artifacts. An exported type change reused 204 artifacts
and rechecked the edited package and its importer. Both controls returned
the expected references for the edited symbol.

| Eleventh worktree change | Indexed type checks | Indexed package hits | Indexed append, ms | Shared append, ms |
| --- | ---: | ---: | ---: | ---: |
| Function body | 1 | 205 | 712.2 | 273.6 |
| Exported return type | 2 | 204 | 1,260.5 | 281.2 |

The four changed-worktree processes are single observations without a
latency qualification claim. A setup attempt with an invalid import alias was
discarded before timing and corrected. Across timed processes, at least
265,505 system descriptors stayed free. The peak of 366 is a whole-tree
sample across multiple processes subject to individual limits.

The cached package payloads already avoid rebuilding an identical sibling.
The remaining work for an identical admission is Go discovery, inventory and
verification. Reusing the base graph must account for the selected build
profile, dependency declarations and possible competing package providers.
A commit ID identifies the starting tree, while working-tree edits and build
inputs determine whether reuse remains valid. [Raw runs, both drivers, and replay](../research/performance-evidence/darwin-agent-only-worktree-fanout.json.gz)

##### Reusing loader evidence during agent-only worktree admission

This comparison ports the retained loader-witness prototype to the exact
broker base used by the agent-only fanout experiment. The candidate runs an
audited Go load when a live peer has a matching projected graph and external
scope. It checks the loader's observed metadata inputs before publication
and on later freshness checks. The first worktree still runs two loads. Both
broker arms use true Git discovery and keep zero native backend sessions.

Five order-balanced pairs use ten live agents on a 205-package graph and
append an eleventh linked worktree from the common commit. All processes
verify 80 warm reference answers, one additional query from each existing
agent during admission, and the new agent's first answer. The same pinned
SDK, backend, warm compiler cache, and extended broker limits apply across
arms. The direct shared and independent controls each ran once.

| Mode | First correct answer, ms | Additional nine, s | Warm p50, ms | Ten-client tree, MiB | 10-to-11 plus existing calls, ms | 10-to-11 CPU, s |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 1,218 | 5.975 | 95.3 | 107.8 | 707.0 | 1.82 |
| Retained loader witness | 1,201 | 4.140 | 92.6 | 105.8 | 506.5 | 1.31 |
| Retained shared gopls | 475 | 1.765 | 62.4 | 257.4 | 302.7 | 0.96 |
| Separate gopls processes | 501 | 2.360 | 38.8 | 1,299.9 | 269.2 | 0.74 |

In every pair the ten initial worktrees used **20 versus 11 Go metadata
loads**, and the eleventh used **two versus one**. Both builds reused all
205 package artifacts for the identical append and performed no new type
checks. The nine later attachments improved **30.6%** by paired median.
The complete append improved **28.2%** and its process-tree CPU improved
**28.0%**. Each of these results held in all five pairs. Warm latency and
warm CPU moved in both directions. The full append includes the fixed burst
of existing queries. The CPU column covers the product process tree and
does not include the separate harness Git process.

Both race-enabled regressions passed on the same candidate. A late missing
module declaration prevents publication, and a topology-changing successor
renews the witness even when ordinary two-load discovery is needed. A
timestamp-only change stays current, while an equal-size change with restored
mtime invalidates the successor.

Two single-run-per-mode screens also append a checkout containing either a
function body change or a public return-type change. The references for the
edited symbol match in all arms. The candidate uses one Go load for each
append and rechecks one package for the body edit or two for the API change.

| Appended edit | Ordinary goplsd, ms | Candidate, ms | Shared gopls, ms | CPU above one ten-only burst, ordinary / candidate / shared, s |
| --- | ---: | ---: | ---: | ---: |
| Function body | 703.9 | 493.2 | 254.5 | 1.335 / 0.809 / 0.580 |
| Public return type | 703.8 | 505.5 | 246.1 | 1.342 / 0.850 / 0.561 |

The CPU values subtract an immediately preceding ten-only burst of the same
ten calls in each process. They are an attribution screen, with one control
burst per process. They leave the matched independent ten-only qualification
open. Across all timed runs, the system retained at least 265,714 free
descriptors and the peak sampled product tree used 338 descriptors across
its individually capped processes.

In the five identical-branch pairs, the counters from the end of ten-agent
startup through the append record 91 checkout inventory scans in every
broker process. External observations number 38 for the ordinary broker and
39 for the candidate, with zero rehashed external bytes in either arm. This
places a separate cost outside package graph construction.

The candidate remains experimental. It uses a locally audited Go command,
and the audit has incomplete coverage of loader inputs across arbitrary Go
SDKs and workspace layouts. The current trace establishes improved
admission with the tested profile. The direct shared control still has lower
latency and CPU. [Raw pairs, source delta, drivers, and race replay](../research/performance-evidence/darwin-agent-only-peer-loader-witness.json.gz)

##### Removing Git subprocesses from the ten-agent warm path

The headless agent-only trace above was repeated on the exact `2486c67`
broker base. Ten active clients used ten linked worktrees from one commit and
the same 205-package graph. The instrumented ordinary broker attributed a
median **62.49 ms** of a **91.80 ms** checked call to the two Git routing
commands. The SDK proof took 0.14 ms, the module proof took 0.05 ms, and the
semantic lookup took 0.09 ms. Waiting for and executing the external proof
took 11.37 and 19.09 ms. These are nested stages from one diagnostic process,
not values added to the uninstrumented comparison below.

The candidate extends the earlier fixture-only pure-Go projection. It reads
the reciprocal primary and linked-worktree markers, checks the complete
bounded registry, preserves physical checkout incarnation and nested
exclusions, and runs the projection twice before accepting it. It now also
requires the primary `HEAD`, object and reference directories, and every
linked `HEAD`. Those checks close the three structural holes that caused the
earlier reader to accept a repository rejected by the system Git. An
unsupported config, lock, alias, missing marker, changed directory identity,
or ambiguous layout still delegates to the existing Git path.

Five fresh pairs alternated the ordinary and candidate brokers. Every process
attached ten agents, verified 80 warm reference answers, created an eleventh
linked worktree from the common commit while all ten existing agents queried,
and verified the new agent's first answer. Both builds used the same SDK,
backend, module cache, source tree, 224-descriptor per-process ceiling, and
resource guard. No editor or native backend session was present.

| Mode | Runs | First correct answer, ms | Additional nine, s | Warm p50, ms | Warm p95, ms | Warm tree CPU, s | Steady tree, MiB | 10-to-11 plus existing calls, ms | 10-to-11 CPU, s |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 5 | 1,169.5 | 5.710 | 83.9 | 116.7 | 3.572 | 107.4 | 666.7 | 1.718 |
| Pure-Go routing candidate | 5 | 1,079.8 | 4.907 | 40.6 | 71.1 | 1.274 | 116.2 | 570.6 | 1.399 |
| Retained shared gopls | 1 separate control | 475.1 | 1.765 | 62.4 | 92.1 | 2.209 | 257.4 | 302.7 | 0.960 |
| Separate gopls processes | 1 separate control | 501.2 | 2.360 | 38.8 | 64.1 | 2.370 | 1,299.9 | 269.2 | 0.741 |

The broker p50 and p95 cells are medians of the five fresh-process values.
Within the five pairs, warm p50 improved **52.9%**, p95 improved **38.9%**,
and whole-tree CPU improved **64.3%**. All three decreased in 5/5 pairs. The
complete append improved 13.5% and its CPU improved 18.0%, also in 5/5 pairs.
The first answer improved 7.1% in 4/5 pairs and the following nine attachments
improved 13.1% in 5/5 pairs. Steady footprint moved in both directions and was
3.6% higher by paired median. Every settled broker process used 169 file
descriptors.

The counted screen recorded 90 in-process warm routes across the timed burst
and the existing-agent append burst with **zero Git child launches** in that
window. Initial discovery and the new agent's attachment still used the
system Git. The candidate's warm p50 was 4.7% above the separately measured
independent control while using 46% less warm CPU and 91% less steady memory.
It was lower than the retained shared control on warm latency, CPU, and
memory. The direct controls are unchanged one-process observations from the
preceding exact workload, not members of the new paired series.

The focused Git topology, replacement, stale-record, nested-boundary, and
structural refusal tests passed twice. Three broader workspace fixtures failed
under the offline test environment in both the candidate and untouched base,
so this round does not claim a full workspace-package pass.

**Decision.** Advance this as the leading warm-routing implementation, while
keeping the present code research-only. The timed reader is still enabled by
the disposable driver's exact root and pristine config. Production eligibility
must be derived from an authoritative initial Git result, preserve supported
user and system configuration, expose fallback reasons, and cover concurrent
topology replacement before the ordinary build can select it. Startup remains
the next dominant product gap. The first client and worktree admission are
still about two times slower than either direct control.

[Raw pairs, trace rows, binary hashes, source deltas, and replay driver](../research/performance-evidence/darwin-agent-only-pure-go-routing.json.gz).

#### Closing unused shallow roots during a full scan

A broader mixed-worktree fixture adds real standard-library package graphs to the public workload. Five saved-file clients and one editor remain live. The five dependency closures contain 69, 195, 195, 205 and 205 Go packages, including the fixture package. The 205-package closure covers their union. The three distinct closures together account for 469 package memberships.

The original full scanner opened all pinned package directories at once. At a per-process limit of 224 descriptors it reached `EMFILE` while opening `go.mod` during indexed MCP initialization. A controlled subprocess regression reproduced the same failure with 288 shallow roots at a limit of 128. The new path opens each independently verified shallow-only directory when it is visited and closes it after reading. Roots that also anchor a deep, explicit-file, identity or provider scope keep their normal lifetime. On APFS, the final implementation captures the directory incarnation while pinning its original descriptor. It compares creation time and file identity at the scoped open and before publication. A direct path check and a stable APFS incarnation witness are both required to shorten the descriptor lifetime. Other filesystems keep the pinned handle for the duration of the scan. [APFS object identifiers](https://developer.apple.com/support/downloads/Apple-File-System-Reference.pdf)

| Mode and per-process descriptor cap | Warm result, ms | Whole-tree CPU for 48 calls, s | Settled physical footprint, MiB | Retained external inventories |
|---|---:|---:|---:|---:|
| Current scanner, 640, diverse closure, two runs | 78.6 | 2.273 | 630.1 | 3 |
| Bounded scanner, 640, diverse closure, two runs | 85.3 | 2.310 | 630.6 | 3 |
| Bounded scanner, 224, diverse closure, two runs | 64.4 | 2.368 | 718.1 | 3 |
| Bounded scanner, 224, same closure, two runs | 91.2 | 1.074 | 688.3 | 1 |
| Retained shared gopls, 224, diverse closure, one run | 82.5 | 1.634 | 653.7 | — |
| Separate gopls processes, 224, diverse closure, one planned run | Deferred | — | — | — |

These full-client rows measured the initial lifetime change at `ca88511`. On that revision the fixed scanner served all five indexed clients at 224, including their first exact replies after a same-size, same-mtime edit to an external module. An additional process checked those replies using five fresh independent gopls sessions. Each timing process verified 40 exact saved results and eight editor results with an unsaved overlay. With the 640 cap on both builds, warm latency and CPU moved in opposite directions between pairs. The product change addresses admission at a bounded descriptor limit. The warm values do not demonstrate a repeatable speedup. Following review, the scanner also checks the captured creation-time incarnation at both opens. The final code passed the low-limit regression and a separate mismatch test with the same device and inode under the race detector.

The same-closure workload retained **one external inventory with 3,670 files** and ran **16 external observations** in each timed process. The diverse closure workload retained **three inventories with 9,555 files** and ran **40 external observations** in each timed process. Both workloads used one semantic index group. The observations represent the independent per-scope scans performed during the same fixed number of calls. Changing import graphs also changes the amount of work per scan and when each scope becomes eligible, so the two closure shapes do not isolate a scheduler effect.

The direct gopls rows use the same fixture and backend in separate processes. The guard checks system-wide file-descriptor headroom before starting a process. A deferred row records an unstarted sample. The samples do not establish parity or superiority over the native modes.

[Raw rows, source harnesses and reproduction](../research/performance-evidence/darwin-shallow-scan-descriptors.json.gz). SDK, backend, source pin, flags and process order are in the archive or the preceding fixed-root replay. Run `timing.py --registration explicit --scope-pattern diverse --fd-limit 640` for the shared-limit comparison. Use `--scope-pattern same` for the identical closure shape. Select the corresponding broker or native `--mode` and cap for each label. Run `oracle.py` with the fixed broker at 224 for the separate independent edit checks.

#### Combining Apple Git setup and the worktree roster

One system Git process can identify its common directory and enumerate registered worktrees. On an ordinary physical primary checkout, goplsd recognizes Git's exact setup record, then applies the regular NUL-safe roster parser. It checks the common directory's identity on either side of enumeration and runs Git again to verify each selected checkout. A linked registration, alternate Git executable or unrecognized trace uses ordinary discovery. If Git omits the trace, later calls on the same resolver skip the probe. Ordinary discovery invokes Git for the common directory, roster and selected membership. The warm binding test counted two Git commands on the qualifying layout and verified that repeated calls after a missing setup record used the original three. Redirecting a linked worktree after enumeration still invalidated the binding. [Git's setup trace](https://git-scm.com/docs/git#Documentation/git.txt-GITTRACESETUP)

The control is merged master `222bbbd8`. The candidate is `f8525060`. Both ordinary Go binaries used CGO disabled and the same Apple Git launcher, Go SDK and private backend. Five alternating pairs ran on the public 69-package fixture, with five divergent worktrees, five saved-file clients and one editor holding an unsaved overlay. Each process served 40 saved-file calls and eight editor calls in the timed window. All 400 timed saved calls matched their checkout-specific URI and ranges. Each process also checked the first five answers after an equal-size, equal-mtime edit to an external module. In a separate candidate run all five post-edit results matched independent fresh gopls sessions.

| Metric | Master, median [range] | Combined probe, median [range] | Median paired change | Pairs lower |
|---|---:|---:|---:|---:|
| Warm saved references, ms | 245.4 [164.2–284.7] | 146.1 [129.3–167.9] | -37.3% | 5/5 |
| Slowest agent per round, ms | 257.9 [180.9–311.6] | 159.1 [134.9–176.5] | -35.5% | 5/5 |
| Whole-tree CPU for 48 calls, s | 3.111 [3.053–3.241] | 2.344 [2.284–2.473] | -23.7% | 5/5 |
| Settled physical footprint, MiB | 332.3 [319.0–560.6] | 320.1 [305.6–412.5] | -1.5% | 4/5 |
| Settled descriptors, FDs | 116 [116–116] | 116 [116–117] | +0.0% | 0/5 |

Each arm's latency cell summarizes five process medians. The paired percentage is the median of changes within the five blocks. CPU includes the product tree and reaped child processes over the 48 calls. Footprint is the settled Darwin physical footprint of the product tree. Background activity and the OS cache were uncontrolled. Earlier independent gopls used 4.3 ms, 0.112 CPU-s and 615.6 MiB. Earlier retained shared gopls used 3.5 ms, 0.110 CPU-s and 315.0 MiB on the same fixture and backend. The two direct controls were measured separately. The candidate still launches Git for every eligible request and verifies checkout and external sources.

The [raw observations and runnable drivers](../research/performance-evidence/darwin-git-roster-setup.json.gz) include the order, binary hashes, first post-edit samples, all independent-oracle samples and the superseded four-pair screen. To replay, extract `sources` into one directory and build both revisions with `CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags '-s -w' -o "$BROKER" ./cmd/goplsd`. Use Go 1.27.4 and the pinned private backend with its sibling manifest. Prepare `golang.org/x/mod@v0.41.0` in the module cache, put the system Git first on `PATH`, and set the Go caches and temporary directory to the study storage. Run the following in a fresh process for each label in `order`, selecting the corresponding broker. Use `oracle.py` once for the candidate's independent post-edit checks.

```sh
python3 timing.py --repo "$REPO" --go "$GO" --mode indexed-mcp --broker "$BROKER" \
  --backend "$BACKEND" --sampler . --out "$OUT/$LABEL.json"
```

#### How much does the macOS Git launcher cost?

Five pairs of fresh processes used the ordinary CGO-disabled broker from `cfd96f8` and the same backend. During setup both arms used the system Git. For the product process tree, each arm received its own directory on `PATH` containing a single `git` symlink. One pointed to `/usr/bin/git` and the other to the executable returned by `/usr/bin/xcrun --find git`. Both reported git version 2.54.0 (Apple Git-157). The standard broker resolves symlinks before running the Git commands. The comparison measures this choice end to end, including child processes. It does not isolate a specific launcher syscall.

Each process served five divergent saved-file clients and one editor with an unsaved overlay. Timing covered eight rounds of five concurrent saved references plus an editor query per round. Each saved result had to be fresh and complete. All 400 timed saved calls matched their checkout-specific reference spans. Each process also checked the first result in all five checkouts after an external dependency edit preserving size and modification time. In two separate runs the five post-edit results in each arm agreed with five fresh independent gopls sessions. The editor overlay stayed off disk in all ten timed runs. On eight disposable Git layouts the two executables also returned identical stdout and exit codes for all 40 discovery probes, including a repaired worktree, a redirected linked worktree, a bare repository and a name containing a newline.

| Metric | System launcher, median [range] | Selected Git, median [range] | Median paired change | Pairs lower |
|---|---:|---:|---:|---:|
| Warm saved references, ms | 170.2 [165.9–201.2] | 136.0 [116.7–176.9] | -18.0% | 4/5 |
| Slowest agent per round, ms | 190.8 [167.2–214.1] | 142.6 [134.5–188.8] | -20.9% | 4/5 |
| Whole-tree CPU for 48 calls, s | 3.225 [3.107–3.306] | 2.209 [2.059–2.310] | -31.5% | 5/5 |
| Settled physical footprint, MiB | 335.3 [311.1–553.3] | 331.3 [309.6–416.2] | +1.3% | 2/5 |
| Settled open descriptors, FDs | 116 [116–116] | 116 [116–116] | +0.0% | 0/5 |

Timing cells summarize five process medians per arm. The CPU window includes all 48 calls and reaped child CPU. The arm that ran first alternated between pairs. Memory and descriptors were sampled in the settled product tree. The filesystem cache and background host load were uncontrolled. In the preceding series on the same fixture and backend, warm references took 4.3 ms with independent gopls and 3.5 ms with a retained shared gopls. Those controls ran separately.

Both arms still query Git for worktree membership. An explicitly selected toolchain executable can reduce CPU on this Mac while keeping full Git semantics for that toolchain. Pinning its absolute path is an operational choice. It can outlive a developer-directory switch or become invalid after an Xcode update. The comparison covers one installed Git version. It supplies no basis for silently rewriting the user's Git selection. Guarded in-process routing remains the candidate for eliminating the launches themselves.

The [raw samples, binary identities and runnable drivers](../research/performance-evidence/darwin-apple-git-launcher.json.gz) include both the timed and independent-oracle runs. Extract the `sources` dictionary into one directory. At the revision above, build the ordinary Darwin arm64 broker with `CGO_ENABLED=0` and `go build -p 2 -trimpath -buildvcs=false -ldflags '-s -w' -o "$BROKER" ./cmd/goplsd`. The rebuild matched the measured broker byte for byte. Supply the pinned backend with its sibling manifest and a module cache containing `golang.org/x/mod@v0.41.0`. Set `GOCACHE`, `GOMODCACHE` and `TMPDIR` to the study storage. Run both series and the layout checks from the extracted directory.

```sh
python3 pair.py --driver timing.py --out "$OUT/timed" --repo "$REPO" --go "$GO" \
  --broker "$BROKER" --backend "$BACKEND" --sampler .
python3 pair.py --driver checked.py --out "$OUT/checked" --repo "$REPO" --go "$GO" \
  --broker "$BROKER" --backend "$BACKEND" --sampler . --pairs 1
python3 binding.py
```

#### Git configuration and warm worktree membership

**Distribution decision.** Further differential testing found four retained bindings that the static native Git package accepted after fresh resolution with Apple Git 2.54.0 rejected them. Each test first established a valid linked binding and then compared its next warm revalidation with full resolution in the same disposable repository. Three cases returned `unavailable_root` through the CLI. They involved a difference in XDG configuration lookup, an unsupported repository format version overridden by an include, and an unsupported object format overridden by an include. In the fourth case, a lock description took the porcelain roster over the existing command-output limit and the CLI returned `backend_failure`. The timing and the earlier 15-case table below describe their original fixtures. Keep routing.2 as a research artifact. Ordinary packages use the configured Git executable. [Differential findings](https://github.com/go-extras/goplsd/pull/79#issuecomment-7353249219)

The previous static native Git candidate accepted an existing indexed binding after a linked worktree's `core.worktree` was redirected to another directory. Fresh resolution through the system Git CLI rejected the binding. The native library had enumerated the linked directory without reproducing Git's per-worktree configuration semantics. Git documents how `extensions.worktreeConfig` changes the interpretation of both common and worktree-specific configuration. [Git worktree configuration](https://git-scm.com/docs/git-worktree#_configuration_file)

The [additional native routing patch](../research/goplsd-patches/darwin-libgit2-worktree-config.patch) requires the extension key to be absent in each opened repository. An intermediate guard accepted an effective false value. It still returned the wrong binding when a direct true in the common config was followed by an included false. The final guard also delegates an explicit false, an invalid value or an indeterminate read to the configured Git CLI. Each repository object is fresh. Failure to open or qualify any member sends the whole routing decision through the configured CLI. Ordinary builds already use that CLI path. Both the direct and late-include redirections returned the same error code as fresh resolution in two race-detector executions each. Fifteen CLI/native comparisons used independent disposable homes and repositories on git version 2.54.0 (Apple Git-157).

| Configuration or topology | Previous routing | Effective Boolean guard | Final guard |
|---|---|---|---|
| User name and ordinary alias | match | match | match |
| Global include sets core.bare | match | match | match |
| Conditional include by Git directory | match | match | match |
| Conditional include by branch | fallback | fallback | fallback |
| Malformed global config | fallback | fallback | fallback |
| Different XDG and CLI config environment | match | match | match |
| Common core.worktree redirects the checkout | fallback | fallback | fallback |
| Linked worktree overrides core.worktree | disagreed | fallback | fallback |
| Relative worktree registry paths | match | match | match |
| Replacement directory with restored .git pointer | match | match | match |
| Moved worktree after git worktree repair | match | match | match |
| Registration through a symlink | match | match | match |
| Registration from a linked worktree | match | match | match |
| Direct extension true, later included false | disagreed | disagreed | fallback |
| Extension explicitly disabled | match | match | fallback |

The built-in reader that ordinary packages use now accepts the direct extension when no `config.worktree` file exists for the primary or the selected checkout. It keeps the content of the common config in its proof and still declines an include in that file.

A match means the projected roots, administration directories, availability, IDs and generations agree in that fixture. Fallback means the native path declined the observation. Configuration files from the developer's account were excluded. The comparison covers the configurations shown above.

| Metric on the ordinary five-worktree layout | Previous native candidate | Guarded native candidate | Median paired change | Pairs lower |
|---|---:|---:|---:|---:|
| Warm saved-file call, ms | 53.4 | 56.4 | +4.4% | 2/5 |
| Whole-tree CPU for 48 calls, s | 0.666 | 0.622 | -3.0% | 4/5 |
| Settled physical footprint, MiB | 402.0 | 305.9 | -23.8% | 4/5 |

All five processes per arm had a live editor and five divergent saved clients. The ordinary layout had no worktree configuration extension key. A clean standalone build reproduced the timed guarded broker byte for byte. Release tooling verified and extracted a local arm64 research ZIP. The extracted binaries also passed the five-worktree editor, external edit and independent gopls checks. The unsigned research ZIP records the underlying master checkout `630c2d5`; it includes the split-directory patch equivalent to `cfd96f8` and the three routing patches. There is no release tag. The separate guarded trace served 40 native routing calls with zero Git children in the warm window. Its five post-edit results also matched five independent fresh backend sessions. The synthetic dependency, backend, Go build profile and concurrent load match the four-arm comparison above. The guard is needed for correctness. Latency moved in both directions across pairs, and the sampled footprint varied between fresh processes. This series does not establish a performance or memory benefit from the guard itself.

The [raw observations and additional Git tests](../research/performance-evidence/darwin-native-worktree-config.json.gz) supply request samples, exact hashes, order and configuration verdicts. For replay, follow the static build instructions above at `cfd96f8` with the two earlier Git patches and the additional worktree configuration patch. Run the new `TestStudyLinkedWorktreeConfigRevalidation` test with `-race -tags goplsd_libgit2_study`. To package the qualified binary from the replay checkout, extract `study-release.patch` from the preceding packaging archive and apply it in `NEW_OUTPUT_DIR/static/broker`. Run the repository release build with `--version v0.0.0-routing.2 --allow-dirty --native-git-study NEW_OUTPUT_DIR/static --backend BACKEND --output NEW_OUTPUT_DIR/package`. Supply the pinned backend build directory with its adjacent manifest and upstream license. Verify and extract the ZIP with the release commands above. The archive also contains a standalone `replay.sh`. With the pinned libgit2 source tarball and a fresh output directory, run `sh replay.sh REPORT_DIR LIBGIT2_TARBALL NEW_OUTPUT_DIR` to build both brokers and run the live binding tests. The supplementary Go test is stored as `configCorpusTest` in the archive. Place it in `internal/workspace/config_corpus_study_test.go`, compile the opt-in workspace tests and start one test process per `configCorpus` key, setting `STUDY_ROUTING_CASE` to that key. The original native candidate disagreed with the CLI in two cases. The final candidate matched nine cases directly and delegated six to the CLI. The archive preserves the intermediate Boolean-guard timing pairs under `gitB/gitQ`, and the final reported pairs under `strictB/strictQ`. The regular five-worktree trials use `timing.py` from the reader-timeline archive.

#### How often can one file determine the reference set?

The research executable reads current Go source and recognizes unambiguous uses of a variable introduced by a short declaration in a block. It rejects ambiguous literal keys, shadowing, repeated short declarations and mapped source positions. It returns a definition and UTF-16 references for eligible positions. The census independently type-checks each selected package and compares the declaration object, identity of every use, and total use count with the syntax result. This comparison assumes a well-typed, selected file.

| Corpus | Selected packages / files | Eligible variables / explicit short variables | Eligible positions / all their positions | Incorrect accepted groups |
| --- | ---: | ---: | ---: | ---: |
| Public goplsd at `4684699` | 26 / 127 | 2,043 / 4,517 (45.2%) | 7,888 / 16,704 (47.2%) | 0 |
| Large frozen checkout | 828 / 3,025 | 30,957 / 63,995 (48.4%) | 111,904 / 228,329 (49.0%) | 0 |

The denominator counts new named variables in short assignments and range declarations. Type-switch case variables are implicit and excluded. Positions include the declaration. These are counts of source constructs. A client workload can have a different query distribution.

On the exact two frozen query points, both process orders returned the three independent gopls reference ranges and the definition for the local variable, and both refused the exported function. Each process repeated these same two locations twelve times. This oracle was originally obtained in smoke mode. The replay verifies the custom fixture manifest, prepared worktree revisions, mutations and clean state, and hashes of the same Go and backend binaries.

| Component on warm files, median and range (ms) | Exported query | Local query |
| --- | ---: | ---: |
| Read source, parse, classify and construct positions | 0.015 (0.014–0.115) | 0.019 (0.016–0.030) |
| Find selected files inside a known package directory with `go/build.ImportDir` | 0.120 (0.109–0.434) | 0.871 (0.823–4.695) |
| Start `go list -find` and decode the selected files | 61.135 (58.942–90.064) | 18.914 (18.004–45.672) |

The component timers exclude MCP transport, routing, graph health and synchronization with concurrent edits. The two selection stages ran in opposite orders in fresh controllers. The prior client-level comparisons on the local point remain **158.5 ms** for ordinary goplsd, **7.4 ms** for retained shared gopls and **7.8 ms** for an independent gopls process.

In the cgo-disabled target profile, the in-process directory scan returned exactly the Go file names selected by the package loader in **820/820** nonempty large-package observations and **26/26** public ones. Eight large package records had no Go files. A separate nested-module control demonstrates the boundary. Adding a child `go.mod` removed the package from the parent's `go list ./...`, while its directory scan still selected the same source. The directory result alone cannot authorize checkout or module membership. The earlier broken side-effect import also still requires a graph-health decision.

**Decision.** Carry the lexical classifier and in-process directory check into a scoped routing experiment. Use the existing checked checkout identity, prove the package still belongs to the selected module/profile, and fall back for ambiguous uses or changes in ownership. Before changing ordinary MCP, exercise nested modules and worktrees, profile changes, overlays, missed filesystem events, concurrent replacement and incomplete graphs. Compare full requests with both direct gopls modes. Twenty-four correct repetitions of one eligible query establish neither a product speedup nor a client hit rate.

For a public replay, build the probe on the host and then survey a separate checkout with the measured target profile.

```sh
go build -o "$PROBE" ./research/lexicalprobe
go test -race -count=1 ./research/lexicalprobe
GOOS=linux GOARCH=amd64 GOAMD64=v1 CGO_ENABLED=0 GOWORK=off GOENV=off \
  GOPACKAGESDRIVER=off GOFLAGS=-mod=readonly "$PROBE" "$MODULE_CHECKOUT"
python3 research/lexicalprobe/frozen_points.py "$PROBE" "$PREPARED" "$ORACLE" \
  --go "$GO" --backend "$BACKEND" --manifest "$MANIFEST" --allow-smoke-oracle
```

Run the last command again with `--cli-first` to reverse the selection-stage order. Exact large-corpus replay requires access to the frozen inputs. The public census and controls require the public source and its dependencies. [Probe source and tests](../research/lexicalprobe/) · [Raw per-observation timings and counts](../research/performance-evidence/darwin-local-query-selection.json)

### macOS launch policy on the serving thread

The shell and disposable user LaunchAgents ran the actual broker against the same large checkout. The default agent used the generated launch policy without a `ProcessType` key. The diagnostic agent used `ProcessType=Interactive`. Each owned label was booted out. The probes recorded `qos_class_self()`, the current and base scheduler priorities returned by `PROC_PIDTHREADID64INFO`, the Mach task role, and logical CPU numbers at the entry and return of actual requests. Apple defines `qos_class_self()` as the **requested** QoS class. Scheduler priorities below are observed kernel values. [Apple thread QoS interface](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/qos.h) · [Apple Silicon performance guidance](https://developer.apple.com/documentation/apple-silicon/tuning-your-code-s-performance-for-apple-silicon)

| Launch mode with the same 90-second request budget | Correct warm pairs | Warm median, ms | First verified pair, s | Warm samples | Requested QoS | Base priority | Current priority |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| Shell | 12 | 327.2 | 21.9 | 24 | 21 | 31 | 23, 31 |
| Default LaunchAgent | 12 | 394.4 | 47.9 | 24 | 21 | 20 | 20 |
| Interactive LaunchAgent | 12 | 236.3 | 23.1 | 24 | 21 | 31 | 31 |

The default LaunchAgent's warm window completed and all answers matched. Its trial recorded a failed cleanup check because the first implementation polled immediately after `bootout`. A separate label inventory confirmed removal. The interactive trial waited for disappearance and completed successfully. Two earlier controller attempts hit a signal-permission error before warming. At the normal 30-second budget a shell run completed and a default LaunchAgent timed out during initialization. All attempts are retained in the archive.

Launch policy changed observed base priority on this host. One process per policy under variable load is insufficient to attribute the latency differences to priority, choose a product-wide policy, or quantify time spent runnable without a core. CPU samples identify logical CPUs only. No foreground QoS override or thread pinning is enabled by these results.

### Reproducing the routing and filesystem experiments

Check out the base revision recorded in each archive before applying its source patch. The native routing experiment requires Darwin arm64, Go 1.27.4 and libgit2 1.9.7 available through `pkg-config`. Both binary builds use the same patched tree. To extract and build the integrated comparison from the repository root, keep the archive file available across the checkout.

```sh
gzip -dc "$routing_archive" | jq -r '.integrated.sourcePatch' | git apply -
go build -trimpath -pgo=off -o "$output/grouped" ./cmd/goplsd
go build -trimpath -pgo=off -tags goplsd_libgit2_study -o "$output/native" ./cmd/goplsd
go test -race -tags goplsd_libgit2_study -run '^TestNativeWarmGitAgainstCLI$' ./internal/workspace
```

Set `routing_archive` to the absolute path of `darwin-libgit2-routing.json.gz` and `output` to an existing directory. Use the Darwin driver documented above with `.supportedDriverDelta` applied to both arms. Use a disposable home and the same pinned local backend. The diagnostic windows and QoS probes are separate from the uninstrumented routing timings. The shared archive carries ordinal matches against the private oracle and individual timings. An exact data replay requires access to the frozen corpus.

To replay the ordinary build, check out code revision `4684699` and build it with `go build -trimpath -pgo=off -o "$BROKER" ./cmd/goplsd`. Use the prepared corpus, matching oracle, descriptor sampler, and separate disposable home described above. The matrix used the following driver argument sets. `$STUDY_DRIVER` points to the Darwin sampler with the archived descriptor delta. For the ten-worktree corpus, supply the matching oracle generated from both the original and modified source variants.

| Workload | Options in addition to the common arguments |
| --- | --- |
| One writable checkout | `--scenarios saved --contexts 1 --save-body` |
| Five linked worktrees and one editor | `--scenarios mixed-editor --contexts 5` |
| Ten linked worktrees, one editor, and an eleventh admission | `--scenarios mixed-editor --contexts 10 --paced-append body` |

```sh
(
  ulimit -Sn 4096 && ulimit -Hn 4096 || exit 1
  python3 "$STUDY_DRIVER" "$CORPUS" \
    --prepared "$PREPARED" --oracle "$ORACLE" --output "$RESULT" \
    --broker "$BROKER" --backend "$BACKEND" --manifest "$BACKEND_MANIFEST" --go "$GO" \
    --arms "$ARM" --rounds 8 --repeats 1 --extended --smoke --timeout 150 \
    --memory-settle-seconds 2 --pre-warm-settle-seconds 4 "$@"
)
```

Set `ARM` to `indexed-batch`, `shared-gopls`, or `independent-gopls` and pass the workload options as positional arguments. Use a distinct output per cell. For the five-block comparison, use one saved context, twelve rounds, separate processes in the recorded order, and omit `--save-body`. That controller checked for at least 4,096 free system file slots before starting each process and inherited the caller’s descriptor limit. The direct-performance archive preserves every client timing, process-tree totals, and the memory guard result. Exact absolute timings depend on the machine and other local work.

| Priority | Change | Measured reason | Acceptance check |
| --- | --- | --- | --- |
| 1 | Reduce repeated module-cache file and directory checks. | The external observer checked 941 module-cache package directories and 272 SDK directories per membership pass. Parallel workers spent a cumulative 126.2 ms on module-cache paths and 44.6 ms on SDK paths. Concurrent checkout verification still took 68.4 ms in the separate critical-path trace. | Compare full-request latency, tree CPU, verified root counts, and direct gopls controls. Exercise missed events, same-time writes, writable mappings, access revocation, and rebinding. Retain the full scan whenever a proposed proof is uncertain. |
| 2 | Evaluate a smaller proof for unambiguous local queries. | In the matched one-checkout run, ordinary goplsd took 158.5 ms for the local probe and retained shared gopls took 7.4 ms. A second valid program disproved general file-only reference caching. Direct gopls and indexed MCP differed on an invalid side-effect import. | Compare exact ranges and errors for shadowing, literal keys, build selection, unavailable workspaces, unsaved overlays, and worktree changes. Qualify any intentional graph-health policy change separately. Measure both eligible coverage and total latency against direct gopls. |
| 3 | Finish qualifying native Git routing for the supported common layout. | Zero warm Git launches on the traced one-worktree workload. | Keep the independent and shared gopls controls. Exercise Git configuration overrides and custom installations, package the exact library, and reproduce the five paired trials on another Mac before enabling it by default. |
| 4 | Isolate the installed daemon's scheduling cost. | The serving thread's observed base priority was 20 for the standard agent and 31 for the shell and interactive agent. | Randomize launches under comparable load and measure runnable-to-running delay. Include whole-tree CPU and background contention in the decision. |
