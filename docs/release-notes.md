# Release notes for v0.1.0

These notes describe the portable service and the opt-in indexed saved-file
agent path as published in v0.1.0. Later versions differ: v0.2.0 runs gopls
inside goplsd, keeps the index on disk, and signs the macOS executables. The
[changelog](../CHANGELOG.md) lists what each published version contains. The
exact qualified version, source revision, platforms and artifact digests of a
release are in its `acceptance.json` asset and native workflow evidence.

## User-visible changes

- `goplsd mcp --indexed` provides a saved-file definition/reference path for
  related agent worktrees. It shares immutable package artifacts, retains a
  delta per checkout generation, and offers `goplsd_index_batch` so several
  related lookups use one source validation and one snapshot.
- An editor can use the shipped LSP forwarding command. Each editor owns a
  separate native LSP session, document versions and unsaved buffers.
- An MCP agent can explicitly select an editor session. Ordinary agents retain
  saved-file contexts. A disconnect or backend epoch change invalidates the old
  attachment handle; clients must reconnect explicitly.
- Per-user lifecycle commands install optional macOS LaunchAgents, Linux systemd
  user units and Windows login-start integration. Setup imports only the selected
  SDK's documented Go cache paths, including `go env -w`; runtime keeps
  `GOENV=off`. Foreground operation uses the same setup without an OS service
  manager.
- Immutable installed versions support verified staging, update and rollback.
  Uninstall preserves project configuration unless purge is requested.
- Reproducible native ZIP bundles include both the manager and private backend,
  source/patch/digest manifests, linked dependency licenses and install guidance.
- Portable native CI and a separate sustained-use workflow reject missing
  editor, isolation, ownership, lifecycle, migration or artifact evidence.

## Requirements and compatibility

The qualification matrix is Linux amd64/arm64, macOS amd64/arm64 and Windows amd64,
with explicit deployment baselines in [releases](releases.md). Use a Go launcher
compatible with the selected project's toolchain and the packaged pinned backend.
The service captures its launcher/environment deliberately. It queries the
selected SDK once for `GOPATH`, `GOMODCACHE` and `GOCACHE`; it does not inherit
arbitrary interactive-shell or `GOENV` settings.

The supported wire contract is LSP 3.17 and MCP `2025-11-25`. MCP uses stdio to the
broker and authenticated native attached sessions internally. Backend TCP
loopback alone is not an authorization boundary. Broker/LSP IPC uses verified
private local endpoints and platform owner checks. The installed backend is a
qualified private variant of upstream gopls v0.24.0; its exact revision, patch
identity, upstream links, security/freshness purpose and removal criteria are
recorded in the [patch ledger](backend-patch.md) and each binary sidecar.

Bundles have no publisher signature, notarization or artifact attestation. The
checksum and reproducibility policy is described in [releases](releases.md).
Installation never silently falls back to an incompatible stock gopls.

## Behavior limits

The indexed agent path is an explicit opt-in, not a replacement for native
gopls. Its qualified profile is one module with `GOWORK=off`, `CGO_ENABLED=0`,
the declared target, supported build tags, read-only module resolution, and
saved files. Go test variants are excluded by default. A separate profile with
`"indexTests": true` includes internal and external test packages and declares
that scope in every result. It supports definition and complete references only
for the documented symbol slice. Exact method correspondence includes supported aliases,
generic instantiations, structural interfaces, promoted methods, pointer/value
method sets, and package-private names. As in native gopls, `//line`
directives do not move results: locations name the physical file and range.
Constraint interfaces, function-local named type identities, cgo packages,
malformed line directives, unsupported profiles, and changing/over-budget
graphs fail explicitly. Diagnostics,
refactoring, unsaved overlays, and other native tools require ordinary
`goplsd mcp` or explicit editor attachment. Direct gopls remains the lower
latency choice for some single warm lookups; indexed batching and shared
residency are the intended resource-saving use case. See the
[indexed acceptance report](indexed-agent-acceptance.md) for measured trade-offs
and the [in-memory completion report](in-memory-optimization-completion.md) for
the optimization stop decision. The
[method-reference report](indexed-method-reference-results.md) publishes the
fixed decision corpus, exactness evidence, remaining refusals, and measured
representation cost.

An indexed latest-generation request compares the modification time and size of
its complete saved source scope. Files younger than two seconds are read again.
Restoring both an old modification time and size is unsupported. Filesystem
events on macOS and Windows only schedule eager indexing. Every request checks
its own worktree. On supported Linux filesystems, that check may reuse a
fail-closed kernel proof retained from a complete scan; unsupported or
invalidated journals repeat the traversal. Dependencies and the SDK are checked
on attach and after a `go.mod`, `go.sum`, or `go.work` change. Historical
snapshot tokens are immutable but do not claim current disk freshness.

The semantic index is in memory only. A complete daemon restart rebuilds it
from the accepted source and profile inputs; this candidate does not ship a
persistent semantic cache or an on-disk index migration path.

That rebuild is visible on the first indexed attach. With an empty isolated Go
build cache, a prepared module cache, and a fast Linux arm64 host, the measured
first correct attach times were:

| Pinned corpus | 4 CPU | 6 CPU | 8 CPU |
| --- | ---: | ---: | ---: |
| Large application | 40.33 s | 29.88 s | 25.81 s |
| `golang/tools` | 7.75 s | 5.95 s | 5.14 s |

CPU count alone does not predict another host's wall time; storage, per-core
performance, and contention also matter.

Initial indexed attachment uses a fixed 120-second initialization budget even
when ordinary requests use the default 30-second budget. If first-run indexing
exceeds that limit, the MCP
response uses error code `-32803`, reports a retryable `timeout`, and says to
retry `initialize`. Keep the daemon alive and repeat the same call: indexing
continues after the first client deadline and the retry can consume the
completed work. In the retained 120-second timeout probe the first attempt
ended at 120.01 seconds, the same-daemon retry initialized in 20.85 seconds,
and its first verified batch took 99.84 milliseconds. Restarting the daemon
would discard the in-memory progress. The controlled 4-CPU host completed
within the limit; the timeout path was forced with a 1-CPU quota on the same
host, so the retry result proves recovery behavior rather than a universal
4-CPU duration.

Saved-file freshness is a bounded observation contract, not an atomic snapshot
against arbitrary concurrent writers. Explicit editor attachments report the
selected editor state and preserve independent overlay ownership. The broker
does not merge editors' buffers, commit unsaved text to disk, or reconstruct
abandoned overlays after a crash. Reconnect requires supported client
reinitialization and replay.

Go native tools retain their documented schemas and semantics when admitted.
Policy refuses unsupported effectful operations explicitly; the exposed native
`go_vulncheck` tool is not enabled for execution until its subprocess effects
satisfy managed write/resource policy. Read-only results may refer to dependency
sources outside the checkout; writes remain subject to explicit scope and
version/provenance checks.

Editor command families are audited against the pinned source. Managed editor
sessions refuse native debug/web servers, test/generator execution and direct
module mutation. `change_signature` and the `unusedparams` fix are admitted:
the pinned backend formats the rewritten declaration without starting Go. Admitted
edit commands return guarded proposals to the originating editor. The detailed
configuration and command restrictions are listed in [editors](editors.md).

Windows integration uses the already qualified AF_UNIX/owner-DACL/token design,
not an unauthenticated TCP fallback. Filesystems or OS environments that cannot
meet owner or checkout-incarnation requirements fail explicitly. Optional user
service managers require the corresponding user/login session; foreground mode
is available where such managers are absent. Automatic machine-wide services,
login lingering, package-manager submissions and store distribution are outside
this candidate.

The earlier registry format is covered through controlled migration/refusal
fixtures. No historical published package is invented as an upgrade baseline.
Installation, update, recovery and cleanup commands are in
[installation](install.md); runtime context, freshness and edit behavior are in
[the runtime guide](runtime.md). Measured memory/performance improvements and
cross-project research remain [M3](roadmap.md#m3--measured-scale-and-extensions).
