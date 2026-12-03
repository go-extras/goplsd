# M2 implementation and release acceptance

M2 covers S14 and S26–S32. A source implementation, a PR smoke result, and a
qualified portable v1 candidate are separate states. Release qualification is
accepted only for one immutable commit and the digests of its extracted native
artifacts. M3 research remains outside portable v1.

| Story | Production implementation | Required evidence |
| --- | --- | --- |
| [S14 / #15](https://github.com/go-extras/goplsd/issues/15) | `lsp`, `editor list`, explicit `mcp --editor-session`; independent native sessions in `internal/editor`; versioned overlay edit guard | `TestNativeEditorIsolation`: two editors, three agents, unsaved definitions/diagnostics/rename, ordinary saved disk changes, keeper reconstruction, stale handles and epoch recovery |
| [S26 / #27](https://github.com/go-extras/goplsd/issues/27) | Bounded LSP/MCP framing, callback ownership, cancellation/deadlines, saved-file and overlay freshness, authenticated IPC | Native package matrix; transport/manager/fault tests; race suite; actual foreign-user denial; all [M1 gates](m1-acceptance.md) remain required |
| [S27 / #28](https://github.com/go-extras/goplsd/issues/28) | Per-user launchd integration, immutable installed versions and captured environment | Native macOS lifecycle fixture on amd64 and arm64; generated plist/escaping; interrupted activation and rollback |
| [S28 / #29](https://github.com/go-extras/goplsd/issues/29) | Optional systemd user unit; foreground `serve`; graceful private shutdown | Native Linux lifecycle under a user manager, foreground packaged CLI smoke, ownership and failure fixtures |
| [S29 / #30](https://github.com/go-extras/goplsd/issues/30) | Native Windows AF_UNIX/owner SID boundary; optional interactive scheduled task; immutable executable paths | Native Windows worktree/editor/protocol and lifecycle tests, ACL/ownership tests, locked-version update/rollback |
| [S30 / #31](https://github.com/go-extras/goplsd/issues/31) | `scripts/release.py`: deterministic bundles, manifests/checksums/notices, safe verification/extraction | Independently rebuild both manager and private backend; reject tampering and traversal; native semantic requests through extracted binaries |
| [S31 / #32](https://github.com/go-extras/goplsd/issues/32) | [Runtime](runtime.md), [workspaces](workspace-resolution.md), [editors](editors.md), [installation](install.md), [releases](releases.md), and contributor guidance | Parsed [client entries](examples/clients.json), CLI help/argument contract test, repository links, native editor and packaged MCP workflow |
| [S32 / #33](https://github.com/go-extras/goplsd/issues/33) | Separate release qualification workflow and digest-bound acceptance collector | Mandatory quality jobs; native platform evidence; registry prior-format/corruption/interruption checks; at least 900 seconds of sustained use on every declared native target |

## Sustained workload

`TestNativeSoak` keeps one service alive across two registered projects,
same-module-path sibling worktrees, two conflicting editor overlays, and five
MCP agents. A recorded seed varies concurrent request order. The workload
changes saved files while preserving mtime, verifies semantic isolation,
disconnects clients, waits for configured idle eviction, restarts backend shards,
and reconnects with newly supplied overlays. It records manager queue/active
counts, inventories, process RSS, descriptors/handles where available, Go heap,
goroutines, iterations, restarts, and confirmed cleanup.

The `managerUsage`, `goHeapBytes` and `goroutines` samples cover the test
process, which contains both the service and its scripted editor/MCP clients.
They are not an isolated production-daemon measurement. `backendUsage` records
each separate backend child. Explicit client teardown releases the test's
cleanup ownership before reconnecting; emergency callbacks still run if the
workload stops early. Heap samples reflect the normal Go collection schedule.

Resource admission is checked against the configured count/byte policy. RSS is
an observation per backend epoch and platform, not a universal ceiling or a
claim that shared processes eliminate duplicate analysis. Missing counters are
reported as unavailable. All owned session/process sets must be empty after
cleanup. The report and raw Go JSON log are bound to the candidate artifact
digest by the acceptance collector; a short developer run is rejected for v1.

## Qualification boundary

Routine PRs build and exercise native artifacts without the expensive soak.
The separate `Release candidate qualification` workflow runs the sustained
workload and aggregate collector. The collector rejects failed jobs, skipped or
missing mandatory tests, absent platforms, stale commits, altered artifacts and
unconfirmed cleanup. No ordinary test, workflow, or installer publishes a tag
or release. See [release instructions](releases.md) for executing the gates.

The initial release uses project registry schema v2 and tests controlled schema
v1 fixtures. Unknown schemas and corrupted state are retained and rejected;
they are not partially rewritten. Installed-version rollback preserves project
configuration. Compatibility with an arbitrary older executable is not inferred
from the existence of a previous-version directory.

Native execution is mandatory. Local environments that forbid AF_UNIX cannot
qualify IPC or editor integration; cross-compilation and explicit environment
skips are recorded separately from passing platform evidence. Final PR evidence
must name the exact commit and CI runs. The release-gate issues close with merged
implementation and recorded evidence; publication of v1 remains a separate act.
