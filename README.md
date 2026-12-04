# goplsd

A local service for sharing Go code intelligence across projects, Git worktrees and AI agents.

**Status: portable v1 and indexed saved-file agent release candidates.**
Register projects, discover worktrees, attach native MCP clients, and forward
independent editor LSP sessions. Agents can explicitly select one editor's
unsaved state. Optional per-user services and verifiable native packages are
implemented; portable v1 requires the separate [release
acceptance](docs/m2-acceptance.md) workflow, while the indexed profile is
bounded by the reports linked below. Start with the
[runtime guide](docs/runtime.md), [editor setup](docs/editors.md) and
[installation guide](docs/install.md). The service uses a
[pinned private gopls variant](docs/backend-patch.md); the stock adapter and
[M0 experiment](docs/feasibility.md) remain independent compatibility evidence.

## Purpose

A developer may have several Go projects, multiple checkouts of the same module, and several agents working concurrently. The intended service gives these clients predictable context selection, retained analysis sessions, and bounded resource use without configuring a separate MCP port for every checkout.

Gopls already provides a shared LSP daemon and native attached MCP endpoints. The problem is broader lifecycle and workspace management; it should not be described as universal lack of Git worktree support. The [upstream evidence](docs/upstream-evidence.md) separates existing capabilities from missing integration.

## Choosing an agent path

`goplsd mcp --indexed` is the resource-saving path for several agents working
from saved files in related worktrees. It shares immutable package artifacts,
keeps checkout-local deltas, and supports definition, references, and a batch
of those operations. Put the related lookups for one task in
`goplsd_index_batch`; the checkout is validated once and every result comes from
one generation. The [indexed acceptance report](docs/indexed-agent-acceptance.md)
records the ten-agent resource, latency, correctness, and sustained-use limits.
The [in-memory completion report](docs/in-memory-optimization-completion.md)
records the optimization stop rule, retained costs, and sustained-memory gate.

The indexed profile is deliberately narrower than gopls: one module,
`GOWORK=off`, `CGO_ENABLED=0`, the declared target, supported build tags, and
saved files only. It does not expose diagnostics, refactoring, arbitrary gopls
settings, complete generic-method reference search, or an editor's unsaved
buffers. A single warm definition can also be materially faster through direct
gopls than through the indexed path. Use ordinary `goplsd mcp` for one-off
native-tool latency, broader language-server features, unsupported indexed
queries, or explicit editor attachment. The [runtime guide](docs/runtime.md#indexed-saved-file-queries)
contains the exact profile and fallback rules.

The first indexed attach builds an in-memory semantic index. With an empty Go
build cache, a prepared module cache, and a fast Linux arm64 host, the measured
first correct attach times were:

| Pinned corpus | 4 CPU | 6 CPU | 8 CPU |
| --- | ---: | ---: | ---: |
| Large application | 40.33 s | 29.88 s | 25.81 s |
| `golang/tools` | 7.75 s | 5.95 s | 5.14 s |

These are environment-specific measurements, not minimum hardware guarantees.
The qualified first-run window starts `goplsd serve` with
`--request-timeout 120s`, matching the fixed 120-second initialization
envelope. The default service request budget is 30 seconds and can end a cold
attach earlier. In either case the error is retryable: leave the daemon running
and repeat the same `initialize` call so it can use the work already completed.
Do not restart the daemon between attempts. The [acceptance
report](docs/indexed-agent-acceptance.md#cold-first-start-and-retry) records the
cache state, raw observations, and same-daemon retry proof.

## Behavior and boundaries

- Register projects and discover their worktrees without eagerly loading all of them.
- Keep each checkout and build profile independent, including checkouts with identical module paths.
- Share a warm disk-based analysis context among agents using the same checkout and profile.
- Share immutable in-memory package artifacts and checkout-local deltas among
  related saved-file agents that explicitly select `mcp --indexed`.
- Preserve native gopls MCP tools through a standard stdio bridge.
- Keep saved-file analysis separate from each editor’s unsaved buffers and attach agents only through an explicit session handle.
- Track external changes, expose readiness and freshness, and unload idle contexts under a resource policy.
- Run as a local service for the current user on macOS, Linux, and Windows, subject to platform acceptance tests.

The foreground service, management CLI, editor forwarding, optional login
services and reproducible unsigned packages are implemented. Native IPC, editor
isolation and platform lifecycle are mandatory CI gates. A separate sustained
qualification run is required for portable v1. M3 scaling research remains open.

## Design and delivery

The service keeps native gopls semantics: one backend per compatible process
profile, persistent LSP keepers, and a separate native MCP connection per client.
A small pinned patch adds authenticated MCP, owner lifetime binding, structured
readiness and filesystem-cache generation invalidation. The patch ledger records
reproducers, source identities, maintenance and removal criteria.

| Milestone | Delivery gate |
| --- | --- |
| [M0](https://github.com/go-extras/goplsd/milestone/1) | Foundation, executed stock-backend feasibility, and tested shared contracts |
| [M1](https://github.com/go-extras/goplsd/milestone/2) | Correct, isolated, usable headless service |
| [M2](https://github.com/go-extras/goplsd/milestone/3) | Editor integration, platform services, and portable release validation |
| [M3](https://github.com/go-extras/goplsd/milestone/4) | Measured scaling and justified optimizations |

Read the [architecture](docs/architecture.md), [roadmap](docs/roadmap.md), and [contribution guide](CONTRIBUTING.md). Implementation should follow the linked stories and their automated acceptance criteria.

## Development

```sh
go mod download
make tools
make check
make private-backend
```

On Linux, run the architecture experiment with the preferred Go toolchain:

```sh
make backend-tools
make feasibility
```

The [development guide](docs/development.md) lists prerequisites, supported Go
versions, individual checks, and CI coverage. [AGENTS.md](AGENTS.md) routes coding
agents to the relevant repository skills; their [research report](docs/skills-research.md)
records the Stokaro and external sources and adaptation decisions.

## License

Original goplsd material is licensed under [MIT](LICENSE). Adapted development configuration and upstream patch context retain their [third-party notices](THIRD_PARTY_NOTICES.md). The external Go backend remains under its upstream BSD license; the private build emits `LICENSE.upstream` beside the binary and manifest.
