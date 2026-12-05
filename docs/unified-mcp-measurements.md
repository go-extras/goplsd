# Unified MCP workload

This experiment measures the cost of serving saved-file indexed navigation and
qualified native operations through one connection. It compares `mcp --hybrid`
with a client that selects `mcp --indexed` or ordinary `mcp` itself against
the same build of goplsd. Both arms open the native keeper on first use.
Only the split arm retains a separate native MCP connection for that agent.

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
reports hybrid resource use separately.
