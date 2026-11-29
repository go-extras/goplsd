# Proposed architecture

This is the production-service design. The [S02 experiment](feasibility.md) established its stock-backend construction for two static worktrees on Linux. The [S03 adapter](compatibility.md) implements its qualified compatibility boundary; the [shared contract](contracts.md) supplies executable readiness/request policy. Production supervision, registry, bridging, and freshness remain subsequent work. Story IDs refer to the [roadmap](roadmap.md) and [umbrella #1](https://github.com/go-extras/goplsd/issues/1).

## Process and session model

A user-level broker owns configuration, context identity, backend supervision, and client routing. It manages a shared gopls backend for each compatible profile group. Multiple backend processes are allowed when configuration or isolation requires them; a single process is not a correctness requirement.

```mermaid
flowchart TD
  E["Editors"] --> L["LSP forwarding"]
  A["Agents"] --> M["MCP bridge and routing"]
  R["Registry, profiles and lifecycle"] --> K["Keeper sessions per context"]
  R --> M
  L --> G["Shared gopls backend"]
  M --> G
  K --> G
```

For each loaded headless context, the broker maintains an initialized LSP connection: a **keeper**. Stock gopls creates a separate session for each connection. Its attached MCP handler serves native tools through `/sessions/<id>`, using that session's server and analysis state. The broker bridges each agent's MCP connection to the selected endpoint. It does not replace native tools with a newly implemented semantic API. Policy may reject unsupported or out-of-scope requests before dispatch. Admitted calls preserve native schemas and semantics; the bridge must not silently rewrite or partially filter their output.

This construction follows the inspected [serve](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cmd/serve.go), [LSP](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/lsprpc/lsprpc.go), and [MCP](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/mcp.go) code. The [S02 experiment](feasibility.md) demonstrates two same-module-path worktrees, native semantic queries, MCP reconnection, and keeper retirement on one stock backend on Linux. The [shared contract](contracts.md) defines readiness and failure policy; production supervision and routing remain separate implementation work.

## Context identity and routing

A project registry entry describes discoverable work; it does not imply a loaded context. Context identity combines physical checkout identity, resolved Go workspace roots, effective build profile, and compatible backend identity. The Git common directory groups related worktrees but must not merge their analysis. Branch names, module paths, and relative filenames are insufficient identities.

Workspace resolution must handle `go.work`, multiple modules, local replacements, nested checkouts, and path aliases. Two branches of one module remain separate contexts even when their module paths match. Creating a synthetic workspace containing every branch is not the proposed solution.

An ordinary MCP connection binds to one context. Fileless operations, including workspace search and diagnostics, inherit that binding. Multi-context clients require explicit per-call dispatch; there is no daemon-global current workspace. Client root changes cannot retarget an in-flight request. Automatic invocation outside Go has an explicit inactive behavior and must not launch a backend; an explicitly requested invalid root produces an error. [S07](https://github.com/go-extras/goplsd/issues/8)–[S13](https://github.com/go-extras/goplsd/issues/14) and [S33](https://github.com/go-extras/goplsd/issues/34) define these contracts.

## Discovery and configuration

The keeper obtains its session ID on its own LSP connection using the version-tested gopls handshake/session extension. A handle includes a backend epoch because numeric session IDs can be reused after restart. A separate inspection connection cannot provide the keeper's identity.

The MCP listener address is distinct from the debug address. The inspected backend logs an ephemeral MCP address but does not include it in the handshake response. The [S03 adapter](compatibility.md) implements a bounded version-tested parser, executable identity checks, epoch-scoped handles, and native MCP initialization checks. No arbitrary HTTP response proves that an endpoint belongs to the expected backend. The process owner supplies owned-log provenance; effective local endpoint authorization remains S05.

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

The inspected attached MCP server listens on TCP. An outer protected Unix socket does **not** stop direct access to that TCP listener. [S05](https://github.com/go-extras/goplsd/issues/6) must provide effective endpoint protection, potentially through a small supported upstream change, before a release claims private per-user access. This is a specific integration requirement, not a remote multi-tenant design.

Failures invalidate the affected backend epoch and handles. Recovery rebuilds eligible disk contexts; pending requests receive explicit outcomes rather than silently executing against another session. A backend failure can affect all contexts in its shard. [S20](https://github.com/go-extras/goplsd/issues/21) and [S26](https://github.com/go-extras/goplsd/issues/27) cover recovery and fault injection.
