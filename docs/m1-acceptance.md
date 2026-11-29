# M1 implementation and acceptance map

M1 is delivered through one consolidated PR on top of the already merged S03
adapter. This map identifies production code and release gates; it does not turn
a skipped native test into qualification. The linked issues remain the detailed
acceptance contract, and the PR records the exact tested commit and CI results.

| Story | Implementation | Automated evidence |
| --- | --- | --- |
| [S03 / #4](https://github.com/go-extras/goplsd/issues/4) | [Backend qualification and discovery](../internal/backend) | Stock adapter unit regressions and unchanged [real feasibility harness](../internal/feasibility) |
| [S04 / #5](https://github.com/go-extras/goplsd/issues/5) | [Supervisor](../internal/supervisor), singleton locks, owned processes and inherited lifetime pipe/handle | Native supervisor tests: concurrent startup, actual handshake, crash/ownership and retirement |
| [S05 / #6](https://github.com/go-extras/goplsd/issues/6) | [Local IPC](../internal/localipc), [Windows ACLs](../internal/ownerfs), [private backend patch](../patches/gopls-v0.24.0-private-mcp.patch) | Native platform permissions, peer credentials, stale/replaced endpoints; patched upstream HTTP bearer qualification |
| [S06 / #7](https://github.com/go-extras/goplsd/issues/7) | [Keeper](../internal/keeper) with callbacks, capability handling and two-phase shutdown | Scripted LSP peers, overlapping IDs, registration/configuration, cancellation, malformed frames, denied applyEdit and shutdown callbacks |
| [S07 / #8](https://github.com/go-extras/goplsd/issues/8) | [Registry](../internal/project), versioned atomic persistence, revision CAS, CLI management | Independent writer processes, migration/corruption rollback, missing roots, aliases, private storage and CLI/control tests |
| [S08 / #9](https://github.com/go-extras/goplsd/issues/9) | [Discovery](../internal/workspace/discovery.go), physical checkout identity and incarnation | Real Git worktrees with unusual path bytes, bare/locked/prunable state, move, removal/recreation and resolver restart |
| [S09 / #10](https://github.com/go-extras/goplsd/issues/10) | [Workspace resolution](../internal/workspace/resolve.go) | go.work/off/explicit/ancestor modes, local replacements, duplicate modules, missing configuration and parse-time replacement |
| [S10 / #11](https://github.com/go-extras/goplsd/issues/11) | [Profiles and shard keys](../internal/workspace/profile.go) | Toolchain compatibility, concurrent target profiles, cache/backend incompatibility, offline and read-only policy inputs |
| [S11 / #12](https://github.com/go-extras/goplsd/issues/12) | [Manager](../internal/manager), lazy singleflight keepers and separate client transports | Fake backend concurrency, lease ownership, cancellation, TTL, generation replacement; native shared worktrees |
| [S12 / #13](https://github.com/go-extras/goplsd/issues/13) | [MCP bridge](../internal/bridge) and [CLI launcher](../internal/cli) | Native schema/result comparison, protocol errors, instructions, independent client cancellation, disconnect and bounded transport tests |
| [S13 / #14](https://github.com/go-extras/goplsd/issues/14) | [Routing](../internal/service/routing.go), fixed attachments and explicit multi-context dispatch | Root ambiguity, inactive/invalid distinction, canonical boundaries, changed configuration/incarnation and worktree interleaving |
| [S15 / #16](https://github.com/go-extras/goplsd/issues/16) | [Watch registrations and inventory](../internal/watch) | Relative/base patterns, registration ownership, unregister, ignored Git files, excludes, dropped-event reconciliation and resource limits |
| [S16 / #17](https://github.com/go-extras/goplsd/issues/17) | [Freshness and leases](../internal/manager/lease.go), generation-safe filesystem patch | Atomic/replaced/new files, same inode/size/mtime regression, pre/post observations, minimum sequence, load failure and cancellation |
| [S17 / #18](https://github.com/go-extras/goplsd/issues/18) | [Edit guard and audit](../internal/editguard), checked native proposals | Unified diffs and WorkspaceEdit/resource operations, URI/symlink/nested boundaries, external edit opt-in, content preconditions and effect audit |
| [S18 / #19](https://github.com/go-extras/goplsd/issues/19) | Parent filters plus independently resolved child contexts | [Native service matrix](../internal/service/native_test.go): sibling, nested ignored/visible, same-module APIs, references, diagnostics, rename, stable parent workspace and path recreation |
| [S19 / #20](https://github.com/go-extras/goplsd/issues/20) | Manager admission/fairness, independent budgets, transport bounds and shard retirement | Saturation, per-client queues, cancellation, TTL, process creation budget, fixed metrics cardinality and slow-reader limits |
| [S20 / #21](https://github.com/go-extras/goplsd/issues/21) | Bounded manager recovery, supervisor upgrade qualification and epoch invalidation | Crash/recovery budgets, stale replies, shutdown ownership, replacement validation and native reconnect gates |
| [S21 / #22](https://github.com/go-extras/goplsd/issues/22) | [Control/status/doctor](../internal/service/control.go), fixed metrics and support export | Healthy/unavailable control behavior, cold doctor, unchanged checkout, seeded secret redaction, 10,000-ID metrics cardinality |
| [S25 / #26](https://github.com/go-extras/goplsd/issues/26) | [Compatibility](compatibility.md), [patch ledger](backend-patch.md), pinned builder | Pristine-vs-patched regressions, watcher/SSE resource ownership measurements, private HTTP auth and executable/manifest refusal |

## Required evidence

The aggregate CI gate requires repository policy, lint/module/vulnerability
checks, native unit/smoke checks on the compiler/platform matrix, the stock
Linux worktree experiment, and the private service matrix on Linux/macOS/Windows.
The private job sets `GOPLSD_REQUIRE_PRIVATE_IPC=1`; native endpoint denial is a
failure, not a skip. Its real backend tests run twice after the patch builder's
upstream qualification regressions. The builder never downloads or executes
an unpinned latest backend.

Local tests use owned temporary directories and repositories. A restricted
executor which denies AF_UNIX can still run scripted protocol, registry,
filesystem, manager, edit-boundary and patched TCP authentication tests. It
cannot establish native private-socket runtime qualification. The final PR
must include passing native CI for the exact proposed revision.

## Explicit release boundaries

S16/#17 covers saved-file freshness in M1. Its original overlay-specific
criterion is retained, unchecked, in [S14/#15](https://github.com/go-extras/goplsd/issues/15),
with the required regression gate for disk refresh with two editor sessions in
[S26/#27](https://github.com/go-extras/goplsd/issues/27). The dated scope decision
in [#17](https://github.com/go-extras/goplsd/issues/17) records this allocation;
overlay freshness and isolation remain mandatory M2/v1 work, not demonstrated
M1 behavior.

M1 is disk-only. `goplsd lsp`, editor overlay attachment, service installation,
packaged releases and performance claims remain the corresponding M2/M3 work.
Native `go_vulncheck` is present in the unchanged catalog but denied at execution
until its subprocess effects can satisfy the same resource and write policy.
Client-root/configuration changes require controlled reconnection. Freshness is
a bounded observation contract, not an atomic snapshot against arbitrary writers.

The stock adapter is retained for comparison. Only the qualified private variant
can serve production contexts; version or manifest mismatch never falls back to
an unprotected endpoint. The [runtime guide](runtime.md) documents operational
limits, typed errors, configuration and recovery commands.
