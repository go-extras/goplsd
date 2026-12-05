# Private backend qualification and patch ledger

The managed service requires the separately qualified private backend. Stock
gopls remains available to the isolated compatibility experiment; it cannot be
selected as a private managed backend merely by changing its filename or version
output. The [stock adapter contract](compatibility.md) still applies to that
comparison path.

## Qualified identity

| Field | Required value |
| --- | --- |
| Upstream module | `golang.org/x/tools/gopls@v0.24.0` |
| Upstream commit | `1f9922d1dcc5836d5c5bcb552c8fed230f885372` |
| Upstream module sum | `h1:nPO/LffYa4sP62Ueuema5PPnZPGaZjGl+vZGvbTek4g=` |
| Private variant | `v0.24.0-goplsd.4` |
| Patch SHA-256 | `8c96a272be5739d29cf0b841008bc779777c71b04d525f30e5e62f4dede6b8d9` |
| Build | Go 1.27 or newer; preferred compiler from `go.mod` |
| Authentication | `bearer-file-v1` |
| Discovery record | `GOPLSD_PRIVATE_MCP_V1` |

[Build script](../scripts/build-backend.py), [patch](../patches/gopls-v0.24.0-private-mcp.patch),
and [managed adapter](../internal/backend/private.go) carry the same pin. The
script verifies the downloaded module checksum and source revision, applies only
the checked-in patch, and builds with `-mod=readonly`, `-trimpath`, and
`-buildvcs=false`. The version override is `-X main.version=...`; upstream `main`
copies this into its internal version package.

The sidecar `<binary>.manifest.json` contains format version, private variant,
upstream version/revision/module sum, patch digest, final binary digest, and build
compiler. Admission checks its bounded JSON, exact pin, embedded module identity,
absence of dependency replacements, binary digest, and executable version.
Executable identity and bytes are checked again before launch and against the
same-connection native handshake. The sidecar detects accidental replacement and
identifies a reproducible source selection. It is not a signature or a defense
against a compromised same-user installer.

```sh
GO=/absolute/path/to/preferred/go python3 scripts/build-backend.py
GOPLSD_TEST_PRIVATE_GOPLS=/absolute/path/to/output/gopls \
GOPLSD_REQUIRE_PRIVATE_IPC=1 go test -count=1 ./internal/supervisor ./internal/service
```

Windows output defaults to `gopls.exe`. Normal qualification runs the source
regressions before writing the binary and manifest. `--skip-tests` is an explicit
local build-only option and does not qualify a release. The required native CI
matrix omits it.

## Compatibility boundaries

| Boundary | Classification | Enforcement |
| --- | --- | --- |
| LSP initialize/initialized, callbacks, shutdown/exit | Public protocol | Bounded keeper framing and capability tests; native service test |
| MCP initialize, tools/list, tools/call and SSE | Public protocol with pinned SDK behavior | Native tool schema/result preservation; connection-scoped client and cancellation |
| `gopls/handshake`, numeric native session ID, `/sessions/{id}` | Probed native extension | Same LSP connection, exact executable, backend epoch, qualified release |
| Stock startup logs and debug endpoint | Internal compatibility assumption | Stock experiment only; bounded version-selected parser |
| Authenticated discovery record and owner lifetime pipe | Private patch contract | Exact source/binary provenance and protocol readiness checks |
| Initial-load progress title | Pinned observation of attempt completion | Never used alone as proof of successful package loading |
| New-session filesystem cache invalidation | Private freshness patch | Fail-before/pass-after content regression and blocked-read epoch regression |

Native attached MCP currently advertises an empty initialize `instructions`
field. Upstream embeds instruction text but does not assign it in the attached
server's `ServerOptions`; the bridge preserves what the backend actually returns.
No semantic tool implementation is copied into goplsd. Readiness, workspace load,
and freshness are separate facts.

## Endpoint and lifetime ownership

The broker and LSP listeners use pathname sockets under a verified private
runtime directory. Linux and macOS use owner-only directory/socket permissions,
OS singleton locking, and peer UID checks. Windows uses native AF_UNIX pathname
sockets, protected owner DACLs, `LockFileEx`, and peer-process token SID checks.
Windows AF_UNIX enforces pathname access permissions, as documented by
[Microsoft](https://devblogs.microsoft.com/commandline/af_unix-comes-to-windows/)
and its [IPC documentation](https://learn.microsoft.com/en-us/windows/win32/ipc/interprocess-communications).
The Windows implementation is tested natively in the required CI matrix;
cross-compilation alone is not permission or lifetime evidence.

Raw native MCP remains a literal loopback TCP listener, protected by a random
256-bit bearer credential on every HTTP route and method, including SSE GET and
POST. The credential is in a separately protected file, is regenerated for each
owned process, and is never part of a URL, native protocol transcript, status
response, or routine log. The adapter adds it only after confining the request to
the qualified endpoint and native session path. Ambient credentials, redirects,
cookies, proxies, and unrelated SSE POST routes are refused. The debug listener
is disabled. Private mode refuses a non-Unix LSP listener or missing MCP listener.

Private HTTP sets a five-second header deadline, a 16 KiB header limit, and a
budget of 256 accepted unauthenticated connections. Excess pending connections
are closed before request goroutines are created. Successful bearer validation
releases that pending slot; there is no response deadline on authenticated SSE.
Rejected requests close their connection and have a bounded body-drain deadline.

A versioned discovery record contains only `address` and `authentication`.
The owned-log parser waits for that record; an earlier stock-style listening log
does not establish protection or readiness. The supervisor's owned process,
epoch, lifetime pipe, same-connection handshake, LSP initialization, and native
MCP initialization supply the remaining identity and readiness evidence. Parsed
endpoint metadata is consumed internally, not forwarded into ordinary logs.

The child inherits only the read end of an owner lifetime pipe. Unix uses FD 3;
Windows uses an explicitly inherited native handle. EOF terminates the private
backend after either orderly service shutdown or abrupt owner death. Ordinary
shutdown first retires MCP clients and keepers, then closes the pipe, with bounded
escalation through the original child process handle. There is no persisted-PID
adoption or arbitrary process signalling. Singleton locks, private epoch paths,
and inode-aware socket cleanup prevent stale files from becoming authority.

## Patch inventory

Maintenance owner for all entries is the `go-extras/goplsd` maintainers, tracked by
[S25](https://github.com/go-extras/goplsd/issues/26). The patch is intentionally
limited to transport/lifetime ownership, the freshness boundary required by a
saved-file or independently retained editor session, and one import step that
would otherwise run Go outside the managed invocation policy.

| Entry | Problem and scope | Reproducer / regression | Removal condition |
| --- | --- | --- | --- |
| P1: private MCP | Stock raw loopback MCP bypasses an outer broker's user boundary | `TestGoplsdPrivateTransportAuthentication` exercises actual patched `mcp.Serve`; missing/wrong header yields 401 for GET, POST, PUT; valid header reaches native routing; query credential has no authority | Qualified upstream provides an equivalent effective owner boundary for every raw MCP route |
| P2: owner pipe and private launch checks | A detached child may outlive a crashed broker; debug/LSP TCP could bypass the intended deployment | Required native supervisor test closes the owner's pipe, observes child exit and epoch invalidation; platform jobs exercise inherited-handle behavior | Qualified upstream offers a verified parent-bound lifetime and equivalent endpoint restrictions |
| P3: filesystem epoch | The shared inode/mtime cache can return pre-edit content to a newly created keeper when an edit preserves timestamps | `TestGoplsdCacheSameTimestamp` fails on stock with the exact stale-content cause and passes on the patch; `TestGoplsdCacheInflightReadDoesNotRepopulate` blocks an old read across reset | A qualified upstream freshness mechanism passes both regressions without this patch |
| P4: workspace checksum guard | Go workspace mode can create or update `go.work.sum` even with `-mod=readonly` | `TestGoplsdWorkspaceChecksumReadOnly` proves stock creates the file and the patched snapshot refuses the write; `TestWorkspaceChecksumGuard` covers the direct supervisor query and preservation of existing checksum bytes | Qualified Go/gopls provide a read-only workspace loading mode that passes the same mutation regression |
| P5: watched-file progress | A managed editor's progress acknowledgment can block native disk invalidation and its LSP fence | `TestGoplsdWatchProgressDoesNotBlockDiskUpdates` resolves the updated disk declaration through an unsaved overlay while the editor holds the callback. `TestGoplsdWatchProgressStopsOnShutdown` checks cleanup with an unanswered callback. | Qualified upstream incorporates saved changes independently of optional progress callbacks and passes both regressions |
| P6: signature import step | Changing a signature formats the declaring file through `imports.Process`, which starts `go env` and `go list -m` with the process environment and working directory instead of the session's managed settings | `TestGoplsdChangeSignatureUsesManagedImports` puts a recording `go` first on `PATH` and drives `gopls.change_signature`, the `unusedparams` fix, the lazy `removeUnusedParam` action and a signature rename through an unsaved buffer. Stock starts `go env -json …`, `go env GOWORK` and `go list -m -e -json …`; the patch starts none and keeps a renamed import. | Qualified upstream formats the rewritten declaration without its own Go runner, or with the session's runner and environment, and passes the same regression |

P6 replaces the call to the public `imports.Process` in
`rewriteSignature`. The private path runs the same import fixer and formatter
with an import source built from the type-checked declaring package: package
names come from its dependency metadata, and no candidate is offered for a
missing reference. Removing or reordering parameters can only leave an import
unused, so the step deletes imports and never resolves new ones. It starts no
Go command, reads no module cache and makes no network request. The names are
needed: an import whose package name differs from its last path element
(`renamed "example.test/signature/other"`) would otherwise be dropped. The
upstream entries that reach this step are the `gopls.change_signature` command,
the `unusedparams` fix, the lazy `refactor.rewrite.removeUnusedParam`,
`moveParamLeft` and `moveParamRight` actions, and a rename at the `func`
keyword whose new name is a function type. Stock mode keeps the upstream call.

P5 keeps one watched-file progress report in flight per managed native session.
The report starts in a goroutine and ends after the change handler and its
diagnostic work finish. Further watched-file changes proceed while this
optional report is pending. Session shutdown cancels its pending registration.
The handler still updates the saved-file snapshot before acknowledging the
change through the LSP fence. See the [editor reconciliation investigation](editor-reconciliation-investigation.md).

P3 clears the memoized filesystem on **private** `cache.NewSession` and before
processing on-disk changes in an existing private session. The live-editor
regression `TestGoplsdLiveEditorDiskRefresh` covers timestamp-preserving writes
without discarding the editor session. Each read
captures the cache epoch before I/O and only updates the cache if that epoch is
unchanged. Existing immutable snapshot handles remain owned by their original
sessions. A pre-reset in-flight read cannot repopulate the new epoch. Stock mode
keeps its original behavior. The manager still scans content, rebuilds after an
observed change, validates initial package loading, and rejects a result if its
post-request observation changed; resetting a cache does not make arbitrary
filesystem writes atomic.

The in-flight regression uses an mtime before the `synctest` clock's year-2000
origin. Its no-invalidation control must populate the cache; resetting the epoch
must prevent the same blocked read from repopulating it. A local mutation check
that removed the effective epoch comparison failed with `cached=1 want=0`, so
the test detects the guard's absence rather than the recent-write cache bypass.

P4 adds an exact-content overlay for the active workspace checksum file, including
an empty overlay when it does not exist. Go then explicitly refuses any necessary
checksum update. It does not synthesize a different `go.work`, change workspace
membership, or write a temporary replacement into the project. Both native
go/packages loading and native Go-command invocations use this guard; the
supervisor's direct package-validation query applies the same policy with private
temporary files. Required checksum maintenance remains an explicit user action.
The guard uses each invocation's effective `GOWORK`, including a final
`GOWORK=off` override, rather than a remembered ancestor workspace. Both paths
refuse non-regular checksums and cap reads at 16 MiB through a checked descriptor.
Unix opens use nonblocking semantics so a FIFO replacement cannot stall before
the type check. The wrapper shares this guard with workspace-resolution queries.

Source anchors for the pin:

- [MCP listener and SSE ownership](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/mcp.go).
- [Server watcher creation and shutdown](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/server/general.go).
- [Memoized filesystem](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/fs_memoized.go).
- [Native session construction](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/session.go).

## Lifecycle research disposition

The build pipeline copies the minimal qualification tests into an isolated
upstream source checkout. These tests use synthetic directories, an empty native
session registry where sufficient, real fsnotify resources, real SSE framing,
and owned HTTP listeners. They require no private repository or user credential.
The lifecycle and stale-content/checksum baselines run against pristine upstream;
private transport, mode, read-bound, and cache-epoch tests qualify the patch.

Observed locally on 2026-11-29, Linux amd64, Go 1.27.4, with three cycles per
candidate:

| Candidate | Expected owner lifetime | Observed on stock and patch | Disposition and managed remedy |
| --- | --- | --- | --- |
| Server file watcher | `server.Shutdown` should release its watcher and prevent callbacks | Per cycle: inotify descriptors `0 → 1` after native shutdown; a subsequent file write still triggers its callback; explicit watcher close restores `0` | **Confirmed.** Managed configuration rejects `fileWatcher` except `"off"`; client-owned bounded subscriptions are closed with the keeper. No unsafe close-under-lock backport is applied |
| Native MCP/SSE | Native session retirement should retire its attached streams | Per cycle: SSE reader goroutines `0 → 1` after session retirement, still live after 200 ms; explicit client close returns readers to `0` | **Confirmed.** The adapter retires connection lifetimes and closes/joins every owned MCP client, including backend loss and downstream disconnect |

The source watcher test exercises production `server.Shutdown` with an actual
watcher assigned to that server. It deliberately isolates ownership from package
indexing. The SSE test initializes a real SDK client through production
`HTTPHandler`, retires the native session, and measures its retained reader.
These are focused lifetime reproducers, not a claim that every upstream goroutine
or operating-system resource has been exhaustively audited. Source inspection
alone did not determine the dispositions above.

The local executor refuses AF_UNIX socket creation with `EPERM`. Thus local
keeper framing/race, lock/ownership, patched HTTP authentication, and upstream
resource regressions ran here; real broker/private-LSP lifecycle requires the
mandatory Linux/macOS/Windows native CI jobs. An environment skip is not a pass.
`GOPLSD_REQUIRE_PRIVATE_IPC=1` converts that limitation into a CI failure.

## Updating, reporting, and licensing

For an upstream update, change the module version/revision/sum and variant;
reinspect the source anchors and native tool catalog; regenerate the focused
patch; update its digest in the builder, managed adapter, and this ledger; then
run both pristine and patched regressions plus every native platform gate. A
changed characterization result requires an explicit new disposition and removal
decision. The same applies if the upstream SDK changes SSE lifetime behavior.
Do not accept an upgrade solely because a version string or TCP port matches.

An upstream report should include the relevant `patches/testdata/*_test.go` reproducer,
exact source/toolchain pin, expected ownership, numeric observations, and the
bounded command. This repository supplies that reporting bundle; it does not
claim that an upstream issue or patch has been submitted. Existing source links
are provenance, not fabricated issue numbers.

The checked-in patch retains upstream copyright context. Upstream Go tools use
the BSD-style license in their pinned `LICENSE`; redistribution of a patched
binary must include that notice and disclaimer. The builder copies it verbatim
as `LICENSE.upstream` beside the executable and manifest. The wrapper, added
private guard code, and qualification tests use this repository's MIT license;
the builder includes that notice as `LICENSE.goplsd` as well. Preserve applicable
dependency notices when packaging distributions; do not relabel upstream source
or binary as exclusively MIT. See [third-party notices](../THIRD_PARTY_NOTICES.md).
