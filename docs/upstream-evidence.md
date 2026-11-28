# Upstream evidence and open assumptions

**Source baseline:** released `gopls/v0.24.0` at `1f9922d1dcc5836d5c5bcb552c8fed230f885372`, checked on 2026-11-28. The [S02 execution record](feasibility.md) now demonstrates the two-worktree keeper/native-MCP construction on Linux. It records the earlier research-snapshot mismatch and the exact module/toolchain identity. A broader version compatibility matrix remains [S03](https://github.com/go-extras/goplsd/issues/4).

## What upstream already provides

| Evidence | Consequence for goplsd |
| --- | --- |
| [Daemon documentation](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/doc/daemon.md) describes shared LSP execution and forwarders. | A shared process does not need to be invented. |
| [serve.go](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/cmd/serve.go) passes the LSP stream server to attached MCP when both listeners are configured. | One backend can expose LSP sessions and their native MCP tools. |
| [lsprpc.go](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/lsprpc/lsprpc.go) creates a session per connection and shuts it down when the connection ends. | Warm context retention requires a live keeper, not only a live process. |
| [mcp.go](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/mcp/mcp.go) routes `/sessions/{id}` to the matching session/server. | Native tools can be reused without implementing a semantic adapter. |

The LSP extensions `gopls/handshake` and `gopls/sessions` expose the current connection's session identity. These are gopls-specific interfaces; their compatibility must be tested. The debug address is not the MCP address, and the inspected handshake does not return an MCP listener address.

The executed fixture obtains each ID on its actual keeper connection and
records it with a fresh backend epoch. Native tool schemas/results, reconnect,
and retired-endpoint refusal are checked by the required S02 CI job.

## Distinctions that shape the design

**Worktree support is not a single capability.** A separately initialized checkout, several same-module-path checkouts in one client, a nested checkout, and a detached MCP server started in the wrong directory are different cases. The project must reproduce each supported topology instead of declaring all worktrees supported or unsupported. [Gopls workspace documentation](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/doc/workspace.md) describes the relevant workspace model.

**Attached and detached MCP differ.** Attached MCP operates within an existing LSP session and can see its unsaved buffers. Detached MCP uses a headless session. [Upstream #78668](https://github.com/golang/go/issues/78668) tracks dynamic multi-workspace MCP, while [#75270](https://github.com/golang/go/issues/75270) discusses discovery and port management. Proposed commands in issue comments are not released functionality. Our candidate design uses attached endpoints backed by broker-owned keepers.

**Shared process is not unlimited deduplication.** Gopls has session-specific state and a persistent cache that already enables reuse across processes. The [implementation overview](https://go.dev/gopls/design/implementation) explains these layers. Savings between worktrees must be measured, including the cost of paths, build variants, metadata, and retained sessions.

## Known integration gaps

Initial-workspace progress marks the end of an attempt, not a complete success
or freshness guarantee. The executed fixture combines it with known positive
API/symbol sentinels before accepting clean diagnostics. The
[shared readiness contract](contracts.md) requires the production adapter to
establish load and freshness evidence explicitly; it does not invent an
upstream readiness or flush method.

The inspected MCP listener binds TCP and reports its address through logging. Structured endpoint discovery and effective private backend access require explicit work. Its session-exit callback also contains a TODO about closing SSE handlers/transports. The broker must close owned MCP connections before keeper teardown and test failure paths; that ordering alone is not evidence that every upstream leak is fixed.

Attached MCP is created with no roots callback in `serve.go`. MCP client roots therefore do not replace LSP workspace initialization or a working watcher. The keeper must implement the negotiated LSP client responsibilities. See [S03](https://github.com/go-extras/goplsd/issues/4), [S05](https://github.com/go-extras/goplsd/issues/6), [S06](https://github.com/go-extras/goplsd/issues/7), [S15](https://github.com/go-extras/goplsd/issues/16), and [S16](https://github.com/go-extras/goplsd/issues/17) in the [roadmap](roadmap.md).

## Worktree regressions and research follow-ups

These tracked cases are inputs to reproducible tests, not proof that every Git worktree fails. Recheck upstream status and exact affected versions when implementing the linked stories.

| Upstream case | Planned disposition |
| --- | --- |
| [#81641: nested module views and directory filters](https://github.com/golang/go/issues/81641), with [CL 836465](https://go.dev/cl/836465) | [S18](https://github.com/go-extras/goplsd/issues/19) tests actual nested worktrees with identical module paths. Excluding a child from its parent must coexist with an independently attached child context. A patch is accepted only with a matching regression. |
| [#81630: server-side watcher filtering](https://github.com/golang/go/issues/81630) | [S15](https://github.com/go-extras/goplsd/issues/16) owns negotiated client-side watch subscriptions; [S16](https://github.com/go-extras/goplsd/issues/17) reconciles missed events. Server-side fsnotify is not assumed to resolve the reported problem. |
| [Duplicate-module workspace fixture](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/test/integration/workspace/broken_test.go) | [S09](https://github.com/go-extras/goplsd/issues/10) preserves valid multi-module workspaces while refusing to combine competing copies of the same main module into one synthetic go.work. |
| [#83453: warm initial workspace load research](https://github.com/golang/go/issues/83453) | [S23](https://github.com/go-extras/goplsd/issues/24) measures an exact candidate revision against the supported baseline. Author-reported gains are not reproduced goplsd results, and same-root reload does not establish cross-worktree reuse. |

The pinned [native rename implementation](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/mcp/rename_symbol.go) returns a unified diff. [S17](https://github.com/go-extras/goplsd/issues/18) preserves that contract; it must not describe the result as an LSP WorkspaceEdit or automatically apply it.

## Fork and attribution policy

Prefer an external broker using stock gopls. Before patching upstream, keep a minimal reproducer and explain why configuration or orchestration cannot satisfy the acceptance criterion. Suitable narrow patches may address discovery, endpoint protection, cleanup, or a reproduced correctness defect.

A maintained fork requires an explicit patch inventory, upstream tracking links, pinned source revisions, regression tests, and a rebase/update policy under [S25](https://github.com/go-extras/goplsd/issues/26). Cache redesign follows measured evidence, not the existence of multiple worktrees.

Original goplsd code and documentation use this repository's MIT license. Copied or modified upstream Go code retains its applicable [BSD license](https://github.com/golang/tools/blob/gopls/v0.24.0/LICENSE) and notices. MIT licensing of the wrapper does not replace upstream attribution obligations.
