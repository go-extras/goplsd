# goplsd

A planned local service for sharing Go code intelligence across projects, Git worktrees, editors, and AI agents.

**Status: development foundation.** A small CLI, tests, repository skills, and pinned developer/CI tooling are available. The daemon is still proposed; there is no installable product release. See the [development guide](docs/development.md) for the exact implemented scope and commands. The executable feasibility gate, **[S02](https://github.com/go-extras/goplsd/issues/3)**, remains open. Track delivery in [umbrella issue #1](https://github.com/go-extras/goplsd/issues/1) and the [roadmap](docs/roadmap.md).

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
| [M0](https://github.com/go-extras/goplsd/milestone/1) | Reproducible foundation and executed feasibility evidence |
| [M1](https://github.com/go-extras/goplsd/milestone/2) | Correct, isolated, usable headless service |
| [M2](https://github.com/go-extras/goplsd/milestone/3) | Editor integration, platform services, and portable release validation |
| [M3](https://github.com/go-extras/goplsd/milestone/4) | Measured scaling and justified optimizations |

Read the [architecture](docs/architecture.md), [roadmap](docs/roadmap.md), and [contribution guide](CONTRIBUTING.md). Implementation should follow the linked stories and their automated acceptance criteria.

## Development

```sh
make tools
make check
```

The [development guide](docs/development.md) lists prerequisites, supported Go
versions, individual checks, and CI coverage. [AGENTS.md](AGENTS.md) routes coding
agents to the relevant repository skills; their [research report](docs/skills-research.md)
records the Stokaro and external sources and adaptation decisions.

## License

Original goplsd material is licensed under [MIT](LICENSE). Adapted development configuration retains its [third-party notices](THIRD_PARTY_NOTICES.md). Running gopls as an external backend does not relicense it. Any future copied upstream Go code must retain its applicable BSD license and attribution; see [upstream evidence](docs/upstream-evidence.md#fork-and-attribution-policy).
