# Unified MCP workload

This experiment measures the cost of serving saved-file indexed navigation and
qualified native operations through one connection. It compares `mcp --hybrid`
with a client that selects `mcp --indexed` or ordinary `mcp` itself against
the same build of goplsd. Both arms open the native keeper on first use.
Only the split arm retains a separate native MCP connection for that agent.

## Results

Hybrid served the mixed workload with three MCP launchers instead of four.
Median indexed definition and references times were 3% and 9% higher in
hybrid. Warm native references and symbol search had slightly lower pooled
medians in hybrid with substantially overlapping ranges. Hybrid had lower
summed RSS in two of three pairs. This run establishes a reduction in client
connections and descriptors. The small sample and wide ranges leave a
general latency or memory advantage unproven.

The six successful cells ran in alternating order on Linux amd64 with Go
1.27.4, private gopls `v0.24.0-goplsd.2`, and broker source `7494157`. The
container had a six-CPU quota, 8 GiB of memory, and a 512-FD process limit.
The driver launched the broker and MCP clients with `GOMAXPROCS=4`.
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
| First agent to first definition, ms | 3 | 7,796 [7,599–48,202] | 7,276 [7,078–7,449] |
| Later agent to first definition, ms | 6 | 909 [807–1,091] | 874 [752–1,110] |
| First native references response, ms | 3 | 10,638 [8,711–11,175] | 9,396 [9,111–10,083] |
| Warm indexed definition, ms | 72 | 231.1 [81.9–452.4] | 223.9 [98.9–432.2] |
| Warm indexed references, ms | 72 | 239.8 [95.6–381.5] | 219.8 [82.6–476.9] |
| Warm native references, ms | 6 | 1,124.7 [485.9–2,250.6] | 1,168.3 [450.9–2,446.9] |
| Warm native symbol search, ms | 6 | 1,683.5 [533.8–2,791.3] | 1,859.1 [550.9–2,794.0] |
| Whole warm workload wall time, ms | 3 | 10,197 [10,090–10,809] | 11,197 [9,103–11,366] |
| Warm process-tree CPU, s | 3 | 10.04 [9.82–10.10] | 10.06 [9.64–10.75] |
| Process-tree CPU through warm workload, s | 3 | 30.12 [29.69–105.05] | 29.14 [28.49–29.19] |
| Steady process-tree RSS, MiB | 3 | 877.1 [858.2–961.0] | 933.7 [879.2–991.6] |
| Sampled peak process-tree RSS, MiB | 3 | 892.4 [880.5–969.7] | 937.3 [894.2–1,003.7] |
| Steady product processes | 3 | 6 [6–6] | 7 [7–7] |
| Steady product descriptors | 3 | 68 [68–68] | 82 [82–82] |

One hybrid cell had a 48.2 s first attach and 105.05 CPU-s through the warm
workload. The raw results retain it. This series supersedes the earlier one,
whose shared `HOME` allowed reuse of the native disk cache. The series also ran
under different CPU and memory limits, so the two series cannot isolate the
effect of cache state on latency or RSS.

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
- Every cell starts a fresh service with a separate empty `HOME`. The managed
  backend derives its disk cache from that directory. The oracle has its own
  `HOME`. Go build and module caches are explicitly shared and prewarmed.
  Corpus preparation, dependency downloads, and the independent LSP oracle
  run before timing. The OS page cache is uncontrolled.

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
