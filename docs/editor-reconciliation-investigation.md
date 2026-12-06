# Editor reconciliation stage attribution

## Native progress callback

The follow-up for [#117](https://github.com/go-extras/goplsd/issues/117) reproduced
eight timeouts during 1,040 verified edits in the retained five-minute Linux
workload. An instrumented build of the `.2` backend recorded the JSON-RPC queue
and native change-handler stages. A goroutine sample during a stall showed
`didModifyFiles` waiting in `progress.Tracker.Start` for the editor to answer
`window/workDoneProgress/create`. The harness enables verbose work-done progress
and services editor callbacks when it queries the overlay, about every 30 seconds.
An editor that delays this optional callback can hold the native request queue.

In one observed timeout, the watched-file handler began executing 0.14 ms after
receipt and stayed between the watcher wake-up and directory expansion for
29,768.66 ms. The snapshot clone then took 1.04 ms and the entire native fence
took 29,770 ms. The sampled stack attributes the long interval to waiting for
progress registration before processing the disk update.

The `.3` backend reports watched-file progress asynchronously for managed
sessions. It admits one outstanding report per session and cancels that report
when the session shuts down. Saved-file invalidation, semantic diagnostics,
and the ordering fence continue to run. The native regression holds progress
registration open, verifies a real definition from an unsaved overlay after its
target moves on disk, and exercises 16 additional watched-file notifications
with one outstanding progress request. A second regression shuts down the
session with the registration unanswered. The first regression failed on `.2`
on Linux while it waited for the callback. Both passed in `.3` qualification.
The focused Linux service suite passed under the race detector with `.3`,
covering editor isolation, combined editor and indexed MCP use, shared
worktrees, idle eviction, and indexed edit differentials.

### Linux before and after

One five-minute pair compared broker `d791310` with backend
`v0.24.0-goplsd.2` against broker `439225e` with `v0.24.0-goplsd.3`. Both
arms used the same pinned `golang/tools` fixture and Go 1.27.4, with a
six-CPU quota, 8 GiB container limit, and 512 descriptors per process.
The order was baseline then candidate. Each arm started with a fresh
broker and native cache, used warm Go build and module caches, and ran on
overlayfs with the Linux snapshot journal inactive. The harness drove ten
indexed agents and one ordinary editor with an unsaved overlay.

| Observation | `.2` baseline | `.3` candidate |
| --- | ---: | ---: |
| Reconciliation timeouts | 7 | 0 |
| Successful reconciliations recorded at or above 1 s | 1 | 0 |
| Native-fence time in timed-out reconciliations | 29,775–29,884 ms | — |
| Interactive editor lookup, median (range), 9 observations | 136.30 ms (77.10–324.38) | 12.25 ms (0.64–32.92) |
| Editor lookup after idle | 29.48 ms | 21.78 ms |
| Verified source edits | 1,234 | 1,107 |
| Product process-tree CPU during churn | 377.10 CPU-s | 452.41 CPU-s |
| Summed RSS at start | 1,199.9 MiB | 1,148.1 MiB |
| Summed RSS at end | 836.8 MiB | 784.4 MiB |
| Summed RSS after 5 s idle | 836.8 MiB | 783.7 MiB |
| Maximum sampled open descriptors | 190 | 158 |

All ten agents returned their expected indexed answers after idle in both
arms. All recorded edit queries advanced their accepted generations, and
the editor still resolved its unsaved overlay. The reconciler logs every
timeout and successful reconciliations of at least one second, so the logs
establish that no candidate reconciliation crossed that logging threshold.
The interactive latency samples measure editor requests independently.

Candidate CPU increased by 20.0% while the time-driven workload verified
10.3% fewer edits. CPU attribution to editor diagnostics and variance across
pairs remain unknown. RSS includes shared pages in each process that maps them.
PSS was unavailable for some processes in the container, leaving the change in
physical memory unverified. The product tree includes broker,
backend, launchers, and their children. The harness runs outside that tree.
The [reduced observations](../research/qualification/results/editor-progress-fence-linux-amd64.json)
retain per-edit timings, semantic digests, resource samples, and stage
durations.

The native regressions passed with the macOS ARM64 qualified backend. An early
macOS attempt stopped before launch because fewer than 2,500 system file
descriptors were available. The [completed macOS pair](#macos-physical-footprint-pair)
used a guarded local run with sufficient descriptor headroom.

### Linux proportional memory, reverse order

A second five-minute pair ran the candidate first. It used the qualified
[master package](https://github.com/go-extras/goplsd/actions/runs/47538922711/artifacts/15940273335)
at `d791310` and the qualified [PR package](https://github.com/go-extras/goplsd/actions/runs/47550752623/artifacts/15945778341)
at merge candidate `f11b569`. The latter's tree matched PR head `eede465`.
The Go executable, corpus, six-CPU quota, 8 GiB limit, 512-descriptor per-process
limit, and overlayfs configuration matched across the pair. The journal was
inactive. The container allowed its UID-0 sampler to read PSS for processes in
its isolated PID namespace. It had no host mounts. The harness recorded the
peak of complete samples at 0.5-second intervals and excluded its own processes.

| Observation | `.2` baseline | `.3` candidate |
| --- | ---: | ---: |
| Reconciliation timeouts | 6 | 0 |
| Successful reconciliations recorded at or above 1 s | 2 | 4 |
| Native-fence time in timed-out reconciliations | 29,126–29,727 ms | — |
| Native-fence time in slow successful reconciliations | 188–2,671 ms | 5–37 ms |
| Interactive editor lookup, median (range), 9 observations | 474.54 ms (88.11–1,542.71) | 49.22 ms (5.42–388.81) |
| Editor lookup after idle | 144.27 ms | 67.97 ms |
| Verified source edits | 436 | 434 |
| Product process-tree CPU during churn | 186.17 CPU-s | 347.50 CPU-s |
| PSS at start | 949.3 MiB | 965.1 MiB |
| PSS at end | 550.3 MiB | 718.1 MiB |
| PSS after 5 s idle | 478.6 MiB | 713.6 MiB |
| Peak sampled PSS | 1,172.8 MiB | 1,084.1 MiB |
| Maximum sampled open descriptors | 183 | 174 |

All ten worktrees advanced their accepted generations, all post-idle
indexed responses matched the oracle, and both editors resolved the unsaved
overlay. Candidate CPU increased 86.7% at essentially the same edit count.
PSS after idle increased 49.1%, concentrated in broker descendants
(308.1 to 545.7 MiB). Peak sampled PSS fell 7.6%. Both cells reported zero
cgroup CPU-throttling periods and zero OOM kills. All four candidate
slow reconciliations spent most of their time in worktree observation.

The two pairs reproduce timeout removal and faster editor answers under
the retained workload. They also show a CPU cost. Cgroup CPU over the full
reverse-order cells, including setup, idle, and the harness, was **281.69**
versus **490.85 CPU-s**. This independently corroborates the increase in the
product-tree CPU measured during churn.

The indexed work counters between the `begin` and `end` samples matched.
Each cell recorded 440 inventory scans and metadata reuses, 276 type checks,
and 6,553 compiler export loads covering 347,040,861 bytes. Both cells
recorded zero fresh metadata jobs during this interval. Accumulated elapsed time increased from 8.76 to
11.36 s in compiler export loading, 18.50 to 21.91 s in metadata proof, and
12.68 to 17.39 s in type checking. These elapsed timers include wait time.
Attribution of the five-minute CPU difference by process and longer-idle
residency remain open. The [reduced observations](../research/qualification/results/editor-progress-fence-linux-amd64.json)
retain the per-role PSS samples, cgroup counter deltas, work deltas, and
per-edit timings.

### Linux progress acknowledgment control

Four two-minute cells used the same Linux packages, Go executable, corpus,
resource limits, indexed agents, and editor profile as the PSS pair.
Verbose progress stayed enabled. A common reader handled the editor
connection in every cell. In delayed mode the normal foreground editor
queries triggered progress replies. In prompt mode the reader answered those
callbacks as soon as it received them. The order was `.2` delayed, `.3`
prompt, `.2` prompt, and `.3` delayed. Each cell represents one run.

| Observation | `.2` delayed | `.2` prompt | `.3` delayed | `.3` prompt |
| --- | ---: | ---: | ---: | ---: |
| Median callback acknowledgment | 28,151 ms | 0.06 ms | 28,869 ms | 0.73 ms |
| Reconciliation timeouts | 3 | 0 | 0 | 0 |
| Median editor lookup (3 observations) | 747.70 ms | 13.82 ms | 13.36 ms | 5.55 ms |
| Verified source edits | 156 | 268 | 507 | 162 |
| Indexed worktree proofs | 160 | 276 | 514 | 164 |
| Product process-tree CPU | 69.83 CPU-s | 117.30 CPU-s | 174.06 CPU-s | 90.57 CPU-s |
| Broker CPU | 61.46 CPU-s | 101.46 CPU-s | 154.57 CPU-s | 75.67 CPU-s |
| Native backend and its descendants | 6.58 CPU-s | 13.58 CPU-s | 15.91 CPU-s | 13.12 CPU-s |
| PSS after 5 s idle | 789.7 MiB | 697.6 MiB | 623.3 MiB | 632.6 MiB |

Prompt acknowledgments alone removed the old build's three timeouts. Its
edit count rose from 156 to 268 while product CPU per verified edit stayed
near 0.44 seconds. With acknowledgments still delayed, the candidate used
104.23 more CPU seconds and completed 351 additional verified edits.
The broker accounted for 93.11 of the additional CPU seconds. The candidate
maintained correct interactive answers while progress replies remained delayed.

This control shows that blocking the progress callback can reduce how much
work the system completes. The five-minute PSS pair still has an unresolved
CPU difference at matched edit counts. Both cells in that pair performed
exactly 440 indexed worktree proofs, 276 type checks, and 6,553 compiler
export loads. The shorter control also changed the direction of the observed
PSS difference. Longer-idle residency and cause attribution remain open.

Use the [control harness](../research/qualification/editor_callback_control.py)
with a fresh runtime and output per cell. The fixture and oracle preparation
are identical to the preceding reproduction. The mode is `delayed` or
`prompt`. The native tree CPU sample includes the persistent gopls process,
its live descendants and waited children. The broker sample covers the
broker process itself. The harness and the launcher processes outside those
two samples remain separate. Per-query latency, observed callback replies,
and the sampled work counters are in the [reduced observations](../research/qualification/results/editor-progress-fence-linux-amd64.json).

```sh
GOPLSD_CALLBACK_MODE="$mode" GOPLSD_CALLBACK_RESULT="$callback_raw" PYTHONPATH=scripts \
  python3 research/qualification/editor_callback_control.py x-tools \
  --prepared "$fixture" --oracle "$oracle" --broker "$broker" \
  --backend "$backend" --manifest "$backend_manifest" --go "$go" \
  --duration-seconds 120 --idle-seconds 5 --edit-interval-seconds 0 \
  --memory-interval-seconds 30 --flush-interval-seconds 10 --settle-seconds 0 \
  --memory-samples 2 --memory-sample-spacing 1 --close-settle-seconds 1 \
  --trace-log "$trace" --editor-log "$editor_log" --output "$raw" --smoke
```

### Indexed-only control on Linux

Five pairs alternated the order of the same builds using
`scale_indexed_mcp.py x-tools --contexts 10 --arms indexed-batch --scenarios saved --extended --shared-prepared-go-caches --memory-settle-seconds 0 --repeats 1 --rounds 8 --smoke`.
Each cell had ten agents in separate worktrees, zero editors, and zero
native backend processes. Every warm batch matched the oracle and each
worktree recorded one inventory scan per batch. The journal was inactive.

| Observation | `.2` baseline | `.3` candidate |
| --- | ---: | ---: |
| Warm batch p50, 400 observations per arm | 247.54 ms | 251.53 ms |
| Warm batch p95, 400 observations per arm | 332.75 ms | 421.79 ms |
| Warm process-tree CPU, median of five cells | 7.82 CPU-s | 7.78 CPU-s |
| Pair-by-pair median latency | 139.60, 258.10, 269.43, 248.75, 281.96 ms | 135.30, 228.38, 274.14, 274.74, 339.49 ms |

The candidate was faster in two pairs and slower in three. The pooled p95
increased by 26.8%. Both arms ran the same indexed path without a native
session, and the proof counts matched. The cause of the tail difference
remains unknown. This series covered only the second public corpus and used
the prior goplsd build as its control. The [reduced observations](../research/qualification/results/editor-progress-fence-linux-amd64.json)
include each batch latency and the observed proof counts.

### macOS physical footprint pair

The five-minute macOS ARM64 pair ran on the same pinned `golang/tools` fixture
with ten indexed agents and one editor holding an unsaved overlay. The
[baseline package](https://github.com/go-extras/goplsd/actions/runs/47538922711/artifacts/15941537166)
at `d791310` used backend `.2`. The
[candidate package](https://github.com/go-extras/goplsd/actions/runs/47550752623/artifacts/15945778226)
at `f11b569` used `.3`. Both used Go 1.27.4, `GOMAXPROCS=3`, and a soft and hard
limit of 224 descriptors per process. The worktrees were on APFS. The baseline
ran first, and both cells used prepared Go caches and fresh native runtime
caches. Host load was uncontrolled.

| Observation | `.2` baseline | `.3` candidate |
| --- | ---: | ---: |
| Reconciliation timeouts | 6 | 0 |
| Successful reconciliations recorded at or above 1 s | 1 | 0 |
| Interactive editor lookup, median (range), 9 observations | 65.66 ms (6.55–333.36) | 0.68 ms (0.41–24.92) |
| Editor lookup after idle | 60.17 ms | 10.03 ms |
| Verified source edits | 1,740 | 1,830 |
| Median verified agent edit query | 134.61 ms | 139.54 ms |
| Product process-tree CPU during churn | 289.88 CPU-s | 419.74 CPU-s |
| Median physical footprint at start | 1,013.4 MiB | 1,008.5 MiB |
| Median physical footprint at end | 683.6 MiB | 829.9 MiB |
| Median physical footprint after 5 s idle | 685.6 MiB | 830.4 MiB |
| Peak sampled physical footprint | 1,367.5 MiB | 1,219.4 MiB |
| Median native backend footprint after 5 s idle | 448.6 MiB | 607.0 MiB |
| Peak sampled product-tree open descriptors | 161 | 187 |

The native fence consumed 29,784–29,930 ms in all six timed-out reconciliations.
Five surfaced in that stage and one surfaced during final observation. The
candidate recorded zero timeouts and zero successful reconciliations at or above
one second. Both arms completed without a semantic or harness failure. Every
verified edit retained its index epoch, all ten agents matched their independent
oracle after idle, and the editor still resolved its unsaved declaration.

The candidate used 44.8% more CPU while completing 5.2% more edits. Indexed
work from reopen through idle rose from 1,740 to 1,840 inventory scans and from
991 to 1,046 type checks. There were zero new metadata jobs in either arm. These
counts describe the completed workload and leave the CPU increase unattributed.
Most of the difference in after-idle footprint was in the native backend. Its
footprint rose by 158.4 MiB while the broker's footprint fell by 13.7 MiB.
The after-idle values use two samples per arm. The resource guard recorded at
least 265,145 free system descriptors throughout the measured pair.

The [reduced macOS observations](../research/qualification/results/editor-progress-fence-darwin-arm64.json.gz)
retain per-edit timings, the foreground overlay samples, stage timings, guard
samples, and physical footprint by process role. This is one matched pair.

### macOS fixed-edit CPU attribution

Two paired rounds used the same release packages, prepared fixture, and
descriptor limit. Each cell verified exactly 120 round-robin source edits,
with at least 0.5 s between edit starts and a 120 s duration cap. The
foreground editor queried its overlay every 31 s during churn and answered
pending progress callbacks then. The first round ran `.2` first. The second
round ran `.3` first. All four cells preserved their index epochs and verified
all ten saved-file answers and the editor overlay again after idle.

| Observation | Round 1 `.2` | Round 1 `.3` | Round 2 `.2` | Round 2 `.3` |
| --- | ---: | ---: | ---: | ---: |
| Reconciliation timeouts | 2 | 0 | 2 | 0 |
| Product-tree CPU | 30.83 s | 42.32 s | 32.94 s | 38.05 s |
| Broker process CPU | 29.23 s | 35.80 s | 31.64 s | 32.05 s |
| Native gopls process CPU | 1.10 s | 3.98 s | 1.03 s | 3.66 s |
| Remaining product-tree CPU | 0.50 s | 2.54 s | 0.27 s | 2.34 s |
| Median verified agent edit query | 166.61 ms | 208.03 ms | 240.10 ms | 177.54 ms |
| Physical footprint before churn | 1,012.2 MiB | 1,229.8 MiB | 1,173.4 MiB | 1,019.8 MiB |
| Physical footprint after 5 s idle | 1,140.8 MiB | 1,305.2 MiB | 1,300.6 MiB | 1,115.6 MiB |
| Native gopls footprint after 5 s idle | 918.7 MiB | 982.6 MiB | 987.0 MiB | 902.8 MiB |

Every cell recorded 120 inventory scans, 120 metadata reuses, zero fresh
metadata jobs, 100 type checks, and 1,801 compiler export loads covering
95,384,525 bytes. Candidate process-tree CPU still rose by 37.3% and 15.5%.
Native gopls itself used an additional 2.88 and 2.62 CPU seconds. The broker
contribution varied between rounds. The remaining CPU includes launchers
and descendants, including waited children, and the samples cannot attribute
that part to a single subsystem.

This is a fixed saved-file edit workload. The earlier backend timed out
while handling editor work in each round. The candidate could proceed while
an editor callback was pending. The indexed counters exclude work on the
editor's reconciliation lane. Cell durations ranged from 61.5 to 78.6 s,
which also leaves different amounts of background polling in the totals.

The candidate's after-idle footprint was higher in one round and lower
in the other. The difference was already present before churn, with the
second cell starting higher in both rounds. The five-minute pair's 158.4 MiB
increase in native gopls after five seconds of idle remains an observation
from that single pair.

An additional pair ran `.3` first and extended the same fixed-edit workload
to 120 s of natural idle. Both arms still matched the post-idle oracle.

| Median physical footprint | `.2` | `.3` |
| --- | ---: | ---: |
| Product tree before churn | 1,031.7 MiB | 1,131.9 MiB |
| Product tree at the end of churn | 1,152.0 MiB | 1,136.1 MiB |
| Product tree after 120 s of idle | 630.7 MiB | 991.3 MiB |
| Native gopls before churn | 831.0 MiB | 830.4 MiB |
| Native gopls after 120 s of idle | 409.6 MiB | 660.6 MiB |

Both trees released physical footprint during idle. Native gopls accounted
for 251.0 MiB of the 360.6 MiB between-arm difference at the final sample.
The result establishes a cost worth checking under matched editor work.
Physical footprint includes memory outside the live Go heap, and a single
pair leaves retained heap and run-to-run variance unresolved.

Use the [callback control](../research/qualification/editor_callback_control.py)
with `GOPLSD_CALLBACK_MODE=delayed` and the preparation and descriptor guards
under [Reproduction](#reproduction). Add `--edit-count 120` to the diagnostic
run, set `--duration-seconds 120 --edit-interval-seconds 0.5
--memory-interval-seconds 31`, and reverse the order for the second round.
The [reduced fixed-edit observations](../research/qualification/results/editor-progress-fence-fixed-edits-darwin-arm64.json.gz)
retain work counters, raw edit timings, callback samples, and CPU and footprint
by process role, including the 120 s idle pair. CPU boundaries use process
incarnations and exclude the harness.

### macOS fixed edits with prompt callback replies

One pair repeated the fixed-edit workload with the editor answering
progress requests immediately. The candidate ran first. Both cells
processed the same indexed work as the delayed control and verified every
answer. The idle window was 12 s. After recording the natural footprint
and rechecking the post-idle answers, the harness called `gopls.mem_stats`
to sample the native heap after three garbage collections.

| Observation | `.2` prompt | `.3` prompt |
| --- | ---: | ---: |
| Churn elapsed time | 62.1 s | 62.2 s |
| Median callback reply during churn | 0.04 ms | 0.05 ms |
| Reconciliation timeouts | 0 | 0 |
| Editor diagnostic publications | 12 | 12 |
| Diagnostic publications with changed content | 1 | 1 |
| Product-tree CPU | 34.68 s | 36.82 s |
| Broker process CPU | 28.54 s | 30.82 s |
| Native gopls process CPU | 3.72 s | 3.61 s |
| Native heap allocated after GC | 171.9 MiB | 172.1 MiB |
| Native heap spans in use after GC | 301.8 MiB | 298.9 MiB |

With prompt responses, `.2` native CPU was comparable to `.3` under either
callback policy. This supports the explanation that the delayed `.2` arm
spent less CPU because progress registration held back native work. The
prompt pair still used 2.14 additional product-tree CPU seconds (+6.2%) on
`.3`, concentrated in the broker process. One pair leaves the repeatability
and source of that broker difference open. The diagnostic counters cover
delivered messages for these edits. Counting canceled or coalesced work
requires native instrumentation.

Repeat the prompt control with `GOPLSD_CALLBACK_MODE=prompt`,
`GOPLSD_CALLBACK_POST_IDLE_GC=1`, and `--idle-seconds 12`. The output from
`GOPLSD_CALLBACK_RESULT` includes the callback and diagnostics counters and
the post-GC sample. The first attempt stopped before churn when the system
descriptor drop exceeded the guard. The reduced observations retain that
attempt separately. The completed retry used the same guard limits.

### macOS delayed callbacks and native heap after idle

Two additional rounds used 120 verified edits and 120 s of natural idle per
cell. Round 1 ran `.2` first and round 2 ran `.3` first. The harness measured
physical footprint before forcing GC. It then rechecked all ten agents and
the editor overlay and sampled the allocated native heap with
`gopls.mem_stats`. All four cells performed the same indexed work and
finished churn in 62.1–63.1 s.

| Observation | Round 1 `.2` | Round 1 `.3` | Round 2 `.2` | Round 2 `.3` |
| --- | ---: | ---: | ---: | ---: |
| Product-tree physical footprint after 120 s idle | 702.2 MiB | 898.5 MiB | 1,255.6 MiB | 1,202.6 MiB |
| Native gopls physical footprint after 120 s idle | 480.4 MiB | 683.2 MiB | 934.1 MiB | 878.2 MiB |
| Native heap allocated after GC | 161.4 MiB | 166.8 MiB | 174.4 MiB | 165.1 MiB |
| Native heap spans in use after GC | 271.6 MiB | 288.2 MiB | 295.2 MiB | 287.3 MiB |
| Product-tree CPU during churn | 27.12 s | 37.40 s | 27.96 s | 33.26 s |
| Broker CPU during churn | 26.07 s | 30.92 s | 27.77 s | 27.06 s |
| Native gopls CPU during churn | 0.81 s | 4.12 s | 0.15 s | 3.66 s |
| Diagnostic publications during churn | 1 | 12 | 2 | 12 |
| Publications with changed diagnostic content | 1 | 1 | 1 | 1 |
| Reconciliation timeouts through idle | 6 | 0 | 1 | 0 |

The whole-tree footprint difference reversed from +196.3 to −53.0 MiB.
The native allocated-heap difference after GC also reversed, from +5.4 to
−9.3 MiB. The retained native Go heap stayed within 10 MiB between versions
in both pairs. The physical-footprint samples cover additional runtime and
operating-system memory. Attribution of that difference remains open.

Under delayed callbacks, native gopls used 3.32 and 3.51 more CPU seconds
and delivered more diagnostic publications in both rounds. Each cell
delivered one publication with changed content. The prompt comparison
above measured 12 publications from each version and similar native CPU
when both could run without waiting for the editor. The broker CPU difference
varied between rounds. Counters for editor reconciliations and native
diagnostic passes would be needed to price any avoidable work.

Repeat with `GOPLSD_CALLBACK_MODE=delayed`,
`GOPLSD_CALLBACK_POST_IDLE_GC=1`, and `--idle-seconds 120` using the
fixed-edit options above. The
[reduced observations](../research/qualification/results/editor-progress-fence-fixed-edits-darwin-arm64.json.gz)
include phase and idle footprint samples by role, callback and diagnostic
counters, CPU, and the post-GC heap for each cell.

### Linux frozen agent qualification with backend `.3`

The later Linux amd64 primary-corpus measurements for #146 used the qualified
`.3` backend and retained shared gopls as the comparison arm. They cover
the frozen saved-file agent workload in #44. The editor churn pair above
measures a separate workload with a live overlay.

| Frozen workload | Observed result |
| --- | --- |
| Ten identical worktrees | Indexed batch used 542 MiB PSS versus 13,616 MiB. Attach took 12.88 versus 34.34 s. Batch p50 and p95 were about 35% of shared gopls. |
| Ten independently diverged worktrees | Five-round attach medians were 27.25 versus 35.88 s with shared prepared caches. The separate isolated build-cache diagnostic took 164.42 versus 39.05 s. |
| Eleventh worktree | Indexed added CPU was 6.3% of shared gopls for identical source and 17.0% for a body edit. |
| Individual queries | All four definition and references cohorts were below the 300 ms limit. Indexed p95 ranged from 160.00 to 203.79 ms. |

Every compared answer matched the independent native oracle. The qualification
records the filesystem proof modes and retained raw cohorts.
[Primary-corpus qualification](indexed-target-measurements.md#ten-clean-worktrees-against-retained-shared-gopls).

## Original stage attribution

The 30-second eager editor reconciliation timeout is not caused by the
worktree inventory scan or by waiting for goplsd's editor lane. It is consumed
by the native synchronization fence that follows
`workspace/didChangeWatchedFiles`.

`internal/editor.session.pollRefresh` now records exclusive elapsed time for
the initial worktree observation, editor-lane wait, native notification write,
native fence, and final observation. A warning also records both the stage at
which the deadline became visible and the stage that consumed the most time.
Ordinary successful saves do not add one log record per edit: only successful
reconciliations slower than one second are recorded, while every timeout
remains visible.

## Bounded reproducer

The reproducer used the fixed public `golang/tools` corpus at revision
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`, Go 1.27.4, and the pinned
`v0.24.0-goplsd.2` backend. It opened ten indexed agents in ten linked
worktrees plus one ordinary editor session with an unsaved overlay. The driver
then saved source continuously across all ten worktrees for five minutes and
finished by querying both every agent and the editor overlay.

| Platform | Logical CPUs | Filesystem | Verified agent edits | Changed editor reconciliations | Timeouts | Worktree observation | Editor lane wait | Native fence | Final observation | Overlay after the run |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS arm64 | 11 | APFS | 1,870 | 9 | 7 | 72–198 ms | 0 ms | 56–29,926 ms | 0–77 ms | 23.00 ms |
| Linux amd64 | 6 | overlayfs | 711 | 11 | 8 | 142–364 ms | 0 ms | 129–29,840 ms | 0–289 ms | 455.31 ms |

All seven macOS timeouts had a native-fence duration between 29,800 and
29,926 ms. Initial observation took 72–198 ms and editor-lane wait was zero in
every timeout. Three warnings reached the final observation before the
deadline became visible, but their preceding fence had already consumed
29,803–29,886 ms. The explicit `dominantStage` field therefore reports
`native_fence` and avoids misreading the last active stage as the source of the
delay.

The macOS run completed without a harness or semantic failure. All 1,870
indexed responses used strictly newer accepted generations, and the unsaved
editor definition remained available after the timeout sequence. All eight
Linux timeouts had `dominantStage=native_fence`: the fence took
29,634–29,840 ms, initial observation took 157–363 ms, editor-lane wait was
zero, and the notification write took 0–4 ms. That run also completed without
a harness or semantic failure; all 711 indexed responses advanced to a newer
accepted generation and the unsaved editor overlay survived. The Linux row
uses the same source, corpus, workload, and backend protocol. Its container
granted process-inspection access only so the existing harness could collect
PSS from descendants; this did not change the reconciliation stage timing.

The private trace logs were reduced to
[`editor-reconciliation-stages.json`](../research/qualification/results/editor-reconciliation-stages.json).
The reduced artifact contains no paths, hostnames, logins, endpoint names, or
repository text.

## Why the fence is the expensive stage

The notification write itself completes in zero to a few milliseconds. The
following `gopls/sessions` request is used as an ordering fence. In gopls
v0.24.0, `jsonrpc2.AsyncHandler` starts each request in a goroutine but does
not allow it to begin until the preceding request or notification releases
the queue. Consequently, the fence measures the time until the preceding
`workspace/didChangeWatchedFiles` handler has completed and the sessions
request can reply. It is not a network round trip and it is not evidence that
the trivial sessions handler is intrinsically slow.

The observed production path is:

```text
worktree observation (tens to hundreds of milliseconds)
    -> editor lane (no measured wait)
    -> didChangeWatchedFiles write (zero to a few milliseconds)
    -> gopls serialized change processing / sessions fence (up to 30 seconds)
    -> final worktree observation (tens of milliseconds)
```

This finding does not authorize removing the fence. Without an explicit
backend acknowledgement, publishing the new inventory before gopls has
incorporated the saved change could return a stale semantic result. Any future
latency change belongs to the backend synchronization contract and must retain
editor overlays and per-request saved-file freshness.

## Reproduction

Prepare the public corpus and oracle as described in
[`development.md`](development.md), then run an instrumented broker:

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/open-corpus.json
python3 scripts/scale_indexed_churn.py x-tools \
  --prepared "$fixture" --oracle "$oracle" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --go "$go" --duration-seconds 300 --idle-seconds 5 \
  --edit-interval-seconds 0 --memory-interval-seconds 30 \
  --flush-interval-seconds 10 --settle-seconds 0 \
  --memory-samples 2 --memory-sample-spacing 1 \
  --close-settle-seconds 1 --trace-log "$trace" \
  --editor-log "$editor_log" --output "$raw" --smoke
```

On macOS, use `--runtime-parent` with a short, owned directory so native Unix
socket paths fit the platform limit. Use the same prepared Go caches for both
arms. The macOS pair used a product-tree guard sampled every 250 ms, a start
floor of 30,000 system descriptors, a stop floor of 25,000, a maximum drop of
1,000, and a 3 GiB footprint stop.

The five-minute run is a bounded diagnostic for the synchronization fence.
The two-hour retention qualification is a separate workload. It deliberately removes the one-second edit pacing to make the
queueing failure repeatable. Heavy profiling was not enabled, and the stage
timers use the ordinary production calls.

## Regression coverage

The [native backend regressions](../patches/testdata/watch_progress_test.go)
hold an editor's progress callback open during a watched-file change. They
verify that a query from the unsaved overlay reaches the updated disk
declaration, that repeated notifications share one pending progress report,
and that shutdown cancels the outstanding callback.

The deterministic regression stalls the native fence after a real saved-file
change. It verifies that the warning names both `stage=native_fence` and
`dominantStage=native_fence`, while the editor session remains live and the
unsaved overlay retains its version and bytes. The existing slow-observation
regression separately verifies `stage=worktree_observation` and retry after a
timed-out scan.
