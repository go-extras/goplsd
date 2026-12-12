# Stock backend compatibility

[S03](https://github.com/go-extras/goplsd/issues/4) implements the narrow stock
adapter in [internal/backend](../internal/backend). It checks executable
identity, discovers independently logged listeners, initializes the actual
keeper connection, and verifies native MCP initialization. The M1 service uses
a separately qualified [private variant](backend-patch.md); this document keeps
stock behavior distinct from the additional authentication, ownership and cache
guarantees. The [runtime guide](runtime.md) describes the production launch path.

## Qualified matrix and upgrade policy

The executable matrix is [SupportedReleases](../internal/backend/releases.go).
Each row has a checked-in [release fixture](../internal/backend/testdata/releases)
and startup/protocol fixtures under [testdata](../internal/backend/testdata).
Unit tests require the fixture rows and executable matrix to agree. CI derives
its real-backend jobs from those rows and runs the two-worktree harness three
times for every qualified version.

| Backend release | Backend build toolchain | Attached transport | MCP protocol | MCP server identity |
| --- | --- | --- | --- | --- |
| `v0.24.0` | Go 1.27 or newer; CI uses Go 1.27.4 | SSE, `/sessions/<keeper session ID>` | `2025-11-25` | `gopls`, `v1.0.0` |

The MCP implementation version `v1.0.0` is an upstream wire field, **not** the
gopls release. The release is established independently through embedded Go
build information and `gopls version`. The audited source is
[`1f9922d1dcc5836d5c5bcb552c8fed230f885372`](https://github.com/golang/tools/tree/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls),
with module checksum
`h1:nPO/LffYa4sP62Ueuema5PPnZPGaZjGl+vZGvbTek4g=`.

Versions absent from the matrix fail with `unsupported_backend`. This includes
older releases, newer patch versions, development builds, prereleases, malformed
version output, and unqualified module checksums. There is no best-effort or
nearest-version fallback. Replaced main modules or dependencies are rejected.
An upgrade requires a source audit, a new matrix row and fixtures, and successful
real-worktree coverage; changing the default tool pin alone does not qualify it.

The local default in [tools/versions.env](../tools/versions.env) selects the
backend installed by `make backend-tools`. It does not widen the adapter's
supported matrix. The broker's minimum supported compiler is Go 1.27.4. The
gopls core that goplsd uses from its fork for #341 requires Go 1.27, and
1.27.4 is the oldest 1.27 release with a qualified package loader.
The Go SDK selected by a project profile is independent of that floor.

## Executable and session identity

Executable inspection requires an absolute path, resolves symlinks, reads the
selected regular file's build metadata, and records its filesystem identity and
SHA-256 digest. The bounded `version` subprocess must report the same exact
release. File identity and bytes are rechecked around that probe and against the
path returned by the keeper's handshake. Replacing a file at the same path or
changing its contents does not preserve the inspected identity. A same-file
alias is accepted only while both paths still resolve to the inspected file.

The digest is a local change detector. It is not an upstream signature or remote
process attestation. The process owner supplies the intended launch environment,
rechecks identity immediately before launch, and must establish which process
and listeners it owns. Atomic execution identity and platform supervision are
[S04](https://github.com/go-extras/goplsd/issues/5).

The supervisor assigns a nonzero backend epoch that it never reuses. The
adapter's `Initialize` calls `gopls/handshake` on the supplied keeper connection
itself, validates the returned executable path and independent debug listener,
then completes LSP `initialize` and `initialized`. It uses neither an inspection
subprocess nor the ordering of a global session list. Concurrent keepers keep
their own results; duplicate live session IDs fail explicitly.

Handles contain both epoch and native session ID. Retiring an epoch or keeper
invalidates its handles. A new backend may reuse a numeric session ID, but that
does not make an old handle valid. Native endpoints are constructed only from a
current handle, and no failure silently retargets work to another session.
Retired IDs remain reserved for that epoch, so an ID reused within the same
epoch cannot reactivate an old handle. The adapter retains at most 65,536 such
IDs; exhausting that budget requires a new backend epoch.

## Listener discovery and protocol verification

The pinned source exposes the MCP address through a startup record and reports
the debug address separately. The adapter consumes only logs from the caller's
owned backend epoch. It recognizes complete LF or CRLF records with the pinned
`mcp.go:<line>:` and `serve.go:<line>:` prefixes, or bare records after an owner
has removed those prefixes. Partial records cannot complete discovery.

MCP records must contain a literal loopback address and a nonzero valid port.
Debug records use `http://localhost:<port>`; the qualified launch configuration
is `-debug=127.0.0.1:0`, so the adapter normalizes that record to the explicitly
selected IPv4 bind address. Other debug bind configurations need qualification.
The debug address is never used as the MCP address. Equal listeners, conflicting
repeated records, malformed recognized records, truncated EOF, and budget
exhaustion fail explicitly. Identical repeated records are harmless.

Discovery retains one incomplete line and no complete log history. It accepts
at most 1 MiB before the complete listener pair and at most 8 KiB per line.
After discovery, ordinary log volume does not consume a lifetime byte budget;
the per-line bound and 1 MiB per-write bound still apply. Later conflicting
records invalidate subsequent snapshots. The adapter rechecks discovery when
using the endpoint. Unknown ordinary log lines establish no protocol fact.

An HTTP response or open port is insufficient. The attached endpoint must
complete MCP initialization with the expected protocol, server name, server
implementation version, and tools capability. The native SDK connection is
bound to the captured epoch/session. These checks reject a wrong service; they
do not authenticate local users. Protecting raw backend TCP listeners remains
[S05](https://github.com/go-extras/goplsd/issues/6), and the stock MCP identity
alone does not prove which process answered.

## Readiness, deadlines, and failures

The adapter reports independent facts:

| Fact | Required evidence |
| --- | --- |
| Process started | The process owner records successful launch |
| LSP initialized | Same-connection handshake and validated LSP initialization complete |
| MCP initialized | Native MCP initialization and expected identity checks complete |
| Workspace loaded | Remains false in this adapter; requires semantic evidence |
| Fresh | Remains false in this adapter; belongs to S16 freshness barriers |

Neither loading progress completion nor an empty diagnostics result changes the
last two facts. The real-worktree harness uses positive source sentinels for its
own static fixture; that does not become a general production freshness claim.

Callers carry one context across the startup sequence. Executable inspection
has a five-second cap and an 8 KiB output limit; files larger than 256 MiB are
refused. Discovery has a ten-second stage cap. The adapter's 30-second startup
deadline also bounds initialization and the first native MCP attachment, so successful
earlier steps do not reset the remaining budget. Earlier caller deadlines and
cancellation take precedence over buffered success or a later backend failure.

Failures use the [S33 taxonomy](contracts.md), with fixed adapter operation
labels for doctor/status integration. Public error strings and serialized
failure data exclude arbitrary backend output, credentials, and filesystem
paths. Private causes remain available to local `errors.Is`/`errors.As` callers.
Cancellation means work was abandoned; it does not claim that the backend
interrupted analysis. Owners still close and join their transports and child
processes on failure or retirement.

## Reproduction and evidence scope

With the preferred compiler on Linux:

```sh
go mod download
make backend-tools
make feasibility
```

The target uses the configured backend pin and performs three uncached runs.
To test another **already qualified** matrix entry with an explicitly installed
binary, set both overrides:

```sh
make feasibility \
  FEASIBILITY_BACKEND=/absolute/path/to/gopls \
  FEASIBILITY_VERSION=v0.24.0
```

The selected binary's metadata and reported version must agree with that
expected version and the matrix. The overrides do not bypass qualification.
`FEASIBILITY_ARTIFACTS` selects the output directory. Each CI matrix job uploads
its three runs under `stock-gopls-feasibility-<version>`; any failed matrix job
fails the aggregate `CI` gate.

Protocol fixtures exercise missing and unknown fields, unsupported identities,
incorrect services, truncated startup records, cancellation, concurrent keeper
identity, and reused session numbers after restart. Native tests on Linux,
macOS, and Windows cover the portable policy/parser implementation. The real
backend experiment remains Linux-only because its process/listener ownership
checks use `/proc`; unit tests and cross-platform compilation do not establish
portable service lifecycle or endpoint permissions.

The original [M0 feasibility record](feasibility.md) is retained as historical
evidence. Current CI executes the production compatibility adapter through the
same two-worktree scenario, preserving native tools and cleanup assertions.
