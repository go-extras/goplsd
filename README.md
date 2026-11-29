# goplsd

A planned local service for sharing Go code intelligence across projects, Git worktrees, editors, and AI agents.

**Status: M1 backend compatibility adapter.** The repository contains the CLI foundation, pinned tooling, tested readiness/error/request policy, and a [qualified stock-gopls adapter](docs/compatibility.md) for executable identity, keeper handshake, listener discovery, and native MCP initialization. The Linux experiment exercises it with two real worktrees and one backend; the [M0 feasibility record](docs/feasibility.md) preserves the original evidence. The production daemon remains M1 work. See the [development guide](docs/development.md) for implemented scope and commands, [umbrella issue #1](https://github.com/go-extras/goplsd/issues/1), and the [roadmap](docs/roadmap.md).

## Purpose

A developer may have several Go projects, multiple checkouts of the same module, and several agents working concurrently. The intended service gives these clients predictable context selection, retained analysis sessions, and bounded resource use without configuring a separate MCP port for every checkout.

Gopls already provides a shared LSP daemon and native attached MCP endpoints. The problem is broader lifecycle and workspace management; it should not be described as universal lack of Git worktree support. The [upstream evidence](docs/upstream-evidence.md) separates existing capabilities from missing integration.

## Intended behavior

- Register projects and discover their worktrees without eagerly loading all of them.
- Keep each checkout and build profile independent, including checkouts with identical module paths.
- Share a warm disk-based analysis context among agents using the same checkout and profile.
- Preserve native gopls MCP tools through a standard stdio bridge.
- Forward editor LSP sessions independently; attach an agent to a specific editor's unsaved state only when explicitly selected.
- Track external changes, expose readiness and freshness, and unload idle contexts under a resource policy.
- Run as a local service for the current user on macOS, Linux, and Windows, subject to platform acceptance tests.

These are requirements, not currently available features. The eventual CLI is expected to cover service lifecycle, project registration, MCP/LSP attachment, status, and diagnosis. Command names and configuration are not yet a released interface.

## Design and delivery

The preferred backend is stock gopls: one shared backend per compatible profile group, persistent LSP keeper connections, and native MCP endpoints bound to those sessions. Small upstream fixes or a narrowly maintained fork remain options where verified gaps require them.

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

Original goplsd material is licensed under [MIT](LICENSE). Adapted development configuration retains its [third-party notices](THIRD_PARTY_NOTICES.md). Running gopls as an external backend does not relicense it. Any future copied upstream Go code must retain its applicable BSD license and attribution; see [upstream evidence](docs/upstream-evidence.md#fork-and-attribution-policy).
