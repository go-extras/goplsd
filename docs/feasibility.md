# Stock gopls feasibility (S02)

This experiment is the executable architecture gate for
[S02](https://github.com/go-extras/goplsd/issues/3). It uses the released backend
without patches and exercises its native MCP tools through two independent
keeper LSP sessions. It is separate from the production service planned in M1.

## Reproduce

Use Linux, Git, Python, GNU Make, and the preferred Go toolchain from
[go.mod](../go.mod). Install dependencies before the offline fixture execution:

```sh
go mod download
make backend-tools
make feasibility
```

`make feasibility` runs `TestStockGoplsWorktrees` three times, with a ten-minute
test-process deadline. `FEASIBILITY_ARTIFACTS` selects the evidence directory;
the default is `.artifacts/feasibility`. CI runs this same target as a required
job and retains its evidence and failure transcripts for 14 days. A failing
assertion remains a failed gate.

The test is opt-in. Normal unit tests do not start gopls; the real experiment
requires `GOPLSD_TEST_GOPLS` to identify the selected backend executable and
`GOPLSD_TEST_GOPLS_VERSION` to identify its configured version. `make feasibility`
supplies both through the pinned installer and `scripts/tools.py pin gopls`,
which reads the single version configuration in `tools/versions.env`. Runtime Go
module downloads are disabled with `GOPROXY=off` and `GOSUMDB=off`.

## Exact backend baseline

| Component | Executed baseline |
| --- | --- |
| Backend module | `golang.org/x/tools/gopls@v0.24.0` |
| Release source revision | `1f9922d1dcc5836d5c5bcb552c8fed230f885372` |
| Backend module checksum | `h1:nPO/LffYa4sP62Ueuema5PPnZPGaZjGl+vZGvbTek4g=` |
| Backend build requirement | Go 1.27 or newer; this repository uses the preferred Go 1.27.4 |
| Native MCP client | Official `github.com/modelcontextprotocol/go-sdk` v1.8.0, SSE transport |
| goplsd compatibility floor | Go 1.26.11; the external backend's build requirement does not raise it |

The release revision was independently checked through the Git tag and the Go
module download's origin metadata. The earlier issue source links used
`68c23e03d41e70b3bf6a0f43cf8f5047097a8c3b`, a different research snapshot.
Runtime evidence in this document applies to the release revision above.
The native MCP `serverInfo.version` is not the gopls release version.

The executable's build version must match the configured pin exactly. Its main
module checksum must also match the audited source baseline in the fixture;
replacement modules are rejected. That checksum is qualification evidence for
the source and native protocol assertions, not a second version setting.
Changing only the configured pin cannot silently reuse the old source claim.
Reports distinguish the configured version from the verified executable and
populate the release source only after its build identity is accepted.

## What the experiment must establish

| Boundary | Assertion |
| --- | --- |
| Process sharing | Exactly one owned backend serves both real Git worktrees |
| Identity | Same module path, different physical checkouts, distinct keeper/session handles |
| Discovery | MCP listener comes from the owned backend's MCP log record; debug address is separate; session ID comes from each keeper itself |
| Initial loading | Observe completion of initial loading and then positively identify known workspace-specific API/symbol sentinels |
| Native tools | Check file context, package API, symbol search, references, diagnostics, and rename proposals using the advertised schemas |
| Diagnostic isolation | A deliberate error in A is reported for A; B is checked after its positive loading assertions |
| Proposal isolation | Rename results refer to the selected checkout and leave the fixture's source files unchanged |
| MCP lifetime | Reconnecting an MCP client preserves its keeper and session identity |
| Keeper lifetime | Closing A's keeper invalidates its native endpoint, including requests from an existing client; B remains usable |
| Cleanup | Close owned clients, sockets, and backend processes; preserve evidence outside the removed fixture |

The harness must reject RPC failures and native `isError` tool results. An empty
response is not a substitute for a known positive sentinel. Session IDs are
recorded with a backend instance identity rather than assumed to begin at 1.

## Observations and decision

**Decision: proceed with the stock-backend design for M1. No fork is required
for the scenario established by this gate.** On 2026-11-28 the Make target
passed three consecutive runs on Linux/amd64 with Go 1.27.4. A separate run
with the Go race detector also passed. The checked-in
[measurement summary](evidence/s02-linux-amd64.json) records each backend
epoch, binary and report hashes, keeper identities, process checkpoints,
readiness observations, native call counts, retirement behavior, and cleanup.

Each run created two real Git worktrees of one repository, both declaring
`example.com/feasibility`. A exposed `Alpha`; B exposed `Beta`. Exactly one
owned gopls process was observed after keeper initialization, while both native
MCP clients were attached, and after all semantic calls. Both clients negotiated
MCP `2025-11-25` using distinct session IDs obtained from their own keepers.

All six native tool families returned the selected checkout's source and
symbols. A's intentional `missingAlphaSymbol` diagnostic did not appear in B;
B's clean diagnostics followed successful positive symbol-search and package-API
sentinels. Rename proposals named the selected checkout's files, and hashes
confirmed that neither checkout was modified. Every run made 15 native tool
calls: 14 successful calls and the expected failure against a retired session.

Closing and reconnecting MCP A preserved keeper A and its identity. Closing
keeper A while its MCP client still existed removed A's route: HTTP probes,
a fresh attachment, and a call from the existing client failed with `404`.
B remained usable. Each run joined the backend process, verified connection
refusal on all three listeners, and found no remaining owned process-group
members. No final report failed or truncated its evidence. The race run
instrumented the harness and its SDK; the external stock gopls executable was
not rebuilt with race instrumentation.

Two earlier failed attempts are retained as failures in the evidence history:

- The local executor refused a Unix listener with `operation not permitted`.
  The final fixture uses stock TCP listeners bound to `127.0.0.1:0`. MCP and
  debug ports come from separate owned startup records. The LSP port is found
  through socket inodes held by the backend PID and Linux `/proc` tables,
  excluding those other listeners. No port is reserved and released for reuse.
- Stock `-listen.timeout=2s` exits with status 2 and the exact terminal message
  `gopls: timed out waiting for new connections`. The first completed semantic
  run failed because cleanup treated that source-defined idle exit as an
  unexpected crash. The final harness preserves the raw status and accepts only
  that precise idle outcome. Other nonzero exits and forced cleanup fail the
  gate; this does not make arbitrary backend failures successful.

This result establishes independent saved-file contexts with static files
present before initialization. It does not establish ongoing filesystem
freshness or a production-wide readiness detector. A future backend upgrade
must rerun this gate, inspect changed upstream contracts, and update its source
and measurement evidence. Changing a version constant alone is insufficient.

## Integration limits to carry into M1

Upstream's `Setting up workspace` progress completion means that the load
attempt finished. Its `AwaitInitialized` call does not expose the stored load
error through that notification. A fileless diagnostics request can also
report no diagnostics for an empty package graph. The fixture therefore uses
positive knowledge of its own source to establish the tested load result.
That is not a universal production readiness probe. The adapter must establish
its own evidence for the [readiness contract](contracts.md).

Native tool descriptions and schemas can differ: in this release,
`go_symbol_references` uses the schema property `symbol`. The test follows the
advertised schema. Native results often carry paths in textual content; rename
returns a unified diff, not an LSP `WorkspaceEdit`, and does not apply it.

Upstream removes the session route after keeper shutdown but does not eagerly
close every already-open SSE transport. The broker must own and close its MCP
clients. Never send LSP `exit` without the required shutdown sequence to a
shared backend: that path can terminate the whole process.

Structured MCP endpoint discovery, raw listener authentication, full filesystem
freshness, editor overlays, resource budgets, crash recovery, and native service
installation remain their own stories. Loopback TCP is not per-user
authorization. This experiment makes no memory-saving, latency, unlimited-scale,
nested-worktree, or portable-service claim.

## Primary source anchors

- [Release LSP sessions and handshake](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/lsprpc/lsprpc.go)
- [Release MCP routing and SSE lifetime](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/mcp.go)
- [Release initialization and workspace progress](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/server/general.go)
- [Release workspace diagnostics](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/server/diagnostics.go)
- [Release rename proposal](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/rename_symbol.go)
- [Release serve and idle shutdown handling](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cmd/serve.go)
- [Pinned RPC listener idle-timeout definition](https://github.com/golang/tools/blob/24a65270771e/internal/jsonrpc2/jsonrpc2.go)
- [MCP client SDK pin](https://github.com/modelcontextprotocol/go-sdk/tree/v1.8.0)
