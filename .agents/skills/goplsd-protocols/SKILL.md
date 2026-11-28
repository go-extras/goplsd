---
name: goplsd-protocols
description: "Implement or review goplsd LSP and MCP framing, initialization, capability handling, request forwarding, session routing, or native gopls compatibility. Use when wire behavior or connection identity changes. Skip registry-only changes, pure Go refactoring, and documentation edits that do not change a protocol contract."
---

# LSP and MCP contracts

## Define the exact boundary

Identify the method, direction, negotiated protocol version, and required
capabilities before changing dispatch. Read the affected contract in the
[architecture](../../../docs/architecture.md) and the pinned backend's source
when using a gopls-specific extension. Keep such extensions behind a small
version-tested adapter; do not infer support from a listening port.

Obtain a keeper's identity on that keeper's connection. Bind requests to the
selected context and backend epoch when admitted. A later root selection,
reconnect, or backend restart must not retarget in-flight work.

## Preserve protocol meaning

Treat client request IDs, progress tokens, and cancellation as connection-scoped
values. Preserve valid string and numeric IDs through routing; do not collapse
distinct clients into one ID namespace. Map responses to the original caller
and reject late replies from obsolete generations. Handle notifications
without manufacturing responses.

Implement the server-to-client methods needed by advertised capabilities,
including configuration and watcher registration. Advertise only behavior the
client actually supports. Reply explicitly to unsupported requests instead of
leaving the backend waiting. Deny `workspace/applyEdit` unless a separately
authorized, validated application path is enabled.

For MCP, preserve advertised native tool names, schemas, content, and error
semantics for admitted calls. Make a policy refusal explicit before dispatch;
do not silently strip results or replace native tools with lookalikes.
Use optional metadata or a separate broker status surface for provenance.
Protocol initialization, semantic readiness, and filesystem freshness are
different states.

Distinguish a rename proposal from applying edits. The audited native gopls
rename tool returns a unified diff; LSP can return a structured
`WorkspaceEdit`. Recheck the pinned implementation on upgrade and preserve
its behavior. Never infer write authorization from receiving a proposal.

## Exercise both directions

Test through real framing and dispatch with a controllable peer: interleave
clients that reuse IDs, issue callbacks during requests, cancel queued and
active work, and deliver late responses after reconnect. Assert completion,
routing, and explicit failure outcomes rather than matching log text.

Enforce frame and message-size limits before unbounded allocation. Bound queued
bytes and output buffering, including for a slow reader. Keep diagnostics off
protocol stdout. Test malformed and truncated input without letting one
connection corrupt another.

Use a pinned real gopls fixture for extensions and native-tool compatibility;
fake peers alone cannot establish upstream behavior. Record the negotiated
versions and backend revision. Follow the
[verification guidance](../goplsd-verification/SKILL.md) for the remaining checks.

Consult [sources](../../SOURCES.md) when updating compatibility assumptions.
