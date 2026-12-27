# Readiness, failure, and request contracts

This document specifies [S33](https://github.com/go-extras/goplsd/issues/34).
The executable reference policy is in
[internal/contract](../internal/contract). Its tests exercise the public
coordinator with scripted peers and serialize transport envelopes. The package
does not start a daemon, discover projects, implement protocol framing, or
validate a real gopls workspace. Future adapters must implement these contracts;
passing the policy tests does not establish their runtime behavior.

## Context identity and state

A context identity contains an opaque generated context ID, a backend epoch, and
a session/context generation. The full tuple is captured when admitting a
request. A module path, branch name, reused session integer, or current global
selection cannot substitute for it. Restart advances generation, even after a
temporary inactive non-Go selection. A backend restart also requires a new
epoch from its owner.

State events also carry the identity captured when their work started. A late
load/freshness callback from an obsolete session cannot initialize a newer one.
Reading the current identity just before submitting an old callback would defeat
this guarantee and is not permitted for adapters.

Five facts are independent: process started, endpoint ready, session initialized,
workspace load validated, and freshness confirmed. A socket connection does not
prove session initialization; initialization does not prove loading or freshness.
Only a `ready` context can dispatch semantic work.

| Current state | Evidence or event | Next state / effect |
| --- | --- | --- |
| New automatic non-Go selection | Resolver confirms an existing non-Go directory | `inactive`, reason `non_go_workspace`; no backend work |
| New Go selection | Valid identity and bounded request limits | `starting` |
| `starting` | Owned process has started | Still `starting`; awaiting endpoint |
| `starting` with process evidence | Endpoint is available | `initializing` |
| `initializing` | Session initialization completes | `loading` |
| `loading` | Broker establishes successful workspace loading | Still `loading`; awaiting freshness |
| `loading` with successful load, or `degraded` | Freshness requirement is satisfied | `ready` |
| `ready` | Filesystem/build context becomes dirty | `degraded`; new dispatch waits |
| `loading` | Workspace load fails | `failed`, `workspace_load_failed` |
| `initializing` | Session initialization fails | `failed`, `backend_failure` |
| Active state | Invalid configuration or backend disconnect | `failed`, typed cause; pending calls fail |
| Non-inactive, non-retiring state | Retirement begins | `retiring`; pending calls fail as stale |
| `retiring` | Owner confirms old resources stopped | `inactive`, reason `stopped` |
| `failed` or `inactive` | Controlled repair with a newer generation | Fresh startup or inactive selection |

An illegal transition returns `invalid_configuration` without changing the
state. The owner must join obsolete work before calling `Restart`; this policy
method does not perform cleanup or replay editor overlays. Active contexts cannot
be rebound by `Restart`. The full root-change workflow belongs to
[S13](https://github.com/go-extras/goplsd/issues/14).

A successfully validated workspace with zero relevant packages is distinct from
a workspace whose load failed or remains unverified. A normal-looking empty
semantic result cannot establish the successful-load fact.

## Inactive MCP startup

Automatic invocation outside Go remains a responsive, initialized MCP server.
`InactiveMCP` supplies a normal initialization result with broker `serverInfo`,
the tools capability, an explanatory instruction, and optional namespaced status
metadata. `tools/list` returns exactly an empty array:

```json
{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}
```

No backend launch is authorized by the inactive state, and request admission is
rejected as `not_ready`. An explicitly selected non-Go or unavailable root
returns `unavailable_root`; a missing automatic root is also an error, not
silently treated as a valid non-Go directory. A root is non-Go when it lies
outside every registered checkout and has no `go.mod` or `go.work` in it or
above it. A selected root that resolves to a module but loads no packages,
such as a nested module that holds no Go source, fails initial validation with
`workspace_load_failed`.

The transport first negotiates a supported MCP revision and then supplies that
revision to `InactiveMCP`. The reference fixtures use the initialization-based
`2025-11-25` revision. This is not a claim to support every newer revision or a
new stateless lifecycle. Later tool-list changes and controlled rebind are adapter
work, so this initializer does not advertise `listChanged`.

## Errors and transport mappings

Machine consumers use `code`, identity, retryability, retry guidance, and stage.
Human messages may change. `Error` retains an optional local cause for
`errors.Is/As`, but its text and JSON never include that cause. Status, LSP data,
and MCP metadata contain only the bounded `Failure` structure: there is no
environment dump, source-file content, root path, or arbitrary backend transcript
field. Context IDs must be generated opaque identifiers; invalid path-like IDs
are omitted from errors.

| Category | Meaning | Retryable |
| --- | --- | --- |
| `invalid_configuration` | Selected configuration is invalid | No |
| `unsupported_backend` | Version/capability cannot meet the contract | No |
| `unavailable_root` | Explicit root unavailable or not Go | No |
| `unknown_context` | Requested context does not exist | No |
| `ambiguous_context` | Selection does not identify one context | No |
| `stale_generation` | Request/reply belongs to an obsolete incarnation | Yes |
| `not_ready` | Required semantic evidence is missing | Yes |
| `workspace_load_failed` | The Go command cannot list the packages, or none of them loads completely | No |
| `cache_unavailable` | Selected Go cache path is invalid or unavailable | No |
| `module_inputs_unavailable` | Required inputs are absent from the selected offline module cache, and no package loads completely without them | No |
| `workspace_checksum_missing` | `go.work.sum` lacks entries required by the selected workspace | No |
| `toolchain_unavailable` | The selected Go SDK is older than the workspace or a dependency requires, and downloads are disabled | No |
| `backend_failure` | Backend operation or connection failed | Yes |
| `permission_denied` | Requested access is unavailable | No |
| `timeout` | End-to-end deadline expired | Yes |
| `cancelled` | Caller abandoned the request | No |
| `resource_exhausted` | Required resources unavailable | Yes |
| `overloaded` | Bounded admission capacity exhausted | Yes |

Retryability permits a caller to consider another attempt after the condition
changes. It never authorizes automatic replay of an edit or another operation
with uncertain effects. Overload returns 250 ms retry guidance, not a guarantee
that capacity will exist then.

Broker failures accepted for a request are copied to its captured identity, so
outer outcome and inner failure metadata cannot name different generations.
The original error value is not modified.

For initialized LSP requests, cancellation maps to `RequestCancelled`
(`-32800`), invalid selection/configuration to `InvalidParams` (`-32602`), and
the remaining semantic failures to `RequestFailed` (`-32803`), with typed
extension data. Semantic `not_ready` is not `ServerNotInitialized` (`-32002`).
A changed backend generation is not automatically document-content modification,
so it is not assigned `ContentModified`. Native LSP errors retain their original
codes and data; adapters must not run them through the broker mapping.
See [LSP 3.17 error codes](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#errorCodes).

For an admitted MCP tool call, a broker execution failure uses a normal
`result` containing text and `isError: true`. Optional metadata under
`go-extras.github.io/goplsd/error` supplies the typed failure. It does not create
a replacement native output schema. While a resilient connection has no loaded
project, or if the loaded project needs too long, some Go tools answer from the
source files. Their result is not an error, begins with `PARTIAL ANSWER` and carries
`go-extras.github.io/goplsd/partial` instead of context metadata. See
[Keep the connection open during a load failure](runtime.md#keep-the-connection-open-during-a-load-failure).
A resilient connection also answers for files that the build of a loaded
project leaves out. It appends a text part to the native content, and only
`go_file_context` for such a file replaces a native error with a partial answer.
See [Files that the build leaves out](runtime.md#files-that-the-build-leaves-out).
Malformed JSON, invalid requests, unknown
methods, and unknown tool names use their separate JSON-RPC errors; unknown
tools map to `-32602`. A frame that cannot be decoded gets a null-ID error,
`-32700` for invalid JSON and `-32600` for any other undecodable message, and
the session continues. An undecodable response, such as a null-ID error, gets
no reply. A native tool error with `isError: true` remains a failure
even when the JSON-RPC call itself succeeded. Native results, instructions, and
explicit native JSON-RPC errors pass through unchanged for admitted operations.
See [MCP tools](https://modelcontextprotocol.io/specification/2025-11-25/server/tools).

## One request budget and terminal outcome

`Admit` reserves capacity immediately and derives one deadline from the earlier
of the caller's deadline and the configured request timeout. That context covers
queueing, initialization, refresh, backend work, and response delivery. The
adapter must begin this budget at its request boundary, retain it across every
phase, and provide cancellation-aware I/O.

`Dispatch` requires readiness. `AcceptReply` checks the captured identity and
enters delivery; neither successful computation nor a failed backend reply ends
the deadline. `Delivered` records a complete response write.
`FailDelivery` records a failed write. A timeout during delivery wins over a
pending semantic reply, including a pending tool error.

The coordinator fixes one terminal outcome under one lock and suppresses later
completion attempts. A stale reply to a newer request is rejected without killing
the valid newer request. Once delivery succeeded, a later cancellation cannot
rewrite that success.

This model cannot retract bytes already written or stop an adapter that ignores
cancellation. The transport must bound writes, handle partial output, close or
otherwise retire a damaged stream, and join its own work. These are required
implementation obligations, not behavior proved by a pure policy test.

`MaxPending` bounds retained broker requests, including delivery. It does not
count unjoined backend operations after local abandonment. In particular,
unsupported cancellation does not release an actual backend slot or lease.
Adapters and [S19](https://github.com/go-extras/goplsd/issues/20) must bound those
resources until the work exits; a client cannot bypass backend admission by
repeatedly cancelling requests.

## Cancellation

Cancellation before admission creates no request. Queued cancellation removes
the reservation and prevents dispatch. After dispatch, the local result becomes
cancelled and late replies are ignored. A separate cancellation signal allows
the adapter to propagate cancellation where supported.

Status distinguishes capability (`unknown`, `supported`, `unsupported`),
cancellation requested, notification forwarded, and explicit acknowledgement.
Forwarding is recorded only after an actual notification write. It does not mean
that backend work stopped. An acknowledgement requires separate evidence; the
ordinary LSP/MCP fire-and-forget notification provides none.

LSP cancellation still requires a response for the original request, using its
defined cancellation error. Under the pinned MCP cancellation contract, the
receiver should suppress the cancelled request's response; `MCPToolError`
therefore returns no result for `cancelled`. The local structured outcome remains
available. A cancelled notification itself never receives a response. MCP
`initialize` must not be cancelled by the client; an initialization deadline
requires transport-level cleanup rather than an invalid cancellation notification.
See [MCP cancellation](https://modelcontextprotocol.io/specification/2025-11-25/basic/utilities/cancellation)
and [LSP cancellation](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#cancelRequest).

## Pinned upstream evidence and limits

The source audit for gopls v0.24.0 uses commit
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`.
[Session setup](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/server/general.go)
waits for initialization and then ends its progress without propagating a load
error from that wait. The
[snapshot API](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/snapshot.go)
does not make a workspace-package getter a load-success barrier.
[Headless workspace diagnostics](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/workspace_diagnostics.go)
can report no diagnostics for an empty graph, and the
[LSP diagnostics path](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/server/diagnostics.go)
suppresses some workspace status errors without open overlays.

Consequently, `EventWorkspaceLoaded` and `EventFresh` mean broker-established
evidence. They are not new gopls RPCs, and adapters must not emit them solely
because native progress ended or a tool returned an empty result. The executable
[S02 experiment and evidence](feasibility.md) supply the
pinned-backend observations; a fixture's positive sentinel is evidence for that
fixture, not a general workspace flush method. Production load validation and
freshness barriers remain implementation work.

## Runnable coverage

The package tests cover serialized inactive initialization and empty tool lists,
explicit bad roots, independent readiness facts, successful zero-result
completion versus initial-load failure, configuration repair, queued
cancellation, supported and unsupported cancellation, cancellation/delivery
races, deadline expiry at every stage, overload, backend disconnect, retirement,
stale replies, failed-reply delivery, stable transport mappings, and diagnostic
redaction. Fake time advances deadlines without wall-clock sleeps.

Run the focused package checks with the repository's configured Go toolchain:

```sh
go test ./internal/contract -count=1 -timeout=45s
go test -race ./internal/contract -count=1 -timeout=45s
```

These checks validate the policy boundary and serialized envelopes. They do not
exercise a complete stdio server, native endpoint security, filesystem watchers,
real cancellation interruption, or live editor recovery.
