# Unified MCP workload

This experiment measures the cost of serving saved-file indexed navigation and
qualified native operations through one connection. It compares `mcp --hybrid`
with a client that selects `mcp --indexed` or ordinary `mcp` itself against
the same build of goplsd. Both arms open the native keeper on first use.
Only the split arm retains a separate native MCP connection for that agent.

## Results

Hybrid served the mixed workload with three MCP launchers instead of four.
Indexed definitions and references had medians within 3 ms of split MCP.
The two native operations were slower in the pooled hybrid samples, and the
hybrid process tree had higher median summed RSS. The comparison establishes
the cost of this workload and the reduction in client connections. It provides
no evidence of a hybrid latency or memory advantage.

The six successful cells ran in alternating order on Linux amd64 with Go
1.27.4, private gopls `v0.24.0-goplsd.2`, and broker source `6d512e9`. The
container had a four-CPU quota, 6 GiB of memory, and a 512-FD process limit.
The corpus ran on overlayfs. The kernel change journal was unavailable on that
filesystem, so both arms performed worktree checks. The [raw observations](../research/qualification/results/unified-mcp-x-tools-linux-amd64.json)
include the executable digests, sampled process counts, and service counters.

Figures are medians with observed minimum and maximum in brackets. First
attach is measured from launcher start through its first verified definition.
Warm request results are pooled across cells. CPU and memory figures summarize
the three cells per arm. The sample size is small for first attach and native
operations.

| Metric | Samples per arm | Hybrid | Split MCP |
| --- | ---: | ---: | ---: |
| First agent to first definition, ms | 3 | 3,484 [3,262–35,812] | 3,382 [3,070–6,048] |
| Later agent to first definition, ms | 6 | 439 [374–842] | 384 [354–1,096] |
| First native references response, ms | 3 | 2,445 [2,056–6,168] | 2,263 [2,189–5,327] |
| Warm indexed definition, ms | 72 | 69.1 [33.8–218.7] | 66.9 [40.8–160.3] |
| Warm indexed references, ms | 72 | 68.5 [37.7–185.1] | 66.5 [37.8–158.0] |
| Warm native references, ms | 6 | 516.6 [385.8–906.1] | 305.4 [250.8–567.0] |
| Warm native symbol search, ms | 6 | 493.6 [255.9–1,097.0] | 367.5 [255.9–869.6] |
| Whole warm workload wall time, ms | 3 | 3,322 [3,002–6,275] | 2,861 [2,729–4,711] |
| Warm process-tree CPU, s | 3 | 6.27 [5.81–8.42] | 5.54 [5.19–7.49] |
| Process-tree CPU through warm workload, s | 3 | 16.36 [15.36–96.27] | 15.88 [15.10–22.16] |
| Steady process-tree RSS, MiB | 3 | 489.9 [417.4–663.0] | 446.6 [425.8–513.5] |
| Sampled peak process-tree RSS, MiB | 3 | 595.7 [425.8–725.7] | 522.0 [489.7–635.7] |
| Steady product processes | 3 | 6 [6–6] | 7 [7–7] |
| Steady product descriptors | 3 | 80 [66–80] | 88 [80–90] |

One hybrid cell had a 35.8 s first attach and 96.27 CPU-s through the warm
workload. The raw results retain it. Steady RSS favored hybrid in one pair and
split in two. The sample does not establish a stable difference in memory use.

Both arms retained three indexed contexts and zero native contexts before any
native call. Exactly 2 of 50 warm navigation requests per cell used the native
route, a scheduled 4% fallback rate. The two native searches are additional.
The broker recorded 54 indexed proof attempts and inventory scans in every
hybrid cell, and 51 in every split cell. Hybrid first checks the index for the
one initial and two warm fallback requests. Split routes all three directly to
native MCP. The measurements do not isolate the cost of the proof from other
differences between the LSP and native MCP paths.

During steady sampling both arms had one native backend and one native keeper.
Hybrid held zero persistent native client leases. Split held one. Immediately
after disconnect both retained three indexed contexts and one native context
with zero clients under the ordinary idle retention policy.

## Workload

- Use `golang/tools` at the revision in the [public qualification manifest](../research/qualification/open-corpus.json).
  Three agents use three linked worktrees with the same test-inclusive
  `linux/amd64` profile, `CGO_ENABLED=0`, and `GOWORK=off`. No editor connects.
- Each agent initializes and requests the definition of the real `packages.Load`
  call in `cmd/deadcode`. The first agent then requests references to a
  type-parameter method from a small fixture added identically to each
  worktree. This query exercises a reference relation the index refuses.
- In each of eight warm rounds each agent requests the definition and references
  of `packages.Load`. The first agent also requests two type-parameter method
  reference sets and two native symbol searches over the eight rounds.
  Each agent issues one request at a time. Agents run concurrently.
- Every arm starts a fresh service and gopls cache. Go build and module caches
  are shared and warm. Corpus preparation, dependency downloads, and the
  independent LSP oracle run before timing. The OS page cache is uncontrolled.

The oracle runs the pinned private gopls binary directly over LSP. Both arms
must return the same checkout-relative UTF-16 spans for indexed operations.
Hybrid fallback must match the LSP spans with the requesting checkout's URI
and fresh native provenance. The native MCP `go_symbol_references` result in the
split arm uses the constraint method's qualified name and exposes file and line
without an end column. The verifier checks the count and exact file/line
multiset. Both arms verify the search symbol and file. Isolation across
divergent worktrees is covered by the native differential integration test.

## Reproduce

Use the Go SDK and qualified backend from the public corpus manifest. Run this
on Linux amd64 as the ordinary user who owns the benchmark paths. Prepare the
checkout and caches before invoking the driver.

```sh
revision=1f9922d1dcc5836d5c5bcb552c8fed230f885372
git init "$corpus"
git -C "$corpus" fetch --depth=1 https://github.com/golang/tools.git "$revision"
git -C "$corpus" checkout --detach FETCH_HEAD
GOWORK=off CGO_ENABLED=0 GOMAXPROCS=4 go -C "$corpus" list -p=4 -deps -export -test ./...
make private-backend
go build -trimpath -o .tools/goplsd ./cmd/goplsd
python3 scripts/scale_hybrid_mcp.py --source "$corpus" --broker .tools/goplsd \
  --backend .tools/private-gopls/gopls --manifest .tools/private-gopls/gopls.manifest.json \
  --agents 3 --rounds 8 --repetitions 3 --memory-metric rss --output "$output"
```

The sampler reads Linux `/proc` and covers the broker, MCP launchers, backend
tree, and descendants. It excludes the harness and oracle. CPU includes
reaped child ticks where the kernel exposes them. The 500 ms sampling interval
can miss short peaks. Steady memory is the median of five snapshots taken one
second apart with all clients still connected. The standard mode measures PSS
through `smaps_rollup`. This container denied `smaps_rollup` and `smaps` access
even for a same-user direct child, so the recorded mode sums per-process RSS
from `statm`. RSS counts resident shared pages in each process that maps them.

The existing [indexed-only acceptance criteria](indexed-agent-acceptance.md)
apply to `mcp --indexed`. This workload exercises a different connection and
reports hybrid resource use separately. `TestNativeEditorAndIndexedMCPIsolation`,
`TestIndexedMCPDifferentialEdits`, and `TestIndexedMCPDifferentialTestVariants`
passed with the qualified backend under the race detector on macOS arm64.
The original ten-agent performance qualification was not repeated for this
opt-in interface.
