# goplsd performance research

## Main findings

- **Warm saved-file MCP queries spend little time in the semantic tool.**
  On the small module, a broker trace took 22.94 ms median, including
  21.12 ms for context revalidation and 0.66 ms in native search. On Ptah,
  the uninstrumented median was 1.225 s. The trace showed three full
  inventories per request, hashing about 208 MiB of workspace content.
- **Sharing the pre-request observation reduced real Ptah latency by
  32%.** Across two counterbalanced pairs, p50 was 1,210–1,223 ms before
  and 824–831 ms after. Broker logical reads fell from 4.38 GiB to
  3.03 GiB per 20 queries in both pairs. The post-request check stayed in place.
- **The editor polling lock dominates warm LSP overhead.** The one-root
  broker variant dropped from 780 ms to 170 ms when periodic polling was
  effectively deferred during the static test. Direct gopls took 167 ms.
  The separate trace observed 762 ms median waiting for the dispatch lane.
- **An ordinary save rebuilds the saved-file keeper.** The first correct
  Ptah answer took 5.15 s median after an ordinary save and 5.19 s after a
  save that preserved size and mtime. Retiring the previous keeper took
  about 4 ms in the ordinary-save trace. Workspace load and the package
  readiness check took 2.23 s and 0.94 s respectively.
- **Sharing a keeper is effective for many agents in one checkout.** Five
  simultaneous MCP clients kept the same generation. Twenty independent
  projects needed 20 generations and one compatible backend process.
  Distinct worktrees retain their own sessions and overlays.
- **Admission pace explains the observed 50-worktree capacity advantage.**
  A shared gopls process reached all 50 worktrees and answered 400/400
  queries once initialization ran one at a time with 11 s spacing. It
  used 25.88 GiB PSS versus the broker's 28.26 GiB. Median query latency
  was 103 ms directly versus 7.41 s through the broker. This changes the
  interpretation of the faster-admission shared trial, which admitted 18.
- **The startup cache gives a clear same-checkout win.** Hash validation
  repaired a reproduced stale-cache case and retained a 5.4× repeat-start
  improvement. The sibling worktree still took about 3.56 s. Sharing
  content-keyed type dependency records reduced duplicate entries and had
  a modest startup effect. The [Ptah report](ptah-scale.md) includes all
  three large-cohort and experimental figures.

## Baseline and reproduction

The request-path tests use the merged production source at
[`ea0b7f6`](https://github.com/go-extras/goplsd/commit/ea0b7f6b3b63072a1c1d8038d5d0b6c83eb24514).
The Ptah LSP scale comparison uses the broker at `94c9af1`. The merged change
to that code was in cross-project MCP search, outside the measured LSP route.
The fixture revisions and limits are in the [Ptah report](ptah-scale.md).
All production-path results use the qualified `v0.24.0-goplsd.2` backend.

| Linux executable | Version or source | SHA-256 |
| --- | --- | --- |
| Go SDK entry point | Go 1.27.4 linux/amd64 | `de0ae3e082ce7599eae4fb69fa2ef1e43b8f31ffd3fce62cdf81930aa9005050` |
| Broker control | `ea0b7f6` | `91b9d54f8fffc14326fd2af97a4a3dd60b10728532b2217a04c991600780a3c4` |
| Qualified backend | `v0.24.0-goplsd.2` | `c3cd7b8f9414ebf5948944a06c8cc8f729328f745e4273d54f3b40bfcacbce5c` |

The execution environment was Linux amd64 with 16 logical CPUs and
58.6 GiB RAM available to the container runtime. The small request harness
was capped at two CPUs and 4 GiB. The Ptah workload used a 12-CPU and
44-GiB cap. Process PSS includes broker, gopls, launchers and observed
Go descendants. Warm idle samples include per-process PSS, RSS,
descriptors, threads, and logical and physical read counters. Cgroup CPU
includes the harness. Exited Go children can be missed by process
snapshots. The 500 ms Ptah peak measurement also misses shorter spikes.
The early timing and tracing reports identify their backend-only process
snapshots in metadata. The full-product, idle and residency passes account
for the broker and observed launchers as well.

A fresh temporary home and gopls cache isolate each invocation. Prepared
Go module and build caches are reused offline. Dependencies and fixture
checkout are prepared outside the measured request phases. The OS
filesystem cache is left to warm normally. Small results use synthetic
dependency-free modules. Large results use public Ptah with a narrow
symbol probe added to an owned detached worktree. An independent copy of
the same backend checked its final result and relative source path.

The cited [full M3 workflow](https://github.com/go-extras/goplsd/actions/runs/46295503008)
has 108 matching semantic operations. Its artifact records checkout
`a82a586ceee9f846e5bad97508317834979119c7` and PR head `bf7161c`.
It compares independent processes, transient sessions in a shared daemon,
one retained session, and the broker on the small module, pinned x/tools,
and Kubernetes v1.35.0. Its separate scenario contains saved-file churn,
two worktree create/remove cycles, one equal-size/equal-mtime freshness probe,
and LSP/MCP concurrency. The newer
[follow-up CI run](https://github.com/go-extras/goplsd/actions/runs/46300411487)
is a small smoke. The full run remains the useful cross-corpus control.
Modes and cache states are separate in the original artifact. The small
and large production MCP cohorts below exercise a different entry point.

| Existing M3 LSP probe, warm sample median | Separate process with disk cache | Transient shared daemon | Live retained session | goplsd LSP |
| --- | ---: | ---: | ---: | ---: |
| Small module | 0.60 ms | 0.48 ms | 0.34 ms | 0.62 ms |
| Multi-module x/tools | 23.87 ms | 16.65 ms | 16.42 ms | 17.20 ms |
| Kubernetes | 135.39 ms | 95.42 ms | 86.47 ms | 1,840.20 ms |

Each median has six observations, or nine in the transient daemon group.
The transient daemon stays up throughout each trial and its first client
can populate the file cache. The artifact also preserves independently
reported cold readiness, query, and full client-cycle measurements.

To rerun the production request suite, build an uninstrumented binary from
`ea0b7f6` with `go build -trimpath -buildvcs=false ./cmd/goplsd`. Use that
revision's qualified backend and manifest. Apply the
[research trace patch](../research/goplsd-patches/request-trace.patch) to a
second clean copy of the same revision and build the second binary with
the same arguments. Use the prepared cache layout in the
[Ptah reproduction procedure](ptah-scale.md#reproduce-the-cohort-comparison).

```sh
common=(--prepared /tmp/perf-cache --backend /tmp/gopls   --manifest /tmp/gopls.manifest.json --rounds 4)

python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd \
  --mode control --output /tmp/request-control.json
python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd \
  --mode control --extended --output /tmp/request-extended.json
python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd \
  --mode large --checkout-repository /tmp/ptah --timeout 120 \
  --output /tmp/request-large.json
python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd \
  --mode idle --idle-seconds 720 --output /tmp/request-idle.json
python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd \
  --mode residency --output /tmp/request-residency.json

python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd-trace \
  --mode trace --output /tmp/request-trace.json
python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd-trace \
  --mode large-trace --checkout-repository /tmp/ptah --timeout 120 \
  --output /tmp/request-large-trace.json
python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd-trace \
  --mode profile --output /tmp/request-profile.json
python3 scripts/scale_request_path.py "${common[@]}" --broker /tmp/goplsd \
  --mode syscalls --output /tmp/request-syscalls.json
python3 scripts/scale_request_report.py research/performance-evidence \
  --output /tmp/request-path.svg
```

Run the Linux harness in an owned PID namespace with cgroup v2 accounting.
The trace and profile binaries are used in separate runs. The small
comparison reports p95 on series of at least 20 requests. Shorter series
report medians and ranges. Stages can overlap and contain other stages.
They describe attribution and should not be added to compute a wall time.

### Production request path

```mermaid
flowchart LR
  A["Launcher and private IPC"] --> B["Registry, checkout, and build profile"]
  B --> D["Saved-file keeper lease"]
  B --> E["Explicit editor session"]
  D --> F["Context lane and freshness checks"]
  E --> G["Editor disk and overlay fence"]
  F --> H["Native MCP request"]
  G --> H
  H --> I["Result, provenance, and delivery checks"]
  I --> J["Response and release"]
```

[Attach](../internal/service/routing.go) resolves the checkout before
and after acquiring its scope gate. A binding check resolves it again.
The manager deduplicates keeper construction, with distinct native MCP
connections per downstream client. [Admission](../internal/manager/admission.go)
gives independent contexts separate lanes under a shared capacity limit.
[Refresh and accept](../internal/manager/lease.go) check inventories before
and after a result. A disk revision change closes existing MCP transports,
closes the keeper and builds its replacement. The
[readiness barrier](../internal/supervisor/barrier.go) waits for gopls
initial load and runs a separate offline package check. Delivery pins keep
the result valid until the bounded transport operation completes. Closing
an MCP connection releases its lease. Unleased keepers follow the idle
policy. The editor branch uses a distinct LSP session and explicitly
selected overlay. [Architecture](architecture.md) · [Runtime](runtime.md) ·
[Editors](editors.md) · [Qualified backend](backend-patch.md)

### Usage scenarios and reuse boundaries

| Scenario | What is reused | Evidence |
| --- | --- | --- |
| One checkout and build profile, several agents | One keeper, its view and analysis, plus process and disk caches. Each agent owns an MCP transport. | Five clients, one generation, 20/20 searches. |
| Diverging worktrees in one repository | A compatible backend and eligible disk artifacts. Each root and overlay has its own live session. | M3 sibling churn plus the distinct-root Ptah cohort. |
| Independent projects | A backend only when shard profiles agree. Keepers and results stay project-scoped. | Five projects on default settings. Twenty simultaneous clients and 20 distinct generations with extended limits. |
| Long-lived editor and saved-file agents | Compatible process and disk cache. The editor and saved-file keeper have separate LSP sessions. | Concurrent editor and disk probes preserved distinct symbols. |
| Agent explicitly attached to editor | The selected editor's own session, documents and analysis. The agent still has an MCP connection. | Concurrent saved and attached searches proved no cross-result markers. |
| Short-lived MCP clients | Warm keeper and process as long as context remains resident. The control handshake and native MCP connection recur. | Four reconnect cycles retained the disk generation. |
| Close and reopen editor | A compatible process may remain. A new LSP session sends its own buffers. | The reopened editor saw its new marker and excluded the old overlay. |

Raw records include the [default](../research/performance-evidence/request-control.json)
and [extended](../research/performance-evidence/request-extended.json) runs.
At five clients the default run measured 61.10 ms median for a shared
checkout and 63.40 ms for distinct projects, with 20 queries each and up
to five simultaneous calls. Twenty projects on extended limits completed
80 queries with 85.74 ms median while queries were issued by up to eight
workers. An additional idle keeper from the earlier phases remained.
These phases use the same backend binary and offer warm reattachment
measurements. Connection creation was sequential. A separately
instrumented queue measurement does not isolate maximum-throughput
startup bursts.

At five clients, p95 was 75.0 ms for the shared checkout and 103.2 ms
for five independent projects. At 20 projects, p95 was 128.6 ms.
The [default limit trial](../research/performance-evidence/request-default-capacity.json)
held the first eight of 20 attempted project clients and retained 12
refusals. The eight admitted clients completed all 32 queries.
The [isolated residency sequence](../research/performance-evidence/request-residency-full-product.json)
sampled 366.22 MiB PSS at one client, 383.76 MiB at five clients, and
367.12 MiB after four disconnected. Every state had one keeper and
five memory samples. This one sequence includes transient runtime
and filesystem effects.

## Confirmed bottlenecks

![Ptah query and save latencies, measured request stages, and 12 minutes of CPU and physical memory samples.](scale-figures/request-path.svg)

### Warm route, repeated resolution and I/O

The [small trace](../research/performance-evidence/request-trace.json)
observed two `go env` calls and one `go mod` call in each of 20 warm
saved-file queries. A separate [execve trace](../research/performance-evidence/request-syscalls.json)
counted the same 40 environment calls and 20 module calls. The small
trace observed three inventory scans per query. The
profile resolves the selected entry point, runs the SDK probe again, and
hashes the Go executable on every resolution. The measured executable
was 17,256,487 bytes. The small fixture's own inventory hashes 86 bytes
per scan. The [broker CPU profile](../research/performance-evidence/request-profile.json)
attributed 1.66 s of 2.66 s sampled CPU to SHA-256 and 0.69 s to Linux
syscalls during the mixed control workload. Allocation samples highlight
`io.copyBuffer`, buffered readers, and JSON decode buffers. Block and
mutex samples include normal channel waiting and SSE reader teardown.
The [cumulative CPU pass](../research/performance-evidence/request-cumulative-profile.json)
attributed 2.42 s of 3.77 s to `workspace.fileDigest`. Block totals
aggregate concurrent goroutines.

The [Ptah control](../research/performance-evidence/request-large.json)
took 8.77 s to initialize the first MCP connection and 10.73 s to
initialize and validate its first native result. For 20 subsequent
queries, p50 was 1,225 ms, p95 was 1,996 ms and the range was 1,208–2,046 ms.
The [Ptah trace](../research/performance-evidence/request-large-trace.json)
found 69.21 MiB per inventory, with a median 397 ms scan. Warm refresh
took 802 ms, including the subscription scan. Result acceptance took
397 ms, native search 39 ms, and binding revalidation 22 ms. The trace
also captured overlapping idle sweeps. Logical bytes hashed describe
application reads. Page cache can satisfy those reads without physical I/O.

Scans are scoped to selected read roots, declared external dependencies,
configured filters and forced workspace files. The implementation uses
open-root and identity checks before publishing an inventory. Generated
source, embedded resources and permitted local replacements can increase
the scan volume. Excluding paths from an inventory requires evidence that
module selection, asset dependencies and build tags stay sound. The watcher
regressions exercise symlinks, changed roots, excluded nested projects
and path aliases. [Inventory implementation](../internal/watch/scan.go)

### Save, reload and readiness

| Ptah save type | n | First correct answer p50 | Observed range |
| --- | ---: | ---: | ---: |
| Ordinary save | 4 | 5.15 s | 5.08–5.43 s |
| Preserved size and mtime | 4 | 5.19 s | 5.10–5.32 s |

Each save produced the new symbol on its first semantic query. On the
small module, one ordinary save took 107 ms and one equal-size/equal-mtime
save took 113 ms. A workspace declaration change explicitly refused the
old binding and took 231 ms to reconnect and receive a correct result.
These small mutation timings have one observation per condition.

On the four traced ordinary Ptah saves, keeper construction took 4.01 s
median. Opening the LSP session took 28 ms, waiting for initial workspace
load 2.23 s, and the broker's second metadata check 0.94 s. Native MCP
reconnection took 2.25 ms. Inventory validation surrounded the native
query and restart path. Repeated saves preserve the process and existing
disk cache while replacing the keeper, its per-view live analysis, and
downstream clients' native transports. A profile or dependency
declaration change additionally invalidates the binding.

An incremental design needs a same-session acknowledgement for the disk
revision that native semantic requests will read. It needs to cover
file additions, replacements, import graph changes, build tags,
generated/embedded inputs and external dependencies. Reload on changed
configuration, lost events, unknown topology, or failed snapshot
validation. The private backend's generation-scoped file cache fixes and
the editor notification fence are relevant contracts. [Patch ledger](backend-patch.md)

### Churn, queues, and retention

Warm MCP launch, initialize, one search and shutdown took 165 ms median
for four cycles, with a 115–187 ms range. A single editor reopen and
validated overlay took 258 ms. Native transport reuse is distinct from
keeper reuse. A 20-context control confirmed independent requests stay
within the shared process and configured admission limits.

The native regression
[TestNativeSessionBudgetPreservesPinnedEditor](../internal/service/performance_native_test.go)
uses a budget of two native sessions. The next context was explicitly
refused. The live editor retained its backend epoch and continued to
answer LSP and attached MCP requests. A separate
[pinned-drain probe](../research/goplsd-patches/pinned-drain-probe.patch)
waited for maintenance to reach `editor_pinned`. The established saved-file
client then received a resource refusal in three runs, while the editor's
overlay remained readable. The manager closes saved-file keepers before
the supervisor reports that the editor blocks rotation. The
[observations](../research/performance-evidence/pinned-drain.json) use a
small budget and a 20 ms poll interval to exercise this ordering.

The configured production default is 100 native sessions per process,
including attempted editor and keeper starts. A pinned editor can
prevent automatic rotation. Draining and starting a replacement process
releases process-global caches after ownership and outstanding delivery
conditions permit it.

The [12-minute idle run](../research/performance-evidence/request-idle.json)
started with two warm keepers, one leased by a connected agent. The first
sample after the unleased keeper's eviction was at 330 s. The pinned
keeper and compatible backend stayed live and answered at 720 s. Sampled
PSS from broker, backend and launchers was 60.65 MiB at the start and
63.34 MiB at the end. Two descriptors on the broker and two on the
backend were released. The cgroup used 3.08 CPU seconds over the interval.
The running processes reported zero physical read bytes. The release of a
session and the operating system's physical memory accounting are separate
observations.

Existing cancellation, partial-delivery and context gate tests cover
slow or canceled clients independently of the timing runs. The
[small request trace](../research/performance-evidence/request-trace.json)
observed 30 lane admissions in each five-client phase, including
initialization. Their p95 wait was 13.92 ms on the shared keeper and
0.005 ms across distinct contexts. The result describes the observed
contention with five clients and this module.

The
[native churn run](../research/performance-evidence/native-churn.json)
executed for 903.75 s on macOS ARM64. It verified 4,005 semantic calls,
445 external writes, 44 explicit backend restarts and 89 idle evictions.
The harness and embedded service reached 63.33 MiB RSS and 76–77 live
goroutines in the samples. The largest sampled backend RSS was 405.31 MiB.
The workload closed all owned sessions and processes. These RSS samples
include shared pages, and their result is specific to the native fixture
and its accelerated 300 ms idle policy.

To rerun native churn after building the qualified backend, set the Go
and native fixture variables in `make private-service`. Use
`GOPLSD_SOAK_DURATION=15m`, `GOPLSD_SOAK_SEED=8675309` and an absolute
`GOPLSD_SOAK_REPORT` with
`go test ./internal/service -run '^TestNativeSoak$' -count=1 -timeout 20m`.
The pinned-drain probe applies to a separate clean copy of `ea0b7f6`.
Run `go test -race ./internal/service -run '^TestObserveNativeBudgetWithPinnedEditor$' -count=3`
with the same native fixture variables to reproduce its outcome.

## PoC findings

| Change | Measured outcome | Qualification boundary |
| --- | --- | --- |
| Shared watcher and freshness observation | Warm Ptah p50 fell from 1,210–1,223 to 824–831 ms. p95 fell from 1,234–1,237 to 831–841 ms. Broker logical reads fell from 4.38 to 3.03 GiB per 20 requests. | Two pairs with opposite order. Full post-result check and reconstruction remain in place. |
| Workspace warm-load patch with content validation | Same-root restart 1.88 s → 0.35 s, 90 correctness matches and six expected damaged-cache refusals. | Pinned upstream stack. Sibling restart stayed around 3.56 s. |
| Content-keyed `typerefs` | Identical sibling produced 0 new records versus 1,770; median 3.59 s → 3.45 s. | Payload contains dependency reachability facts. Type objects, locations, and overlays retain their own scope. |

Two additional policy experiments isolate the cost of eager work.

| Policy experiment | Measured outcome | Qualification boundary |
| --- | --- | --- |
| Open-file diagnostics | At 10 worktrees 27.08 → 23.11 GiB PSS, 611 → 306 CPU s, 59.93 → 28.16 s readiness. Post-GC live heap fell about 40%. | Different push-diagnostics policy. Open-file error/recovery and rooted navigation passed. 50 and 100 requests reached 45 and 43 verified worktrees under the guard. |
| Spaced editor scanning | At 10 static worktrees p50 1,516 → 630 ms and query CPU 336 → 92 s. | One static-fixture attribution trial. The hour interval delays background disk updates. |

The [Ptah report](ptah-scale.md) has the raw comparisons, hardware and
runtime boundaries, and reproducible chart generation. No benchmark
qualifies new defaults. The candidate cache boundaries include selected
files and build settings, dependency identities, Go and backend
versions, workspace declarations, path-sensitive artifacts and overlays.

The [shared observation patch](../research/goplsd-patches/shared-watch-observation.patch)
captures the subscriber set before its full scan. For an unchanged
snapshot, the manager uses that scan for both watcher delivery and
pre-request freshness. It keeps the independent post-result scan.
A changed snapshot follows the existing keeper rebuild path. Across the
[control](../research/performance-evidence/request-large-full-product.json),
[candidate](../research/performance-evidence/request-inventory-poc.json), and
[reversed](../research/performance-evidence/request-inventory-poc-reverse.json)
[pair](../research/performance-evidence/request-large-control-reverse.json),
all 32 saves and four independent final probes passed. Ordinary save
p50 remained around 5 s. Query-phase cgroup CPU fell from 34.77–35.08 s
to 23.70–23.82 s. The test suite covered rejected observation delivery,
generated and embedded inputs, external roots, pinned-root replacement,
overlay isolation, and cancellation under the race detector. Qualification
still needs concurrent registration changes and a second real corpus.
Reproduce by applying the patch to `ea0b7f6`, building a separate broker,
and running `--mode large` in control/candidate/candidate/control order.

## LSP baseline and capacity attribution

The completed 1–10-worktree LSP cells favor shared gopls for readiness
and request latency. With one worktree, routing through goplsd adds
444 ms to the measured median. The 25- and 50-worktree broker rows
establish capacity under this workload and policy. The different numbers
of verified roots prevent equal-load memory comparisons at those counts.
The startup rate, time spent in native analysis, and retained live heap
must be controlled before attributing the capacity difference to cache reuse.

| Ptah worktrees | Broker/shared readiness | Broker/shared query p50 | Broker PSS savings |
| ---: | ---: | ---: | ---: |
| 1 | 1.72× | 3.46× | −26.4% |
| 5 | 1.42× | 3.37× | 2.2% |
| 10 | 1.67× | 2.25× | 4.9% |

The [single-worktree repeat](../research/performance-evidence/lsp-single.json)
interleaves three cold namespace trials per architecture. Each admits one
LSP client and issues eight verified warm requests. Both routes use the
same qualified backend. The median was 167.37 ms directly and 779.97 ms
through the broker, with p95 of 258.76 ms and 1,075.24 ms respectively.
The first cohort's 444 ms gap therefore reproduces with a larger observed
gap in the repeat.

### Exact-head polling attribution

The parallel-manifest branch repeated the direct shared-gopls control at
`32eeb2d` after the filesystem fast path was implemented. Both arms used the
same qualified backend, pinned source revision, build profile, prepared
caches, semantic probe, six-way admission and query concurrency, 12-CPU
quota, and 44 GiB memory limit. Each cell below contains three complete
trials. That yields 24 verified queries per one-worktree arm, 120 per
five-worktree arm, and 240 per ten-worktree arm.

| Worktrees | Mode | Ready | Initialization CPU | Steady PSS | Query p50 | Query p95 |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 1 | Shared gopls | 7.59 s | 68.54 s | 3.67 GiB | 181 ms | 408 ms |
| 1 | goplsd, 1 s poll | 9.19 s | 79.48 s | 4.15 GiB | 664 ms | 1,145 ms |
| 1 | goplsd, 1 h poll | 9.70 s | 73.80 s | 3.44 GiB | 192 ms | 331 ms |
| 5 | Shared gopls | 36.64 s | 352.85 s | 12.85 GiB | 574 ms | 985 ms |
| 5 | goplsd, 1 s poll | 56.45 s | 509.56 s | 11.66 GiB | 1,285 ms | 2,004 ms |
| 5 | goplsd, 1 h poll | 39.91 s | 358.36 s | 12.76 GiB | 580 ms | 836 ms |
| 10 | Shared gopls | 78.26 s | 625.24 s | 24.22 GiB | 845 ms | 2,504 ms |
| 10 | goplsd, 1 s poll | 116.64 s | 1,094.91 s | 21.31 GiB | 1,602 ms | 4,001 ms |
| 10 | goplsd, 1 h poll | 77.55 s | 647.05 s | 26.35 GiB | 709 ms | 1,800 ms |

The default broker is 3.67x, 2.24x, and 1.90x slower than shared gopls at
one, five, and ten worktrees. Deferring the periodic poll changes those p50
ratios to 1.06x, 1.01x, and 0.84x. Its p95 is 19%, 15%, and 28% lower than
the corresponding shared-gopls result. Initialization CPU is within 8% at
one worktree and within 4% at five and ten.

The one-hour interval is an attribution control, not a production policy. It
delays external file observation and therefore does not meet the freshness
contract. The result isolates the per-context polling loop as the dominant
warm latency and scaling cost. The production replacement must feed a bounded
dirty bitmap from platform change journals, validate only dirty manifest
indexes, and fall back to complete reconciliation after overflow, gaps, or an
unsupported filesystem. The final response fence remains mandatory.

The sparse-poll PSS values are not evidence of semantic sharing. Changing the
background work and readiness duration also changes garbage-collection and
page-reclamation phase. A settled-memory cohort is still required. The raw
[default](../research/performance-evidence/pr67-direct-confirm.json) and
[sparse-poll](../research/performance-evidence/pr67-poll-1h.json) runs retain
all observations and workload headers.

### Why the initial shared process reached fewer worktrees

The [paced shared trial](../research/performance-evidence/ptah-shared-paced.json)
used one initializer, at least 11 s between scheduled starts, the same
qualified backend executable, and six query workers after admission.
The first and last admission started 539 s apart. The original broker
completed all admission and readiness checks in 537 s. The paced control
finished those checks in 544 s. The two runs hold all 50 clients while
querying and match the saved digest for the real symbol and every isolated
overlay check.

| Fifty requested worktrees | Shared, six initializers | Shared, paced one initializer | Broker, six initializers |
| --- | ---: | ---: | ---: |
| Verified worktrees | 18 | **50** | **50** |
| Steady PSS | 42.23 GiB for 18 | **25.88 GiB** | 28.26 GiB |
| Peak sampled PSS during readiness | 42.21 GiB | 26.10 GiB | 28.69 GiB |
| Ready wall time | Partial | 544.21 s | 537.43 s |
| Ready CPU time | Partial | 2,183 s | 6,350 s |
| Requests completed at full load | Partial | 400 | 400 |
| Query p50 / p95 | Partial | **103 / 176 ms** | 7,411 / 8,816 ms |
| Query CPU time | Partial | **88 s** | 5,960 s |

The earlier ceiling of 18 was an admission guard reached during overlapping
initializations, with zero kernel OOM kills. Serial, paced initialization
was sufficient to fit 50 in the same budget and had lower steady PSS in
the observed comparison. This intervention changes concurrency and the
time available between loads. It does not isolate garbage collection,
background diagnostics, and filesystem cache effects within that interval.
There is one 50-root trial per policy. The result needs no cross-worktree
semantic sharing to explain the original capacity observation.

### Single-worktree LSP latency

![The one-worktree polling comparison and the 50-worktree admission-rate control.](scale-figures/lsp-attribution.svg)

On an unchanged worktree, increasing the poll interval from one second
to one hour reduced the broker median from **780 ms to 170 ms**. Direct
shared gopls was **167 ms**. The p95 values were **1,075 ms**, **306 ms**,
and **259 ms** respectively. Each policy has 24 verified requests.
The one-hour interval delays external file observation. It isolates the
background polling cost on the static fixture. A qualified editor
configuration still needs timely observation and response fencing.
[Long-interval control](../research/performance-evidence/lsp-single-sparse-poll.json)

The editor sends each semantic request through its session operation lane.
The periodic poll acquires the same lane. It then reads the entire
inventory, sends changes, waits for the native synchronization request,
and reads the inventory again. The long-interval control changes just the
broker's poll frequency on a static checkout. It delays detection of disk
changes and serves as attribution. The LSP traces isolate dispatch lock
wait from end-to-end query time. These paths are separate from the three
saved-file MCP inventories. [Editor polling](../internal/editor/session.go) ·
[Editor refresh](../internal/editor/state.go)

In the [instrumented run](../research/performance-evidence/lsp-single-trace.json),
21 of 24 requests waited during an overlapping editor refresh. Request
p50 was 802 ms and dispatch lock wait p50 was **762 ms**. Median background
refresh took 1,210 ms. The median per-request residual after subtracting
its lock wait was **43 ms**. The wait samples and experiment that changes
polling frequency point to the same production path.

Initialization has a separate cost. In the [direct handshake control](../research/performance-evidence/lsp-single-shared-init.json)
the median initialize response took 1.39 ms. The instrumented broker's
initialize response took 623 ms. Before forwarding initialization,
the broker resolved the project five times at about 21 ms each, hashed
the initial inventory in 417 ms, and launched the backend in 66 ms
(stage medians). Later polls also ran during workspace loading and the
readiness probes. Reducing polling frequency improved uninstrumented
broker full readiness to 7.55 s. The main direct repeat had 5.43 s
median full readiness, so the initial gap remains material.

Reproduce using the arguments under the [Ptah baseline](ptah-scale.md#reproduce-the-cohort-comparison).
Keep the same disposable CPU and memory limits. Apply
[`request-trace.patch`](../research/goplsd-patches/request-trace.patch)
followed by [`lsp-dispatch-trace.patch`](../research/goplsd-patches/lsp-dispatch-trace.patch)
to a separate broker executable for the tracing run.

```sh
common=(--worktrees /tmp/ptah-worktrees --prepared /tmp/perf-cache \
  --backend /tmp/gopls --manifest /tmp/gopls.manifest.json --rounds 8)
python3 scripts/scale_worktrees.py measure "${common[@]}" --broker /tmp/goplsd \
  --counts 1 --modes shared broker --jobs 1 --trials 3 --output /tmp/lsp-single.json
python3 scripts/scale_worktrees.py measure "${common[@]}" --broker /tmp/goplsd \
  --counts 50 --modes shared --jobs 1 --query-jobs 6 --admission-spacing 11 \
  --output /tmp/ptah-shared-paced.json
python3 scripts/scale_worktrees.py measure "${common[@]}" --broker /tmp/goplsd \
  --counts 1 --modes broker --jobs 1 --trials 3 --broker-poll-interval 1h \
  --output /tmp/lsp-single-sparse-poll.json
python3 scripts/scale_worktrees.py measure "${common[@]}" --broker /tmp/goplsd-trace \
  --counts 1 --modes broker --jobs 1 --trials 3 --trace-broker \
  --output /tmp/lsp-single-trace.json
python3 scripts/scale_worktrees.py measure "${common[@]}" --broker /tmp/goplsd \
  --counts 1 --modes shared --jobs 1 --trials 3 --output /tmp/lsp-single-shared-init.json
python3 scripts/scale_attribution_report.py --output /tmp/lsp-attribution.svg
```

Use the same private backend, fixture, SDK, LSP settings and semantic
oracle for the gates. Compare both offered and observed concurrency.
Hold the full cohort alive while sampling PSS. Include incomplete runs
and verify equivalent work after each edit or dependency change.

| Metric | Acceptance target for changes |
| --- | --- |
| Warm broker overhead | Keep p50 and p95 within 10% of shared gopls at 1, 5 and 10 worktrees. Aim for 5% when load and semantics match. |
| Workspace initialization | Full cohort ready within 110% of the shared baseline for each comparable complete cohort. |
| Physical memory at 10 worktrees | At least 30% lower steady PSS under the same active workload and admission schedule. |
| Physical memory at 50 worktrees | All 50 worktrees and 400 requests complete at or below 28.26 GiB steady PSS, with the measured latency distribution as a regression check. |
| Ordinary save | First correct semantic answer on the existing keeper generation. Invalidate the route when its workspace identity or dependency profile changes. |

## Prioritized implementation plan

| Priority | Change | Confirmed problem | Measured or expected effect | Complexity | Correctness risks | Acceptance criterion |
| --- | --- | --- | --- | --- | --- | --- |
| P0 | Share a coherent inventory between watch delivery and request validation. Introduce ordered dirty-file events with bounded full reconciliation on gaps. | Three 69.21 MiB scans per warm Ptah query. Editor polling holds the same lock as dispatch. | Measured 32% lower p50 for sharing. Event-driven target is ≥50% fewer logical bytes and Ptah p50 <600 ms. | High | Missed events, equal-stat writes, stale result from a racing writer, nested roots, embedded assets, and alien local replacement. | Differentiate unchanged, ordinary save, equal-stat save, overflow and replacement fixtures against an independent backend. Measure bytes and p95 with PR limits. |
| P0 | Keep a saved-file keeper across proven source-only updates via a native snapshot acknowledgement. | A correct Ptah update takes 5.15 s, with 4.01 s in keeper construction. | Expected target ordinary-save p50 <2 s. Separate measurement for declarations and topology changes. | High | Wrong or stale snapshot, edits during loading, stale package selection, and leaked native clients. | Keep the native generation for stable source saves, match independent symbols/references, and force a rebuild or refusal under missing events or changed configuration. |
| P1 | Separate immutable SDK verification from repeated workspace resolution. Reuse content-keyed declaration parsing and validated launch facts. | 21.12 of 22.94 ms in small warm binding check; two Go environment probes, one module read, and a 16.46 MiB executable hash per query. | Expected ≥50% less warm routing time on the small module. Retain an explicit conservative path for mutable Go launchers. | Medium | Replaced SDK/wrapper, changed environment, new ancestor workspace, stale module or local replacement. | Test same-size tool replacement, changed launcher output, build tags, external replacements, profiles and go.work changes. Require current identities and ≤1 Go subprocess for an unchanged verified workspace query. |
| P1 | Qualify warm-load rehash across release targets. | Repeated same-checkout initialization discards validated metadata. | Measured 5.4× in the Ptah probe. Target ≥2× on two public corpora after correctness qualification. | Medium | Metadata trust across mutable source, cache damage, version/dependency mismatch, differing roots. | Differential matrix matches under supported platforms and toolchains. Cold startup and changed-root cases remain within a declared regression budget. |
| P1 | Reserve a rotatable shard before closing healthy keepers. | Three native probes lost an established saved-file route during a blocked rotation. | Expected availability improvement for pinned editor sessions. Residency and capacity impact are unmeasured. | Medium | Race with a new editor, retiring operations, or consumed startup reservations. | Keep existing agents and overlays responsive while an editor blocks rotation. Bound additional commitments and verify post-disconnect reclamation. |
| P2 | Offer a navigation-focused per-session profile with explicit diagnostics semantics. | Eager whole-workspace diagnostics increase retained syntax/type memory and CPU. | Measured −40% post-GC heap on ten worktrees. Effect with mixed IDE/MCP workloads is pending. | Medium | Error clearing, coverage of in-scope diagnostics, accidental sharing of background policy with IDEs. | Test mixed sessions in one process, full and open-file diagnostics, independent semantic oracle, and inactivity/churn. Collect PSS and first-request tails. |

### Three next tasks

1. **Measure and cut duplicate inventories.** Add stage and byte counters
   for each caller, use one root/profile coordinator with a versioned
   inventory, and preserve error behavior on missed or ambiguous changes.
   Gate on equal-stat edits, event overflow, symlink and workspace
   replacement, and ≥50% fewer bytes in the unchanged Ptah trace.
2. **Prototype source-only keeper update.** Introduce a versioned native
   acknowledgement for an observed disk revision. Keep the full rebuild
   path on profile, workspace or ambiguous graph changes. Gate on
   same-generation normal saves, independent-oracle correctness, cancellation
   and a Ptah median from write to answer below 2 s.
3. **Remove repeated SDK and declaration checks from the warm route.**
   Define an immutable verified SDK lifetime, attach a content-keyed
   declaration cache, and revalidate the mutable inputs. Keep wrapper
   and SDK replacement tests. Require unchanged-query routing time to fall
   at least 50% on the small module and rerun the multi-module correctness
   and OS-specific suites.

## Uncertainties and follow-up experiments

- The primary Ptah comparison has one run per architecture and count.
  Repeat the ten, 25 and 50 cells with a frozen order schedule to estimate
  run-to-run variation and the latency cost of context contention.
- The 100-worktree diagnostics experiment was guarded at 43 verified
  roots. The shipped broker has 64 concurrent IPC slots. A 100-client
  baseline needs a deliberate admission design and a separately measured
  resource budget.
- A same-stat write can invalidate a stat-only cache while preserving
  size and mtime. A future event-first design needs gap detection and
  bounded digest reconciliation. Quantify false refreshes and external
  mutation latency under load before advancing it.
- The experiments cover the observed semantic paths and dependency
  summaries. They do not estimate cross-worktree sharing for all live
  syntax, type objects, references or diagnostics. A versioned,
  position-independent intermediate representation and divergence corpus
  would be necessary to justify that broader project.
- The saved-file cohort timed a fixed symbol workload and small
  lifecycle cases. Compare search, definition, references, diagnostics,
  slow clients, renames and workload-specific tails on separately frozen
  profiles before adopting a different product default.
