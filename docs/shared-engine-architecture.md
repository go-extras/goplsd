# Shared engine architecture

Status: **accepted** for [#341](https://github.com/go-extras/goplsd/issues/341)
step 2, with a condition. The maintainer accepted option B on 2026-12-12 and
asked for an end-to-end prototype before further implementation. The
prototype must prove sharing across worktree paths, correct worktree
binding, editor isolation and recovery on broken code. It does not exist
yet. Moving gopls into the broker process does not by itself count as
sharing or as functional parity.

## Requirement

The [frozen contract](shared-engine-contract.md) asks the shared engine for
57 LSP methods, 11 admitted commands, 14 fixes, 26 code action kinds, 8
inlay hint kinds, the analyzer baseline (248 analyzers, 161 on by default)
and 15 MCP tools. It also asks for error-tolerant analysis, cold attachment
to broken code and isolated unsaved buffers. The engine must share unchanged
package work across worktrees and clients.

## What one gopls process shares today

The qualified backend keeps one `cache.Cache` for every session. That cache
holds only a memoized file system and goimports state. The parse cache
belongs to each session, the metadata graph to each view, and type-checked
packages and their indexes to each snapshot. Export data, analysis
summaries, diagnostics, cross-references, method sets, test indexes and
symbols are written to the on-disk `filecache`, which sessions and
processes share. The `filecache` is keyed by the package key.

The package key does not identify a package independently of its location.
`localPackageKey` hashes the package ID that `go list` reported, the IDs of
its dependencies, and the `file.Identity` of every file. That identity is
the file's URI and the hash of its content. Packages in the module cache or
GOROOT have the same absolute path in every worktree, so their keys and
cached results are shared. Workspace packages are not shared: the same
package at `/w1/pkg` and `/w2/pkg` gets two keys, two parses, two type
checks and two `filecache` records.
[localPackageKey](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/check.go#L1544),
[file.Identity](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/file/file.go#L22)
[Cache](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/cache.go),
[Session](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/session.go),
[Snapshot](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/snapshot.go)

Identical worktrees therefore reuse disk results, but each session parses,
loads metadata and type-checks the packages it needs again, and keeps them
in memory. `scripts/probe_shared_sessions.py` measures this directly. It
attaches four identical copies of this repository (480 Go files) to one
private backend, opens two files in each and records the live heap after
garbage collection:

| Run | 1 session | 2 | 3 | 4 | Mean per added worktree |
| --- | ---: | ---: | ---: | ---: | ---: |
| A | 195 MiB | 275 | 320 | 356 | 54 MiB |
| B | 177 MiB | 238 | 282 | 333 | 52 MiB |

These runs used macOS arm64, `v0.24.0-goplsd.4` and 25 s of settling per
session. The host was busy, with a one-minute load average of about 25 on
11 CPUs. An earlier run with 15 s of settling measured 667 MiB for the first
session while background analysis was still running, and is excluded. Each
identical worktree adds about 30% of the first session's live heap. That
heap is duplicated work, not new information. The existing large-corpus
reports show the same shape at scale. On Ptah under LSP, ten worktrees used
24–27 GiB PSS against 3.7–3.8 GiB for one
([Ptah scale](ptah-scale.md), [performance research](performance-research.md)).

The saved-file index removes that duplication for navigation. An identical
worktree costs no parse or type check, and memory at ten worktrees is
95–96% lower ([acceptance](indexed-agent-acceptance.md)). It reaches that
by keeping only compact facts from complete, valid packages.

## Options

### A. Extend the semantic index

Add lazy syntax, types and analyzer state to the immutable package artifacts
of `internal/semanticindex`. Then implement the contract on that state.

- The sharing, verified inputs, persistence and resource gates already
  exist and pass for navigation.
- The index rejects incomplete and erroneous packages. It publishes nothing
  until a package graph is complete, and it keeps no syntax trees or
  `go/types` objects. The diagnostics prototype that worked around this
  timed out on navigation after the first clean save, and the cause was
  never attributed ([study](indexed-diagnostics-feasibility.md)).
- Nearly every contract entry would need a new implementation. Completion,
  refactorings, code actions, fixes, inlay hints and most analyzers live in
  `gopls/internal`, a module-internal tree that another module cannot
  import. Reusing them means copying them and adapting their pervasive
  dependence on gopls `cache.Snapshot`, `cache.Package` and parsed-file
  types to a different storage model.

### B. Adopt the gopls core and share its storage

Fork the qualified gopls core (`cache`, `golang`, `server`, `analysis`,
`protocol` and their internal `x/tools` dependencies) and run it in the
broker process. Replace its per-session and per-view storage with
process-wide storage keyed by a location-independent package identity.
The existing package key cannot serve as that identity because it includes
absolute file URIs; see the next section.

- Parity follows from the source: `TestNativeSharedEngineBaseline` can run
  against the embedded core unchanged. Error-tolerant analysis, partial
  packages, diagnostics on broken code, cold attachment to invalid code and
  per-session overlays already exist upstream.
- Sharing needs a location-independent package identity and a binding
  layer that presents shared results under each worktree's paths. The
  design follows. Storage moves out of the session and view, but the
  feature code keeps working with ordinary `cache.Package` values.
- The cost is the fork. The core is about 92,000 lines without tests
  (`golang` 36k, `cache` 19k, `protocol` 18k, `server` 8k, `analysis` 8k)
  plus 188 `x/tools` packages in its dependency closure. Go does not allow
  importing `gopls/internal` from another module, so the goplsd entry
  point must live inside the fork's gopls module, which keeps its upstream
  module path. The fork is a separate repository,
  [go-extras/golang-tools](https://github.com/go-extras/golang-tools); see
  "Delivery". Each upstream upgrade becomes a rebase of the goplsd
  commits, like the private backend patch today, and there will be more of
  them. The upstream BSD license and notices carry over.

## Shared package identity and worktree binding

### Identity

A shared key replaces each absolute file path by a location that does not
depend on the checkout:

- For a file under a workspace root, the root's role and the path relative
  to that root. The role is the main module, a `go.work` module or a local
  `replace` target, named by the module path.
- For a file outside every workspace root, such as the module cache or
  GOROOT, the absolute path. These files are already shared.

The shared key hashes:

- the package path, the package name and the module's Go version;
- the build configuration (GOOS, GOARCH, tags, cgo setting, flags);
- for every compiled Go, Go and assembly file, its location and content
  hash;
- the import map, with each dependency's shared key instead of its
  `go list` ID;
- the type sizes and the view type.

The location-dependent `linkTarget` and related-information settings belong
to the presentation layer, not to the type-check key.

Two packages share work only if their shared keys are equal. The key
covers every input of type checking, and dependencies enter it through
their shared keys. Equal keys therefore mean the same files and contents
at the same relative locations, checked against equal dependencies. An
unsaved buffer changes its content hash, so a package with a modified
overlay gets its own key. Two editors with the same unsaved content may
share; neither can observe content it does not already have.

Some packages cannot be relocated and stay private to their worktree with
the current per-path key:

- cgo packages, whose generated files carry absolute paths;
- files with `//line` directives naming absolute paths;
- packages whose load inputs could not be verified.

The metadata graph from `go list` is keyed separately. The key is the
verified load inputs: `go.mod`, `go.sum` and `go.work` contents, the package
directory listing and the build configuration. The semantic index already
proves these inputs per checkout, and its proofs are the candidate source.

### Binding

Shared values keep positions as `token.Pos`. The process-wide parse cache
gives every parsed file a unique base. A worktree binds a shared package
through its own view of each file:

- a `ParsedGoFile` with the worktree's URI and the shared AST, source and
  token data;
- a twin `token.File` with the same base, size and line table, named with
  the worktree's path.

Every `token.Pos` from the shared syntax and `types` objects then resolves
to the requesting worktree's file. Feature code produces that worktree's
locations, diagnostics and edits without changes. Results that leave the
engine pass two checks:

- Each URI must belong to the requesting worktree, to the module cache or
  GOROOT, or to a file outside the workspace that the request may read.
- Edits keep the existing document-version and disk-precondition checks of
  `internal/editguard`.

Cached indexes that store URIs, such as cross-references, are recorded per
binding or stored with relative locations; the prototype determines which.

## Recommendation

Choose **B**. Option A would reimplement or copy most of the same upstream
code and adapt it to a storage model that cannot represent broken code. The
recommendation does not keep a native process for any contract entry. Keep
the index as the navigation path until B meets the #44 navigation gates
itself, then retire it or keep only the parts that B reuses.

## Delivery

1. **Fork mechanics.** Branch `goplsd/v0.24.0` of
   [go-extras/golang-tools](https://github.com/go-extras/golang-tools)
   starts at upstream `gopls/v0.24.0`. It keeps the upstream history,
   module paths and tests, and carries goplsd changes as separate commits,
   beginning with the private backend patch and the `goplsdengine` entry
   package. goplsd replaces gopls with a `gopls/v0.24.0-goplsd.N` tag of the
   fork and x/tools with the `v0.51.1-goplsd.N` tag of the same commit,
   whose `go.mod` equals that of the x/tools version gopls requires.
   `make fork-check` verifies both in CI.
2. **Prototype.** Run the embedded core in the broker with the shared key,
   process-wide shared packages and the binding layer. The prototype must
   show:
   - identical packages at different absolute paths share analysis, as
     type-check counters show;
   - definitions, diagnostics and proposed edits name the correct
     worktree;
   - unsaved changes of two editors stay isolated;
   - attachment to broken code and `valid → invalid → valid` work without
     a navigation stall;
   - no native backend or fallback is used, and memory is measured.

   Moving gopls into the process does not count as progress toward sharing
   or parity on its own.
3. **Engine.** Serve keeper and editor sessions from the embedded core
   behind the existing manager and editor interfaces.
   `TestNativeSharedEngineBaseline` must pass with no backend executable.
   Done for tests: `engine.Factory` implements `manager.Factory` and
   `editor.Backend`, and the harness passes on it with and without sharing
   (#349 and #350). `serve --engine` selects it in production without a
   backend bundle, and a restart drains the shard and starts a new epoch
   with a fresh engine. Each session runs its profile's Go: the fork's
   `internal/gocommand` resolves `go` on the `PATH` of the session's
   environment. Still open: making the engine the default and qualifying
   it for release.
4. **Shared storage.** Analyzer results are shared (see
   [Shared analysis](#shared-analysis)), and the counters and retention
   budget below are in place. Extend sharing to package indexes and
   metadata.
   Bound retention by reference counts and a budget, and publish counters
   for parses, type checks, cache hits and retained bytes per kind.
5. **Integrated slice.** Use three worktrees with shared dependencies,
   through MCP and two editors. It passes only if:
   - identical packages are type-checked once;
   - the probe's live heap per added identical worktree is at most 10% of
     the first session;
   - every response meets the request deadline in both execution orders;
   - the baseline harness passes.

   The resource and latency gates of #251 apply afterwards. Results are in
   [Integrated slice](#integrated-slice). The schedule and budgets for
   those measurements are frozen in the
   [qualification page](shared-engine-qualification.md).

## Prototype results

The prototype is the commit
`gopls/internal/cache: share type-checked packages between worktrees` on the
fork branch, tag `gopls/v0.24.0-goplsd.6`. It implements the shared key,
the process-wide store and the binding layer described above. Sharing is
off unless `engine.Options.Sharing` enables it, and no production route
uses the engine yet. `go test ./internal/engine` checks the five agreed
conditions without a backend executable:

| Condition | Test | Result |
| --- | --- | --- |
| Identical packages at different paths share analysis | `TestSharingChecksIdenticalWorktreePackagesOnce` | The first worktree checks 3 packages and the second checks none, binding 10–12 packages. Without sharing, each worktree checks 12. |
| Definitions, diagnostics and edits name the correct worktree | `TestSharingChecksIdenticalWorktreePackagesOnce`, `TestSharedDiagnosticsNameTheirWorktree` | Definition, references and rename edits in the second worktree name only its files. Diagnostics published for a shared broken package name each worktree's own file. |
| Unsaved changes of two editors are isolated | `TestSharingKeepsUnsavedBuffersIsolated` | Two editors of one worktree with different buffers for the same file, a saved-file client and a sibling worktree's editor each see only their own symbols and diagnostics. |
| Broken code and `valid → invalid → valid` | `TestSharingRecoversFromBrokenCode` | A cold attach to a broken worktree, and the same transitions in a buffer and on disk, answer every request within the 15 s request deadline. |
| No backend or fallback; memory measured | `TestSharingLiveHeapReport` | The engine serves in-process. Memory is in the table below. |

The tests pass three times in a row with the race detector. The upstream
marker suite, `gopls/internal/test/marker`, passes on the fork with sharing
off. It also passes with sharing forced on, which bound 1,097 packages
while checking 1,513 from syntax.

`TestSharingLiveHeapReport` measured the live heap after garbage
collection. It attached four copies of this repository, opened two files
in each and waited for the counters to settle. The host was macOS arm64
with Go 1.27.5 and a one-minute load average of 18–34 on 11 CPUs.

| Sharing | 1 session | 2 | 3 | 4 | Mean added per worktree | Syntax checks added per worktree |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Off | 985 MiB | 1,139 | 1,284 | 1,430 | 148 MiB (15%) | 29–119 |
| On | 1,091 MiB | 1,151 | 1,208 | 1,267 | 59 MiB (5.4%) | 3–6 |

With sharing on, the first session holds 106 MiB more: the retention limit
keeps 67 type-checked packages alive for later worktrees.

## Shared analysis

Tag `gopls/v0.24.0-goplsd.10` extends sharing to analyzer results. For a
package that type checking may share, the analysis cache key uses the
shared package key and the relative names of the package's other and
ignored files. The stored summary names the view's folder by a
placeholder in diagnostic locations, messages, fix edits and command
arguments, and each worktree reads it back under its own folder.
`Stats.AnalysisHits` counts results read from the cache.

The other packages, mostly in the module cache, are keyed by their shared
key too, which for them is a hash of their absolute inputs and all their
dependencies. Their ordinary package key hashes only the packages that
type references reach, and that set depends on which package handles are
evaluated together: `go/callgraph/internal/chautil` reached `unsafe` in one
worktree and not in the next, so its key and the keys of its dependents
differed, and their analyzers ran again in each worktree even without
sharing. With sharing off, the ordinary key is used unchanged.

`TestSharingAnalyzesIdenticalWorktreePackagesOnce` opens a package with an
analyzer finding in two identical worktrees. With sharing, the second
worktree runs no analyzers; its diagnostics and quick-fix edits name only
its own files. Without sharing it runs them for all three packages again.
The upstream marker suite passes with sharing forced on. The diagnostics,
workspace, misc and codelens integration suites give the same results
with sharing forced on as with it off; seven tests fail in their
forwarded mode on this host either way.

The same probe on four copies of this repository at the branch's revision,
on a host with a load average of 15–37 on 11 CPUs:

| Sharing | 1 session | 2 | 3 | 4 | Mean added per worktree | Analyzer runs added per worktree | Syntax checks added per worktree |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Off | 1,096 MiB | 1,297 | 1,549 | 1,727 | 210 MiB (19%) | 43–114 | 85–156 |
| On | 1,188 MiB | 1,245 | 1,302 | 1,358 | 57 MiB (4.8%) | 0 | 0 |

The corpus now depends on the gopls fork, so these numbers are not
comparable with the prototype table. The remaining per-worktree cost is
not shared yet:

- The metadata graph and package handles belong to each view.

## Integrated slice

`TestEngineIntegratedSlice` runs delivery step 5 on one engine with sharing
and no backend process. Three identical worktrees share a dependency
module outside them. Each worktree is served through MCP (`go_search`,
`go_diagnostics`, `go_symbol_references`, `go_file_context`), and the
first two also through an editor (definition, hover, references). The
worktrees are attached in the order 0, 1, 2 and, on a fresh engine, 2, 1,
0. In both orders the first worktree checked 3 packages from syntax and
ran 3 analyses, the next two checked and analyzed nothing, and the
slowest response took about 50 ms against a 10 s deadline. With the probe
on this repository, an added identical worktree costs 4.8% of the first
session's live heap ([Shared analysis](#shared-analysis)), within the 10%
limit, and the contract harness passes with and without sharing. The
slice therefore meets its four conditions; the #251 gates are still to be
measured on their own corpora and hosts.

## Cache compatibility across updates

The embedded engine computes its identity once per broker process. It
includes the versioned gopls fork when available, the Go runtime version
and the SHA-256 digest of the broker executable. The workspace profile
combines this identity with the selected Go command and build inputs.
Both single-module and go.work indexes use the result in their store keys.
If the broker cannot verify its own executable at startup, it chooses a
process-specific identity so a later process must rebuild.

Copying the same binary preserves compatibility. Switching from the old
fork-only identity, changing builds or switching engines causes a cold
lookup. Old entries remain available to a matching build until normal
eviction. No migration rewrites them or deletes a user's cache. The gopls
core separately namespaces its file cache by executable digest and checks
the full digest in `exe.sha256`. In-memory shared packages live only in
the current process.

## Profiles and settings on the engine

Stage 5 of #341 asks which existing profile and settings restrictions the
engine keeps, which no longer apply and which it cannot support. The
classification below covers every restriction in profile validation
(`internal/project/config.go`), editor settings (`internal/editor/state.go`)
and index eligibility.

Kept, because they protect workspace isolation for every backend:

- Profile environment keys are Go environment variables only, with
  `GOTOOLCHAIN=local`, `GOENV=off`, `CGO_ENABLED` of `0` or `1`, `GOWORK` of
  `off` or an absolute path, and `GOPROXY` entries without credentials,
  queries or fragments. The Go executable and `GOWORK` paths are absolute.
- An editor may repeat a profile setting or environment value only when it
  matches; `directoryFilters` keep the profile exclusions after the editor's.
- `vulncheck` is forced off, `telemetryPrompt` to false and `fileWatcher` to
  off; `linksInHover: "gopls"` and `allowImplicitNetworkAccess` are refused.
  The engine runs these settings through the same policy before the core
  sees them.

No longer needed with the engine: index eligibility. The index accepts only
the linux/amd64, linux/arm64, darwin/amd64, darwin/arm64 and windows/amd64
targets, `CGO_ENABLED=0`, `-mod=readonly` or `-mod=vendor`, and the settings
it understands; Hybrid borrows a backend session for any other profile. The
engine has no eligibility rule of its own: a profile passes the same
validation as for a backend keeper and is served by an engine session, so
it needs no fallback. The contract harness runs on the engine with
`mcpTools` enabling every optional tool. The rules stay for
`mcp --indexed` itself.

Engine-specific:

- A profile's Go executable must be named `go` (`go.exe` on Windows) and be
  the first `go` on the profile's `PATH`, since the core looks that name up
  there (#355). Another name is refused with `invalid_configuration`; a
  backend process could run it.
- Sharing, the retention budget and the core's log are process-wide options
  of `serve --engine`, not profile settings.

No setting needs migration: the engine is the gopls core, so it interprets
every forwarded setting as the backend does, and the contract records each
one as shared ([shared engine contract](shared-engine-contract.md)). cgo
inputs are handled as described in [cgo inputs](#cgo-inputs).

## cgo inputs

The go command keys the Go files that cgo generates on the package
directory, the reported compiler version and the flags. A warm build cache
therefore keeps stale generated files after an edit to a header outside the
package directory, after a header is deleted, or after the compiler is
replaced at the same path ([cgo study](indexed-cgo-feasibility.md)). The
core type-checks those generated files, so the engine would answer with
stale types, as a backend process does.

An engine disk session whose profile enables cgo (`go env CGO_ENABLED`) uses
a private build cache when the read roots contain C-family inputs or Go
sources that import `"C"`. The cache lives under the runtime directory and is
removed when the session closes. A bounded inspection of Go import headers
selects the private cache when it cannot rule out cgo. Filtered scopes also
use it without inspecting Go sources outside the filters.

Adding the first possible cgo input to a running session replaces the session
and switches caches before publishing the new generation. A C-family file
change or compiler launcher change replaces an existing private cache within
the same request. The regression `TestEngineInlineCgoRevalidatesTheCompiler`
covers an inline C preamble at first attach and introduced into a live session.

The disk session resolves the first argument of Go's CC, CXX, and FC
commands on the profile's PATH. It repeats lookup to detect a newly
available earlier executable and checks the selected file's identity,
size, mode, and modification time. A replacement with a different file
identity invalidates the private cache even with the same metadata.

`TestEngineCgoInputsInvalidateGeneratedFiles` checks a header outside the
package directory, a header inside it, a compiler wrapper replaced at the
same path, and a deleted header. Without the private cache the first change
already returns the stale length. Scope and limits:

- Headers outside the read roots, such as SDK and system headers, count as
  part of the compiler installation and are revalidated only with the
  compiler launcher.
- The launcher check observes the executable selected by PATH. Compilers
  and tools invoked indirectly by the launcher are outside this check.
- A new session regenerates every cgo package of the context with a cold
  cache, which took a few seconds per change in the study.
- Editor sessions keep the shared cache and see C-family changes only on
  their next restart, as with a backend.
- `pkg-config` runs as the go command runs it; its output is not part of
  the identity.
- cgo packages are not shared between worktrees, because their compiled
  files lie outside the checkout.

`TestEngineCgoLocationsAndDivergentWorktrees` covers locations and worktrees
with sharing on. Two worktrees of one cgo module whose header defines a
different array length each report their own length, and an edit in one
leaves the other unchanged. References to a Go declaration in a cgo file
return the original file and lines, as the generated files' line
directives map them. A definition of a C name, such as `C.EXT_N`, returns a
location in a generated file in a Go build cache, outside every root; gopls
has no C source location to give, and goplsd passes the location through
as a backend does. A client must not treat it as a source location, and it
dangles once the cache that holds it is removed.

## Counters and retention

`engine.ReadStats`, and the `work` field of the engine's status, count for
the whole process:

| Counter | Meaning |
| --- | --- |
| `Loads`, `LoadedPackages` | `go/packages` loads and the packages they returned |
| `Parses`, `ParseHits` | Go files parsed, and files found in a parse cache |
| `SyntaxChecks`, `ImportChecks` | packages type-checked from syntax, and for import only |
| `SharedBinds`, `SharedCores` | packages bound from another session's result, and live shared results |
| `ExportHits` | imports read from cached export data |
| `OverlayChecks` | syntax checks of packages that include an unsaved buffer |
| `AnalysisRuns`, `AnalysisHits` | packages whose analyzers ran, and results read from the cache |
| `Retained`, `RetainedBytes` | shared results kept for later sessions, and their Go source size |

A shared result lives while a session uses it. The process also keeps the
most recently used results for later sessions, up to 1,024 results and
8 MiB of their compiled Go source; `engine.Options.RetentionBytes` changes
the budget. On this repository the 67 retained results held 4.9 MB of
source and 91 MiB of heap (1,188 MiB for the first session against 1,097
MiB without retention), about 19 bytes per byte of source. Without
retention the second worktree added 120 MiB instead of 57 MiB: it read 72
more packages from export data, each into a copy of its own, instead of
binding retained results.

Shared results are released with their users. The store holds them by weak
reference; only sessions and the retention list keep them alive.
`TestSharedStateIsReleasedWithItsSessions` ends two sessions that shared
packages, with retention set to keep none, and sees the process hold no
shared result after garbage collection. A batch that needs a package
another batch is checking waits for that check; it stops waiting when its
own request is cancelled, and checks the package itself when the other
check fails or is cancelled (the fork's `TestClaimSharedCheck`). The
type-checking CPU limit and the manager's session and admission limits
apply to the engine as they do to a backend.

Packages with cgo or assembly files, files outside the folder, or IDs that
name absolute paths are never relocated: other worktrees reuse their
results only where the absolute paths match, as in the module cache. Files with absolute `//line`
directives are not detected yet. A one-off measurement on a busy host is
not a qualification; the #251 gates still apply to the integrated slice.

## Reproduce the probe

```sh
for i in 1 2 3 4; do rsync -a --exclude .git ./ "$work/wt$i/"; done
python3 scripts/probe_shared_sessions.py --backend "$backend" \
  --worktree "$work/wt1" --worktree "$work/wt2" --worktree "$work/wt3" --worktree "$work/wt4" \
  --open internal/service/hybrid.go --open internal/semanticindex/engine.go \
  --query Contract --settle 25
```

`$backend` is the private backend built by `scripts/build-backend.py`. Run
the probe with the Go SDK of the build profile first on `PATH`.

The in-process measurement uses the engine directly:

```sh
for i in 1 2 3 4; do rsync -a --exclude .git ./ "$work/wt$i/"; done
for sharing in 0 1; do
  GOPLSD_ENGINE_HEAP_WORKTREES="$work/wt1:$work/wt2:$work/wt3:$work/wt4" \
  GOPLSD_ENGINE_HEAP_SHARING=$sharing \
  GOPLSD_ENGINE_HEAP_OPEN=internal/service/hybrid.go,internal/semanticindex/engine.go \
  go test -count=1 -v -run TestSharingLiveHeapReport ./internal/engine
done
```
