# Indexed MCP service pilot

The indexed service returned the expected definitions and references in all
18 trials. With ten saved-file worktrees it used 467 MiB of steady process-tree
PSS, compared with 12,749 MiB for shared gopls and 23,778 MiB for independent
gopls. It took 7.21 seconds per warm query pair, compared with 235 ms and 94 ms
respectively. The measured memory reduction comes with a large latency and CPU
cost. The configuration is unsuitable for interactive requests at these
latencies.

![Steady PSS, warm query latency and CPU for all three modes](scale-figures/indexed-mcp-pilot.svg)

## Control results

Each cell ran once and performed four warm definition/reference pairs per
agent after workspace admission. Latency is the median across the pairs in
that cell. Each PSS value is the median of five post-burst samples.

| Workload | Active worktrees | Indexed PSS (MiB) | Shared PSS (MiB) | Independent PSS (MiB) | Indexed pair (ms) | Shared pair (ms) | Independent pair (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Saved files | 1 | 373 | 2,818 | 2,998 | 4,361 | 47 | 47 |
| Saved files | 5 | 414 | 7,319 | 12,039 | 5,231 | 87 | 69 |
| Saved files | 10 | 467 | 12,749 | 23,778 | 7,208 | 235 | 94 |
| Open editor | 1 | 5,286 | 6,220 | 6,614 | 4,714 | 54 | 98 |
| Open editor | 5 | 4,264 | 10,517 | 15,402 | 6,040 | 102 | 109 |
| Open editor | 10 | 3,234 | 14,004 | 25,837 | 7,793 | 553 | 197 |

The mixed workload includes a live editor with an unsaved buffer. All three
arms returned the editor's overlay definition and the agents' saved-file
answers. The indexed service retained one native editor session and one MCP
launcher per worktree. Mixed cells have different editor ages at the steady
sample because worktree admission and query bursts take different amounts of
time. For example, the indexed mixed sampled peaks were 6,697, 6,707, and
6,827 MiB at one, five, and ten worktrees.

The indexed arm serves the scoped saved-file definition/reference MCP
operations. Each native agent uses an LSP session and carries gopls's normal
analysis state. The mixed arms all include native editor analysis. PSS covers
owned servers, launchers, and descendants. The benchmark driver runs outside
the sampled product tree. See the [raw control runs](../research/performance-evidence/indexed-mcp-pilot.json)
and [validated aggregates](../research/performance-evidence/indexed-mcp-pilot-summary.json)
for ranges, counts, admission times, and CPU. The ten-worktree saved burst
used 351.31 CPU-seconds in indexed MCP, 10.84 in shared gopls, and 4.82 in
independent gopls.

## Where the warm time goes

A separate traced one-worktree run recorded 20 successful warm operations.
Each row's share divides its accumulated wall time by the accumulated
duration of all traced requests. Medians are computed per operation.

| Stage | Median (ms) | Share of request time |
| --- | ---: | ---: |
| External input validation | 1,428 | 62.24% |
| Checkout inventory | 731 | 31.99% |
| Workspace and profile resolution | 79 | 3.45% |
| Admission and lane wait | <0.01 | 2.27% |
| Semantic lookup | 1.00 | 0.044% |
| Remaining work in the routed call | 0.17 | 0.008% |
| Total routed call | 2,236 | 100% |

Every measured call scanned the checkout and the external input scope before
and after lookup. A checkout scan covered 72,572,151 bytes across 10,611
entries. An external scan covered 255,494,379 bytes across 14,910 entries.
Together they covered about 626 MiB per call. Workspace validation also ran
two `go env` calls, one `go mod` call, and 44 other resolution subprocesses
per operation. The [trace timing](../research/performance-evidence/indexed-mcp-timing.json),
[sanitized stage events](../research/performance-evidence/indexed-mcp-spans.tsv),
and [attribution totals](../research/performance-evidence/indexed-mcp-attribution.json)
show the calculation.

The [separate profile pass](../research/performance-evidence/indexed-mcp-profile-pass.json)
included startup, admission, and five warm pairs. `watch.Scan` accounted for
63.5% of sampled CPU and 86.5% of sampled allocation bytes cumulatively.
Linux syscalls and hardware SHA-256 accounted for 41.1% and 8.6% of sampled
flat CPU respectively. `io.copyBuffer` accounted for 77.7% of sampled flat
allocation bytes. The [profile summary](../research/performance-evidence/indexed-mcp-profiles.json)
includes the separate CPU, allocation, heap, block, mutex, and goroutine
views. The heap and goroutine samples were captured during shutdown. The
block and mutex views aggregate time across goroutines.

The next optimization should share the observed workspace and external input
versions across requests and keep the unchanged query path off full filesystem
scans. The correctness gate is to preserve fresh, isolated answers after normal
saves, equal-size and equal-mtime changes, dependency changes, and incomplete
filesystem event delivery. SDK and profile validation remain a separate
measured cost once the scans are removed. [Issue #51](https://github.com/go-extras/goplsd/issues/51)
tracks this work.

## Reproduce

The control broker was built from `85cda6ad5cd0ea0d4afa4b515371a8e54fcef088`.
The frozen public fixture revision was `e4bfb85d0da1aa1ca4ab3090301e0517c48b6980`.
The Go SDK and private gopls matched the executable hashes in the
[shared-index manifest](../research/shared-index/experiment.json). Both runs
used Linux amd64, a 12-CPU quota, a 44 GiB memory limit with zero extra swap,
and offline module resolution. Each cell started with a copied prepared Go
module and build cache and an empty gopls disk cache. The OS page cache was
uncontrolled. The service used raised context and initialization limits.

Use the [indexed measurement and tracing procedure](development.md#implemented-scope).
For the control, select `--contexts 1 5 10 --repeats 1 --rounds 4 --extended`.
For the stage timing, use the instrumented binary with `--rounds 10` and the
single indexed saved-file trial described there. The raw JSON records the
binary and harness digests. Runtime results cover one repeat on this platform.
