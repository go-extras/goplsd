# Delivery roadmap

The live [umbrella issue #1](https://github.com/go-extras/goplsd/issues/1) tracks all 34 stories. Individual issues are the source of truth for acceptance criteria, current progress, and implementation evidence. M0 has the CLI/tooling foundation, the [executed S02 experiment](feasibility.md), and [S33's tested contracts](contracts.md). The [development guide](development.md) records the implemented scope; M1's runtime and qualification gates are described below. Story identifiers remain stable even though GitHub issue numbers are different.

M1 builds on [S03's qualified backend adapter](compatibility.md) with the
[headless runtime](runtime.md). The [acceptance map](m1-acceptance.md) records all
nineteen stories, production packages and required validation gates. Issue closure
and milestone completion follow the consolidated M1 PR and its CI/review results.

## Milestones

| Milestone | Stories | Outcome |
| --- | ---: | --- |
| [M0 — Evidence and foundations](https://github.com/go-extras/goplsd/milestone/1) | 3 | Repository/tooling foundation, executed same-module-path worktree feasibility, and shared readiness/error contracts |
| [M1 — Usable shared service](https://github.com/go-extras/goplsd/milestone/2) | 19 | Project/worktree registry, build profiles, retained keepers, native MCP, freshness, scoped edits, resource limits, recovery, and observability |
| [M2 — Portable v1 release](https://github.com/go-extras/goplsd/milestone/3) | 8 | Editor integration, isolation/fault gates, macOS/Linux/Windows lifecycle, packaging, executable documentation, and v1 qualification |
| [M3 — Measured scale and extensions](https://github.com/go-extras/goplsd/milestone/4) | 4 | Reproducible measurements, an opt-in shared saved-file index, and explicit cross-project search |

## Priorities and dependencies

Priorities describe delivery importance, not incident severity or a strict global sequence. Milestones and prerequisite links determine implementation order.

- **P0:** architecture, correctness, isolation, and release gates.
- **P1:** implementation, operability, portability, and measurement work. M0–M2 items are required for v1; M3 measurement remains a later milestone.
- **P2:** optional extensions and evaluated optimization research.

The prerequisite column defines the implementation dependency graph. Other story references in prose describe integration points, not additional prerequisites. The graph was checked for cycles and for prerequisites assigned to a later milestone. Release qualification also requires the milestone-wide gates below.

## Starting sequence

1. [S01 · #2](https://github.com/go-extras/goplsd/issues/2) establishes the repository, executable boundaries, and reproducible validation commands.
2. [S02 · #3](https://github.com/go-extras/goplsd/issues/3) executes the stock-gopls/keeper/native-MCP experiment on real worktrees with identical module paths and divergent APIs. Record a failed experiment as a failure and revise the design if needed.
3. [S33 · #34](https://github.com/go-extras/goplsd/issues/34) fixes readiness, error, inactive-workspace, deadline, cancellation, and overload contracts using that evidence.
4. [S03 · #4](https://github.com/go-extras/goplsd/issues/4) establishes the supported backend adapter. Backend supervision/IPC/keeper work and project/worktree resolution can then progress according to their prerequisites.
5. Complete the integrated M1 service before the M2 editor/platform/release gates. Keep M3 experiments independent of portable v1 acceptance.

## M0 — Evidence and foundations

| Story | Priority | Scope | Prerequisites |
| --- | --- | --- | --- |
| [S01 · #2](https://github.com/go-extras/goplsd/issues/2) | P0 | Establish the repository, CLI foundation, and deterministic developer/CI baseline | None |
| [S02 · #3](https://github.com/go-extras/goplsd/issues/3) | P0 | Execute a feasibility spike using stock gopls, two same-module-path worktrees, and native attached MCP | [S01 · #2](https://github.com/go-extras/goplsd/issues/2) |
| [S33 · #34](https://github.com/go-extras/goplsd/issues/34) | P0 | Define structured readiness, failure, cancellation, and overload contracts | [S01 · #2](https://github.com/go-extras/goplsd/issues/2), [S02 · #3](https://github.com/go-extras/goplsd/issues/3) |

## M1 — Usable shared service

| Story | Priority | Scope | Prerequisites |
| --- | --- | --- | --- |
| [S03 · #4](https://github.com/go-extras/goplsd/issues/4) | P0 | Define supported gopls versions and reliable handshake, endpoint discovery, and protocol readiness | [S02 · #3](https://github.com/go-extras/goplsd/issues/3), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S04 · #5](https://github.com/go-extras/goplsd/issues/5) | P0 | Supervise the shared backend with race-safe singleton startup and verified process identity | [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S05 · #6](https://github.com/go-extras/goplsd/issues/6) | P0 | Enforce private per-user IPC and isolate every backend endpoint, including native MCP TCP | [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S04 · #5](https://github.com/go-extras/goplsd/issues/5) |
| [S06 · #7](https://github.com/go-extras/goplsd/issues/7) | P0 | Implement a complete minimal keeper LSP client with configuration and capability handling | [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S07 · #8](https://github.com/go-extras/goplsd/issues/8) | P0 | Persist project registrations and versioned configuration | [S01 · #2](https://github.com/go-extras/goplsd/issues/2), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S08 · #9](https://github.com/go-extras/goplsd/issues/9) | P0 | Discover Git worktrees and maintain correct checkout identities | [S07 · #8](https://github.com/go-extras/goplsd/issues/8), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S09 · #10](https://github.com/go-extras/goplsd/issues/10) | P0 | Resolve Go workspaces and module boundaries for each checkout | [S07 · #8](https://github.com/go-extras/goplsd/issues/8), [S08 · #9](https://github.com/go-extras/goplsd/issues/9), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S10 · #11](https://github.com/go-extras/goplsd/issues/11) | P0 | Resolve build profiles and shard incompatible backend environments | [S02 · #3](https://github.com/go-extras/goplsd/issues/3), [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S07 · #8](https://github.com/go-extras/goplsd/issues/8), [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S11 · #12](https://github.com/go-extras/goplsd/issues/12) | P0 | Manage headless contexts with isolated keeper sessions, deduplicated creation, and pinned lifetimes | [S04 · #5](https://github.com/go-extras/goplsd/issues/5), [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S06 · #7](https://github.com/go-extras/goplsd/issues/7), [S07 · #8](https://github.com/go-extras/goplsd/issues/8), [S08 · #9](https://github.com/go-extras/goplsd/issues/9), [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S12 · #13](https://github.com/go-extras/goplsd/issues/13) | P0 | Bridge MCP stdio to native attached MCP while preserving schemas, instructions, and cancellation | [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S13 · #14](https://github.com/go-extras/goplsd/issues/14) | P0 | Route every request to an explicit workspace context, including fileless tools and multi-context agents | [S08 · #9](https://github.com/go-extras/goplsd/issues/9), [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S12 · #13](https://github.com/go-extras/goplsd/issues/13), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S15 · #16](https://github.com/go-extras/goplsd/issues/16) | P0 | Implement client-owned file watching with correct registration lifecycle | [S06 · #7](https://github.com/go-extras/goplsd/issues/7), [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S16 · #17](https://github.com/go-extras/goplsd/issues/17) | P0 | Enforce freshness barriers and recover from missed filesystem changes | [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S13 · #14](https://github.com/go-extras/goplsd/issues/14), [S15 · #16](https://github.com/go-extras/goplsd/issues/16), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S17 · #18](https://github.com/go-extras/goplsd/issues/18) | P0 | Constrain semantic edits to the intended context and validate versions | [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S13 · #14](https://github.com/go-extras/goplsd/issues/14), [S16 · #17](https://github.com/go-extras/goplsd/issues/17), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S18 · #19](https://github.com/go-extras/goplsd/issues/19) | P0 | Prove nested-worktree isolation and resolve filter compatibility gaps | [S02 · #3](https://github.com/go-extras/goplsd/issues/3), [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S13 · #14](https://github.com/go-extras/goplsd/issues/14), [S15 · #16](https://github.com/go-extras/goplsd/issues/16), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S19 · #20](https://github.com/go-extras/goplsd/issues/20) | P1 | Bound active contexts, request queues, and backend resource growth | [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S16 · #17](https://github.com/go-extras/goplsd/issues/17), [S20 · #21](https://github.com/go-extras/goplsd/issues/21), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S20 · #21](https://github.com/go-extras/goplsd/issues/21) | P1 | Recover backend failures and upgrade binaries without stale session reuse | [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S04 · #5](https://github.com/go-extras/goplsd/issues/5), [S06 · #7](https://github.com/go-extras/goplsd/issues/7), [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S16 · #17](https://github.com/go-extras/goplsd/issues/17), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S21 · #22](https://github.com/go-extras/goplsd/issues/22) | P1 | Expose actionable status, doctor diagnostics, and bounded observability | [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S07 · #8](https://github.com/go-extras/goplsd/issues/8), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S25 · #26](https://github.com/go-extras/goplsd/issues/26) | P1 | Define upstream compatibility policy and validate targeted lifecycle patches | [S02 · #3](https://github.com/go-extras/goplsd/issues/3), [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S06 · #7](https://github.com/go-extras/goplsd/issues/7) |

## M2 — Portable v1 release

M1 S16/#17 establishes saved-file freshness. M2 implements its overlay-specific
criterion in S14/#15 and the required disk-refresh gate with two editors in
S26/#27, as recorded by the dated scope decision in #17. The
[M2 acceptance map](m2-acceptance.md) connects each implementation to its native
gate. Qualification requires the complete portable candidate workflow and its
immutable evidence; completing M1 alone does not qualify unsaved editor state.

| Story | Priority | Scope | Prerequisites |
| --- | --- | --- | --- |
| [S14 · #15](https://github.com/go-extras/goplsd/issues/15) | P1 | Forward editor LSP sessions and explicitly attach agents to selected unsaved editor state | [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S04 · #5](https://github.com/go-extras/goplsd/issues/5), [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S06 · #7](https://github.com/go-extras/goplsd/issues/7), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S12 · #13](https://github.com/go-extras/goplsd/issues/13), [S13 · #14](https://github.com/go-extras/goplsd/issues/14), [S17 · #18](https://github.com/go-extras/goplsd/issues/18), [S20 · #21](https://github.com/go-extras/goplsd/issues/21), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S26 · #27](https://github.com/go-extras/goplsd/issues/27) | P0 | Gate releases on cross-client isolation and fault-injection integration tests | [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S06 · #7](https://github.com/go-extras/goplsd/issues/7), [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S12 · #13](https://github.com/go-extras/goplsd/issues/13), [S13 · #14](https://github.com/go-extras/goplsd/issues/14), [S14 · #15](https://github.com/go-extras/goplsd/issues/15), [S15 · #16](https://github.com/go-extras/goplsd/issues/16), [S16 · #17](https://github.com/go-extras/goplsd/issues/17), [S17 · #18](https://github.com/go-extras/goplsd/issues/18), [S18 · #19](https://github.com/go-extras/goplsd/issues/19), [S19 · #20](https://github.com/go-extras/goplsd/issues/20), [S20 · #21](https://github.com/go-extras/goplsd/issues/21), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |
| [S27 · #28](https://github.com/go-extras/goplsd/issues/28) | P1 | Install and manage a macOS LaunchAgent with a predictable tool environment | [S04 · #5](https://github.com/go-extras/goplsd/issues/5), [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S20 · #21](https://github.com/go-extras/goplsd/issues/21), [S21 · #22](https://github.com/go-extras/goplsd/issues/22) |
| [S28 · #29](https://github.com/go-extras/goplsd/issues/29) | P1 | Support Linux systemd user services and a portable foreground mode | [S04 · #5](https://github.com/go-extras/goplsd/issues/5), [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S20 · #21](https://github.com/go-extras/goplsd/issues/21), [S21 · #22](https://github.com/go-extras/goplsd/issues/22) |
| [S29 · #30](https://github.com/go-extras/goplsd/issues/30) | P1 | Deliver Windows per-user lifecycle and authenticated local IPC parity | [S04 · #5](https://github.com/go-extras/goplsd/issues/5), [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S20 · #21](https://github.com/go-extras/goplsd/issues/21), [S21 · #22](https://github.com/go-extras/goplsd/issues/22) |
| [S30 · #31](https://github.com/go-extras/goplsd/issues/31) | P1 | Build verifiable releases with pinned backend versions and platform packages | [S01 · #2](https://github.com/go-extras/goplsd/issues/2), [S03 · #4](https://github.com/go-extras/goplsd/issues/4), [S25 · #26](https://github.com/go-extras/goplsd/issues/26), [S26 · #27](https://github.com/go-extras/goplsd/issues/27) |
| [S31 · #32](https://github.com/go-extras/goplsd/issues/32) | P1 | Document executable editor and agent workflows plus contributor contracts | [S05 · #6](https://github.com/go-extras/goplsd/issues/6), [S07 · #8](https://github.com/go-extras/goplsd/issues/8), [S09 · #10](https://github.com/go-extras/goplsd/issues/10), [S10 · #11](https://github.com/go-extras/goplsd/issues/11), [S12 · #13](https://github.com/go-extras/goplsd/issues/13), [S13 · #14](https://github.com/go-extras/goplsd/issues/14), [S14 · #15](https://github.com/go-extras/goplsd/issues/15), [S16 · #17](https://github.com/go-extras/goplsd/issues/17), [S17 · #18](https://github.com/go-extras/goplsd/issues/18), [S21 · #22](https://github.com/go-extras/goplsd/issues/22), [S27 · #28](https://github.com/go-extras/goplsd/issues/28), [S28 · #29](https://github.com/go-extras/goplsd/issues/29), [S29 · #30](https://github.com/go-extras/goplsd/issues/30), [S30 · #31](https://github.com/go-extras/goplsd/issues/31) |
| [S32 · #33](https://github.com/go-extras/goplsd/issues/33) | P0 | Qualify v1 with portable release acceptance, migration, and sustained-use checks | [S19 · #20](https://github.com/go-extras/goplsd/issues/20), [S20 · #21](https://github.com/go-extras/goplsd/issues/21), [S21 · #22](https://github.com/go-extras/goplsd/issues/22), [S25 · #26](https://github.com/go-extras/goplsd/issues/26), [S26 · #27](https://github.com/go-extras/goplsd/issues/27), [S27 · #28](https://github.com/go-extras/goplsd/issues/28), [S28 · #29](https://github.com/go-extras/goplsd/issues/29), [S29 · #30](https://github.com/go-extras/goplsd/issues/30), [S30 · #31](https://github.com/go-extras/goplsd/issues/31), [S31 · #32](https://github.com/go-extras/goplsd/issues/32) |

## M3 — Measured scale and extensions

The original cache experiments produced a narrower production result:
`goplsd mcp --indexed` shares immutable semantic package artifacts across
related agent worktrees while retaining a verified delta for each checkout.
It is not native gopls feature parity. The public readiness boundary is the
[indexed acceptance report](indexed-agent-acceptance.md): ten saved-file agents,
one module, the declared build profile, definition/references, explicit refusal
outside supported coverage, and ordinary native gopls as the fallback. Issues
[#44](https://github.com/go-extras/goplsd/issues/44),
[#51](https://github.com/go-extras/goplsd/issues/51),
[#53](https://github.com/go-extras/goplsd/issues/53), and
[#55](https://github.com/go-extras/goplsd/issues/55) retain the performance,
snapshot, qualification, and in-memory completion evidence. Persistent index
storage is outside this delivery and remains unstarted. The
[in-memory completion report](in-memory-optimization-completion.md) records the
explicit PASS/BLOCKED gate without authorizing storage work. The first indexed
attach rebuilds the in-memory index. Initial attachment uses the fixed
120-second initialization envelope independently of the shorter ordinary
request budget and exposes a retryable timeout so the client can continue on
the same daemon; this release does not hide that cold-start cost behind
persistence.

| Story | Priority | Scope | Prerequisites |
| --- | --- | --- | --- |
| [S22 · #23](https://github.com/go-extras/goplsd/issues/23) | P1 | Measure startup, latency, and memory against reproducible backend baselines | [S02 · #3](https://github.com/go-extras/goplsd/issues/3), [S06 · #7](https://github.com/go-extras/goplsd/issues/7), [S11 · #12](https://github.com/go-extras/goplsd/issues/12), [S19 · #20](https://github.com/go-extras/goplsd/issues/20), [S21 · #22](https://github.com/go-extras/goplsd/issues/22) |
| [S23 · #24](https://github.com/go-extras/goplsd/issues/24) | P2 | Evaluate upstream warm workspace-load caching before retaining a performance fork | [S22 · #23](https://github.com/go-extras/goplsd/issues/23), [S25 · #26](https://github.com/go-extras/goplsd/issues/26) |
| [S24 · #25](https://github.com/go-extras/goplsd/issues/25) | P2 | Prototype path-independent worktree caching with explicit invalidation boundaries | [S22 · #23](https://github.com/go-extras/goplsd/issues/23), [S23 · #24](https://github.com/go-extras/goplsd/issues/24) |
| [S34 · #35](https://github.com/go-extras/goplsd/issues/35) | P2 | Add explicit cross-project search with provenance and partial results | [S13 · #14](https://github.com/go-extras/goplsd/issues/14), [S16 · #17](https://github.com/go-extras/goplsd/issues/17), [S17 · #18](https://github.com/go-extras/goplsd/issues/18), [S19 · #20](https://github.com/go-extras/goplsd/issues/20), [S33 · #34](https://github.com/go-extras/goplsd/issues/34) |

## Release and completion gates

Portable v1 is qualified by [S32 · #33](https://github.com/go-extras/goplsd/issues/33) after the required M0–M2 stories, including their platform and integration evidence. The release must demonstrate independent same-module-path worktrees; separate editor overlays and saved-file contexts; deterministic file-based and fileless routing; freshness after external changes and event loss; bounded retention, bytes, queues, and cancellation; endpoint ownership; crash recovery; and usable installations on the declared supported platforms.

[S22 · #23](https://github.com/go-extras/goplsd/issues/23) provides later comparative measurements. [S23 · #24](https://github.com/go-extras/goplsd/issues/24) and [S24 · #25](https://github.com/go-extras/goplsd/issues/25) are evaluated research decisions and may close with a documented no-go outcome. [S34 · #35](https://github.com/go-extras/goplsd/issues/35) is an explicit read-only extension. None is an implicit prerequisite for portable v1.

The umbrella remains open until its complete roadmap checklist is resolved. A deferred or removed requirement needs an explicit decision and a linked follow-up. Closing a research decision must not be described as shipping an optimization.

## Evidence required when closing a story

- Link the implementation change or evaluated research decision.
- Record which acceptance criteria were demonstrated and the exact relevant backend/toolchain versions.
- Link reproducible automated validation and any material untested limitation.
- Update architecture, compatibility, configuration, or user documentation when behavior changes.

See [architecture](architecture.md), [upstream evidence](upstream-evidence.md), and [contribution guidance](../CONTRIBUTING.md).

