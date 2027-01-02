# Architecture

The service implements the broker/keeper construction below, independent editor forwarding and explicit overlay attachment. The [M2 acceptance map](m2-acceptance.md) links portability and release gates. The [S02 experiment](feasibility.md) established its stock-backend construction, and the [S03 adapter](compatibility.md) preserves that qualification path. The [runtime guide](runtime.md), [private-backend patch ledger](backend-patch.md) and [acceptance map](m1-acceptance.md) describe the implemented boundaries and required native tests. Story IDs refer to the [roadmap](roadmap.md).

## Process and session model

A user-level broker owns configuration, context identity, session lifetime
and client routing. By default, `goplsd serve` runs the gopls core inside
the broker. Compatible worktrees can share type-checked packages. Each
editor has a separate session and keeps its unsaved text to itself.
The engine can still launch the Go command and compiler tools.

The service selects the engine at startup. The client selects which tools
to use when it connects. The default service has these paths.

```mermaid
flowchart TD
  E["Editor via LSP"] --> L["Editor session with private overlays"]
  A["Agent via MCP"] --> K["Saved-file session for this checkout and profile"]
  A -. "Explicit editor attachment" .-> L
  L --> G["Embedded gopls core"]
  K --> G
  I["Indexed MCP"] --> S["Saved-file index"]
  H["Hybrid MCP"] --> S
  H --> K
```

The broker holds an initialized LSP connection called a **keeper** for
each loaded headless context that needs a gopls session. The embedded
engine serves that session's MCP tools in process. Plain `goplsd mcp`
uses the saved files unless the agent explicitly attaches to an editor.
`mcp --hybrid` can use the index for navigation and the session for
other tools or a supported fallback. Choosing Hybrid on the default
service does not start a separate gopls.

The [private backend](runtime.md#embedded-engine) is a separate service
configuration for comparison. In that mode the broker supervises gopls
processes by compatible profile group. It connects MCP clients to the
selected session at `/sessions/<id>`. The same checkout and edit boundaries
apply in both service configurations.

An explicitly [indexed MCP connection](runtime.md#indexed-saved-file-queries) uses the same registry, admission, context and delivery checks. Its saved-file index shares immutable package artifacts for matching verified package inputs and retains a package delta for each checkout snapshot. Every latest request validates its own worktree source scope. External package directories, the SDK, and dependency configuration are pinned at attach and checked again after workspace configuration changes. Editor LSP and editor attachment use native sessions, which own their overlays independently. The [indexed acceptance report](indexed-agent-acceptance.md) and [in-memory completion report](in-memory-optimization-completion.md) record the qualified workload, direct controls, sustained lifecycle, and explicit stopping rule.

For indexed latest-generation reads, equal modification time and size prove a
stable file unchanged; files younger than two seconds are read again. Restoring
both old values is outside the supported contract. Filesystem events can start
a successor build early but do not establish freshness, so each request still
reconciles its selected worktree. A historical snapshot token selects an
immutable published generation and therefore reports that it is not fresh
against disk. Agent disconnect/reopen does not transfer editor overlays, and
the in-memory package artifacts remain subject to the service's ownership and
retention budgets. No persistent semantic-index format is part of this design.

This construction follows the inspected [serve](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cmd/serve.go), [LSP](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/lsprpc/lsprpc.go), and [MCP](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/mcp.go) code. The [S02 experiment](feasibility.md) preserves stock feasibility evidence. The M1 private-runtime matrix adds production supervision, routing, disk freshness and endpoint access checks.

## Context identity and routing

A project registry entry describes discoverable work; it does not imply a loaded context. Context identity combines physical checkout identity, resolved Go workspace roots, effective build profile, and compatible backend identity. The Git common directory groups related worktrees but must not merge their analysis. Branch names, module paths, and relative filenames are insufficient identities.

Workspace resolution must handle `go.work`, multiple modules, local replacements, nested checkouts, and path aliases. Two branches of one module remain separate contexts even when their module paths match. Creating a synthetic workspace containing every branch is not the proposed solution.

An ordinary MCP connection binds to one context. Fileless operations, including workspace search and diagnostics, inherit that binding. A call for another context names it explicitly, by its ID or, on a resilient connection, by an absolute path in its checkout; there is no daemon-global current workspace, and such a call does not change the binding. Client root changes cannot retarget an in-flight request. The opt-in [cross-project search](search.md) groups independently observed saved-file results with their checkout and generation. Automatic invocation outside Go has an explicit inactive behavior and must not launch a backend; an explicitly requested invalid root produces an error. [S07](https://github.com/go-extras/goplsd/issues/8)–[S13](https://github.com/go-extras/goplsd/issues/14) and [S33](https://github.com/go-extras/goplsd/issues/34) define these contracts.

## Discovery and configuration

The keeper obtains its session ID on its own LSP connection using the version-tested gopls handshake/session extension. A handle includes a backend epoch because numeric session IDs can be reused after restart. A separate inspection connection cannot provide the keeper's identity.

The stock MCP listener address is distinct from its debug address. The [S03 adapter](compatibility.md) preserves bounded version-tested stock discovery. Managed service mode instead requires a versioned authenticated-readiness record, disables debug, and verifies the owned process, executable, epoch and native initialization before admission. Arbitrary HTTP responses never establish endpoint ownership.

Each context captures its effective toolchain, environment, build flags, platform, cgo settings, and workspace configuration. Direct LSP clients must supply this deliberately; they cannot assume the daemon's startup environment matches every caller. Configuration changes invalidate or replace incompatible contexts. [S10](https://github.com/go-extras/goplsd/issues/11) decides when backend sharding is necessary.

## Freshness and editing

Protocol readiness means that initialization and transport negotiation completed. It does not prove that analysis reflects the latest filesystem state. The broker must honor file-watch registrations, detect external edits and topology changes, and establish a freshness barrier before reporting semantically current results. Missed events require recovery; an open file queried successfully is not proof that newly added packages were discovered. [S15](https://github.com/go-extras/goplsd/issues/16) and [S16](https://github.com/go-extras/goplsd/issues/17) own this behavior. Provenance and freshness metadata use optional, backward-compatible MCP `_meta` fields or separate broker status; native content/result schemas remain intact.

Read-only semantic queries may legitimately return dependency files outside a checkout. Source edits require a stricter policy: preserve target context, file/document versions, and content preconditions; reject stale or out-of-scope edits. Native rename proposals remain proposals unless a separate authorized application operation accepts them. [S17](https://github.com/go-extras/goplsd/issues/18) defines this distinction.

Editors receive independent LSP sessions and unsaved overlays. An agent may explicitly attach to one editor session; its default context uses saved files. Backend recovery must not invent or silently transfer unsaved content. Editor replay requires supported client reconnect/reinitialization behavior, verified in [S14](https://github.com/go-extras/goplsd/issues/15) and [S20](https://github.com/go-extras/goplsd/issues/21).

## Lifetime and resource policy

Contexts load lazily, deduplicate concurrent creation, and hold leases for clients and active requests. Idle contexts retain their keeper until the resource policy unloads them. Teardown closes agent MCP connections before the keeper, then releases registrations and handles. A live backend process alone does not retain a disconnected upstream session.

[S19](https://github.com/go-extras/goplsd/issues/20) defines limits for active contexts, memory pressure, indexing concurrency, idle retention, frame sizes, queued bytes, and output buffers. Slow readers receive bounded backpressure or a documented disconnect. Registered projects may outnumber loaded contexts. If every retained context is pinned, the service must queue or reject new work explicitly. Per-context memory estimates must be labelled as estimates. Performance and cross-worktree cache claims require measurements under [S22](https://github.com/go-extras/goplsd/issues/23)–[S24](https://github.com/go-extras/goplsd/issues/25); a common process does not imply that all session state is shared.

## Local access and failure boundaries

The service runs under the current user's identity. Broker IPC requires private runtime paths and platform-appropriate ownership controls. The raw backend endpoints are part of the same boundary.

The private variant authenticates every native MCP TCP route with a random per-epoch bearer read from an owner-only file. Broker and LSP sockets have owner permissions/ACLs and peer checks; debug is disabled. The stock experiment deliberately remains a separate qualification path. See [S05](https://github.com/go-extras/goplsd/issues/6) and the patch ledger for the complete access boundary and tests.

Failures invalidate the affected backend epoch and handles. Recovery rebuilds eligible disk contexts; pending requests receive explicit outcomes rather than silently executing against another session. A backend failure can affect all contexts in its shard. [S20](https://github.com/go-extras/goplsd/issues/21) and [S26](https://github.com/go-extras/goplsd/issues/27) cover recovery and fault injection.
